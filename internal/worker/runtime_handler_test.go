package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"forcefield/internal/task"
)

type recordingBroker struct {
	mu    sync.Mutex
	ops   []BrokerOp
	calls []BrokerRequestPayload
	fail  map[BrokerOp]string
}

func (b *recordingBroker) CallBroker(ctx context.Context, req BrokerRequestPayload) (BrokerResponsePayload, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.ops = append(b.ops, req.Op)
	b.calls = append(b.calls, req)
	if msg, bad := b.fail[req.Op]; bad {
		return BrokerResponsePayload{OK: false, ErrorCode: "budget_exhausted", Error: msg}, nil
	}
	if req.Op == BrokerOpReserveTurn {
		return BrokerResponsePayload{OK: true, Data: json.RawMessage(`{"turn_index":1}`)}, nil
	}
	return BrokerResponsePayload{OK: true}, nil
}

func TestRuntimeExecuteHandler_SuccessAndBrokerAccounting(t *testing.T) {
	broker := &recordingBroker{}
	handler := NewRuntimeExecuteHandler(func(agentType string) (RuntimeStreamer, error) {
		return RuntimeStreamerFunc(func(ctx context.Context, req ExecutePayload) (<-chan RuntimeEvent, error) {
			ch := make(chan RuntimeEvent, 4)
			ch <- RuntimeEvent{Kind: RuntimeEventText, Text: "done!"}
			ch <- RuntimeEvent{Kind: RuntimeEventUsage, PromptTokens: 120, CompletionTokens: 30}
			ch <- RuntimeEvent{Kind: RuntimeEventTurnEnd}
			close(ch)
			return ch, nil
		}), nil
	})

	ctx := WithBrokerCaller(context.Background(), broker)
	res := handler(ctx, validFencing(), ExecutePayload{StepID: "s1", AgentType: "coding"})

	if !res.Success || res.ExitCode != 0 || res.Outcome != "completed" {
		t.Fatalf("unexpected result: %+v", res)
	}
	if res.TurnsUsed != 1 || res.PromptTokens != 120 || res.CompletionTokens != 30 || res.TotalTokens != 150 {
		t.Fatalf("unexpected usage: %+v", res)
	}
	if res.Summary != "done!" {
		t.Fatalf("summary = %q, want %q", res.Summary, "done!")
	}

	wantOps := []BrokerOp{BrokerOpStartRun, BrokerOpReserveTurn, BrokerOpReconcileUsage, BrokerOpFinishRun}
	if len(broker.ops) != len(wantOps) {
		t.Fatalf("broker ops = %v, want %v", broker.ops, wantOps)
	}
	for i, op := range wantOps {
		if broker.ops[i] != op {
			t.Fatalf("broker ops[%d] = %q, want %q", i, broker.ops[i], op)
		}
	}
}

func TestRuntimeExecuteHandler_BudgetExhaustedStopsBeforeStream(t *testing.T) {
	broker := &recordingBroker{fail: map[BrokerOp]string{BrokerOpReserveTurn: "max tokens exceeded"}}
	streamed := false
	handler := NewRuntimeExecuteHandler(func(agentType string) (RuntimeStreamer, error) {
		return RuntimeStreamerFunc(func(ctx context.Context, req ExecutePayload) (<-chan RuntimeEvent, error) {
			streamed = true
			ch := make(chan RuntimeEvent)
			close(ch)
			return ch, nil
		}), nil
	})

	res := handler(WithBrokerCaller(context.Background(), broker), validFencing(), ExecutePayload{StepID: "s1"})
	if res.Success || streamed {
		t.Fatalf("expected failure before streaming when reserve_turn fails (res=%+v, streamed=%v)", res, streamed)
	}
}

