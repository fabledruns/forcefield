package runtime

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"forcefield/internal/providers"
	"forcefield/internal/task"
	"forcefield/internal/tools"
)

type failVerificationTool struct{}

func (failVerificationTool) Name() string        { return "shell" }
func (failVerificationTool) Description() string { return "Runs shell commands." }
func (failVerificationTool) InputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"command": map[string]any{"type": "string"},
		},
	}
}
func (failVerificationTool) Execute(_ context.Context, _ map[string]any) (tools.Result, error) {
	return tools.Result{
		Tool:           "shell",
		Content:        "--- FAIL: TestFeature (0.02s)\nexpected 200 got 500\nFAIL",
		Stdout:         "--- FAIL: TestFeature (0.02s)\nexpected 200 got 500\nFAIL",
		ExitCode:       1,
		CommandFailure: true,
	}, nil
}

func newTestRuntimeWithTool(p providers.ModelProvider, extraTool tools.Tool) *Runtime {
	manager := tools.NewManager(tools.NewRegistry())
	_ = manager.Register(echoTool{})
	if extraTool != nil {
		_ = manager.Register(extraTool)
	}
	return &Runtime{
		provider:  p,
		agent:     nil,
		manager:   manager,
		scheduler: newScheduler(manager, nil, nil, DefaultSchedulerConfig),
	}
}

// TestRuntime_MultiStepDAG_AdvancesStepOnCompletion verifies that when an active step completes,
// the runtime recalculates readiness, advances to the next ready step, and yields without marking
// the task complete prematurely.
func TestRuntime_MultiStepDAG_AdvancesStepOnCompletion(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	wsDir := filepath.Join(t.TempDir(), "workspace")
	store := task.NewStore(tasksDir)

	pt := task.NewTask("task-dag-advance", "Multi-step DAG Execution")
	pt.Steps = []task.PlanStep{
		{
			ID:     "step-1",
			Title:  "Step One",
			Intent: task.IntentImplementation,
			Status: task.StepComplete,
		},
		{
			ID:           "step-2",
			Title:        "Step Two",
			Intent:       task.IntentImplementation,
			Status:       task.StepPending,
			Dependencies: []string{"step-1"},
		},
	}
	pt.ActiveStepID = "step-1"
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	provider := &scriptedProvider{
		turns: [][]providers.StreamEvent{
			{
				{Text: "Step 1 complete, moving to step 2.", Done: true},
			},
		},
	}

	rt := newTestRuntimeWithLimits(provider, Limits{})
	rt.workspaceRoot = wsDir

	binding := TaskBinding{
		TaskID:       pt.ID,
		StepID:       "step-1",
		Store:        store,
		WorkspaceDir: wsDir,
	}
	ctx := WithTaskBinding(context.Background(), binding)

	events, err := rt.StreamChat(ctx, []providers.Message{{Role: providers.UserRole, Content: "execute"}})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}
	for range events {
	}

	diskTask, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}

	// Step 2 must now be StepReady and ActiveStepID
	if diskTask.ActiveStepID != "step-2" {
		t.Fatalf("expected ActiveStepID = step-2, got: %s", diskTask.ActiveStepID)
	}
	if diskTask.Steps[1].Status != task.StepReady {
		t.Fatalf("expected step-2 status StepReady, got: %s", diskTask.Steps[1].Status)
	}

	// Task must NOT be marked complete because step-2 is still incomplete
	if diskTask.Status == task.TaskComplete {
		t.Fatalf("task was prematurely marked TaskComplete!")
	}
	if diskTask.Status != task.TaskPaused {
		t.Fatalf("expected TaskStatus = TaskPaused, got: %s", diskTask.Status)
	}

	// Run outcome must be RunYieldedBudget with ExitOK (0)
	if len(diskTask.Runs) != 1 {
		t.Fatalf("expected 1 run, got %d", len(diskTask.Runs))
	}
	rec := diskTask.Runs[0]
	if rec.Outcome != task.RunYieldedBudget || rec.ExitCode != task.ExitOK {
		t.Fatalf("expected RunYieldedBudget with ExitOK (0), got outcome=%s exit=%d", rec.Outcome, rec.ExitCode)
	}
}

