package task_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"forcefield/internal/task"
)

func TestAccounting_AtomicReserveNextTurnIteration_Sequencing(t *testing.T) {
	dir := t.TempDir()
	store := task.NewStore(dir)

	pt := task.NewTaskWithID("task-acct-seq", "Accounting Task", "Test Objective")
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	lease, pt, err := store.StartRun(context.Background(), pt.ID, "run-1", task.LockOptions{Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("StartRun failed: %v", err)
	}
	defer lease.Release()

	// 1. Reserve Turn 1
	res1, err := store.ReserveNextTurnIteration(context.Background(), lease)
	if err != nil {
		t.Fatalf("ReserveNextTurnIteration (1) failed: %v", err)
	}
	if res1.Status != task.ReservationCreated {
		t.Errorf("status = %q, want %q", res1.Status, task.ReservationCreated)
	}
	if res1.TurnIndex != 1 {
		t.Errorf("turnIndex = %d, want 1", res1.TurnIndex)
	}
	if res1.Task.Usage.TotalIterations != 1 {
		t.Errorf("TotalIterations = %d, want 1", res1.Task.Usage.TotalIterations)
	}
	if res1.Task.Runs[0].TurnsReserved != 1 {
		t.Errorf("TurnsReserved = %d, want 1", res1.Task.Runs[0].TurnsReserved)
	}

	// Reconcile Turn 1
	recTask, err := store.ReconcileTurnUsage(context.Background(), lease, 1, 100, 50, 200*time.Millisecond, false)
	if err != nil {
		t.Fatalf("ReconcileTurnUsage (1) failed: %v", err)
	}
	if recTask.Usage.TotalTokens != 150 {
		t.Errorf("TotalTokens = %d, want 150", recTask.Usage.TotalTokens)
	}
	if recTask.Runs[0].LastReconciledTurn != 1 {
		t.Errorf("LastReconciledTurn = %d, want 1", recTask.Runs[0].LastReconciledTurn)
	}

	// 2. Reserve Turn 2
	res2, err := store.ReserveNextTurnIteration(context.Background(), lease)
	if err != nil {
		t.Fatalf("ReserveNextTurnIteration (2) failed: %v", err)
	}
	if res2.Status != task.ReservationCreated {
		t.Errorf("status = %q, want %q", res2.Status, task.ReservationCreated)
	}
	if res2.TurnIndex != 2 {
		t.Errorf("turnIndex = %d, want 2", res2.TurnIndex)
	}
	if res2.Task.Usage.TotalIterations != 2 {
		t.Errorf("TotalIterations = %d, want 2", res2.Task.Usage.TotalIterations)
	}
	if res2.Task.Runs[0].TurnsReserved != 2 {
		t.Errorf("TurnsReserved = %d, want 2", res2.Task.Runs[0].TurnsReserved)
	}
}

func TestAccounting_ReservationResultStatusContract(t *testing.T) {
	dir := t.TempDir()
	store := task.NewStore(dir)

	pt := task.NewTaskWithID("task-status-contract", "Status Contract Task", "Test Objective")
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	lease, _, err := store.StartRun(context.Background(), pt.ID, "run-1", task.LockOptions{Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("StartRun failed: %v", err)
	}
	defer lease.Release()

	// First attempt creates reservation
	res1, err := store.ReserveNextTurnIteration(context.Background(), lease)
	if err != nil {
		t.Fatalf("ReserveNextTurnIteration failed: %v", err)
	}
	if res1.Status != task.ReservationCreated {
		t.Fatalf("expected ReservationCreated, got: %s", res1.Status)
	}

	// Second attempt while turn 1 is un-reconciled returns ReservationAlreadyReserved
	resDup, err := store.ReserveNextTurnIteration(context.Background(), lease)
	if err != nil {
		t.Fatalf("ReserveNextTurnIteration (duplicate) failed: %v", err)
	}
	if resDup.Status != task.ReservationAlreadyReserved {
		t.Fatalf("expected ReservationAlreadyReserved, got: %s", resDup.Status)
	}
	if resDup.TurnIndex != 1 {
		t.Errorf("expected duplicate to report TurnIndex 1, got %d", resDup.TurnIndex)
	}
	// Counters must not have been double incremented
	if resDup.Task.Usage.TotalIterations != 1 {
		t.Errorf("TotalIterations was incremented on duplicate: %d", resDup.Task.Usage.TotalIterations)
	}
	if resDup.Task.Runs[0].TurnsReserved != 1 {
		t.Errorf("TurnsReserved was incremented on duplicate: %d", resDup.Task.Runs[0].TurnsReserved)
	}

	// Reconcile Turn 1
	_, err = store.ReconcileTurnUsage(context.Background(), lease, 1, 200, 100, 150*time.Millisecond, false)
	if err != nil {
		t.Fatalf("ReconcileTurnUsage failed: %v", err)
	}

	// Re-reconciling Turn 1 is an idempotent no-op
	recTask2, err := store.ReconcileTurnUsage(context.Background(), lease, 1, 200, 100, 150*time.Millisecond, false)
	if err != nil {
		t.Fatalf("re-reconcile failed: %v", err)
	}
	if recTask2.Usage.TotalTokens != 300 {
		t.Errorf("TotalTokens was double counted: %d, want 300", recTask2.Usage.TotalTokens)
	}
}

func TestAccounting_BudgetEnforcement_MaxIterations(t *testing.T) {
	dir := t.TempDir()
	store := task.NewStore(dir)

	pt := task.NewTaskWithID("task-max-iter", "Max Iterations Task", "Test Objective")
	pt.Budget.MaxIterations = 2
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	lease, _, err := store.StartRun(context.Background(), pt.ID, "run-1", task.LockOptions{Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("StartRun failed: %v", err)
	}
	defer lease.Release()

	// Turn 1: OK
	res1, err := store.ReserveNextTurnIteration(context.Background(), lease)
	if err != nil || res1.Status != task.ReservationCreated {
		t.Fatalf("turn 1 failed: %v", err)
	}
	_, _ = store.ReconcileTurnUsage(context.Background(), lease, 1, 10, 10, 10*time.Millisecond, false)

	// Turn 2: OK
	res2, err := store.ReserveNextTurnIteration(context.Background(), lease)
	if err != nil || res2.Status != task.ReservationCreated {
		t.Fatalf("turn 2 failed: %v", err)
	}
	_, _ = store.ReconcileTurnUsage(context.Background(), lease, 2, 10, 10, 10*time.Millisecond, false)

	// Turn 3: Exceeded MaxIterations (2)
	_, err = store.ReserveNextTurnIteration(context.Background(), lease)
	if err == nil {
		t.Fatal("expected ErrIterationBudgetExhausted on turn 3, got nil")
	}
	if !errors.Is(err, task.ErrIterationBudgetExhausted) {
		t.Fatalf("expected ErrIterationBudgetExhausted, got: %v", err)
	}
}

func TestAccounting_BudgetEnforcement_MaxTurnsPerRun(t *testing.T) {
	dir := t.TempDir()
	store := task.NewStore(dir)

	pt := task.NewTaskWithID("task-max-turns-run", "Max Turns Run Task", "Test Objective")
	pt.Budget.MaxTurnsPerRun = 2
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	lease, _, err := store.StartRun(context.Background(), pt.ID, "run-1", task.LockOptions{Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("StartRun failed: %v", err)
	}
	defer lease.Release()

	// Turn 1: OK
	_, err = store.ReserveNextTurnIteration(context.Background(), lease)
	if err != nil {
		t.Fatalf("turn 1 failed: %v", err)
	}
	_, _ = store.ReconcileTurnUsage(context.Background(), lease, 1, 10, 10, 10*time.Millisecond, false)

	// Turn 2: OK
	_, err = store.ReserveNextTurnIteration(context.Background(), lease)
	if err != nil {
		t.Fatalf("turn 2 failed: %v", err)
	}
	_, _ = store.ReconcileTurnUsage(context.Background(), lease, 2, 10, 10, 10*time.Millisecond, false)

	// Turn 3: Exceeded MaxTurnsPerRun (2)
	_, err = store.ReserveNextTurnIteration(context.Background(), lease)
	if err == nil {
		t.Fatal("expected ErrRunTurnBudgetExhausted on turn 3, got nil")
	}
	if !errors.Is(err, task.ErrRunTurnBudgetExhausted) {
		t.Fatalf("expected ErrRunTurnBudgetExhausted, got: %v", err)
	}
}

func TestAccounting_BudgetEnforcement_MaxRuns(t *testing.T) {
	dir := t.TempDir()
	store := task.NewStore(dir)

	pt := task.NewTaskWithID("task-max-runs", "Max Runs Task", "Test Objective")
	pt.Budget.MaxRuns = 1
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	// Run 1: OK
	lease1, _, err := store.StartRun(context.Background(), pt.ID, "run-1", task.LockOptions{Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("StartRun 1 failed: %v", err)
	}
	_, _ = store.FinishRun(context.Background(), lease1, task.RunYieldedBudget, 6, "first run yield")
	_ = lease1.Release()

	// Run 2: Exceeded MaxRuns (1)
	_, _, err = store.StartRun(context.Background(), pt.ID, "run-2", task.LockOptions{Timeout: 2 * time.Second})
	if err == nil {
		t.Fatal("expected ErrRunBudgetExhausted on run 2, got nil")
	}
	if !errors.Is(err, task.ErrRunBudgetExhausted) {
		t.Fatalf("expected ErrRunBudgetExhausted, got: %v", err)
	}
}

func TestAccounting_UnknownTokens_BlocksFurtherCallsUnderBudget(t *testing.T) {
	dir := t.TempDir()
	store := task.NewStore(dir)

	pt := task.NewTaskWithID("task-unknown-tokens-budget", "Unknown Tokens Budget", "Test Objective")
	pt.Budget.MaxTokens = 10000 // Configured token ceiling
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	lease, _, err := store.StartRun(context.Background(), pt.ID, "run-1", task.LockOptions{Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("StartRun failed: %v", err)
	}
	defer lease.Release()

	// Turn 1: Normal clean reconciliation (3000 tokens)
	_, err = store.ReserveNextTurnIteration(context.Background(), lease)
	if err != nil {
		t.Fatalf("turn 1 reserve failed: %v", err)
	}
	_, err = store.ReconcileTurnUsage(context.Background(), lease, 1, 2000, 1000, 100*time.Millisecond, false)
	if err != nil {
		t.Fatalf("turn 1 reconcile failed: %v", err)
	}

	// Turn 2: Ambiguous attempt (e.g. read timeout where server may have processed request)
	_, err = store.ReserveNextTurnIteration(context.Background(), lease)
	if err != nil {
		t.Fatalf("turn 2 reserve failed: %v", err)
	}
	// Reconciled with hasAmbiguousAttempts = true
	t2, err := store.ReconcileTurnUsage(context.Background(), lease, 2, 500, 200, 50*time.Millisecond, true)
	if err != nil {
		t.Fatalf("turn 2 reconcile failed: %v", err)
	}
	if !t2.Usage.UnknownTokens {
		t.Error("expected Usage.UnknownTokens to be true after ambiguous attempt")
	}
	if t2.Usage.UnmeteredIterations != 1 {
		t.Errorf("UnmeteredIterations = %d, want 1", t2.Usage.UnmeteredIterations)
	}
	if !t2.Runs[0].TokensUnknown {
		t.Error("expected Runs[0].TokensUnknown to be true")
	}

	// Turn 3: Must be blocked from dispatching because MaxTokens > 0 and UnknownTokens == true
	_, err = store.ReserveNextTurnIteration(context.Background(), lease)
	if err == nil {
		t.Fatal("expected ErrUnknownTokenUsageUnderBudget on turn 3, got nil")
	}
	if !errors.Is(err, task.ErrUnknownTokenUsageUnderBudget) {
		t.Fatalf("expected ErrUnknownTokenUsageUnderBudget, got: %v", err)
	}
}

func TestAccounting_UnknownTokens_AllowedWhenBudgetUnlimited(t *testing.T) {
	dir := t.TempDir()
	store := task.NewStore(dir)

	pt := task.NewTaskWithID("task-unknown-unlimited", "Unknown Tokens Unlimited", "Test Objective")
	pt.Budget.MaxTokens = 0 // Unlimited token budget
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	lease, _, err := store.StartRun(context.Background(), pt.ID, "run-1", task.LockOptions{Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("StartRun failed: %v", err)
	}
	defer lease.Release()

	// Turn 1: Ambiguous attempt
	_, err = store.ReserveNextTurnIteration(context.Background(), lease)
	if err != nil {
		t.Fatalf("turn 1 reserve failed: %v", err)
	}
	_, err = store.ReconcileTurnUsage(context.Background(), lease, 1, 0, 0, 50*time.Millisecond, true)
	if err != nil {
		t.Fatalf("turn 1 reconcile failed: %v", err)
	}

	// Turn 2: Permitted because MaxTokens == 0 (unlimited)
	res2, err := store.ReserveNextTurnIteration(context.Background(), lease)
	if err != nil {
		t.Fatalf("turn 2 reserve failed under unlimited budget: %v", err)
	}
	if res2.Status != task.ReservationCreated {
		t.Errorf("expected ReservationCreated, got: %s", res2.Status)
	}
	if res2.TurnIndex != 2 {
		t.Errorf("TurnIndex = %d, want 2", res2.TurnIndex)
	}
}

func TestAccounting_AcknowledgeUnknownTokens_AuditableReset(t *testing.T) {
	dir := t.TempDir()
	store := task.NewStore(dir)

	pt := task.NewTaskWithID("task-ack-unknown", "Acknowledge Unknown Task", "Test Objective")
	pt.Budget.MaxTokens = 10000
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	lease, _, err := store.StartRun(context.Background(), pt.ID, "run-1", task.LockOptions{Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("StartRun failed: %v", err)
	}
	defer lease.Release()

	// Turn 1 has ambiguous drop
	_, _ = store.ReserveNextTurnIteration(context.Background(), lease)
	_, _ = store.ReconcileTurnUsage(context.Background(), lease, 1, 1000, 500, 50*time.Millisecond, true)

	// Turn 2 is blocked
	_, err = store.ReserveNextTurnIteration(context.Background(), lease)
	if !errors.Is(err, task.ErrUnknownTokenUsageUnderBudget) {
		t.Fatalf("expected ErrUnknownTokenUsageUnderBudget, got: %v", err)
	}

	// Operator explicitly acknowledges unmetered tokens with audit record
	operator := "operator@forcefield.dev"
	reason := "inspected provider console; unmetered call incurred 450 tokens; accepted"
	ackedTask, err := store.AcknowledgeUnknownTokens(context.Background(), lease, operator, reason)
	if err != nil {
		t.Fatalf("AcknowledgeUnknownTokens failed: %v", err)
	}
	if ackedTask.Usage.UnknownTokens {
		t.Error("expected Usage.UnknownTokens to be false after acknowledgement")
	}
	if len(ackedTask.UnknownTokenAudits) != 1 {
		t.Fatalf("len(UnknownTokenAudits) = %d, want 1", len(ackedTask.UnknownTokenAudits))
	}
	audit := ackedTask.UnknownTokenAudits[0]
	if audit.Operator != operator {
		t.Errorf("audit.Operator = %q, want %q", audit.Operator, operator)
	}
	if audit.Reason != reason {
		t.Errorf("audit.Reason = %q, want %q", audit.Reason, reason)
	}
	if audit.PriorUnmeteredIterations != 1 {
		t.Errorf("audit.PriorUnmeteredIterations = %d, want 1", audit.PriorUnmeteredIterations)
	}

	// Turn 2 can now be reserved cleanly!
	res2, err := store.ReserveNextTurnIteration(context.Background(), lease)
	if err != nil {
		t.Fatalf("turn 2 reserve failed after acknowledgement: %v", err)
	}
	if res2.Status != task.ReservationCreated {
		t.Errorf("expected ReservationCreated, got: %s", res2.Status)
	}
}

func TestAccounting_InterruptedRun_DanglingReservationReconciliation(t *testing.T) {
	dir := t.TempDir()
	store := task.NewStore(dir)

	pt := task.NewTaskWithID("task-crash-reconcile", "Crash Reconcile Task", "Test Objective")
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	// Run 1 starts, reserves Turn 1, then crashes before ReconcileTurnUsage
	lease1, _, err := store.StartRun(context.Background(), pt.ID, "run-crash-1", task.LockOptions{Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("StartRun 1 failed: %v", err)
	}
	_, err = store.ReserveNextTurnIteration(context.Background(), lease1)
	if err != nil {
		t.Fatalf("reserve turn 1 failed: %v", err)
	}
	_ = lease1.Release() // Process crash simulated: lease released without FinishRun or ReconcileTurnUsage

	// Successor runner starts run-2
	lease2, updatedTask, err := store.StartRun(context.Background(), pt.ID, "run-successor-2", task.LockOptions{Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("StartRun 2 failed: %v", err)
	}
	defer lease2.Release()

	// Prior run must be reconciled into RunInterrupted
	if len(updatedTask.Runs) != 2 {
		t.Fatalf("len(Runs) = %d, want 2", len(updatedTask.Runs))
	}
	crashedRun := updatedTask.Runs[0]
	if crashedRun.Outcome != task.RunInterrupted {
		t.Errorf("crashed run outcome = %q, want %q", crashedRun.Outcome, task.RunInterrupted)
	}
	if !crashedRun.TokensUnknown {
		t.Error("expected crashedRun.TokensUnknown to be true")
	}
	if !updatedTask.Usage.UnknownTokens {
		t.Error("expected updatedTask.Usage.UnknownTokens to be true")
	}
	if updatedTask.Usage.UnmeteredIterations != 1 {
		t.Errorf("UnmeteredIterations = %d, want 1", updatedTask.Usage.UnmeteredIterations)
	}
	if updatedTask.Usage.TotalIterations != 1 {
		t.Errorf("TotalIterations = %d, want 1 (preserved from crashed run)", updatedTask.Usage.TotalIterations)
	}
	if updatedTask.ActiveReservation != nil {
		t.Error("expected ActiveReservation to be cleared on crash reconciliation")
	}

	// New run reserves its first turn: TurnIndex 1 for run-successor-2
	resNext, err := store.ReserveNextTurnIteration(context.Background(), lease2)
	if err != nil {
		t.Fatalf("ReserveNextTurnIteration for run 2 failed: %v", err)
	}
	if resNext.Status != task.ReservationCreated {
		t.Errorf("status = %q, want %q", resNext.Status, task.ReservationCreated)
	}
	if resNext.TurnIndex != 1 {
		t.Errorf("TurnIndex for run 2 = %d, want 1", resNext.TurnIndex)
	}
	if resNext.Task.Usage.TotalIterations != 2 {
		t.Errorf("TotalIterations = %d, want 2", resNext.Task.Usage.TotalIterations)
	}
}

func TestAccounting_SchemaMigration_BackwardCompatibility(t *testing.T) {
	dir := t.TempDir()
	store := task.NewStore(dir)

	// Construct legacy v1-style JSON string without new Checkpoint 2 fields
	legacyJSON := `{
		"version": 1,
		"id": "task-legacy-v1",
		"title": "Legacy Task",
		"objective": "Legacy Objective",
		"status": "pending",
		"created_at": "2026-11-15T10:00:00Z",
		"updated_at": "2026-11-15T10:00:00Z",
		"budget": {
			"max_iterations": 0,
			"max_runs": 10,
			"max_turns_per_run": 30
		},
		"usage": {
			"total_iterations": 5,
			"total_runs": 1,
			"total_tokens": 1200
		},
		"runs": [
			{
				"run_id": "run-legacy-1",
				"started_at": "2026-11-15T10:00:00Z",
				"completed_at": "2026-11-15T10:05:00Z",
				"outcome": "completed",
				"turns_used": 5,
				"tokens_used": 1200
			}
		]
	}`

	var pt task.PersistentTask
	if err := json.Unmarshal([]byte(legacyJSON), &pt); err != nil {
		t.Fatalf("unmarshal legacy task: %v", err)
	}

	if err := store.Save(&pt); err != nil {
		t.Fatalf("save legacy task: %v", err)
	}

	loaded, err := store.Load("task-legacy-v1")
	if err != nil {
		t.Fatalf("load legacy task: %v", err)
	}

	if loaded.Version != task.CurrentSchemaVersion {
		t.Errorf("version = %d, want %d", loaded.Version, task.CurrentSchemaVersion)
	}
	if loaded.Runs[0].TurnsReserved != 5 {
		t.Errorf("TurnsReserved synced = %d, want 5", loaded.Runs[0].TurnsReserved)
	}
	if loaded.UnknownTokenAudits == nil {
		t.Error("expected non-nil UnknownTokenAudits")
	}
	if loaded.ActiveReservation != nil {
		t.Error("expected nil ActiveReservation")
	}
}

func TestAccounting_ReconcileTurnUsage_RejectsNegativeAndUnreservedTurns(t *testing.T) {
	dir := t.TempDir()
	store := task.NewStore(dir)

	pt := task.NewTaskWithID("task-reconcile-bounds", "Bounds Test", "Reject negative/unreserved turns")
	if err := store.Save(pt); err != nil {
		t.Fatalf("save task: %v", err)
	}

	lease, _, err := store.StartRun(context.Background(), pt.ID, "run-bounds-1", task.LockOptions{Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	defer lease.Release()

	res, err := store.ReserveNextTurnIteration(context.Background(), lease)
	if err != nil {
		t.Fatalf("ReserveNextTurnIteration: %v", err)
	}
	if res.TurnIndex != 1 {
		t.Fatalf("TurnIndex = %d, want 1", res.TurnIndex)
	}

	// Negative prompt tokens
	if _, err := store.ReconcileTurnUsage(context.Background(), lease, 1, -1, 10, time.Millisecond, false); err == nil {
		t.Error("expected error for negative promptTokens")
	}
	// Negative completion tokens
	if _, err := store.ReconcileTurnUsage(context.Background(), lease, 1, 10, -5, time.Millisecond, false); err == nil {
		t.Error("expected error for negative completionTokens")
	}
	// Negative duration
	if _, err := store.ReconcileTurnUsage(context.Background(), lease, 1, 10, 10, -time.Millisecond, false); err == nil {
		t.Error("expected error for negative duration")
	}

	// turnIndex > run.TurnsReserved (2 > 1)
	if _, err := store.ReconcileTurnUsage(context.Background(), lease, 2, 10, 10, time.Millisecond, false); err == nil {
		t.Error("expected error for turnIndex > TurnsReserved")
	}

	// Verify no state mutation occurred from rejected calls.
	disk, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}
	if disk.Runs[0].LastReconciledTurn != 0 {
		t.Errorf("LastReconciledTurn = %d, want 0", disk.Runs[0].LastReconciledTurn)
	}
	if disk.Usage.TotalTokens != 0 {
		t.Errorf("TotalTokens = %d, want 0", disk.Usage.TotalTokens)
	}
}
