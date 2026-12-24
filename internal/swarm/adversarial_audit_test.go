package swarm

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"forcefield/internal/providers"
	"forcefield/internal/runtime"
	"forcefield/internal/task"
)

// Audit Scenario 1: Unverified Step False Completion
// A coding worker finishes its model response without running verification or fixing tests.
// Invariant: An implementation step with a verification requirement MUST NOT become StepComplete
// if verification was never authorized and executed.
func TestAudit_UnverifiedStepFalseCompletion(t *testing.T) {
	wsDir := filepath.Join(t.TempDir(), "workspace")
	_ = os.MkdirAll(wsDir, 0755)
	store, _, cleanup := setupTestSwarmStore(t)
	defer cleanup()

	// Provider returns completion without executing verification tool
	mockP := &mockScriptedProvider{
		events: []providers.StreamEvent{
			{Text: "I wrote the code in main.go, but I did not run any verification command."},
		},
	}
	rf := func(agentType string) (*runtime.Runtime, error) {
		return runtime.NewTestRuntime(mockP), nil
	}

	cfg := DefaultConfig()
	step := task.PlanStep{
		ID:             "step-impl",
		Title:          "Implement feature",
		Intent:         task.IntentImplementation,
		Status:         task.StepReady,
		AssignedAgent:  "coding",
		TargetFiles:    []string{"main.go"},
		DynamicTargets: false,
		Evidence: task.StepEvidence{
			VerificationCmd: []string{"go", "test", "./..."},
		},
	}

	pt := task.NewTaskWithID("proj-audit-1", "Test Project", "Test unverified completion")
	pt.Steps = []task.PlanStep{step}
	sw := NewSwarmState(pt.ID, 1)
	_ = store.CreateProject(context.Background(), pt, sw)

	lease, pt, sw, err := store.ClaimStep(context.Background(), pt.ID, step.ID, "worker-coding-1", "coding")
	if err != nil {
		t.Fatalf("ClaimStep failed: %v", err)
	}

	worker := NewWorker("worker-coding-1", "coding", store, wsDir, rf, cfg)
	resultStep, execErr := worker.Execute(context.Background(), pt, &step, lease)
	if execErr != nil {
		t.Fatalf("worker Execute failed: %v", execErr)
	}

	// AUDIT CHECK: Did the worker falsely mark the unverified step as StepComplete?
	t.Logf("Resulting step status: %s (Evidence ExecutedCmd: %v)", resultStep.Status, resultStep.Evidence.ExecutedCmd)
	if resultStep.Status == task.StepComplete && resultStep.Evidence.ExecutedCmd == "" {
		t.Errorf("DEFECT CONFIRMED: worker.Execute marked unverified step %s as StepComplete without verification execution!", resultStep.ID)
	}
}

// Audit Scenario 2: Target Conflict Ignores Directory Overlap
// Step A targets "pkg/auth" and Step B targets "pkg/auth/token.go".
// Invariant: Two concurrent steps with hierarchical directory containment MUST be detected as conflicting.
func TestAudit_TargetConflictIgnoresDirectoryContainment(t *testing.T) {
	cd := NewConflictDetector()

	stepDir := task.PlanStep{
		ID:          "step-dir",
		Intent:      task.IntentImplementation,
		TargetFiles: []string{"pkg/auth"},
	}
	stepFile := task.PlanStep{
		ID:          "step-file",
		Intent:      task.IntentImplementation,
		TargetFiles: []string{"pkg/auth/token.go"},
	}

	conflicts := cd.HasTargetConflict(stepDir, stepFile)
	t.Logf("Conflict between 'pkg/auth' and 'pkg/auth/token.go': %v", conflicts)
	if !conflicts {
		t.Errorf("DEFECT CONFIRMED: HasTargetConflict failed to detect directory containment collision between %v and %v",
			stepDir.TargetFiles, stepFile.TargetFiles)
	}
}

