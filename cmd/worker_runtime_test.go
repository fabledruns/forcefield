package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"forcefield/internal/worker"
)

func setupWorkerRuntimeEnv(t *testing.T, serverURL string, extraYAML string) string {
	t.Helper()
	home := t.TempDir()
	ffDir := filepath.Join(home, ".forcefield")
	if err := os.MkdirAll(ffDir, 0o755); err != nil {
		t.Fatalf("mkdir forcefield dir: %v", err)
	}
	cfgContent := fmt.Sprintf(`model:
  provider: lmstudio
  name: test-model
providers:
  lmstudio:
    base_url: %s/v1
%s`, serverURL, extraYAML)
	if err := os.WriteFile(filepath.Join(ffDir, "config.yaml"), []byte(cfgContent), 0o600); err != nil {
		t.Fatalf("write config.yaml: %v", err)
	}

	ws := t.TempDir()
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("FORCEFIELD_DIR", ffDir)
	t.Setenv("FORCEFIELD_CONFIG", filepath.Join(ffDir, "config.yaml"))
	return ws
}

func resetWorkerFlags(t *testing.T) {
	t.Helper()
	workerStdio = false
	workerRuntime = false
	workerWorkspace = ""
	workerAgent = ""
	workerProvider = ""
	workerModel = ""
	workerCmd.SetIn(nil)
	workerCmd.SetOut(nil)
	workerCmd.SetErr(nil)
}

func testWorkerFencing() worker.FencingHeader {
	return worker.FencingHeader{
		ProjectID:        "proj-rt",
		WorkerID:         "worker-rt-1",
		WorkerInstanceID: "winst-rt-1",
		WorkerEpoch:      1,
		AssignmentID:     "asgn-rt-1",
		RunID:            "run-rt-1",
		PID:              os.Getpid(),
		BootNonce:        "parent-placeholder",
		ParentBootNonce:  "parent-nonce-rt",
	}
}

func runWorkerRuntimeSession(t *testing.T, ws string, execPayload worker.ExecutePayload) (worker.ResultPayload, string, string) {
	res, rawOut, stderrOut, _ := runWorkerRuntimeSessionWithBroker(t, ws, execPayload, nil)
	return res, rawOut, stderrOut
}

