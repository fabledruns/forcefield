package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"forcefield/internal/task"
)

// RuntimeEventKind classifies events yielded by a RuntimeStreamer.
type RuntimeEventKind string

const (
	RuntimeEventText      RuntimeEventKind = "text"
	RuntimeEventUsage     RuntimeEventKind = "usage"
	RuntimeEventTurnEnd   RuntimeEventKind = "turn_end"
	RuntimeEventError     RuntimeEventKind = "error"
	RuntimeEventCancelled RuntimeEventKind = "cancelled"
)

// RuntimeEvent is a minimal event produced by a child-side RuntimeStreamer.
type RuntimeEvent struct {
	Kind             RuntimeEventKind
	Text             string
	PromptTokens     int64
	CompletionTokens int64
	Err              error
}

// RuntimeStreamer is the narrow child-side streaming contract driven by
// NewRuntimeExecuteHandler. Production callers can adapt *runtime.Runtime;
// tests can supply deterministic fake streamers.
type RuntimeStreamer interface {
	StreamStep(ctx context.Context, req ExecutePayload) (<-chan RuntimeEvent, error)
}

// RuntimeStreamerFunc adapts a function to RuntimeStreamer.
type RuntimeStreamerFunc func(ctx context.Context, req ExecutePayload) (<-chan RuntimeEvent, error)

func (f RuntimeStreamerFunc) StreamStep(ctx context.Context, req ExecutePayload) (<-chan RuntimeEvent, error) {
	return f(ctx, req)
}

// PerTurnBrokerStreamer is an optional interface implemented by RuntimeStreamer
// implementations that perform broker reserve_turn and reconcile_usage calls
// per model turn inside the runtime loop instead of relying on an outer
// single-turn reservation in NewRuntimeExecuteHandler.
type PerTurnBrokerStreamer interface {
	ManagesPerTurnBroker() bool
}

