package runtime

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"forcefield/internal/providers"
	"forcefield/internal/task"
	"forcefield/internal/tools"
)

type mockReadFileTool struct {
	workspaceDir string
}

func (m mockReadFileTool) Name() string        { return "read_file" }
func (m mockReadFileTool) Description() string { return "mock read_file tool" }
func (m mockReadFileTool) InputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path": map[string]any{"type": "string"},
		},
	}
}
func (m mockReadFileTool) Execute(_ context.Context, args map[string]any) (tools.Result, error) {
	rel, _ := args["path"].(string)
	abs := filepath.Join(m.workspaceDir, rel)
	data, err := os.ReadFile(abs)
	if err != nil {
		return tools.Result{Content: "dummy content", IsError: false}, nil
	}
	return tools.Result{Content: string(data), IsError: false}, nil
}

func TestRuntime_StallYield_TriggersAtTurnBoundary(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	wsDir := filepath.Join(t.TempDir(), "workspace")
	store := task.NewStore(tasksDir)

	pt := task.NewTask("test-stall", "Test stall yield objective")
	pt.Budget.MaxStallStreak = 2 // Yield after 2 consecutive non-progress turns
	pt.Steps = []task.PlanStep{
		{
			ID:          "step-1",
			Title:       "implementing feature",
			Intent:      task.IntentImplementation,
			Status:      task.StepRunning,
			TargetFiles: []string{"foo.go"},
		},
	}
	pt.ActiveStepID = "step-1"
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	// Provider executes read_file twice without writing; both evaluate to VerdictStalled for Implementation intent
	provider := &scriptedProvider{
		turns: [][]providers.StreamEvent{
			{
				{
					ToolCalls: []providers.ToolCall{
						{
							ID:        "call-1",
							Name:      "read_file",
							Arguments: map[string]any{"path": "foo.go"},
						},
					},
				},
				{
					Done: true,
					Usage: &providers.Usage{
						PromptTokens:     100,
						CompletionTokens: 50,
						TotalTokens:      150,
					},
				},
			},
			{
				{
					ToolCalls: []providers.ToolCall{
						{
							ID:        "call-2",
							Name:      "read_file",
							Arguments: map[string]any{"path": "foo.go"},
						},
					},
				},
				{
					Done: true,
					Usage: &providers.Usage{
						PromptTokens:     100,
						CompletionTokens: 50,
						TotalTokens:      150,
					},
				},
			},
			{
				// Turn 3 should never execute because run yields after turn 2
				{Text: "unreachable turn 3", Done: true},
			},
		},
	}

	readFile := mockReadFileTool{workspaceDir: wsDir}
	rt := newTestRuntimeWithLimits(provider, Limits{}, readFile)
	rt.workspaceRoot = wsDir

	binding := TaskBinding{
		TaskID:       pt.ID,
		StepID:       "step-1",
		Store:        store,
		WorkspaceDir: wsDir,
	}
	ctx := WithTaskBinding(context.Background(), binding)

	events, err := rt.StreamChat(ctx, []providers.Message{{Role: providers.UserRole, Content: "go"}})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}

	var blockedEvent *Event
	for e := range events {
		if e.Type == EventBlocked {
			eCopy := e
			blockedEvent = &eCopy
		}
	}

	if blockedEvent == nil {
		t.Fatal("expected EventBlocked when StallStreak reached MaxStallStreak")
	}

	// Verify task on disk
	diskTask, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}

	if diskTask.ActiveRunID != "" {
		t.Errorf("ActiveRunID = %q, want empty", diskTask.ActiveRunID)
	}
	if diskTask.Status != task.TaskPaused {
		t.Errorf("task Status = %q, want %q", diskTask.Status, task.TaskPaused)
	}
	if len(diskTask.Runs) != 1 {
		t.Fatalf("len(Runs) = %d, want 1", len(diskTask.Runs))
	}
	rec := diskTask.Runs[0]
	if rec.Outcome != task.RunYieldedStalled {
		t.Errorf("run Outcome = %q, want %q", rec.Outcome, task.RunYieldedStalled)
	}
	if rec.ExitCode != task.ExitRetryable {
		t.Errorf("run ExitCode = %d, want %d (ExitRetryable)", rec.ExitCode, task.ExitRetryable)
	}
	if rec.TurnsUsed != 2 {
		t.Errorf("run TurnsUsed = %d, want 2", rec.TurnsUsed)
	}

	step := diskTask.FindStep("step-1")
	if step == nil || step.Progress == nil {
		t.Fatal("expected non-nil step progress")
	}
	if step.Progress.StallStreak != 2 {
		t.Errorf("step StallStreak = %d, want 2", step.Progress.StallStreak)
	}

	// Invariant: execution lease is cleanly released after yield
	probeLease, err := store.TryAcquireExecutionLease(pt.ID, "probe-run")
	if err != nil {
		t.Fatalf("execution lease was leaked after stall yield: %v", err)
	}
	_ = probeLease.Release()
}

