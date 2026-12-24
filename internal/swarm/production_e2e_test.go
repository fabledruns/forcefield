package swarm

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"forcefield/internal/recovery"
	"forcefield/internal/task"
	"forcefield/internal/worker"
)

// TestProductionE2EHelperProcess acts as a real isolated worker subprocess for
// TestProductionE2E_* tests.
func TestProductionE2EHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_PRODUCTION_E2E_HELPER") != "1" {
		return
	}
	err := worker.RunStdio(context.Background(), worker.StdioConfig{
		Stdin:  os.Stdin,
		Stdout: os.Stdout,
		Stderr: os.Stderr,
		PID:    os.Getpid(),
		Handler: func(ctx context.Context, f worker.FencingHeader, req worker.ExecutePayload) worker.ResultPayload {
			b := worker.BrokerCallerFromContext(ctx)
			switch req.StepID {
			case "step-a", "step-b":
				if b == nil {
					return worker.ResultPayload{StepID: req.StepID, Success: false, Error: "broker missing", ExitCode: 1}
				}
				// Start run
				startData, _ := json.Marshal(map[string]any{"step_id": req.StepID})
				if resp, err := b.CallBroker(ctx, worker.BrokerRequestPayload{Op: worker.BrokerOpStartRun, Data: startData}); err != nil || !resp.OK {
					return worker.ResultPayload{StepID: req.StepID, Success: false, Error: fmt.Sprintf("start_run: %v %s", err, resp.Error), ExitCode: 1}
				}
				// Record this child's OS PID as discovery evidence
				evData, _ := json.Marshal(map[string]any{
					"step_id":     req.StepID,
					"discoveries": []string{fmt.Sprintf("pid:%d", os.Getpid())},
				})
				if resp, err := b.CallBroker(ctx, worker.BrokerRequestPayload{Op: worker.BrokerOpRecordEvidence, Data: evData}); err != nil || !resp.OK {
					return worker.ResultPayload{StepID: req.StepID, Success: false, Error: fmt.Sprintf("record_evidence: %v %s", err, resp.Error), ExitCode: 1}
				}
				// Reserve a turn and sleep briefly so both disjoint steps overlap on distinct PIDs
				if resp, err := b.CallBroker(ctx, worker.BrokerRequestPayload{Op: worker.BrokerOpReserveTurn}); err != nil || !resp.OK {
					return worker.ResultPayload{StepID: req.StepID, Success: false, Error: fmt.Sprintf("reserve_turn: %v %s", err, resp.Error), ExitCode: 1}
				}
				time.Sleep(150 * time.Millisecond)

				recData, _ := json.Marshal(map[string]any{
					"turn_index":        1,
					"prompt_tokens":     10,
					"completion_tokens": 5,
					"duration_ms":       25,
					"ambiguous":         false,
				})
				if resp, err := b.CallBroker(ctx, worker.BrokerRequestPayload{Op: worker.BrokerOpReconcileUsage, Data: recData}); err != nil || !resp.OK {
					return worker.ResultPayload{StepID: req.StepID, Success: false, Error: fmt.Sprintf("reconcile_usage: %v %s", err, resp.Error), ExitCode: 1}
				}
				finData, _ := json.Marshal(map[string]any{
					"outcome":   string(task.RunCompleted),
					"exit_code": 0,
					"summary":   fmt.Sprintf("completed on pid %d", os.Getpid()),
				})
				if resp, err := b.CallBroker(ctx, worker.BrokerRequestPayload{Op: worker.BrokerOpFinishRun, Data: finData}); err != nil || !resp.OK {
					return worker.ResultPayload{StepID: req.StepID, Success: false, Error: fmt.Sprintf("finish_run: %v %s", err, resp.Error), ExitCode: 1}
				}
				return worker.ResultPayload{StepID: req.StepID, Success: true, Summary: "ok", ExitCode: 0}

			case "step-shutdown-broker":
				if b == nil {
					return worker.ResultPayload{StepID: req.StepID, Success: false, Error: "broker missing", ExitCode: 1}
				}
				startData, _ := json.Marshal(map[string]any{"step_id": req.StepID})
				if resp, err := b.CallBroker(ctx, worker.BrokerRequestPayload{Op: worker.BrokerOpStartRun, Data: startData}); err != nil || !resp.OK {
					return worker.ResultPayload{StepID: req.StepID, Success: false, Error: fmt.Sprintf("start_run: %v %s", err, resp.Error), ExitCode: 1}
				}
				if resp, err := b.CallBroker(ctx, worker.BrokerRequestPayload{Op: worker.BrokerOpReserveTurn}); err != nil || !resp.OK {
					return worker.ResultPayload{StepID: req.StepID, Success: false, Error: fmt.Sprintf("reserve_turn: %v %s", err, resp.Error), ExitCode: 1}
				}
				evData, _ := json.Marshal(map[string]any{
					"step_id":     req.StepID,
					"discoveries": []string{"turn_reserved"},
				})
				if resp, err := b.CallBroker(ctx, worker.BrokerRequestPayload{Op: worker.BrokerOpRecordEvidence, Data: evData}); err != nil || !resp.OK {
					return worker.ResultPayload{StepID: req.StepID, Success: false, Error: fmt.Sprintf("record_evidence: %v %s", err, resp.Error), ExitCode: 1}
				}
				// Wait for cancellation from parent, then perform final broker RPCs
				// using a background context so they execute during ShutdownGrace.
				<-ctx.Done()
				bg := context.Background()
				recData, _ := json.Marshal(map[string]any{
					"turn_index":        1,
					"prompt_tokens":     42,
					"completion_tokens": 8,
					"duration_ms":       10,
					"ambiguous":         false,
				})
				if resp, err := b.CallBroker(bg, worker.BrokerRequestPayload{Op: worker.BrokerOpReconcileUsage, Data: recData}); err != nil || !resp.OK {
					return worker.ResultPayload{StepID: req.StepID, Success: false, Error: fmt.Sprintf("final reconcile_usage failed: %v %s", err, resp.Error), ExitCode: 1}
				}
				finData, _ := json.Marshal(map[string]any{
					"outcome":   string(task.RunInterrupted),
					"exit_code": recovery.ExitPaused,
					"summary":   "reconciled during shutdown",
				})
				if resp, err := b.CallBroker(bg, worker.BrokerRequestPayload{Op: worker.BrokerOpFinishRun, Data: finData}); err != nil || !resp.OK {
					return worker.ResultPayload{StepID: req.StepID, Success: false, Error: fmt.Sprintf("final finish_run failed: %v %s", err, resp.Error), ExitCode: 1}
				}
				return worker.ResultPayload{StepID: req.StepID, Success: false, Outcome: string(StepOutcomePaused), Cause: string(CauseOperatorPause), Error: "shutdown complete", ExitCode: recovery.ExitPaused}

			default:
				return worker.ResultPayload{StepID: req.StepID, Success: true, Summary: "ok", ExitCode: 0}
			}
		},
	})
	if err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

