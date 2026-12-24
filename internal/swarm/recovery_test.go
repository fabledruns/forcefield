package swarm

import (
	"context"
	"errors"
	"testing"
	"time"

	"forcefield/internal/providers"
	"forcefield/internal/runtime"
	"forcefield/internal/task"
)

func TestSwarm_AbandonedWorkerReconciliation(t *testing.T) {
	swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
	defer cleanup()

	pt := task.NewTask("proj-reconcile", "Abandoned worker reconciliation test")
	pt.Steps = []task.PlanStep{
		{
			ID:            "step-1",
			Title:         "Stalled step",
			Intent:        task.IntentImplementation,
			Status:        task.StepReady,
			AssignedAgent: "coding",
			TargetFiles:   []string{"foo.go"},
			MaxRetries:    2,
		},
	}
	state := NewSwarmState(pt.ID, 3)
	if err := swarmStore.CreateProject(context.Background(), pt, state); err != nil {
		t.Fatalf("CreateProject failed: %v", err)
	}

	lease, _, _, err := swarmStore.ClaimStep(context.Background(), pt.ID, "step-1", "crashed-worker", "coding")
	if err != nil {
		t.Fatalf("ClaimStep failed: %v", err)
	}

	// Simulate process crash: release the OS worker lease without calling ReleaseStep
	_ = lease.Release()

	// ReconcileAbandoned must detect that the worker lock is unheld
	reclaimed, err := swarmStore.ReconcileAbandoned(context.Background(), pt.ID, 10*time.Second)
	if err != nil {
		t.Fatalf("ReconcileAbandoned failed: %v", err)
	}

	if len(reclaimed) != 1 || reclaimed[0] != "step-1" {
		t.Fatalf("expected step-1 to be reclaimed, got: %v", reclaimed)
	}

	// Verify step was reverted to StepReady because RetryCount (1) < MaxRetries (2)
	loadedTask, err := taskStore.Load(pt.ID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}
	step := loadedTask.FindStep("step-1")
	if step == nil || step.Status != task.StepReady {
		t.Errorf("step status = %v, want StepReady for retry", step.Status)
	}
	if step.AssignedWorker != "" {
		t.Errorf("step AssignedWorker = %q, want empty", step.AssignedWorker)
	}

	// Verify assignment record marked abandoned
	loadedSwarm, err := swarmStore.LoadSwarm(pt.ID)
	if err != nil {
		t.Fatalf("load swarm: %v", err)
	}
	asgn := loadedSwarm.Assignments[0]
	if asgn.Status != AssignmentAbandoned {
		t.Errorf("assignment status = %v, want abandoned", asgn.Status)
	}
}

func TestSwarm_AbandonedWorkerMaxRetriesBlocks(t *testing.T) {
	swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
	defer cleanup()

	pt := task.NewTask("proj-reconcile-block", "Max retries block test")
	pt.Steps = []task.PlanStep{
		{
			ID:            "step-1",
			Title:         "Repeatedly crashing step",
			Intent:        task.IntentImplementation,
			Status:        task.StepReady,
			AssignedAgent: "coding",
			TargetFiles:   []string{"foo.go"},
			MaxRetries:    1, // Only 1 attempt allowed
		},
	}
	state := NewSwarmState(pt.ID, 3)
	if err := swarmStore.CreateProject(context.Background(), pt, state); err != nil {
		t.Fatalf("CreateProject failed: %v", err)
	}

	lease, _, _, err := swarmStore.ClaimStep(context.Background(), pt.ID, "step-1", "crash-1", "coding")
	if err != nil {
		t.Fatalf("ClaimStep: %v", err)
	}
	_ = lease.Release()

	// Reconcile
	reclaimed, err := swarmStore.ReconcileAbandoned(context.Background(), pt.ID, 10*time.Second)
	if err != nil {
		t.Fatalf("ReconcileAbandoned: %v", err)
	}
	if len(reclaimed) != 1 {
		t.Fatalf("expected 1 reclaimed step, got %d", len(reclaimed))
	}

	// RetryCount was 1 and MaxRetries is 1 -> Step must transition to StepBlocked
	loadedTask, err := taskStore.Load(pt.ID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}
	step := loadedTask.FindStep("step-1")
	if step == nil || step.Status != task.StepBlocked {
		t.Errorf("step status = %v, want StepBlocked when max retries exceeded", step.Status)
	}
}