// TestRuntime_MultiStepDAG_CompletesTaskWhenAllStepsComplete verifies that when the final step in a
// DAG completes, the run settles with RunCompleted and transitions the task to TaskComplete.
func TestRuntime_MultiStepDAG_CompletesTaskWhenAllStepsComplete(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	wsDir := filepath.Join(t.TempDir(), "workspace")
	store := task.NewStore(tasksDir)

	pt := task.NewTask("task-dag-finish", "Multi-step DAG Finish")
	pt.Steps = []task.PlanStep{
		{
			ID:     "step-1",
			Title:  "Step One",
			Intent: task.IntentImplementation,
			Status: task.StepComplete,
		},
		{
			ID:           "step-2",
			Title:        "Step Two",
			Intent:       task.IntentImplementation,
			Status:       task.StepComplete,
			Dependencies: []string{"step-1"},
		},
	}
	pt.ActiveStepID = "step-2"
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	provider := &scriptedProvider{
		turns: [][]providers.StreamEvent{
			{
				{Text: "Final step complete.", Done: true},
			},
		},
	}

	rt := newTestRuntimeWithLimits(provider, Limits{})
	rt.workspaceRoot = wsDir

	binding := TaskBinding{
		TaskID:       pt.ID,
		StepID:       "step-2",
		Store:        store,
		WorkspaceDir: wsDir,
	}
	ctx := WithTaskBinding(context.Background(), binding)

	events, err := rt.StreamChat(ctx, []providers.Message{{Role: providers.UserRole, Content: "execute"}})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}
	for range events {
	}

	diskTask, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}

	// Task must now be TaskComplete
	if diskTask.Status != task.TaskComplete {
		t.Fatalf("expected TaskComplete, got: %s", diskTask.Status)
	}
	if len(diskTask.Runs) != 1 {
		t.Fatalf("expected 1 run, got %d", len(diskTask.Runs))
	}
	if diskTask.Runs[0].Outcome != task.RunCompleted || diskTask.Runs[0].ExitCode != task.ExitOK {
		t.Fatalf("expected RunCompleted with ExitOK, got outcome=%s exit=%d", diskTask.Runs[0].Outcome, diskTask.Runs[0].ExitCode)
	}
}

// TestRuntime_AdaptiveIntentSwitching_VerificationFailure verifies that when an implementation step
// fails a verification check, the runtime adaptively repairs the plan by switching intent to IntentDebugging.
func TestRuntime_AdaptiveIntentSwitching_VerificationFailure(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	wsDir := filepath.Join(t.TempDir(), "workspace")
	store := task.NewStore(tasksDir)

	pt := task.NewTask("task-intent-switch", "Adaptive Intent Switch")
	pt.Steps = []task.PlanStep{
		{
			ID:     "step-1",
			Title:  "Feature Implementation",
			Intent: task.IntentImplementation,
			Status: task.StepRunning,
		},
	}
	pt.ActiveStepID = "step-1"
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	// Turn 1: model executes run_verification (which fails with exit code 1)
	// Turn 2: model inspects failure and responds
	provider := &scriptedProvider{
		turns: [][]providers.StreamEvent{
			{
				{
					ToolCalls: []providers.ToolCall{
						{
							ID:        "call-verify-1",
							Name:      "shell",
							Arguments: map[string]any{"command": "go test ./..."},
						},
					},
				},
				{Done: true},
			},
			{
				{Text: "Test failed, switching to debugging.", Done: true},
			},
		},
	}

	rt := newTestRuntimeWithTool(provider, failVerificationTool{})
	rt.workspaceRoot = wsDir

	binding := TaskBinding{
		TaskID:       pt.ID,
		StepID:       "step-1",
		Store:        store,
		WorkspaceDir: wsDir,
	}
	ctx := WithTaskBinding(context.Background(), binding)

	events, err := rt.StreamChat(ctx, []providers.Message{{Role: providers.UserRole, Content: "execute"}})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}
	for range events {
	}

	diskTask, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}

	step1 := diskTask.FindStep("step-1")
	if step1 == nil {
		t.Fatalf("step-1 not found")
	}

	// Step intent must have been switched to IntentDebugging
	if step1.Intent != task.IntentDebugging {
		t.Fatalf("expected step-1 intent IntentDebugging, got: %s", step1.Intent)
	}

	// Plan history must contain a recorded PlanRevision
	if len(diskTask.PlanHistory) != 1 {
		t.Fatalf("expected 1 PlanRevision, got: %d", len(diskTask.PlanHistory))
	}
	if diskTask.PlanHistory[0].Steps[0].Intent != task.IntentImplementation {
		t.Fatalf("expected historical revision to preserve IntentImplementation, got: %s", diskTask.PlanHistory[0].Steps[0].Intent)
	}

	// Repair history must contain 1 decision
	if len(diskTask.RepairHistory) != 1 {
		t.Fatalf("expected 1 RepairDecision, got: %d", len(diskTask.RepairHistory))
	}
	if diskTask.RepairHistory[0].Strategy != task.StrategySwitchToDebug {
		t.Fatalf("expected StrategySwitchToDebug, got: %s", diskTask.RepairHistory[0].Strategy)
	}
}