func newProductionE2EPool(t *testing.T, maxWorkers int) *worker.Pool {
	t.Helper()
	pool := worker.NewPool(worker.PoolConfig{
		MaxWorkers:    maxWorkers,
		PingInterval:  40 * time.Millisecond,
		ShutdownGrace: 3 * time.Second,
		LaunchConfig: worker.LaunchConfig{
			BinaryPath:    os.Args[0],
			Args:          []string{"-test.run=TestProductionE2EHelperProcess"},
			Env:           append(os.Environ(), "GO_WANT_PRODUCTION_E2E_HELPER=1"),
			ShutdownGrace: 3 * time.Second,
		},
	})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = pool.CloseAll(ctx)
	})
	return pool
}

func TestProductionE2E_SubprocessOrchestrator_DisjointConcurrentPIDs(t *testing.T) {
	wsDir := t.TempDir()
	taskStore := task.NewStore(t.TempDir())
	store := NewStore(taskStore)
	pool := newProductionE2EPool(t, 2)

	cfg := DefaultConfig()
	cfg.MaxConcurrency = 2
	cfg.HeartbeatInterval = 50 * time.Millisecond

	orch := NewOrchestrator(store, wsDir, nil, cfg).
		WithSubprocessPool(pool, SubprocessWorkerConfig{
			HeartbeatInterval: 50 * time.Millisecond,
			ShutdownGrace:     3 * time.Second,
		})

	steps := []task.PlanStep{
		{
			ID:            "step-a",
			Title:         "Disjoint Step A",
			Intent:        task.IntentImplementation,
			Status:        task.StepReady,
			AssignedAgent: "coding",
			TargetFiles:   []string{"a.go"},
		},
		{
			ID:            "step-b",
			Title:         "Disjoint Step B",
			Intent:        task.IntentImplementation,
			Status:        task.StepReady,
			AssignedAgent: "coding",
			TargetFiles:   []string{"b.go"},
		},
	}

	const projID = "prod-e2e-disjoint"
	if _, _, err := orch.CreateProject(context.Background(), projID, "Production E2E", "Run 2 disjoint steps on distinct child PIDs", steps); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	code, err := orch.Run(context.Background(), projID)
	if err != nil {
		t.Fatalf("orch.Run failed (code=%d): %v", code, err)
	}
	if code != recovery.ExitOK {
		t.Fatalf("expected ExitOK (%d), got %d", recovery.ExitOK, code)
	}

	// Verify <projectID>.json state
	pt, err := taskStore.Load(projID)
	if err != nil {
		t.Fatalf("Load task: %v", err)
	}
	if pt.Status != task.TaskComplete {
		t.Fatalf("expected task complete, got %q", pt.Status)
	}
	if pt.ActiveRunID != "" || pt.ActiveStepID != "" {
		t.Fatalf("expected no orphaned active run/step, got run=%q step=%q", pt.ActiveRunID, pt.ActiveStepID)
	}

	parentPID := fmt.Sprintf("pid:%d", os.Getpid())
	stepA := pt.FindStep("step-a")
	stepB := pt.FindStep("step-b")
	if stepA == nil || stepB == nil {
		t.Fatalf("missing steps in persisted task: %+v", pt.Steps)
	}
	if stepA.Status != task.StepComplete || stepB.Status != task.StepComplete {
		t.Fatalf("expected both steps complete, got A=%q B=%q", stepA.Status, stepB.Status)
	}
	if len(stepA.Evidence.Discoveries) != 1 || len(stepB.Evidence.Discoveries) != 1 {
		t.Fatalf("expected pid discovery on both steps, got A=%v B=%v", stepA.Evidence.Discoveries, stepB.Evidence.Discoveries)
	}
	pidA := stepA.Evidence.Discoveries[0]
	pidB := stepB.Evidence.Discoveries[0]
	if pidA == parentPID || pidB == parentPID {
		t.Fatalf("expected child PIDs distinct from parent %s, got A=%s B=%s", parentPID, pidA, pidB)
	}
	if pidA == pidB {
		t.Fatalf("expected concurrent disjoint steps on distinct child OS PIDs, both ran on %s", pidA)
	}

	// Verify <projectID>.swarm.json has zero orphaned active assignments
	sw, err := store.LoadSwarm(projID)
	if err != nil {
		t.Fatalf("LoadSwarm: %v", err)
	}
	if sw.Status != SwarmComplete {
		t.Fatalf("expected swarm complete, got %q", sw.Status)
	}
	for _, a := range sw.Assignments {
		if a.Status == AssignmentActive {
			t.Fatalf("found orphaned active assignment: %+v", a)
		}
	}
	if pool.ActiveCount() != 0 {
		t.Fatalf("expected 0 active pool workers after completion, got %d", pool.ActiveCount())
	}
}