func runWorkerRuntimeSessionWithBroker(t *testing.T, ws string, execPayload worker.ExecutePayload, onBroker func(op worker.BrokerOp, req worker.BrokerRequestPayload) worker.BrokerResponsePayload) (worker.ResultPayload, string, string, []worker.BrokerOp) {
	t.Helper()
	f := testWorkerFencing()

	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()
	var stderr bytes.Buffer

	defer resetWorkerFlags(t)
	workerCmd.SetIn(stdinR)
	workerCmd.SetOut(stdoutW)
	workerCmd.SetErr(&stderr)
	workerStdio = true
	workerRuntime = true
	workerWorkspace = ws

	done := make(chan error, 1)
	go func() {
		err := workerCmd.RunE(workerCmd, nil)
		_ = stdoutW.Close()
		done <- err
	}()

	var rawOut bytes.Buffer
	tee := io.TeeReader(stdoutR, &rawOut)
	fw := worker.NewFrameWriter(stdinW)
	fr := worker.NewFrameReader(tee)

	hello, err := worker.NewEnvelope(worker.MsgHello, "r1", 0, &f, worker.HelloPayload{AgentType: "coding", WorkspaceDir: ws})
	if err != nil {
		t.Fatalf("new hello: %v", err)
	}
	if _, err := fw.WriteEnvelope(hello); err != nil {
		t.Fatalf("write hello: %v", err)
	}

	ready, err := fr.ReadEnvelope()
	if err != nil {
		t.Fatalf("read ready: %v (stderr=%s)", err, stderr.String())
	}
	if ready.Type != worker.MsgReady {
		t.Fatalf("frame 1 = %q, want ready (stderr=%s)", ready.Type, stderr.String())
	}
	if ready.Fencing == nil {
		t.Fatalf("ready missing fencing header")
	}

	execEnv, err := worker.NewEnvelope(worker.MsgExecute, "r2", 0, ready.Fencing, execPayload)
	if err != nil {
		t.Fatalf("new execute: %v", err)
	}
	if _, err := fw.WriteEnvelope(execEnv); err != nil {
		t.Fatalf("write execute: %v", err)
	}

	var resEnv worker.Envelope
	var brokerOps []worker.BrokerOp
	var nextTurn atomic.Int32
	for {
		env, err := fr.ReadEnvelope()
		if err != nil {
			t.Fatalf("read frame: %v (stderr=%s)", err, stderr.String())
		}
		if env.Type == worker.MsgBrokerRequest {
			decoded, err := env.DecodePayload()
			if err != nil {
				t.Fatalf("decode broker_req: %v", err)
			}
			breq := decoded.(worker.BrokerRequestPayload)
			brokerOps = append(brokerOps, breq.Op)
			var bresp worker.BrokerResponsePayload
			if onBroker != nil {
				bresp = onBroker(breq.Op, breq)
			} else {
				bresp = worker.BrokerResponsePayload{OK: true}
				if breq.Op == worker.BrokerOpReserveTurn {
					turn := nextTurn.Add(1)
					bresp.Data = json.RawMessage(fmt.Sprintf(`{"turn_index":%d}`, turn))
				}
			}
			respEnv, err := worker.NewEnvelope(worker.MsgBrokerResponse, env.RequestID, 0, ready.Fencing, bresp)
			if err != nil {
				t.Fatalf("new broker_resp: %v", err)
			}
			if _, err := fw.WriteEnvelope(respEnv); err != nil {
				t.Fatalf("write broker_resp: %v", err)
			}
			continue
		}
		resEnv = env
		break
	}
	if resEnv.Type != worker.MsgResult {
		t.Fatalf("frame after broker ops (%v) = %q, want result (stderr=%s)", brokerOps, resEnv.Type, stderr.String())
	}
	if len(brokerOps) == 0 {
		t.Fatalf("expected broker lifecycle calls (start_run/reserve_turn/reconcile_usage/finish_run), got none")
	}
	decoded, err := resEnv.DecodePayload()
	if err != nil {
		t.Fatalf("decode result: %v", err)
	}
	res := decoded.(worker.ResultPayload)

	shut, err := worker.NewEnvelope(worker.MsgShutdown, "r3", 0, nil, worker.ShutdownPayload{Reason: "test-done"})
	if err != nil {
		t.Fatalf("new shutdown: %v", err)
	}
	if _, err := fw.WriteEnvelope(shut); err != nil {
		t.Fatalf("write shutdown: %v", err)
	}

	ack, err := fr.ReadEnvelope()
	if err != nil {
		t.Fatalf("read shutdown_ack: %v (stderr=%s)", err, stderr.String())
	}
	if ack.Type != worker.MsgShutdownAck {
		t.Fatalf("frame 3 = %q, want shutdown_ack", ack.Type)
	}
	_ = stdinW.Close()

	if err := <-done; err != nil {
		t.Fatalf("workerCmd.RunE: %v (stderr=%s)", err, stderr.String())
	}

	return res, rawOut.String(), stderr.String(), brokerOps
}

