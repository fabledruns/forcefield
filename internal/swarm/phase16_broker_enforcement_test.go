package swarm

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"forcefield/internal/task"
	"forcefield/internal/worker"
)

func phase16FencingFor(projID string, lease *task.WorkerLease) worker.FencingHeader {
	return worker.FencingHeader{
		ProjectID:        projID,
		WorkerID:         lease.WorkerID(),
		WorkerInstanceID: lease.WorkerInstanceID(),
		WorkerEpoch:      lease.WorkerEpoch(),
		AssignmentID:     lease.AssignmentID(),
		RunID:            lease.RunID(),
		PID:              os.Getpid(),
		BootNonce:        "nonce-phase16",
		ParentBootNonce:  "nonce-phase16",
	}
}

func TestPhase16_MultiTurnBrokerSequencePersistsExactCounters(t *testing.T) {
	ctx := context.Background()
	store, pt, step, lease := setupSwarmStepProject(t, "phase16-multiturn", "step-1", "worker-1")

	h := NewTaskBrokerHandler(store.TaskStore(), lease, pt.ID, step.ID)
	f := phase16FencingFor(pt.ID, lease)

	if resp := h(ctx, f, worker.BrokerRequestPayload{Op: worker.BrokerOpStartRun}); !resp.OK {
		t.Fatalf("start_run failed: %+v", resp)
	}

	// Turn 1 reserve & reconcile
	rsv1 := h(ctx, f, worker.BrokerRequestPayload{Op: worker.BrokerOpReserveTurn})
	if !rsv1.OK {
		t.Fatalf("reserve_turn #1 failed: %+v", rsv1)
	}
	var rsv1Data struct {
		TurnIndex int    `json:"turn_index"`
		Status    string `json:"status"`
	}
	if err := json.Unmarshal(rsv1.Data, &rsv1Data); err != nil {
		t.Fatalf("unmarshal reserve_turn #1: %v", err)
	}
	if rsv1Data.TurnIndex != 1 {
		t.Fatalf("reserve_turn #1 turn_index = %d, want 1", rsv1Data.TurnIndex)
	}

	rec1Payload, _ := json.Marshal(map[string]any{
		"turn_index":        1,
		"prompt_tokens":     120,
		"completion_tokens": 30,
		"duration_ms":       25,
		"ambiguous":         false,
	})
	rec1 := h(ctx, f, worker.BrokerRequestPayload{Op: worker.BrokerOpReconcileUsage, Data: rec1Payload})
	if !rec1.OK {
		t.Fatalf("reconcile_usage #1 failed: %+v", rec1)
	}
	var rec1Data struct {
		TotalTokens int64 `json:"total_tokens"`
	}
	if err := json.Unmarshal(rec1.Data, &rec1Data); err != nil {
		t.Fatalf("unmarshal reconcile_usage #1: %v", err)
	}
	if rec1Data.TotalTokens != 150 {
		t.Fatalf("reconcile_usage #1 total_tokens = %d, want 150", rec1Data.TotalTokens)
	}

	// Turn 2 reserve & reconcile
	rsv2 := h(ctx, f, worker.BrokerRequestPayload{Op: worker.BrokerOpReserveTurn})
	if !rsv2.OK {
		t.Fatalf("reserve_turn #2 failed: %+v", rsv2)
	}
	var rsv2Data struct {
		TurnIndex int    `json:"turn_index"`
		Status    string `json:"status"`
	}
	if err := json.Unmarshal(rsv2.Data, &rsv2Data); err != nil {
		t.Fatalf("unmarshal reserve_turn #2: %v", err)
	}
	if rsv2Data.TurnIndex != 2 {
		t.Fatalf("reserve_turn #2 turn_index = %d, want 2", rsv2Data.TurnIndex)
	}

	rec2Payload, _ := json.Marshal(map[string]any{
		"turn_index":        2,
		"prompt_tokens":     80,
		"completion_tokens": 45,
		"duration_ms":       40,
		"ambiguous":         false,
	})
	rec2 := h(ctx, f, worker.BrokerRequestPayload{Op: worker.BrokerOpReconcileUsage, Data: rec2Payload})
	if !rec2.OK {
		t.Fatalf("reconcile_usage #2 failed: %+v", rec2)
	}
	var rec2Data struct {
		TotalTokens int64 `json:"total_tokens"`
	}
	if err := json.Unmarshal(rec2.Data, &rec2Data); err != nil {
		t.Fatalf("unmarshal reconcile_usage #2: %v", err)
	}
	if rec2Data.TotalTokens != 275 {
		t.Fatalf("reconcile_usage #2 total_tokens = %d, want 275", rec2Data.TotalTokens)
	}

	finPayload, _ := json.Marshal(map[string]any{
		"outcome":   "completed",
		"exit_code": 0,
		"summary":   "two-turn run complete",
	})
	if fin := h(ctx, f, worker.BrokerRequestPayload{Op: worker.BrokerOpFinishRun, Data: finPayload}); !fin.OK {
		t.Fatalf("finish_run failed: %+v", fin)
	}

	loaded, err := store.TaskStore().Load(pt.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(loaded.Runs) != 1 {
		t.Fatalf("len(Runs) = %d, want 1", len(loaded.Runs))
	}
	run := loaded.Runs[0]
	if loaded.Usage.TotalIterations != 2 {
		t.Errorf("TotalIterations = %d, want 2", loaded.Usage.TotalIterations)
	}
	if run.TurnsReserved != 2 {
		t.Errorf("TurnsReserved = %d, want 2", run.TurnsReserved)
	}
	if run.LastReconciledTurn != 2 {
		t.Errorf("LastReconciledTurn = %d, want 2", run.LastReconciledTurn)
	}
	if loaded.Usage.PromptTokens != 200 {
		t.Errorf("PromptTokens = %d, want 200", loaded.Usage.PromptTokens)
	}
	if loaded.Usage.CompletionTokens != 75 {
		t.Errorf("CompletionTokens = %d, want 75", loaded.Usage.CompletionTokens)
	}
	if loaded.Usage.TotalTokens != 275 {
		t.Errorf("TotalTokens = %d, want 275", loaded.Usage.TotalTokens)
	}
	if loaded.Usage.UnknownTokens {
		t.Errorf("UnknownTokens = true, want false")
	}
}

func TestPhase16_BrokerEnforcesMaxTokensOnTurn2(t *testing.T) {
	ctx := context.Background()
	store, pt, step, lease := setupSwarmStepProject(t, "phase16-maxtokens", "step-1", "worker-1")

	loaded, err := store.TaskStore().Load(pt.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	loaded.Budget.MaxTokens = 100
	loaded.Budget.MaxTurnsPerRun = 10
	if err := store.TaskStore().Save(loaded); err != nil {
		t.Fatalf("Save: %v", err)
	}

	h := NewTaskBrokerHandler(store.TaskStore(), lease, pt.ID, step.ID)
	f := phase16FencingFor(pt.ID, lease)

	if resp := h(ctx, f, worker.BrokerRequestPayload{Op: worker.BrokerOpStartRun}); !resp.OK {
		t.Fatalf("start_run failed: %+v", resp)
	}
	if resp := h(ctx, f, worker.BrokerRequestPayload{Op: worker.BrokerOpReserveTurn}); !resp.OK {
		t.Fatalf("reserve_turn #1 failed: %+v", resp)
	}
	rec1Payload, _ := json.Marshal(map[string]any{
		"turn_index":        1,
		"prompt_tokens":     70,
		"completion_tokens": 35,
		"duration_ms":       15,
	})
	if resp := h(ctx, f, worker.BrokerRequestPayload{Op: worker.BrokerOpReconcileUsage, Data: rec1Payload}); !resp.OK {
		t.Fatalf("reconcile_usage #1 failed: %+v", resp)
	}

	rsv2 := h(ctx, f, worker.BrokerRequestPayload{Op: worker.BrokerOpReserveTurn})
	if rsv2.OK {
		t.Fatalf("expected reserve_turn #2 to fail under MaxTokens=100 after 105 tokens consumed")
	}
	if rsv2.ErrorCode != "budget_exhausted" {
		t.Fatalf("reserve_turn #2 ErrorCode = %q, want %q (err=%s)", rsv2.ErrorCode, "budget_exhausted", rsv2.Error)
	}

	after, err := store.TaskStore().Load(pt.ID)
	if err != nil {
		t.Fatalf("Load after: %v", err)
	}
	if after.Usage.TotalTokens != 105 {
		t.Errorf("TotalTokens = %d, want 105", after.Usage.TotalTokens)
	}
	if after.Runs[0].TurnsReserved != 1 {
		t.Errorf("TurnsReserved = %d, want 1", after.Runs[0].TurnsReserved)
	}
	if after.Runs[0].LastReconciledTurn != 1 {
		t.Errorf("LastReconciledTurn = %d, want 1", after.Runs[0].LastReconciledTurn)
	}
}

func TestPhase16_AmbiguousTurn1FailsClosedOnTurn2UnderMaxTokens(t *testing.T) {
	ctx := context.Background()
	store, pt, step, lease := setupSwarmStepProject(t, "phase16-ambiguous", "step-1", "worker-1")

	loaded, err := store.TaskStore().Load(pt.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	loaded.Budget.MaxTokens = 500
	loaded.Budget.MaxTurnsPerRun = 5
	if err := store.TaskStore().Save(loaded); err != nil {
		t.Fatalf("Save: %v", err)
	}

	h := NewTaskBrokerHandler(store.TaskStore(), lease, pt.ID, step.ID)
	f := phase16FencingFor(pt.ID, lease)

	if resp := h(ctx, f, worker.BrokerRequestPayload{Op: worker.BrokerOpStartRun}); !resp.OK {
		t.Fatalf("start_run failed: %+v", resp)
	}
	if resp := h(ctx, f, worker.BrokerRequestPayload{Op: worker.BrokerOpReserveTurn}); !resp.OK {
		t.Fatalf("reserve_turn #1 failed: %+v", resp)
	}
	rec1Payload, _ := json.Marshal(map[string]any{
		"turn_index": 1,
		"ambiguous":  true,
	})
	if resp := h(ctx, f, worker.BrokerRequestPayload{Op: worker.BrokerOpReconcileUsage, Data: rec1Payload}); !resp.OK {
		t.Fatalf("reconcile_usage #1 failed: %+v", resp)
	}

	rsv2 := h(ctx, f, worker.BrokerRequestPayload{Op: worker.BrokerOpReserveTurn})
	if rsv2.OK {
		t.Fatalf("expected reserve_turn #2 to fail closed after ambiguous turn 1 under MaxTokens > 0")
	}
	if rsv2.ErrorCode != "unknown_tokens_blocked" {
		t.Fatalf("reserve_turn #2 ErrorCode = %q, want %q (err=%s)", rsv2.ErrorCode, "unknown_tokens_blocked", rsv2.Error)
	}

	after, err := store.TaskStore().Load(pt.ID)
	if err != nil {
		t.Fatalf("Load after: %v", err)
	}
	if !after.Usage.UnknownTokens {
		t.Errorf("UnknownTokens = false, want true")
	}
	if after.Usage.UnmeteredIterations != 1 {
		t.Errorf("UnmeteredIterations = %d, want 1", after.Usage.UnmeteredIterations)
	}
	if after.Runs[0].TurnsReserved != 1 {
		t.Errorf("TurnsReserved = %d, want 1", after.Runs[0].TurnsReserved)
	}
}

func TestPhase16_CrashAfterReserveTurn2FailsClosedOnNextRun(t *testing.T) {
	ctx := context.Background()
	store, pt, step, lease1 := setupSwarmStepProject(t, "phase16-crash-recovery", "step-1", "worker-1")

	loaded, err := store.TaskStore().Load(pt.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	loaded.Budget.MaxTokens = 1000
	loaded.Budget.MaxTurnsPerRun = 5
	if err := store.TaskStore().Save(loaded); err != nil {
		t.Fatalf("Save: %v", err)
	}

	// Run 1: turn 1 reconciles cleanly, turn 2 is reserved and then child crashes before reconciling.
	h1 := NewTaskBrokerHandler(store.TaskStore(), lease1, pt.ID, step.ID)
	f1 := phase16FencingFor(pt.ID, lease1)

	if resp := h1(ctx, f1, worker.BrokerRequestPayload{Op: worker.BrokerOpStartRun}); !resp.OK {
		t.Fatalf("run1 start_run failed: %+v", resp)
	}
	if resp := h1(ctx, f1, worker.BrokerRequestPayload{Op: worker.BrokerOpReserveTurn}); !resp.OK {
		t.Fatalf("run1 reserve_turn #1 failed: %+v", resp)
	}
	rec1Payload, _ := json.Marshal(map[string]any{
		"turn_index":        1,
		"prompt_tokens":     50,
		"completion_tokens": 25,
		"duration_ms":       10,
	})
	if resp := h1(ctx, f1, worker.BrokerRequestPayload{Op: worker.BrokerOpReconcileUsage, Data: rec1Payload}); !resp.OK {
		t.Fatalf("run1 reconcile_usage #1 failed: %+v", resp)
	}
	if resp := h1(ctx, f1, worker.BrokerRequestPayload{Op: worker.BrokerOpReserveTurn}); !resp.OK {
		t.Fatalf("run1 reserve_turn #2 failed: %+v", resp)
	}

	// Parent detects crash and settles run 1 with FinishRun.
	if _, err := store.TaskStore().FinishRun(ctx, lease1, task.RunFailed, 1, "child crashed after reserve_turn #2"); err != nil {
		t.Fatalf("FinishRun run1: %v", err)
	}
	if err := lease1.Release(); err != nil {
		t.Fatalf("release lease1: %v", err)
	}

	afterCrash, err := store.TaskStore().Load(pt.ID)
	if err != nil {
		t.Fatalf("Load after crash: %v", err)
	}
	if !afterCrash.Usage.UnknownTokens {
		t.Fatalf("after crash UnknownTokens = false, want true")
	}
	if afterCrash.Usage.UnmeteredIterations < 1 {
		t.Fatalf("after crash UnmeteredIterations = %d, want >= 1", afterCrash.Usage.UnmeteredIterations)
	}

	// Next run acquires a fresh lease and attempts reserve_turn under MaxTokens > 0.
	lease2, err := store.TaskStore().AcquireWorkerLease(ctx, pt.ID, step.ID, "worker-2", task.LockOptions{
		Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("AcquireWorkerLease run2: %v", err)
	}
	defer func() { _ = lease2.Release() }()

	h2 := NewTaskBrokerHandler(store.TaskStore(), lease2, pt.ID, step.ID)
	f2 := phase16FencingFor(pt.ID, lease2)

	if resp := h2(ctx, f2, worker.BrokerRequestPayload{Op: worker.BrokerOpStartRun}); !resp.OK {
		t.Fatalf("run2 start_run failed: %+v", resp)
	}
	rsvNext := h2(ctx, f2, worker.BrokerRequestPayload{Op: worker.BrokerOpReserveTurn})
	if rsvNext.OK {
		t.Fatalf("expected run2 reserve_turn to fail closed after unreconciled turn #2 crash")
	}
	if rsvNext.ErrorCode != "unknown_tokens_blocked" {
		t.Fatalf("run2 reserve_turn ErrorCode = %q, want %q (err=%s)", rsvNext.ErrorCode, "unknown_tokens_blocked", rsvNext.Error)
	}
}
