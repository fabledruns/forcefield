package task_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"forcefield/internal/task"
)

func TestStore_AdvanceDAG(t *testing.T) {
	dir := t.TempDir()
	store := task.NewStore(dir)

	tk := task.NewTaskWithID("task-adv-1", "DAG Task", "Objective")
	tk.Steps = []task.PlanStep{
		{ID: "step-1", Title: "First Step", Status: task.StepPending},
		{ID: "step-2", Title: "Second Step", Dependencies: []string{"step-1"}, Status: task.StepPending},
	}

	if err := store.Save(tk); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	ctx := context.Background()

	// Initial Advance: step-1 has no deps -> should become StepReady, and active step
	advanced, err := store.AdvanceDAG(ctx, tk.ID)
	if err != nil {
		t.Fatalf("AdvanceDAG failed: %v", err)
	}
	if advanced.ActiveStepID != "step-1" {
		t.Fatalf("expected ActiveStepID = step-1, got: %s", advanced.ActiveStepID)
	}
	if advanced.Steps[0].Status != task.StepReady {
		t.Fatalf("expected step-1 Status = StepReady, got: %s", advanced.Steps[0].Status)
	}

	// Mark step-1 complete, save, then advance DAG
	advanced.Steps[0].Status = task.StepComplete
	if err := store.Save(advanced); err != nil {
		t.Fatalf("save after step 1 complete: %v", err)
	}

	advanced, err = store.AdvanceDAG(ctx, tk.ID)
	if err != nil {
		t.Fatalf("AdvanceDAG second time failed: %v", err)
	}
	if advanced.ActiveStepID != "step-2" {
		t.Fatalf("expected ActiveStepID = step-2, got: %s", advanced.ActiveStepID)
	}
	if advanced.Steps[1].Status != task.StepReady {
		t.Fatalf("expected step-2 Status = StepReady, got: %s", advanced.Steps[1].Status)
	}

	// Mark step-2 complete, advance -> DAG complete
	advanced.Steps[1].Status = task.StepComplete
	if err := store.Save(advanced); err != nil {
		t.Fatalf("save after step 2 complete: %v", err)
	}

	advanced, err = store.AdvanceDAG(ctx, tk.ID)
	if err != nil {
		t.Fatalf("AdvanceDAG final time failed: %v", err)
	}
	if advanced.Status != task.TaskComplete {
		t.Fatalf("expected TaskStatus = TaskComplete, got: %s", advanced.Status)
	}
}

func TestStore_RepairPlan_Persistence(t *testing.T) {
	dir := t.TempDir()
	store := task.NewStore(dir)

	tk := task.NewTaskWithID("task-repair-persist", "Repair Task", "Objective")
	tk.Steps = []task.PlanStep{
		{ID: "step-1", Title: "Implementation", Intent: task.IntentImplementation, Status: task.StepRunning},
	}
	if err := store.Save(tk); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	ctx := context.Background()
	decision := task.RepairDecision{
		ID:           "repair-switch-debug",
		TaskID:       tk.ID,
		FailedStepID: "step-1",
		Strategy:     task.StrategySwitchToDebug,
		Reason:       "assertion failed",
		DecidedAt:    time.Now(),
		Fingerprint:  task.ComputeRepairFingerprint("step-1", task.StrategySwitchToDebug, "assertion failed"),
	}

	repaired, err := store.RepairPlan(ctx, tk.ID, decision, nil)
	if err != nil {
		t.Fatalf("RepairPlan failed: %v", err)
	}
	if repaired.Steps[0].Intent != task.IntentDebugging {
		t.Fatalf("expected IntentDebugging, got: %s", repaired.Steps[0].Intent)
	}
	if len(repaired.PlanHistory) != 1 {
		t.Fatalf("expected 1 PlanRevision, got: %d", len(repaired.PlanHistory))
	}

	// Verify persistence: load from disk fresh
	reloaded, err := store.Load(tk.ID)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if reloaded.Steps[0].Intent != task.IntentDebugging {
		t.Fatalf("reloaded expected IntentDebugging, got: %s", reloaded.Steps[0].Intent)
	}
	if len(reloaded.PlanHistory) != 1 {
		t.Fatalf("reloaded expected 1 PlanRevision, got: %d", len(reloaded.PlanHistory))
	}
	if len(reloaded.RepairHistory) != 1 {
		t.Fatalf("reloaded expected 1 RepairDecision, got: %d", len(reloaded.RepairHistory))
	}
}