// Audit Scenario 3: Running Orchestrator Ignores External Pause
// An operator pauses the project via CLI/store while the orchestrator loop is running.
// Invariant: An orchestrator MUST respect persisted TaskPaused / SwarmPaused state and halt execution.
func TestAudit_OrchestratorIgnoresExternalPause(t *testing.T) {
	wsDir := filepath.Join(t.TempDir(), "workspace")
	_ = os.MkdirAll(wsDir, 0755)
	store, taskStore, cleanup := setupTestSwarmStore(t)
	defer cleanup()

	// Provider hangs slightly so we can pause from the outside
	mockP := &mockScriptedProvider{
		events: []providers.StreamEvent{
			{Text: "step finished"},
		},
	}
	rf := func(agentType string) (*runtime.Runtime, error) {
		return runtime.NewTestRuntime(mockP), nil
	}

	cfg := DefaultConfig()
	cfg.MaxConcurrency = 1
	orch := NewOrchestrator(store, wsDir, rf, cfg)

	steps := []task.PlanStep{
		{
			ID:            "step-1",
			Title:         "First step",
			Intent:        task.IntentResearch,
			Status:        task.StepReady,
			AssignedAgent: "research",
		},
		{
			ID:            "step-2",
			Title:         "Second step",
			Intent:        task.IntentResearch,
			Status:        task.StepPending,
			Dependencies:  []string{"step-1"},
			AssignedAgent: "research",
		},
	}

	pt, _, err := orch.CreateProject(context.Background(), "proj-pause-audit", "Pause Audit", "Test external pause", steps)
	if err != nil {
		t.Fatalf("CreateProject failed: %v", err)
	}

	// Simulate external operator pause BEFORE step-2 runs:
	// We run orch in background, but immediately pause the project in the store
	_ = orch.Pause(context.Background(), pt.ID, "operator paused via CLI")

	// Now run the orchestrator with a timeout
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	code, runErr := orch.Run(ctx, pt.ID)
	t.Logf("Orchestrator Run returned exit code %d, err: %v", code, runErr)

	// Check final state
	loadedTask, _ := taskStore.Load(pt.ID)
	loadedSwarm, _ := store.LoadSwarm(pt.ID)

	t.Logf("Persisted task status: %s, swarm status: %s", loadedTask.Status, loadedSwarm.Status)
	// If the orchestrator ran through to completion despite being paused, that's a defect!
	if loadedTask.Status == task.TaskComplete {
		t.Errorf("DEFECT CONFIRMED: Orchestrator ran and completed task %s despite being paused by operator!", pt.ID)
	}
}

// Audit Scenario 4: Scheduler Infinite Loop on Incomplete DAG Without Ready Steps
// Invariant: If a project DAG is incomplete, no steps are ready, and no workers are running,
// the scheduler must detect that no forward progress is possible and transition to blocked,
// rather than looping indefinitely.
func TestAudit_SchedulerInfiniteLoopOnUnresolvableDAG(t *testing.T) {
	wsDir := filepath.Join(t.TempDir(), "workspace")
	_ = os.MkdirAll(wsDir, 0755)
	store, _, cleanup := setupTestSwarmStore(t)
	defer cleanup()

	cfg := DefaultConfig()
	orch := NewOrchestrator(store, wsDir, nil, cfg)

	// Step-1 is tainted (e.g. from invalidation), Step-2 depends on Step-1.
	// Neither step is ready, no workers are running, neither step is blocked/failed.
	steps := []task.PlanStep{
		{
			ID:            "step-1",
			Title:         "Tainted step",
			Intent:        task.IntentImplementation,
			Status:        task.StepTainted,
			AssignedAgent: "coding",
		},
		{
			ID:            "step-2",
			Title:         "Dependent step",
			Intent:        task.IntentVerification,
			Status:        task.StepPending,
			Dependencies:  []string{"step-1"},
			AssignedAgent: "devops",
		},
	}

	pt := task.NewTaskWithID("proj-deadlock-taint", "Taint Deadlock Audit", "Test unresolvable DAG")
	pt.Steps = steps
	sw := NewSwarmState(pt.ID, 1)
	_ = store.CreateProject(context.Background(), pt, sw)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	code, err := orch.Run(ctx, pt.ID)
	t.Logf("Orchestrator Run returned code %d, err: %v", code, err)

	// If it timed out due to context deadline exceeded, it hung in the select loop!
	if errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("DEFECT CONFIRMED: Orchestrator looped infinitely on unresolvable DAG (tainted steps) until context deadline exceeded!")
	}
}