// NewRuntimeExecuteHandler returns an ExecuteHandler that executes an assigned
// step through the runtime factory while mediating persistence/budget calls
// through the BrokerCaller attached to ctx (when present).
func NewRuntimeExecuteHandler(factory func(agentType string) (RuntimeStreamer, error)) ExecuteHandler {
	return func(ctx context.Context, fencing FencingHeader, req ExecutePayload) ResultPayload {
		res := ResultPayload{
			StepID: req.StepID,
		}
		if factory == nil {
			res.Success = false
			res.ExitCode = 1
			res.Outcome = "failed"
			res.Cause = "runtime_error"
			res.StepStatus = "failed"
			res.Error = "runtime factory is nil"
			return res
		}

		broker := BrokerCallerFromContext(ctx)
		if broker != nil {
			if bResp, err := callBrokerJSON(ctx, broker, BrokerOpStartRun, map[string]any{
				"step_id": req.StepID,
			}); err != nil || !bResp.OK {
				res.Success = false
				res.ExitCode = 1
				res.Outcome = "failed"
				res.Cause = "runtime_error"
				res.StepStatus = "failed"
				res.Error = brokerErrMessage("start_run", bResp, err)
				return res
			}
		}

		streamer, err := factory(req.AgentType)
		if err != nil {
			res.Success = false
			res.ExitCode = 1
			res.Outcome = "failed"
			res.Cause = "runtime_error"
			res.StepStatus = "failed"
			res.Error = fmt.Sprintf("create runtime (%s): %v", req.AgentType, err)
			if fErr := finishBrokerRun(broker, "failed", 1, res.Error); fErr != nil {
				res.Error = appendError(res.Error, fErr.Error())
			}
			return res
		}
		defer func() {
			if c, ok := streamer.(io.Closer); ok {
				_ = c.Close()
			}
		}()

		perTurn := false
		if pt, ok := streamer.(PerTurnBrokerStreamer); ok && pt.ManagesPerTurnBroker() {
			perTurn = true
		}

		// Reserve turn iteration before invoking the streamer when broker is active
		// and the streamer does not manage per-turn broker reservations itself.
		turnIndex := 0
		if broker != nil && !perTurn {
			bResp, bErr := callBrokerJSON(ctx, broker, BrokerOpReserveTurn, map[string]any{
				"step_id": req.StepID,
			})
			if bErr != nil || !bResp.OK {
				res.Success = false
				res.ExitCode = 1
				res.Outcome, res.Cause, res.StepStatus = classifyReserveTurnError(bResp, bErr)
				res.Error = brokerErrMessage("reserve_turn", bResp, bErr)
				if fErr := finishBrokerRun(broker, res.Outcome, 1, res.Error); fErr != nil {
					res.Error = appendError(res.Error, fErr.Error())
				}
				return res
			}
			var rsv struct {
				TurnIndex int `json:"turn_index"`
			}
			if err := json.Unmarshal(bResp.Data, &rsv); err != nil {
				res.Success = false
				res.ExitCode = 1
				res.Outcome = "failed"
				res.Cause = "runtime_error"
				res.StepStatus = "failed"
				res.Error = fmt.Sprintf("broker reserve_turn: decode response: %v", err)
				if fErr := finishBrokerRun(broker, res.Outcome, 1, res.Error); fErr != nil {
					res.Error = appendError(res.Error, fErr.Error())
				}
				return res
			}
			turnIndex = rsv.TurnIndex
		}

		turnStart := time.Now()
		events, err := streamer.StreamStep(ctx, req)
		if err != nil {
			outcome, cause, status, msg := classifyHandlerError(ctx, err)
			res.Success = false
			res.ExitCode = 1
			res.Outcome = outcome
			res.Cause = cause
			res.StepStatus = status
			res.Error = msg
			if fErr := finishBrokerRun(broker, outcome, 1, msg); fErr != nil {
				res.Error = appendError(res.Error, fErr.Error())
			}
			return res
		}

		var (
			summaryBuf       strings.Builder
			promptTokens     int64
			completionTokens int64
			turnsUsed        int
			finalErr         error
			cancelled        bool
		)
		for ev := range events {
			switch ev.Kind {
			case RuntimeEventText:
				summaryBuf.WriteString(ev.Text)
			case RuntimeEventUsage:
				promptTokens += ev.PromptTokens
				completionTokens += ev.CompletionTokens
			case RuntimeEventTurnEnd:
				turnsUsed++
			case RuntimeEventError:
				if ev.Err != nil {
					finalErr = ev.Err
				}
			case RuntimeEventCancelled:
				cancelled = true
				if ev.Err != nil {
					finalErr = ev.Err
				}
			}
		}

		if !perTurn && turnsUsed == 0 && (promptTokens > 0 || completionTokens > 0 || summaryBuf.Len() > 0) {
			turnsUsed = 1
		}
		res.TurnsUsed = turnsUsed
		res.PromptTokens = promptTokens
		res.CompletionTokens = completionTokens
		res.TotalTokens = promptTokens + completionTokens
		res.Summary = summaryBuf.String()

		if finalErr == nil && (cancelled || ctx.Err() != nil) {
			if cause := context.Cause(ctx); cause != nil {
				finalErr = cause
			} else if ctx.Err() != nil {
				finalErr = ctx.Err()
			} else {
				finalErr = context.Canceled
			}
		}

		var reconcileErr error
		if broker != nil && !perTurn {
			reconcilePayload := map[string]any{
				"turn_index":        turnIndex,
				"prompt_tokens":     promptTokens,
				"completion_tokens": completionTokens,
				"duration_ms":       time.Since(turnStart).Milliseconds(),
			}
			if finalErr != nil || cancelled {
				reconcilePayload["ambiguous"] = true
			}
			rCtx, rCancel := context.WithTimeout(context.Background(), brokerPostCallTimeout)
			rResp, rErr := callBrokerJSON(rCtx, broker, BrokerOpReconcileUsage, reconcilePayload)
			rCancel()
			if rErr != nil || !rResp.OK {
				reconcileErr = errors.New(brokerErrMessage("reconcile_usage", rResp, rErr))
				res.Error = appendError(res.Error, reconcileErr.Error())
			}
		}

		if finalErr != nil {
			outcome, cause, status, msg := classifyHandlerError(ctx, finalErr)
			res.Success = false
			res.ExitCode = 1
			res.Outcome = outcome
			res.Cause = cause
			res.StepStatus = status
			res.Error = appendError(res.Error, msg)
			if fErr := finishBrokerRun(broker, outcome, 1, msg); fErr != nil {
				res.Error = appendError(res.Error, fErr.Error())
			}
			return res
		}

		if reconcileErr != nil {
			res.Success = false
			res.ExitCode = 1
			res.Outcome = "failed"
			res.Cause = "runtime_error"
			res.StepStatus = "failed"
			if fErr := finishBrokerRun(broker, "failed", 1, res.Error); fErr != nil {
				res.Error = appendError(res.Error, fErr.Error())
			}
			return res
		}

		if fErr := finishBrokerRun(broker, "completed", 0, res.Summary); fErr != nil {
			res.Success = false
			res.ExitCode = 1
			res.Outcome = "failed"
			res.Cause = "runtime_error"
			res.StepStatus = "failed"
			res.Error = appendError(res.Error, fErr.Error())
			return res
		}

		res.Success = true
		res.ExitCode = 0
		res.Outcome = "completed"
		res.Cause = "completed"
		res.StepStatus = "complete"
		return res
	}
}