// TestRuntime_StallStreak_YieldsAndRepairsToDebug verifies that when a step with IntentImplementation
// reaches the stall streak ceiling, the runtime cleanly yields at the turn boundary, and adaptive
// repair diagnoses the stall streak and transitions the step to IntentDebugging for subsequent execution.
func TestRuntime_StallStreak_YieldsAndRepairsToDebug(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	wsDir := filepath.Join(t.TempDir(), "workspace")
	store := task.NewStore(tasksDir)

	pt := task.NewTask("task-stall-replan", "Adaptive Stall Re-planning")
	pt.Budget.MaxStallStreak = 5
	pt.Steps = []task.PlanStep{
		{
			ID:     "step-1",
			Title:  "Feature Implementation",
			Intent: task.IntentImplementation,
			Status: task.StepRunning,
			Progress: &task.StepProgress{
				StallStreak: 5,
				History:     task.NewStepEvaluationHistory(),
			},
		},
	}
	pt.ActiveStepID = "step-1"
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	// Turn 1: model executes an unprogressing echo call -> hits stall streak ceiling -> yields
	provider1 := &scriptedProvider{
		turns: [][]providers.StreamEvent{
			{
				{
					ToolCalls: []providers.ToolCall{
						{
							ID:        "call-echo-1",
							Name:      "echo",
							Arguments: map[string]any{"value": "thinking..."},
						},
					},
				},
				{Done: true},
			},
		},
	}

	rt1 := newTestRuntimeWithTool(provider1, nil)
	rt1.workspaceRoot = wsDir

	binding1 := TaskBinding{
		TaskID:       pt.ID,
		StepID:       "step-1",
		Store:        store,
		WorkspaceDir: wsDir,
	}
	ctx1 := WithTaskBinding(context.Background(), binding1)

	events1, err := rt1.StreamChat(ctx1, []providers.Message{{Role: providers.UserRole, Content: "execute"}})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}
	var sawBlocked bool
	for ev := range events1 {
		if ev.Type == EventBlocked {
			sawBlocked = true
		}
	}

	if !sawBlocked {
		t.Fatalf("expected EventBlocked when StallStreak reached ceiling")
	}

	// Verify task yielded on disk with ExitRetryable
	diskTask, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}
	if diskTask.Status != task.TaskPaused {
		t.Fatalf("expected TaskPaused, got: %s", diskTask.Status)
	}
	if len(diskTask.Runs) != 1 || diskTask.Runs[0].Outcome != task.RunYieldedStalled || diskTask.Runs[0].ExitCode != task.ExitRetryable {
		t.Fatalf("expected RunYieldedStalled with ExitRetryable (3), got outcome=%s exit=%d", diskTask.Runs[0].Outcome, diskTask.Runs[0].ExitCode)
	}

	// 2. Controller diagnoses and repairs the stalled task
	dec, repaired, err := store.DiagnoseAndRepairStep(context.Background(), pt.ID, "step-1", task.TurnEvidence{}, nil)
	if err != nil {
		t.Fatalf("DiagnoseAndRepairStep failed: %v", err)
	}
	if dec.Strategy != task.StrategySwitchToDebug {
		t.Fatalf("expected StrategySwitchToDebug, got: %s", dec.Strategy)
	}
	if repaired.Steps[0].Intent != task.IntentDebugging {
		t.Fatalf("expected repaired intent IntentDebugging, got: %s", repaired.Steps[0].Intent)
	}
	if repaired.Steps[0].Progress.StallStreak != 0 {
		t.Fatalf("expected stall streak reset to 0, got: %d", repaired.Steps[0].Progress.StallStreak)
	}

	// 3. Subsequent run resumes and runs under debugging intent
	provider2 := &scriptedProvider{
		turns: [][]providers.StreamEvent{
			{
				{Text: "Resumed under IntentDebugging.", Done: true},
			},
		},
	}
	rt2 := newTestRuntimeWithTool(provider2, nil)
	rt2.workspaceRoot = wsDir

	binding2 := TaskBinding{
		TaskID:       pt.ID,
		StepID:       "step-1",
		Store:        store,
		WorkspaceDir: wsDir,
	}
	ctx2 := WithTaskBinding(context.Background(), binding2)

	events2, err := rt2.StreamChat(ctx2, []providers.Message{{Role: providers.UserRole, Content: "resume"}})
	if err != nil {
		t.Fatalf("StreamChat resume: %v", err)
	}
	for range events2 {
	}

	resumedDisk, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("load resumed task: %v", err)
	}
	if resumedDisk.Steps[0].Intent != task.IntentDebugging {
		t.Fatalf("expected IntentDebugging preserved after resume, got: %s", resumedDisk.Steps[0].Intent)
	}
}