func TestProductionE2E_SubprocessShutdownBrokerRPCs(t *testing.T) {
	// Proves H1: defer retireNow() finishes BEFORE SetBrokerHandler(nil), so
	// final reconcile_usage and finish_run broker RPCs sent during shutdown succeed.
	pool := newProductionE2EPool(t, 1)
	store, pt, step, lease := setupSwarmStepProject(t, "prod-e2e-h1", "step-shutdown-broker", "worker-h1")

	sw := NewSubprocessWorker("worker-h1", "coding", store, pool, t.TempDir(), SubprocessWorkerConfig{
		HeartbeatInterval: 50 * time.Millisecond,
		CancelGrace:       3 * time.Second,
		ShutdownGrace:     3 * time.Second,
	})

	ctx, cancel := context.WithCancelCause(context.Background())
	done := make(chan struct{})
	var res ExecutionResult
	var execErr error
	go func() {
		defer close(done)
		res, execErr = sw.ExecuteUnit(ctx, pt, step, lease)
	}()

	// Wait until StartRun has been recorded by the child via broker
	deadline := time.Now().Add(3 * time.Second)
	for {
		select {
		case <-done:
			t.Fatalf("ExecuteUnit exited before start_run: res=%+v err=%v", res, execErr)
		default:
		}
		loaded, err := store.TaskStore().Load(pt.ID)
		if err == nil {
			if st := loaded.FindStep(step.ID); st != nil && len(st.Evidence.Discoveries) > 0 {
				break
			}
		}
		if time.Now().After(deadline) {
			cancel(task.ErrPauseRequested)
			<-done
			t.Fatalf("timed out waiting for child start_run: res=%+v err=%v", res, execErr)
		}
		time.Sleep(15 * time.Millisecond)
	}

	cancel(task.ErrPauseRequested)
	<-done

	if execErr != nil {
		t.Fatalf("ExecuteUnit returned unexpected error: %v", execErr)
	}
	if res.StepOutcome != StepOutcomePaused {
		t.Fatalf("expected StepOutcomePaused, got %+v", res)
	}

	loaded, err := store.TaskStore().Load(pt.ID)
	if err != nil {
		t.Fatalf("Load task: %v", err)
	}
	if loaded.Usage.TotalTokens != 50 {
		t.Fatalf("expected reconciled tokens=50 from shutdown broker RPC, got %d (res=%+v err=%v runs=%+v usage=%+v)", loaded.Usage.TotalTokens, res, execErr, loaded.Runs, loaded.Usage)
	}
	if len(loaded.Runs) == 0 || loaded.Runs[len(loaded.Runs)-1].Summary != "reconciled during shutdown" {
		t.Fatalf("expected finish_run summary persisted during shutdown, got runs=%+v", loaded.Runs)
	}
}