func TestRuntimeExecuteHandler_CancelPauseDeadlineClassification(t *testing.T) {
	t.Run("cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		handler := NewRuntimeExecuteHandler(func(string) (RuntimeStreamer, error) {
			return RuntimeStreamerFunc(func(ctx context.Context, req ExecutePayload) (<-chan RuntimeEvent, error) {
				return nil, ctx.Err()
			}), nil
		})
		res := handler(ctx, validFencing(), ExecutePayload{StepID: "s1"})
		if res.Success || res.Outcome != "cancelled" || res.Cause != "context_cancelled" {
			t.Fatalf("unexpected cancel result: %+v", res)
		}
	})

	t.Run("deadline exceeded", func(t *testing.T) {
		handler := NewRuntimeExecuteHandler(func(string) (RuntimeStreamer, error) {
			return RuntimeStreamerFunc(func(ctx context.Context, req ExecutePayload) (<-chan RuntimeEvent, error) {
				return nil, context.DeadlineExceeded
			}), nil
		})
		res := handler(context.Background(), validFencing(), ExecutePayload{StepID: "s1"})
		if res.Success || res.Outcome != "failed" || res.Cause != "timeout" {
			t.Fatalf("unexpected timeout result: %+v", res)
		}
	})

	t.Run("pause sentinel", func(t *testing.T) {
		handler := NewRuntimeExecuteHandler(func(string) (RuntimeStreamer, error) {
			return RuntimeStreamerFunc(func(ctx context.Context, req ExecutePayload) (<-chan RuntimeEvent, error) {
				return nil, task.ErrPauseRequested
			}), nil
		})
		res := handler(context.Background(), validFencing(), ExecutePayload{StepID: "s1"})
		if res.Success || res.Outcome != "paused" || res.Cause != "operator_pause" {
			t.Fatalf("unexpected pause result: %+v", res)
		}
	})

	t.Run("non-sentinel pause strings stay runtime_error", func(t *testing.T) {
		for _, msg := range []string{"GC pause timeout", "stream paused unexpectedly"} {
			handler := NewRuntimeExecuteHandler(func(string) (RuntimeStreamer, error) {
				return RuntimeStreamerFunc(func(ctx context.Context, req ExecutePayload) (<-chan RuntimeEvent, error) {
					return nil, errors.New(msg)
				}), nil
			})
			res := handler(context.Background(), validFencing(), ExecutePayload{StepID: "s1"})
			if res.Success || res.Outcome != "failed" || res.Cause != "runtime_error" {
				t.Fatalf("msg %q misclassified as %+v, want failed/runtime_error", msg, res)
			}
		}
	})
}

type perTurnTestStreamer struct {
	fn func(ctx context.Context, req ExecutePayload) (<-chan RuntimeEvent, error)
}

func (s perTurnTestStreamer) ManagesPerTurnBroker() bool { return true }
func (s perTurnTestStreamer) StreamStep(ctx context.Context, req ExecutePayload) (<-chan RuntimeEvent, error) {
	return s.fn(ctx, req)
}

func TestRuntimeExecuteHandler_PerTurnBudgetErrorsClassifiedBlocked(t *testing.T) {
	tests := []struct {
		name      string
		err       error
		wantCause string
	}{
		{name: "budget_exhausted", err: task.ErrBudgetExhausted, wantCause: "budget_exhausted"},
		{name: "unknown_tokens_blocked", err: task.ErrUnknownTokenUsageUnderBudget, wantCause: "unknown_tokens_blocked"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			handler := NewRuntimeExecuteHandler(func(string) (RuntimeStreamer, error) {
				return perTurnTestStreamer{fn: func(ctx context.Context, req ExecutePayload) (<-chan RuntimeEvent, error) {
					ch := make(chan RuntimeEvent, 1)
					ch <- RuntimeEvent{Kind: RuntimeEventError, Err: tc.err}
					close(ch)
					return ch, nil
				}}, nil
			})
			res := handler(context.Background(), validFencing(), ExecutePayload{StepID: "s1"})
			if res.Success || res.Outcome != "blocked" || res.Cause != tc.wantCause || res.StepStatus != "blocked" {
				t.Fatalf("unexpected result for %s: %+v", tc.name, res)
			}
		})
	}
}