func TestStore_DiagnoseAndRepairStep(t *testing.T) {
	dir := t.TempDir()
	store := task.NewStore(dir)

	tk := task.NewTaskWithID("task-diag-rep", "Diag Repair Task", "Objective")
	tk.Steps = []task.PlanStep{
		{
			ID:     "step-1",
			Title:  "Build Code",
			Intent: task.IntentImplementation,
			Status: task.StepRunning,
		},
	}
	if err := store.Save(tk); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	ctx := context.Background()
	ev := task.TurnEvidence{
		Verification: task.VerificationExecution{
			Executed:    true,
			Command:     "go test ./...",
			HasExitCode: true,
			ExitCode:    1,
			Output:      "FAIL: assertion failed",
		},
		Tests: &task.TestExecutionSummary{
			RanTests:        true,
			HasFailureCount: true,
			FailingCount:    1,
			FailedAssertion: "expected true got false",
		},
	}

	dec, repaired, err := store.DiagnoseAndRepairStep(ctx, tk.ID, "step-1", ev, nil)
	if err != nil {
		t.Fatalf("DiagnoseAndRepairStep failed: %v", err)
	}
	if dec.Strategy != task.StrategySwitchToDebug {
		t.Fatalf("expected StrategySwitchToDebug, got: %s", dec.Strategy)
	}
	if repaired.Steps[0].Intent != task.IntentDebugging {
		t.Fatalf("expected step intent to be IntentDebugging, got: %s", repaired.Steps[0].Intent)
	}
}

func TestStore_FinishRun_IncompletePlanRejected(t *testing.T) {
	dir := t.TempDir()
	store := task.NewStore(dir)

	tk := task.NewTaskWithID("task-incomplete-guard", "Guard Task", "Objective")
	tk.Steps = []task.PlanStep{
		{ID: "step-1", Title: "First", Status: task.StepComplete},
		{ID: "step-2", Title: "Second", Dependencies: []string{"step-1"}, Status: task.StepPending},
	}
	if err := store.Save(tk); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	ctx := context.Background()
	runID := "run-guard-1"
	lease, _, err := store.StartRun(ctx, tk.ID, runID, task.LockOptions{Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("StartRun failed: %v", err)
	}
	defer lease.Release()

	// Attempting to finish run with RunCompleted while step-2 is still pending must fail!
	_, err = store.FinishRun(ctx, lease, task.RunCompleted, 0, "completed prematurely")
	if err == nil {
		t.Fatalf("expected FinishRun to fail with ErrIncompletePlanCompletion")
	}
	if !errors.Is(err, task.ErrIncompletePlanCompletion) {
		t.Fatalf("expected ErrIncompletePlanCompletion, got: %v", err)
	}

	// Now mark step-2 complete, and finish run again -> must succeed
	tReloaded, err := store.Load(tk.ID)
	if err != nil {
		t.Fatalf("reload task: %v", err)
	}
	tReloaded.Steps[1].Status = task.StepComplete
	if err := store.Save(tReloaded); err != nil {
		t.Fatalf("save step-2 complete: %v", err)
	}

	finished, err := store.FinishRun(ctx, lease, task.RunCompleted, 0, "all steps verified")
	if err != nil {
		t.Fatalf("FinishRun failed after all steps complete: %v", err)
	}
	if finished.Status != task.TaskComplete {
		t.Fatalf("expected TaskComplete, got: %s", finished.Status)
	}
}