// Audit Scenario 5: Two-Phase Commit Persistence Stranding
// When ClaimStep succeeds in saving pt to disk, but fails to save swarm state,
// the step is marked StepRunning in <project-id>.json, but missing from <project-id>.swarm.json.
// Invariant: ReconcileAbandoned MUST be able to detect and recover orphaned StepRunning steps
// even if the assignment was missing from .swarm.json.
func TestAudit_ReconcileAbandonedMissesStrandedStepRunning(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "tasks")
	_ = os.MkdirAll(dir, 0755)
	taskStore := task.NewStore(dir)
	store := NewStore(taskStore)

	projectID := "proj-stranded-1"
	pt := task.NewTaskWithID(projectID, "Stranded Step", "Test recovery of stranded StepRunning")
	pt.Steps = []task.PlanStep{
		{
			ID:             "step-1",
			Title:          "Stranded step",
			Intent:         task.IntentImplementation,
			Status:         task.StepRunning, // Stranded on disk!
			AssignedWorker: "worker-dead-1",
			RetryCount:     1,
			MaxRetries:     3,
		},
	}
	_ = taskStore.CreateTask(context.Background(), pt)

	// SwarmState exists but has NO record of this assignment (simulating crash between the two saves)
	sw := NewSwarmState(projectID, 2)
	_ = store.SaveSwarm(sw)

	// Run ReconcileAbandoned with timeout 0
	reclaimed, err := store.ReconcileAbandoned(context.Background(), projectID, 0)
	if err != nil {
		t.Fatalf("ReconcileAbandoned failed: %v", err)
	}

	t.Logf("Reclaimed steps: %v", reclaimed)
	reloadedTask, _ := taskStore.Load(projectID)
	step := reloadedTask.FindStep("step-1")

	// If step is still StepRunning, it was NOT reclaimed!
	if step.Status == task.StepRunning {
		t.Errorf("DEFECT CONFIRMED: ReconcileAbandoned failed to reconcile stranded StepRunning step not listed in SwarmState.Assignments!")
	}
}

// Audit Scenario 6: Worker Leases Bypass Persistent Macro Budget Accounting
// Invariant: Model iterations, token usage, and runs executed by swarm workers MUST be
// accounted for in the project's persistent TaskBudget and TaskUsage records.
func TestAudit_MacroBudgetBypassedByWorker(t *testing.T) {
	wsDir := filepath.Join(t.TempDir(), "workspace")
	_ = os.MkdirAll(wsDir, 0755)
	store, taskStore, cleanup := setupTestSwarmStore(t)
	defer cleanup()

	mockP := &mockScriptedProvider{
		events: []providers.StreamEvent{
			{Text: "Worker completed some work"},
		},
	}
	rf := func(agentType string) (*runtime.Runtime, error) {
		return runtime.NewTestRuntime(mockP), nil
	}

	cfg := DefaultConfig()
	step := task.PlanStep{
		ID:            "step-budget",
		Title:         "Count budget",
		Intent:        task.IntentResearch,
		Status:        task.StepReady,
		AssignedAgent: "research",
	}

	pt := task.NewTaskWithID("proj-audit-budget", "Budget Audit", "Test budget accounting")
	pt.Steps = []task.PlanStep{step}
	sw := NewSwarmState(pt.ID, 1)
	_ = store.CreateProject(context.Background(), pt, sw)

	lease, pt, sw, err := store.ClaimStep(context.Background(), pt.ID, step.ID, "worker-research-1", "research")
	if err != nil {
		t.Fatalf("ClaimStep failed: %v", err)
	}

	worker := NewWorker("worker-research-1", "research", store, wsDir, rf, cfg)
	_, execErr := worker.Execute(context.Background(), pt, &step, lease)
	if execErr != nil {
		t.Fatalf("worker Execute failed: %v", execErr)
	}

	loadedTask, err := taskStore.Load(pt.ID)
	if err != nil {
		t.Fatalf("loading task: %v", err)
	}

	t.Logf("Persisted Task TotalIterations: %d, TotalRuns: %d, Runs recorded: %d",
		loadedTask.Usage.TotalIterations, loadedTask.Usage.TotalRuns, len(loadedTask.Runs))

	// In Babbage, every turn/run must be accounted for in task.Usage.TotalIterations, task.Usage.TotalRuns, and task.Runs
	if loadedTask.Usage.TotalIterations == 0 || loadedTask.Usage.TotalRuns == 0 || len(loadedTask.Runs) == 0 {
		t.Errorf("worker execution under WorkerLease failed to update accounting: TotalIterations=%d, TotalRuns=%d, Runs=%d",
			loadedTask.Usage.TotalIterations, loadedTask.Usage.TotalRuns, len(loadedTask.Runs))
	}
	if len(loadedTask.Runs) > 0 && (loadedTask.Runs[0].RunID == "" || loadedTask.Runs[0].RunID != lease.RunID() || loadedTask.Runs[0].WorkerID != "worker-research-1") {
		t.Errorf("expected run record with RunID %q and WorkerID %q, got RunID=%q WorkerID=%q",
			lease.RunID(), "worker-research-1", loadedTask.Runs[0].RunID, loadedTask.Runs[0].WorkerID)
	}
}