func TestRuntime_StallYield_ResetByVerifiableProgress(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	wsDir := filepath.Join(t.TempDir(), "workspace")
	store := task.NewStore(tasksDir)

	pt := task.NewTask("test-progress-reset", "Test progress reset objective")
	pt.Budget.MaxStallStreak = 2
	pt.Steps = []task.PlanStep{
		{
			ID:          "step-1",
			Title:       "implementing feature",
			Intent:      task.IntentImplementation,
			Status:      task.StepRunning,
			TargetFiles: []string{"foo.go"},
		},
	}
	pt.ActiveStepID = "step-1"
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	// Turn 1: read_file (stalled, streak = 1)
	// Turn 2: write_file to target foo.go (verifiable progress, streak resets to 0)
	// Turn 3: read_file (stalled, streak = 1, NOT yielding because 1 < 2)
	provider := &scriptedProvider{
		turns: [][]providers.StreamEvent{
			{
				{
					ToolCalls: []providers.ToolCall{
						{
							ID:        "call-1",
							Name:      "read_file",
							Arguments: map[string]any{"path": "foo.go"},
						},
					},
				},
				{Done: true, Usage: &providers.Usage{PromptTokens: 100, CompletionTokens: 50, TotalTokens: 150}},
			},
			{
				{
					ToolCalls: []providers.ToolCall{
						{
							ID:   "call-2",
							Name: "write_file",
							Arguments: map[string]any{
								"path":    "foo.go",
								"content": "package foo\n",
							},
						},
					},
				},
				{Done: true, Usage: &providers.Usage{PromptTokens: 100, CompletionTokens: 50, TotalTokens: 150}},
			},
			{
				{
					ToolCalls: []providers.ToolCall{
						{
							ID:        "call-3",
							Name:      "read_file",
							Arguments: map[string]any{"path": "foo.go"},
						},
					},
				},
				{Done: true, Usage: &providers.Usage{PromptTokens: 100, CompletionTokens: 50, TotalTokens: 150}},
			},
			{
				// Turn 4: Final turn completing conversing
				{Text: "all done", Done: true, Usage: &providers.Usage{PromptTokens: 50, CompletionTokens: 20, TotalTokens: 70}},
			},
		},
	}

	readFile := mockReadFileTool{workspaceDir: wsDir}
	writeFile := mockWriteFileTool{workspaceDir: wsDir}
	rt := newTestRuntimeWithLimits(provider, Limits{}, readFile, writeFile)
	rt.workspaceRoot = wsDir

	binding := TaskBinding{
		TaskID:       pt.ID,
		StepID:       "step-1",
		Store:        store,
		WorkspaceDir: wsDir,
	}
	ctx := WithTaskBinding(context.Background(), binding)

	events, err := rt.StreamChat(ctx, []providers.Message{{Role: providers.UserRole, Content: "go"}})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}

	for range events {
	}

	diskTask, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}

	// 3 tool turns + 1 final turn executed without premature stall yield
	if diskTask.Usage.TotalIterations != 4 {
		t.Errorf("TotalIterations = %d, want 4", diskTask.Usage.TotalIterations)
	}

	step := diskTask.FindStep("step-1")
	if step == nil || step.Progress == nil {
		t.Fatal("expected non-nil step progress")
	}
	// Streak was 1 at turn 1, reset to 0 at turn 2, then became 1 at turn 3
	if step.Progress.StallStreak != 1 {
		t.Errorf("step StallStreak = %d, want 1 (reset at turn 2)", step.Progress.StallStreak)
	}
}

func TestRuntime_StallYield_InconclusiveDoesNotIncrementStreak(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	wsDir := filepath.Join(t.TempDir(), "workspace")
	store := task.NewStore(tasksDir)

	pt := task.NewTask("test-inconclusive", "Test inconclusive does not increment objective")
	pt.Budget.MaxStallStreak = 2
	pt.Steps = []task.PlanStep{
		{
			ID:          "step-1",
			Title:       "implementing feature",
			Intent:      task.IntentImplementation,
			Status:      task.StepRunning,
			TargetFiles: []string{"foo.go"},
		},
	}
	pt.ActiveStepID = "step-1"
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	// 3 turns of echo (not an observable action -> VerdictInconclusive)
	provider := &scriptedProvider{
		turns: [][]providers.StreamEvent{
			{
				{ToolCalls: []providers.ToolCall{{ID: "c1", Name: "echo", Arguments: map[string]any{"value": "1"}}}},
				{Done: true, Usage: &providers.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15}},
			},
			{
				{ToolCalls: []providers.ToolCall{{ID: "c2", Name: "echo", Arguments: map[string]any{"value": "2"}}}},
				{Done: true, Usage: &providers.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15}},
			},
			{
				{ToolCalls: []providers.ToolCall{{ID: "c3", Name: "echo", Arguments: map[string]any{"value": "3"}}}},
				{Done: true, Usage: &providers.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15}},
			},
			{
				{Text: "done conversing", Done: true, Usage: &providers.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15}},
			},
		},
	}

	rt := newTestRuntime(provider)
	rt.workspaceRoot = wsDir

	binding := TaskBinding{
		TaskID:       pt.ID,
		StepID:       "step-1",
		Store:        store,
		WorkspaceDir: wsDir,
	}
	ctx := WithTaskBinding(context.Background(), binding)

	events, err := rt.StreamChat(ctx, []providers.Message{{Role: providers.UserRole, Content: "go"}})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}
	for range events {
	}

	diskTask, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}

	step := diskTask.FindStep("step-1")
	if step == nil || step.Progress == nil {
		t.Fatal("expected non-nil step progress")
	}
	// StallStreak MUST be 0 because VerdictInconclusive does not increment streaks!
	if step.Progress.StallStreak != 0 {
		t.Errorf("step StallStreak = %d, want 0 (inconclusive must not increment)", step.Progress.StallStreak)
	}
}