func TestProductionE2E_BrokerErrorClassification_UnknownTokensAndBudget(t *testing.T) {
	// Proves H3: ErrUnknownTokenUsageUnderBudget -> "unknown_tokens_blocked"
	// and budget exhaustion -> "budget_exhausted".
	ctx := context.Background()
	fencingFor := func(projID string, lease *task.WorkerLease) worker.FencingHeader {
		return worker.FencingHeader{
			ProjectID:        projID,
			WorkerID:         lease.WorkerID(),
			WorkerInstanceID: lease.WorkerInstanceID(),
			WorkerEpoch:      lease.WorkerEpoch(),
			AssignmentID:     lease.AssignmentID(),
			RunID:            lease.RunID(),
			PID:              os.Getpid(),
			BootNonce:        "nonce-test",
			ParentBootNonce:  "nonce-test",
		}
	}

	t.Run("budget_exhausted", func(t *testing.T) {
		store, pt, step, lease := setupSwarmStepProject(t, "prod-e2e-h3-budget", "step-1", "worker-1")
		// Set MaxTurnsPerRun = 1 so second reserve fails with ErrRunTurnBudgetExhausted.
		loaded, err := store.TaskStore().Load(pt.ID)
		if err != nil {
			t.Fatal(err)
		}
		loaded.Budget.MaxTurnsPerRun = 1
		if err := store.TaskStore().Save(loaded); err != nil {
			t.Fatal(err)
		}

		h := NewTaskBrokerHandler(store.TaskStore(), lease, pt.ID, step.ID)
		f := fencingFor(pt.ID, lease)
		if resp := h(ctx, f, worker.BrokerRequestPayload{Op: worker.BrokerOpStartRun}); !resp.OK {
			t.Fatalf("start_run failed: %+v", resp)
		}
		if resp := h(ctx, f, worker.BrokerRequestPayload{Op: worker.BrokerOpReserveTurn}); !resp.OK {
			t.Fatalf("first reserve_turn failed: %+v", resp)
		}
		recData, _ := json.Marshal(map[string]any{"turn_index": 1, "prompt_tokens": 10, "completion_tokens": 5})
		if resp := h(ctx, f, worker.BrokerRequestPayload{Op: worker.BrokerOpReconcileUsage, Data: recData}); !resp.OK {
			t.Fatalf("reconcile_usage failed: %+v", resp)
		}
		resp := h(ctx, f, worker.BrokerRequestPayload{Op: worker.BrokerOpReserveTurn})
		if resp.OK || resp.ErrorCode != "budget_exhausted" {
			t.Fatalf("expected ErrorCode=budget_exhausted, got %+v", resp)
		}
	})

	t.Run("unknown_tokens_blocked", func(t *testing.T) {
		store, pt, step, lease := setupSwarmStepProject(t, "prod-e2e-h3-unknown", "step-1", "worker-1")
		loaded, err := store.TaskStore().Load(pt.ID)
		if err != nil {
			t.Fatal(err)
		}
		loaded.Budget.MaxTokens = 1000
		loaded.Budget.MaxTurnsPerRun = 5
		if err := store.TaskStore().Save(loaded); err != nil {
			t.Fatal(err)
		}

		h := NewTaskBrokerHandler(store.TaskStore(), lease, pt.ID, step.ID)
		f := fencingFor(pt.ID, lease)
		if resp := h(ctx, f, worker.BrokerRequestPayload{Op: worker.BrokerOpStartRun}); !resp.OK {
			t.Fatalf("start_run failed: %+v", resp)
		}
		if resp := h(ctx, f, worker.BrokerRequestPayload{Op: worker.BrokerOpReserveTurn}); !resp.OK {
			t.Fatalf("first reserve_turn failed: %+v", resp)
		}
		recData, _ := json.Marshal(map[string]any{"turn_index": 1, "ambiguous": true})
		if resp := h(ctx, f, worker.BrokerRequestPayload{Op: worker.BrokerOpReconcileUsage, Data: recData}); !resp.OK {
			t.Fatalf("reconcile_usage failed: %+v", resp)
		}
		resp := h(ctx, f, worker.BrokerRequestPayload{Op: worker.BrokerOpReserveTurn})
		if resp.OK || resp.ErrorCode != "unknown_tokens_blocked" {
			t.Fatalf("expected ErrorCode=unknown_tokens_blocked, got %+v", resp)
		}
	})

	t.Run("mapWorkerResult_preserves_blocked_cause", func(t *testing.T) {
		for _, cause := range []string{"budget_exhausted", "unknown_tokens_blocked"} {
			res := mapWorkerResult(context.Background(), nil, worker.ResultPayload{
				StepID:  "step-1",
				Success: false,
				Outcome: string(StepOutcomeBlocked),
				Cause:   cause,
				Error:   "stopped: " + cause,
			})
			if res.StepOutcome != StepOutcomeBlocked || res.StepStatus != task.StepBlocked || string(res.Cause) != cause {
				t.Fatalf("cause %q mapped unexpectedly: %+v", cause, res)
			}
		}
	})
}