// Audit Scenario 7: Integration Failure Must Never Produce TaskComplete
// Invariant: If an integration verification check fails, the project must NOT transition
// to SwarmComplete or TaskComplete.
func TestAudit_IntegrationFailureDoesNotProduceTaskComplete(t *testing.T) {
	wsDir := filepath.Join(t.TempDir(), "workspace")
	_ = os.MkdirAll(wsDir, 0755)
	store, taskStore, cleanup := setupTestSwarmStore(t)
	defer cleanup()

	mockP := &mockScriptedProvider{
		events: []providers.StreamEvent{
			{Text: "I examined the integration test."},
		},
	}
	rf := func(agentType string) (*runtime.Runtime, error) {
		return runtime.NewTestRuntime(mockP), nil
	}

	cfg := DefaultConfig()
	cfg.MaxRetriesPerStep = 1
	orch := NewOrchestrator(store, wsDir, rf, cfg)

	// Step-1 completed, Step-2 is verification with a failing command
	steps := []task.PlanStep{
		{
			ID:            "step-1",
			Title:         "Research",
			Intent:        task.IntentResearch,
			Status:        task.StepComplete,
			AssignedAgent: "research",
		},
		{
			ID:            "step-2",
			Title:         "Integration Verification",
			Intent:        task.IntentVerification,
			Status:        task.StepReady,
			Dependencies:  []string{"step-1"},
			AssignedAgent: "devops",
			Evidence: task.StepEvidence{
				VerificationCmd: []string{"go", "test", "./nonexistent_failing_pkg_12345"},
			},
			MaxRetries: 1,
		},
	}

	pt, _, err := orch.CreateProject(context.Background(), "proj-integ-fail", "Integ Fail Test", "Test integ failure", steps)
	if err != nil {
		t.Fatalf("CreateProject failed: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	code, runErr := orch.Run(ctx, pt.ID)
	t.Logf("Orchestrator Run exited with code %d, err: %v", code, runErr)

	loadedTask, _ := taskStore.Load(pt.ID)
	loadedSwarm, _ := store.LoadSwarm(pt.ID)

	t.Logf("Persisted Task status: %s, Swarm status: %s", loadedTask.Status, loadedSwarm.Status)
	if loadedTask.Status == task.TaskComplete || loadedSwarm.Status == SwarmComplete {
		t.Fatalf("DEFECT CONFIRMED: Project falsely transitioned to Complete despite failing integration verification!")
	}
	if loadedTask.Status != task.TaskBlocked && loadedTask.Status != task.TaskFailed {
		t.Errorf("expected project to be Blocked or Failed, got: %s", loadedTask.Status)
	}
}

// Audit Scenario 8: Swarm Persistence Durability and Version Safety
// Invariant: SaveSwarm and LoadSwarm must validate schema versions, reject future versions,
// and handle empty or corrupted files safely.
func TestAudit_SwarmPersistenceDurability(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "tasks")
	_ = os.MkdirAll(dir, 0755)
	taskStore := task.NewStore(dir)
	store := NewStore(taskStore)

	projectID := "proj-durability-1"

	// 1. Normal save and load
	sw := NewSwarmState(projectID, 2)
	sw.Version = CurrentSwarmSchemaVersion
	if err := store.SaveSwarm(sw); err != nil {
		t.Fatalf("SaveSwarm failed: %v", err)
	}

	loaded, err := store.LoadSwarm(projectID)
	if err != nil {
		t.Fatalf("LoadSwarm failed: %v", err)
	}
	if loaded.Version != CurrentSwarmSchemaVersion {
		t.Errorf("loaded version = %d, want %d", loaded.Version, CurrentSwarmSchemaVersion)
	}

	// 2. Reject saving future version
	futureSwarm := NewSwarmState(projectID, 2)
	futureSwarm.Version = CurrentSwarmSchemaVersion + 999
	if err := store.SaveSwarm(futureSwarm); err == nil || !errors.Is(err, ErrUnsupportedVersion) {
		t.Errorf("expected ErrUnsupportedVersion when saving future version, got: %v", err)
	}

	// 3. Reject loading future version
	futurePath, _ := store.SwarmPath("proj-future-disk")
	_ = os.WriteFile(futurePath, []byte(`{"version": 999, "project_id": "proj-future-disk"}`), 0600)
	if _, err := store.LoadSwarm("proj-future-disk"); err == nil || !errors.Is(err, ErrUnsupportedVersion) {
		t.Errorf("expected ErrUnsupportedVersion when loading future version from disk, got: %v", err)
	}

	// 4. Reject corrupted empty file
	emptyPath, _ := store.SwarmPath("proj-empty-disk")
	_ = os.WriteFile(emptyPath, []byte{}, 0600)
	if _, err := store.LoadSwarm("proj-empty-disk"); err == nil {
		t.Errorf("expected error when loading empty swarm state file, got nil")
	}
}