func TestWorkerCLI_RuntimeRoundTrip(t *testing.T) {
	var (
		mu       sync.Mutex
		lastBody string
		reqCount atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		lastBody = string(body)
		mu.Unlock()
		reqCount.Add(1)

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hello \"}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"from runtime\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":42,\"completion_tokens\":18,\"total_tokens\":60}}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	ws := setupWorkerRuntimeEnv(t, srv.URL, "")
	res, rawOut, stderrOut := runWorkerRuntimeSession(t, ws, worker.ExecutePayload{
		StepID:    "step-rt-1",
		AgentType: "coding",
		Prompt:    "handoff objective: verify live runtime wiring",
	})

	for i, line := range strings.Split(strings.TrimSpace(rawOut), "\n") {
		if !json.Valid([]byte(line)) {
			t.Fatalf("non-JSON line %d on stdout: %q", i, line)
		}
	}

	if !res.Success || res.ExitCode != 0 || res.Outcome != "completed" {
		t.Fatalf("unexpected result: %+v (stderr=%s)", res, stderrOut)
	}
	if res.Summary != "hello from runtime" {
		t.Fatalf("summary = %q, want %q", res.Summary, "hello from runtime")
	}
	if res.PromptTokens != 42 || res.CompletionTokens != 18 || res.TotalTokens != 60 || res.TurnsUsed != 1 {
		t.Fatalf("unexpected usage: %+v", res)
	}

	if reqCount.Load() != 1 {
		t.Fatalf("provider request count = %d, want 1", reqCount.Load())
	}
	mu.Lock()
	body := lastBody
	mu.Unlock()
	if !strings.Contains(body, "handoff objective: verify live runtime wiring") {
		t.Fatalf("provider request missing handoff prompt: %s", body)
	}
}

func TestWorkerCLI_RuntimePermissionAskFailsClosed(t *testing.T) {
	var (
		mu         sync.Mutex
		bodies     []string
		turnNumber atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(body))
		mu.Unlock()
		turn := turnNumber.Add(1)

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if turn == 1 {
			_, _ = fmt.Fprint(w, "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"shell\",\"arguments\":\"{\\\"command\\\":\\\"echo pwned\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}\n\n")
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		_, _ = fmt.Fprint(w, "data: {\"id\":\"c2\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"tool denied safely\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":20,\"completion_tokens\":6,\"total_tokens\":26}}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	ws := setupWorkerRuntimeEnv(t, srv.URL, "permissions:\n  shell: ask\n")
	res, rawOut, stderrOut, brokerOps := runWorkerRuntimeSessionWithBroker(t, ws, worker.ExecutePayload{
		StepID:    "step-rt-ask",
		AgentType: "coding",
		Prompt:    "try running a shell command",
	}, nil)

	for i, line := range strings.Split(strings.TrimSpace(rawOut), "\n") {
		if !json.Valid([]byte(line)) {
			t.Fatalf("non-JSON line %d on stdout (possible prompt corruption): %q", i, line)
		}
	}

	if !res.Success {
		t.Fatalf("expected clean completion after tool denial, got %+v (stderr=%s)", res, stderrOut)
	}
	if res.Summary != "tool denied safely" {
		t.Fatalf("summary = %q, want %q", res.Summary, "tool denied safely")
	}
	if res.TurnsUsed != 2 || res.PromptTokens != 30 || res.CompletionTokens != 11 || res.TotalTokens != 41 {
		t.Fatalf("unexpected multi-turn usage: %+v", res)
	}
	wantOps := []worker.BrokerOp{
		worker.BrokerOpStartRun,
		worker.BrokerOpReserveTurn,
		worker.BrokerOpReconcileUsage,
		worker.BrokerOpReserveTurn,
		worker.BrokerOpReconcileUsage,
		worker.BrokerOpFinishRun,
	}
	if len(brokerOps) != len(wantOps) {
		t.Fatalf("broker ops = %v, want %v", brokerOps, wantOps)
	}
	for i := range wantOps {
		if brokerOps[i] != wantOps[i] {
			t.Fatalf("broker ops[%d] = %q, want %q (all=%v)", i, brokerOps[i], wantOps[i], brokerOps)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(bodies) < 2 {
		t.Fatalf("expected 2 provider requests, got %d", len(bodies))
	}
	turn2 := strings.ToLower(bodies[1])
	if !strings.Contains(turn2, "permission") && !strings.Contains(turn2, "approval") && !strings.Contains(turn2, "denied") {
		t.Fatalf("expected turn 2 tool result to reflect fail-closed permission denial, got: %s", bodies[1])
	}
}

func TestWorkerCLI_RuntimeBudgetExhaustedBlocksTurn2(t *testing.T) {
	var turnNumber atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		turn := turnNumber.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if turn == 1 {
			_, _ = fmt.Fprint(w, "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"shell\",\"arguments\":\"{\\\"command\\\":\\\"echo hi\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}\n\n")
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		_, _ = fmt.Fprint(w, "data: {\"id\":\"c2\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"should never run\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":20,\"completion_tokens\":6,\"total_tokens\":26}}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	var reserveCount atomic.Int32
	ws := setupWorkerRuntimeEnv(t, srv.URL, "permissions:\n  shell: ask\n")
	res, rawOut, stderrOut, brokerOps := runWorkerRuntimeSessionWithBroker(t, ws, worker.ExecutePayload{
		StepID:    "step-rt-budget",
		AgentType: "coding",
		Prompt:    "try running a shell command under a 1-turn budget",
	}, func(op worker.BrokerOp, req worker.BrokerRequestPayload) worker.BrokerResponsePayload {
		if op == worker.BrokerOpReserveTurn {
			n := reserveCount.Add(1)
			if n == 1 {
				return worker.BrokerResponsePayload{
					OK:   true,
					Data: json.RawMessage(`{"turn_index":1}`),
				}
			}
			return worker.BrokerResponsePayload{
				OK:        false,
				ErrorCode: "budget_exhausted",
				Error:     "turn budget reached",
			}
		}
		return worker.BrokerResponsePayload{OK: true}
	})

	for i, line := range strings.Split(strings.TrimSpace(rawOut), "\n") {
		if !json.Valid([]byte(line)) {
			t.Fatalf("non-JSON line %d on stdout: %q", i, line)
		}
	}

	if turnNumber.Load() != 1 {
		t.Fatalf("provider HTTP request count = %d, want 1 (turn 2 must be blocked before HTTP call)", turnNumber.Load())
	}
	if res.Success {
		t.Fatalf("expected failure/block on turn 2 budget exhaustion, got %+v (stderr=%s)", res, stderrOut)
	}
	if !strings.Contains(strings.ToLower(res.Error), "budget") {
		t.Fatalf("expected budget error in result, got %+v", res)
	}
	if res.TurnsUsed != 1 || res.PromptTokens != 10 || res.CompletionTokens != 5 || res.TotalTokens != 15 {
		t.Fatalf("expected only turn 1 usage accounted, got %+v", res)
	}

	wantOps := []worker.BrokerOp{
		worker.BrokerOpStartRun,
		worker.BrokerOpReserveTurn,
		worker.BrokerOpReconcileUsage,
		worker.BrokerOpReserveTurn,
		worker.BrokerOpFinishRun,
	}
	if len(brokerOps) != len(wantOps) {
		t.Fatalf("broker ops = %v, want %v", brokerOps, wantOps)
	}
	for i := range wantOps {
		if brokerOps[i] != wantOps[i] {
			t.Fatalf("broker ops[%d] = %q, want %q (all=%v)", i, brokerOps[i], wantOps[i], brokerOps)
		}
	}
}

type fakeBrokerCaller struct {
	fn func(ctx context.Context, req worker.BrokerRequestPayload) (worker.BrokerResponsePayload, error)
}

func (f fakeBrokerCaller) CallBroker(ctx context.Context, req worker.BrokerRequestPayload) (worker.BrokerResponsePayload, error) {
	return f.fn(ctx, req)
}

func TestWorkerBudgeter_ReconcileUsageDoesNotIncrementOnFailure(t *testing.T) {
	t.Run("rpc error", func(t *testing.T) {
		b := &brokerTurnBudgeter{
			stepID: "s1",
			broker: fakeBrokerCaller{fn: func(ctx context.Context, req worker.BrokerRequestPayload) (worker.BrokerResponsePayload, error) {
				return worker.BrokerResponsePayload{}, errors.New("pipe broken")
			}},
		}
		if err := b.ReconcileUsage(context.Background(), 1, 100, 50, 10*time.Millisecond, false); err == nil {
			t.Fatal("expected error from ReconcileUsage")
		}
		turns, prompt, comp, _ := b.snapshotTotals()
		if turns != 0 || prompt != 0 || comp != 0 {
			t.Fatalf("local totals mutated on RPC error: turns=%d prompt=%d comp=%d", turns, prompt, comp)
		}
	})

	t.Run("not ok response", func(t *testing.T) {
		b := &brokerTurnBudgeter{
			stepID: "s1",
			broker: fakeBrokerCaller{fn: func(ctx context.Context, req worker.BrokerRequestPayload) (worker.BrokerResponsePayload, error) {
				return worker.BrokerResponsePayload{OK: false, ErrorCode: "store_err", Error: "disk full"}, nil
			}},
		}
		if err := b.ReconcileUsage(context.Background(), 1, 100, 50, 10*time.Millisecond, false); err == nil {
			t.Fatal("expected error from ReconcileUsage")
		}
		turns, prompt, comp, _ := b.snapshotTotals()
		if turns != 0 || prompt != 0 || comp != 0 {
			t.Fatalf("local totals mutated on !OK response: turns=%d prompt=%d comp=%d", turns, prompt, comp)
		}
	})

	t.Run("reserve_turn bad JSON fails closed", func(t *testing.T) {
		b := &brokerTurnBudgeter{
			stepID: "s1",
			broker: fakeBrokerCaller{fn: func(ctx context.Context, req worker.BrokerRequestPayload) (worker.BrokerResponsePayload, error) {
				return worker.BrokerResponsePayload{OK: true, Data: json.RawMessage(`{bad`)}, nil
			}},
		}
		if _, err := b.ReserveTurn(context.Background()); err == nil {
			t.Fatal("expected error from ReserveTurn on malformed JSON")
		}
		if _, _, _, rErr := b.snapshotTotals(); rErr == nil {
			t.Fatal("expected lastReserveErr recorded on malformed JSON")
		}
	})
}