// TestRuntime_WorkPreservation_AcrossStepRepairs verifies that completed steps with evidence and checkpoints
// are strictly preserved when subsequent steps fail and undergo adaptive re-planning.
func TestRuntime_WorkPreservation_AcrossStepRepairs(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	wsDir := filepath.Join(t.TempDir(), "workspace")
	store := task.NewStore(tasksDir)

	pt := task.NewTask("task-work-preservation", "Work Preservation Across Repairs")
	now := time.Now()
	pt.Steps = []task.PlanStep{
		{
			ID:            "step-1",
			Title:         "Data Modeling",
			Intent:        task.IntentImplementation,
			Status:        task.StepComplete,
			TargetFiles:   []string{"types.go"},
			ModifiedFiles: []string{"types.go"},
			Evidence: task.StepEvidence{
				CompletedAt:       now,
				CommittedTreeHash: "valid-tree-hash-12345",
				FileHashes:        map[string]string{"types.go": "hash123"},
			},
			Checkpoint: &task.StepCheckpoint{
				StepID:    "step-1",
				CreatedAt: now,
			},
		},
		{
			ID:           "step-2",
			Title:        "Business Logic",
			Intent:       task.IntentImplementation,
			Status:       task.StepRunning,
			Dependencies: []string{"step-1"},
		},
	}
	pt.ActiveStepID = "step-2"
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	provider := &scriptedProvider{
		turns: [][]providers.StreamEvent{
			{
				{
					ToolCalls: []providers.ToolCall{
						{
							ID:        "call-fail-verify",
							Name:      "shell",
							Arguments: map[string]any{"command": "go test ./..."},
						},
					},
				},
				{Done: true},
			},
			{
				{Text: "Test failed, switching intent.", Done: true},
			},
		},
	}

	rt := newTestRuntimeWithTool(provider, failVerificationTool{})
	rt.workspaceRoot = wsDir

	binding := TaskBinding{
		TaskID:       pt.ID,
		StepID:       "step-2",
		Store:        store,
		WorkspaceDir: wsDir,
	}
	ctx := WithTaskBinding(context.Background(), binding)

	events, err := rt.StreamChat(ctx, []providers.Message{{Role: providers.UserRole, Content: "execute"}})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}
	for range events {
	}

	diskTask, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}

	// 1. Step 1 work must be 100% preserved
	step1 := diskTask.FindStep("step-1")
	if step1 == nil {
		t.Fatalf("step-1 missing from disk")
	}
	if step1.Status != task.StepComplete {
		t.Fatalf("step-1 status mutated: expected StepComplete, got: %s", step1.Status)
	}
	if step1.Evidence.CommittedTreeHash != "valid-tree-hash-12345" {
		t.Fatalf("step-1 committed tree hash lost: %v", step1.Evidence)
	}
	if step1.Checkpoint == nil || step1.Checkpoint.StepID != "step-1" {
		t.Fatalf("step-1 checkpoint lost: %v", step1.Checkpoint)
	}

	// 2. Step 2 was repaired to IntentDebugging
	step2 := diskTask.FindStep("step-2")
	if step2 == nil {
		t.Fatalf("step-2 missing from disk")
	}
	if step2.Intent != task.IntentDebugging {
		t.Fatalf("expected step-2 intent IntentDebugging, got: %s", step2.Intent)
	}
}