func TestRuntimeExecuteHandler_ReserveTurnBadJSONFailsClosed(t *testing.T) {
	broker := &customBroker{fn: func(ctx context.Context, req BrokerRequestPayload) (BrokerResponsePayload, error) {
		if req.Op == BrokerOpReserveTurn {
			return BrokerResponsePayload{OK: true, Data: json.RawMessage(`{not-json`)}, nil
		}
		return BrokerResponsePayload{OK: true}, nil
	}}
	streamed := false
	handler := NewRuntimeExecuteHandler(func(string) (RuntimeStreamer, error) {
		return RuntimeStreamerFunc(func(ctx context.Context, req ExecutePayload) (<-chan RuntimeEvent, error) {
			streamed = true
			ch := make(chan RuntimeEvent)
			close(ch)
			return ch, nil
		}), nil
	})
	res := handler(WithBrokerCaller(context.Background(), broker), validFencing(), ExecutePayload{StepID: "s1"})
	if res.Success || streamed || res.ExitCode != 1 {
		t.Fatalf("expected fail closed before stream on bad reserve_turn JSON: res=%+v streamed=%v", res, streamed)
	}
}

func TestRuntimeExecuteHandler_BrokerPostCallFailureMarksFailed(t *testing.T) {
	for _, failOp := range []BrokerOp{BrokerOpReconcileUsage, BrokerOpFinishRun} {
		t.Run(string(failOp), func(t *testing.T) {
			broker := &customBroker{fn: func(ctx context.Context, req BrokerRequestPayload) (BrokerResponsePayload, error) {
				if req.Op == BrokerOpReserveTurn {
					return BrokerResponsePayload{OK: true, Data: json.RawMessage(`{"turn_index":1}`)}, nil
				}
				if req.Op == failOp {
					return BrokerResponsePayload{OK: false, ErrorCode: "store_down"}, nil
				}
				return BrokerResponsePayload{OK: true}, nil
			}}
			handler := NewRuntimeExecuteHandler(func(string) (RuntimeStreamer, error) {
				return RuntimeStreamerFunc(func(ctx context.Context, req ExecutePayload) (<-chan RuntimeEvent, error) {
					ch := make(chan RuntimeEvent, 1)
					ch <- RuntimeEvent{Kind: RuntimeEventText, Text: "ok"}
					close(ch)
					return ch, nil
				}), nil
			})
			res := handler(WithBrokerCaller(context.Background(), broker), validFencing(), ExecutePayload{StepID: "s1"})
			if res.Success || res.ExitCode == 0 || res.Outcome != "failed" {
				t.Fatalf("expected failed result when %s fails, got %+v", failOp, res)
			}
			if !strings.Contains(res.Error, "store_down") {
				t.Fatalf("expected error code store_down in %q", res.Error)
			}
		})
	}
}

type customBroker struct {
	fn func(ctx context.Context, req BrokerRequestPayload) (BrokerResponsePayload, error)
}

func (b *customBroker) CallBroker(ctx context.Context, req BrokerRequestPayload) (BrokerResponsePayload, error) {
	return b.fn(ctx, req)
}

func TestStdioBrokerCaller_PreCancelledContextWritesNothing(t *testing.T) {
	var buf bytes.Buffer
	var seq atomic.Uint64
	var mu sync.Mutex
	closed := false
	pending := make(map[string]chan Envelope)
	caller := &stdioBrokerCaller{
		writer:  NewFrameWriter(&buf),
		fencing: validFencing(),
		seq:     &seq,
		mu:      &mu,
		pending: pending,
		closed:  &closed,
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := caller.CallBroker(ctx, BrokerRequestPayload{Op: BrokerOpLoadTask})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if buf.Len() != 0 {
		t.Fatalf("expected zero bytes written on pre-cancelled context, got %d bytes: %q", buf.Len(), buf.String())
	}
	if seq.Load() != 0 {
		t.Fatalf("expected reqID seq unchanged (0), got %d", seq.Load())
	}
	if len(pending) != 0 {
		t.Fatalf("expected no pending waiters, got %d", len(pending))
	}
}