func TestProductionE2E_BrokerDiscoveriesCapAndDedup(t *testing.T) {
	// Proves M1: deduplication of identical discovery strings and 64 KiB total cap.
	ctx := context.Background()
	store, pt, step, lease := setupSwarmStepProject(t, "prod-e2e-m1", "step-1", "worker-1")
	f := worker.FencingHeader{
		ProjectID:        pt.ID,
		WorkerID:         lease.WorkerID(),
		WorkerInstanceID: lease.WorkerInstanceID(),
		WorkerEpoch:      lease.WorkerEpoch(),
		AssignmentID:     lease.AssignmentID(),
		RunID:            lease.RunID(),
		PID:              os.Getpid(),
		BootNonce:        "nonce-m1",
		ParentBootNonce:  "nonce-m1",
	}
	h := NewTaskBrokerHandler(store.TaskStore(), lease, pt.ID, step.ID)

	// 1. Deduplication within and across requests
	dupPayload, _ := json.Marshal(map[string]any{
		"step_id":     step.ID,
		"discoveries": []string{"alpha", "beta", "alpha"},
	})
	if resp := h(ctx, f, worker.BrokerRequestPayload{Op: worker.BrokerOpRecordEvidence, Data: dupPayload}); !resp.OK {
		t.Fatalf("record_evidence dup1 failed: %+v", resp)
	}
	dupPayload2, _ := json.Marshal(map[string]any{
		"step_id":     step.ID,
		"discoveries": []string{"beta", "gamma"},
	})
	if resp := h(ctx, f, worker.BrokerRequestPayload{Op: worker.BrokerOpRecordEvidence, Data: dupPayload2}); !resp.OK {
		t.Fatalf("record_evidence dup2 failed: %+v", resp)
	}

	loaded, err := store.TaskStore().Load(pt.ID)
	if err != nil {
		t.Fatal(err)
	}
	got := loaded.FindStep(step.ID).Evidence.Discoveries
	if len(got) != 3 || got[0] != "alpha" || got[1] != "beta" || got[2] != "gamma" {
		t.Fatalf("expected deduplicated [alpha beta gamma], got %v", got)
	}

	// 2. Total 64 KiB cap (each entry <= 4096 bytes)
	chunk := make([]string, 0, 20)
	for i := 0; i < 18; i++ {
		prefix := fmt.Sprintf("%02d-", i)
		chunk = append(chunk, prefix+strings.Repeat("x", 4000-len(prefix)))
	}
	overCapPayload, _ := json.Marshal(map[string]any{
		"step_id":     step.ID,
		"discoveries": chunk,
	})
	resp := h(ctx, f, worker.BrokerRequestPayload{Op: worker.BrokerOpRecordEvidence, Data: overCapPayload})
	if resp.OK || resp.ErrorCode != "evidence_limit_exceeded" {
		t.Fatalf("expected evidence_limit_exceeded on >64KiB total discoveries, got %+v", resp)
	}
}

func TestProductionE2E_MapRunOutcome_BudgetAndUnknownTokens(t *testing.T) {
	tests := []struct {
		raw  string
		want task.RunOutcome
	}{
		{raw: "blocked", want: task.RunYieldedBudget},
		{raw: "budget_exhausted", want: task.RunYieldedBudget},
		{raw: "unknown_tokens_blocked", want: task.RunNeedsHuman},
		{raw: "completed", want: task.RunCompleted},
		{raw: "paused", want: task.RunInterrupted},
		{raw: "cancelled", want: task.RunInterrupted},
		{raw: "failed", want: task.RunFailed},
	}
	for _, tc := range tests {
		if got := mapRunOutcome(tc.raw); got != tc.want {
			t.Fatalf("mapRunOutcome(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}