func TestWorker_CancellationDoesNotFalselyCompleteStep(t *testing.T) {
	swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
	defer cleanup()

	pt := task.NewTask("proj-worker-cancel", "Worker cancellation test")
	pt.Steps = []task.PlanStep{
		{
			ID:            "step-research",
			Title:         "System Research",
			Intent:        task.IntentResearch, // Research step has no VerificationCmd
			Status:        task.StepReady,
			AssignedAgent: "research",
			MaxRetries:    2,
		},
	}
	state := NewSwarmState(pt.ID, 3)
	if err := swarmStore.CreateProject(context.Background(), pt, state); err != nil {
		t.Fatalf("CreateProject failed: %v", err)
	}

	lease, _, _, err := swarmStore.ClaimStep(context.Background(), pt.ID, "step-research", "worker-research", "research")
	if err != nil {
		t.Fatalf("ClaimStep failed: %v", err)
	}

	runtimeStarted := make(chan struct{})
	runtimeFactory := func(agentType string) (*runtime.Runtime, error) {
		p := &mockScriptedProvider{
			events: []providers.StreamEvent{
				{Text: "thinking..."},
			},
		}
		close(runtimeStarted)
		return runtime.NewTestRuntime(p), nil
	}

	cfg := DefaultConfig()
	worker := NewWorker("worker-research", "research", swarmStore, t.TempDir(), runtimeFactory, cfg)

	ctx, cancel := context.WithCancel(context.Background())

	execDone := make(chan error, 1)
	go func() {
		<-runtimeStarted
		// Cancel context mid-execution
		cancel()
	}()

	go func() {
		_, execErr := worker.Execute(ctx, pt, &pt.Steps[0], lease)
		execDone <- execErr
	}()

	select {
	case <-execDone:
	case <-time.After(3 * time.Second):
		t.Fatal("worker Execute timed out")
	}

	// Verify that the step was NOT marked StepComplete
	loadedTask, err := taskStore.Load(pt.ID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}
	step := loadedTask.FindStep("step-research")
	if step == nil {
		t.Fatal("step not found")
	}
	if step.Status == task.StepComplete {
		t.Fatalf("FALSE COMPLETION: step %s was marked StepComplete despite context cancellation", step.ID)
	}
}

func TestSwarm_Resume_PropagatesPersistenceErrors(t *testing.T) {
	wsDir := t.TempDir()
	swarmStore, _, cleanup := setupTestSwarmStore(t)
	defer cleanup()

	runtimeFactory := func(agentType string) (*runtime.Runtime, error) {
		return runtime.NewTestRuntime(&mockScriptedProvider{}), nil
	}

	cfg := DefaultConfig()
	orch := NewOrchestrator(swarmStore, wsDir, runtimeFactory, cfg)

	steps := []task.PlanStep{
		{
			ID:            "step-1",
			Title:         "Step 1",
			Intent:        task.IntentImplementation,
			Status:        task.StepReady,
			AssignedAgent: "coding",
			TargetFiles:   []string{"foo.go"},
			MaxRetries:    2,
		},
	}

	pt, _, err := orch.CreateProject(context.Background(), "proj-resume-fail", "Resume Fail", "Objective", steps)
	if err != nil {
		t.Fatalf("CreateProject failed: %v", err)
	}

	// Inject a deterministic swarm-save failure so LoadSwarm still succeeds but
	// the resume transition cannot persist. This does not depend on filesystem
	// rename or permission semantics.
	swarmStore.SetSaveFailureForTest(errors.New("injected swarm save failure"))
	t.Cleanup(func() { swarmStore.SetSaveFailureForTest(nil) })

	exitCode, err := orch.Resume(context.Background(), pt.ID)
	if err == nil {
		t.Fatalf("expected Resume to fail when SaveSwarm fails, but returned nil error and exitCode %d", exitCode)
	}
	if exitCode != 1 {
		t.Fatalf("expected exitCode 1 on resume failure, got %d", exitCode)
	}
}