func TestRuntime_RunTurnBudgetYield_TriggersAtTurnBoundary(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	wsDir := filepath.Join(t.TempDir(), "workspace")
	store := task.NewStore(tasksDir)

	pt := task.NewTask("test-run-budget", "Test run turn budget yield objective")
	pt.Budget.MaxTurnsPerRun = 2 // Bounded run of 2 turns maximum
	pt.Budget.MaxStallStreak = 10
	pt.Steps = []task.PlanStep{
		{
			ID:          "step-1",
			Title:       "implementing feature",
			Intent:      task.IntentImplementation,
			Status:      task.StepRunning,
			TargetFiles: []string{"foo.go"},
		},
	}
	pt.ActiveStepID = "step-1"
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	// Both turns make progress, but after turn 2, MaxTurnsPerRun (2) is reached
	provider := &scriptedProvider{
		turns: [][]providers.StreamEvent{
			{
				{
					ToolCalls: []providers.ToolCall{
						{
							ID:   "call-1",
							Name: "write_file",
							Arguments: map[string]any{
								"path":    "foo.go",
								"content": "package foo\nvar A = 1\n",
							},
						},
					},
				},
				{Done: true, Usage: &providers.Usage{PromptTokens: 100, CompletionTokens: 50, TotalTokens: 150}},
			},
			{
				{
					ToolCalls: []providers.ToolCall{
						{
							ID:   "call-2",
							Name: "write_file",
							Arguments: map[string]any{
								"path":    "foo.go",
								"content": "package foo\nvar A = 2\n",
							},
						},
					},
				},
				{Done: true, Usage: &providers.Usage{PromptTokens: 100, CompletionTokens: 50, TotalTokens: 150}},
			},
			{
				// Turn 3 must NOT execute
				{Text: "unreachable turn 3", Done: true},
			},
		},
	}

	writeFile := mockWriteFileTool{workspaceDir: wsDir}
	rt := newTestRuntimeWithLimits(provider, Limits{}, writeFile)
	rt.workspaceRoot = wsDir

	binding := TaskBinding{
		TaskID:       pt.ID,
		StepID:       "step-1",
		Store:        store,
		WorkspaceDir: wsDir,
	}
	ctx := WithTaskBinding(context.Background(), binding)

	events, err := rt.StreamChat(ctx, []providers.Message{{Role: providers.UserRole, Content: "go"}})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}

	var blockedEvent *Event
	for e := range events {
		if e.Type == EventBlocked {
			eCopy := e
			blockedEvent = &eCopy
		}
	}

	if blockedEvent == nil {
		t.Fatal("expected EventBlocked when TurnsUsed reached MaxTurnsPerRun")
	}

	diskTask, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}

	if diskTask.ActiveRunID != "" {
		t.Errorf("ActiveRunID = %q, want empty", diskTask.ActiveRunID)
	}
	if diskTask.Status != task.TaskPaused {
		t.Errorf("task Status = %q, want %q", diskTask.Status, task.TaskPaused)
	}
	if len(diskTask.Runs) != 1 {
		t.Fatalf("len(Runs) = %d, want 1", len(diskTask.Runs))
	}
	rec := diskTask.Runs[0]
	if rec.Outcome != task.RunYieldedBudget {
		t.Errorf("run Outcome = %q, want %q", rec.Outcome, task.RunYieldedBudget)
	}
	if rec.ExitCode != task.ExitYieldedBudget {
		t.Errorf("run ExitCode = %d, want %d (ExitYieldedBudget)", rec.ExitCode, task.ExitYieldedBudget)
	}
	if rec.TurnsUsed != 2 {
		t.Errorf("run TurnsUsed = %d, want 2", rec.TurnsUsed)
	}

	// Execution lease was released cleanly
	probeLease, err := store.TryAcquireExecutionLease(pt.ID, "probe-run")
	if err != nil {
		t.Fatalf("execution lease was leaked after budget yield: %v", err)
	}
	_ = probeLease.Release()
}