func callBrokerJSON(ctx context.Context, broker BrokerCaller, op BrokerOp, payload any) (BrokerResponsePayload, error) {
	var raw json.RawMessage
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return BrokerResponsePayload{}, err
		}
		raw = b
	}
	return broker.CallBroker(ctx, BrokerRequestPayload{
		Op:   op,
		Data: raw,
	})
}

func brokerErrMessage(op string, resp BrokerResponsePayload, err error) string {
	if err != nil {
		return fmt.Sprintf("broker %s: %v", op, err)
	}
	if resp.Error != "" {
		if resp.ErrorCode != "" {
			return fmt.Sprintf("broker %s [%s]: %s", op, resp.ErrorCode, resp.Error)
		}
		return fmt.Sprintf("broker %s: %s", op, resp.Error)
	}
	if resp.ErrorCode != "" {
		return fmt.Sprintf("broker %s [%s] failed", op, resp.ErrorCode)
	}
	return fmt.Sprintf("broker %s failed", op)
}

const brokerPostCallTimeout = 5 * time.Second

func classifyReserveTurnError(resp BrokerResponsePayload, err error) (outcome, cause, status string) {
	if err == nil {
		switch resp.ErrorCode {
		case "budget_exhausted":
			return "blocked", "budget_exhausted", "blocked"
		case "unknown_tokens_blocked":
			return "blocked", "unknown_tokens_blocked", "blocked"
		}
	}
	return "failed", "runtime_error", "failed"
}

func appendError(existing, next string) string {
	existing = strings.TrimSpace(existing)
	next = strings.TrimSpace(next)
	if existing == "" {
		return next
	}
	if next == "" {
		return existing
	}
	return existing + "; " + next
}

func finishBrokerRun(broker BrokerCaller, outcome string, exitCode int, summary string) error {
	if broker == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), brokerPostCallTimeout)
	defer cancel()
	resp, err := callBrokerJSON(ctx, broker, BrokerOpFinishRun, map[string]any{
		"outcome":   outcome,
		"exit_code": exitCode,
		"summary":   summary,
	})
	if err != nil || !resp.OK {
		return errors.New(brokerErrMessage("finish_run", resp, err))
	}
	return nil
}

func classifyHandlerError(ctx context.Context, err error) (outcome, cause, status, msg string) {
	var ctxCause error
	if ctx != nil {
		ctxCause = context.Cause(ctx)
	}
	msg = "execution failed"
	if err != nil {
		msg = err.Error()
	}

	switch {
	case task.IsPauseRequested(ctx, err):
		return "paused", "operator_pause", "ready", msg
	case errors.Is(err, task.ErrUnknownTokenUsageUnderBudget):
		return "blocked", "unknown_tokens_blocked", "blocked", msg
	case errors.Is(err, task.ErrBudgetExhausted):
		return "blocked", "budget_exhausted", "blocked", msg
	case errors.Is(err, context.DeadlineExceeded) || errors.Is(ctxCause, context.DeadlineExceeded):
		return "failed", "timeout", "failed", msg
	case errors.Is(err, context.Canceled) || errors.Is(ctxCause, context.Canceled):
		return "cancelled", "context_cancelled", "cancelled", msg
	default:
		return "failed", "runtime_error", "failed", msg
	}
}
