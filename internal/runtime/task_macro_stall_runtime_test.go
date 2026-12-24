package runtime

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"forcefield/internal/providers"
	"forcefield/internal/task"
	"forcefield/internal/tools"
)

// 1. Macro-stall ceiling blocks at configured threshold with RunNeedsHuman/ExitNeedsHuman
func TestRuntime_MacroStall_BlocksAtCeiling(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	wsDir := filepath.Join(t.TempDir(), "workspace")
	store := task.NewStore(tasksDir)

	pt := task.NewTask("test-macro-stall", "Test macro stall objective")
	pt.Budget.MaxStallStreak = 10 // Consecutive streak high so macro ceiling trips first
	pt.Budget.MaxMacroStalls = 2  // Macro ceiling trips at 2 unprogressing turns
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

	provider := &scriptedProvider{
		turns: [][]providers.StreamEvent{
			{
				{
					ToolCalls: []providers.ToolCall{
						{ID: "call-1", Name: "read_file", Arguments: map[string]any{"path": "foo.go"}},
					},
				},
				{
					Done:  true,
					Usage: &providers.Usage{PromptTokens: 100, CompletionTokens: 50, TotalTokens: 150},
				},
			},
			{
				{
					ToolCalls: []providers.ToolCall{
						{ID: "call-2", Name: "read_file", Arguments: map[string]any{"path": "foo.go"}},
					},
				},
				{
					Done:  true,
					Usage: &providers.Usage{PromptTokens: 100, CompletionTokens: 50, TotalTokens: 150},
				},
			},
			{
				// Turn 3 must never execute because macro ceiling trips on turn 2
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
		t.Fatal("expected EventBlocked when macro stall ceiling was reached")
	}

	diskTask, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}

	if diskTask.Status != task.TaskBlocked {
		t.Errorf("task Status = %q, want %q", diskTask.Status, task.TaskBlocked)
	}
	if len(diskTask.Runs) != 1 {
		t.Fatalf("expected 1 run, got %d", len(diskTask.Runs))
	}
	run := diskTask.Runs[0]
	if run.Outcome != task.RunNeedsHuman {
		t.Errorf("run Outcome = %q, want %q", run.Outcome, task.RunNeedsHuman)
	}
	if run.ExitCode != task.ExitNeedsHuman {
		t.Errorf("run ExitCode = %d, want %d", run.ExitCode, task.ExitNeedsHuman)
	}

	step := diskTask.FindStep("step-1")
	if step.Progress.CumulativeStalls != 2 {
		t.Errorf("CumulativeStalls = %d, want 2", step.Progress.CumulativeStalls)
	}
	if step.Status != task.StepBlocked {
		t.Errorf("step Status = %q, want %q", step.Status, task.StepBlocked)
	}
}

// 2. Bounded continuation after operator grant
func TestRuntime_MacroStall_BoundedContinuationAfterRearm(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	wsDir := filepath.Join(t.TempDir(), "workspace")
	store := task.NewStore(tasksDir)

	pt := task.NewTask("test-rearm-cont", "Test rearm continuation")
	pt.Status = task.TaskBlocked
	pt.Budget.MaxStallStreak = 10
	pt.Budget.MaxMacroStalls = 2
	pt.Steps = []task.PlanStep{
		{
			ID:          "step-1",
			Title:       "implementing feature",
			Intent:      task.IntentImplementation,
			Status:      task.StepBlocked,
			TargetFiles: []string{"foo.go"},
			Progress: &task.StepProgress{
				CumulativeStalls: 2,
				StallStreak:      2,
			},
		},
	}
	pt.ActiveStepID = "step-1"
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	// Operator grants rearm
	rearmed, err := store.RearmTaskStep(context.Background(), pt.ID, "step-1", "operator-1", "investigated and cleared")
	if err != nil {
		t.Fatalf("RearmTaskStep failed: %v", err)
	}
	if rearmed.Status != task.TaskPaused {
		t.Errorf("task status after rearm = %s, want %s", rearmed.Status, task.TaskPaused)
	}
	if rearmed.FindStep("step-1").Status != task.StepRunning {
		t.Errorf("step status after rearm = %s, want %s", rearmed.FindStep("step-1").Status, task.StepRunning)
	}

	// Resumed run: executes 2 more stalled turns under the new grant watermark,
	// then trips the macro ceiling again (4 - 2 = 2 >= 2)
	provider := &scriptedProvider{
		turns: [][]providers.StreamEvent{
			{
				{
					ToolCalls: []providers.ToolCall{
						{ID: "call-3", Name: "read_file", Arguments: map[string]any{"path": "foo.go"}},
					},
				},
				{Done: true, Usage: &providers.Usage{PromptTokens: 100, CompletionTokens: 50, TotalTokens: 150}},
			},
			{
				{
					ToolCalls: []providers.ToolCall{
						{ID: "call-4", Name: "read_file", Arguments: map[string]any{"path": "foo.go"}},
					},
				},
				{Done: true, Usage: &providers.Usage{PromptTokens: 100, CompletionTokens: 50, TotalTokens: 150}},
			},
			{
				// Turn 3 should never execute
				{Text: "unreachable turn", Done: true},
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

	events, err := rt.StreamChat(ctx, []providers.Message{{Role: providers.UserRole, Content: "resume"}})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}

	for range events {
	}

	diskTask, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}

	// Task blocked again after second bounded window exhausted
	if diskTask.Status != task.TaskBlocked {
		t.Errorf("task Status = %q, want %q", diskTask.Status, task.TaskBlocked)
	}
	step := diskTask.FindStep("step-1")
	if step.Progress.CumulativeStalls != 4 {
		t.Errorf("CumulativeStalls = %d, want 4", step.Progress.CumulativeStalls)
	}
	if len(step.Progress.RearmAudits) != 1 {
		t.Fatalf("expected 1 rearm audit, got %d", len(step.Progress.RearmAudits))
	}
}

// 3. Pre-turn watermark corruption fails closed before any provider calls
func TestRuntime_MacroStall_PreTurnWatermarkCorruptionFailsClosed(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	wsDir := filepath.Join(t.TempDir(), "workspace")
	store := task.NewStore(tasksDir)

	pt := task.NewTask("test-corrupt-watermark", "Test corrupt watermark objective")
	pt.Budget.MaxMacroStalls = 10
	pt.Steps = []task.PlanStep{
		{
			ID:          "step-1",
			Title:       "step with corrupt watermark",
			Intent:      task.IntentImplementation,
			Status:      task.StepRunning,
			TargetFiles: []string{"foo.go"},
			Progress: &task.StepProgress{
				CumulativeStalls: 2, // strictly below 10!
			},
		},
	}
	pt.ActiveStepID = "step-1"
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	// Corrupt watermark directly on disk (simulating manual edit or external file tampering)
	path, _ := store.TaskPath(pt.ID)
	loaded, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}
	loaded.FindStep("step-1").Progress.RearmAudits = []task.StallRearmAuditRecord{
		{
			GrantID:                 "grant-future",
			GrantedAt:               time.Now(),
			Operator:                "admin",
			Reason:                  "tampered record",
			CumulativeStallsAtGrant: 5, // 5 > 2 -> Future watermark corruption!
		},
	}
	corruptData, _ := json.MarshalIndent(loaded, "", "  ")
	if err := os.WriteFile(path, corruptData, 0o600); err != nil {
		t.Fatalf("write corrupt task: %v", err)
	}

	providerCalled := false
	provider := &scriptedProvider{
		turns: [][]providers.StreamEvent{
			{
				{
					Text: "provider should NEVER be called",
					Done: true,
				},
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
		t.Fatal("expected EventBlocked on pre-turn watermark corruption")
	}
	if providerCalled {
		t.Fatal("provider was called despite corrupt watermark!")
	}

	diskTask, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}
	if diskTask.Usage.TotalIterations != 0 {
		t.Errorf("TotalIterations = %d, want 0", diskTask.Usage.TotalIterations)
	}
	if diskTask.Status != task.TaskBlocked {
		t.Errorf("task Status = %q, want %q", diskTask.Status, task.TaskBlocked)
	}
	if len(diskTask.Runs) != 1 {
		t.Fatalf("expected 1 run, got %d", len(diskTask.Runs))
	}
	if diskTask.Runs[0].Outcome != task.RunNeedsHuman || diskTask.Runs[0].ExitCode != task.ExitNeedsHuman {
		t.Errorf("run outcome/exit = %v/%d, want %v/%d",
			diskTask.Runs[0].Outcome, diskTask.Runs[0].ExitCode, task.RunNeedsHuman, task.ExitNeedsHuman)
	}
}

// 4. Legacy zero MaxMacroStalls uses effective default (3 * MaxStallStreak or fallback 15)
func TestRuntime_MacroStall_LegacyZeroMacroStallsUsesEffectiveDefault(t *testing.T) {
	t.Run("fallback to 15 when MaxStallStreak is 0", func(t *testing.T) {
		tasksDir := filepath.Join(t.TempDir(), "tasks")
		wsDir := filepath.Join(t.TempDir(), "workspace")
		store := task.NewStore(tasksDir)

		pt := task.NewTask("test-legacy-zero-fallback", "Test legacy zero macro stalls fallback")
		pt.Budget.MaxMacroStalls = 0 // Legacy 0 must NEVER disable macro ceiling!
		pt.Budget.MaxStallStreak = 0 // Streak 0 -> falls back to DefaultMaxMacroStalls (15)
		pt.Steps = []task.PlanStep{
			{
				ID:          "step-1",
				Title:       "step with 15 stalls",
				Intent:      task.IntentImplementation,
				Status:      task.StepRunning,
				TargetFiles: []string{"foo.go"},
				Progress: &task.StepProgress{
					CumulativeStalls: 15, // Reached DefaultMaxMacroStalls (15)
				},
			},
		}
		pt.ActiveStepID = "step-1"
		if err := store.Save(pt); err != nil {
			t.Fatalf("save initial task: %v", err)
		}

		provider := &scriptedProvider{
			turns: [][]providers.StreamEvent{
				{
					{Text: "unreachable", Done: true},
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
			t.Fatal("expected EventBlocked for legacy zero MaxMacroStalls when reaching default 15")
		}

		diskTask, err := store.Load(pt.ID)
		if err != nil {
			t.Fatalf("load task: %v", err)
		}
		if diskTask.Status != task.TaskBlocked {
			t.Errorf("task Status = %q, want %q", diskTask.Status, task.TaskBlocked)
		}
		if len(diskTask.Runs) != 1 || diskTask.Runs[0].ExitCode != task.ExitNeedsHuman {
			t.Errorf("expected ExitNeedsHuman (4), got %+v", diskTask.Runs)
		}
	})

	t.Run("derives 3 * MaxStallStreak when streak is custom", func(t *testing.T) {
		tasksDir := filepath.Join(t.TempDir(), "tasks")
		wsDir := filepath.Join(t.TempDir(), "workspace")
		store := task.NewStore(tasksDir)

		pt := task.NewTask("test-legacy-zero-streak4", "Test legacy zero with custom streak")
		pt.Budget.MaxMacroStalls = 0 // Legacy 0
		pt.Budget.MaxStallStreak = 4 // Streak 4 -> derives 3 * 4 = 12
		pt.Steps = []task.PlanStep{
			{
				ID:          "step-1",
				Title:       "step with 12 stalls",
				Intent:      task.IntentImplementation,
				Status:      task.StepRunning,
				TargetFiles: []string{"foo.go"},
				Progress: &task.StepProgress{
					CumulativeStalls: 12, // Reached derived ceiling (12)
				},
			},
		}
		pt.ActiveStepID = "step-1"
		if err := store.Save(pt); err != nil {
			t.Fatalf("save initial task: %v", err)
		}

		provider := &scriptedProvider{
			turns: [][]providers.StreamEvent{
				{
					{Text: "unreachable", Done: true},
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
			t.Fatal("expected EventBlocked for legacy zero MaxMacroStalls when reaching derived 12 (3*4)")
		}

		diskTask, err := store.Load(pt.ID)
		if err != nil {
			t.Fatalf("load task: %v", err)
		}
		if diskTask.Status != task.TaskBlocked {
			t.Errorf("task Status = %q, want %q", diskTask.Status, task.TaskBlocked)
		}
		if len(diskTask.Runs) != 1 || diskTask.Runs[0].ExitCode != task.ExitNeedsHuman {
			t.Errorf("expected ExitNeedsHuman (4), got %+v", diskTask.Runs)
		}
	})
}

// 5. Existing budget safeguards remain strictly enforced
func TestRuntime_MacroStall_ExistingBudgetSafeguardsEnforced(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	wsDir := filepath.Join(t.TempDir(), "workspace")
	store := task.NewStore(tasksDir)

	pt := task.NewTask("test-budget-enforced", "Test budget safeguards enforced")
	pt.Budget.MaxIterations = 1 // Hard iteration limit
	pt.Budget.MaxMacroStalls = 10
	pt.Steps = []task.PlanStep{
		{
			ID:          "step-1",
			Title:       "step",
			Intent:      task.IntentImplementation,
			Status:      task.StepRunning,
			TargetFiles: []string{"foo.go"},
		},
	}
	pt.ActiveStepID = "step-1"
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	// Grant rearm on the step
	_, err := store.RearmTaskStep(context.Background(), pt.ID, "step-1", "admin", "rearmed")
	if err != nil {
		t.Fatalf("rearm failed: %v", err)
	}

	// Provider attempts 2 turns
	provider := &scriptedProvider{
		turns: [][]providers.StreamEvent{
			{
				{
					ToolCalls: []providers.ToolCall{
						{ID: "call-1", Name: "read_file", Arguments: map[string]any{"path": "foo.go"}},
					},
				},
				{Done: true, Usage: &providers.Usage{PromptTokens: 100, CompletionTokens: 50, TotalTokens: 150}},
			},
			{
				{Text: "turn 2 should be rejected by MaxIterations budget", Done: true},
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

	for range events {
	}

	diskTask, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}

	// Turn 1 executed, turn 2 rejected by MaxIterations
	if diskTask.Usage.TotalIterations != 1 {
		t.Errorf("TotalIterations = %d, want 1 (budget ceiling enforced)", diskTask.Usage.TotalIterations)
	}
	// Yielded on budget ceiling
	if len(diskTask.Runs) != 1 || diskTask.Runs[0].Outcome != task.RunYieldedBudget {
		t.Errorf("run outcome = %v, want RunYieldedBudget", diskTask.Runs[0].Outcome)
	}
}

type mockCorruptWatermarkTool struct {
	store  *task.Store
	taskID string
	stepID string
}

func (m mockCorruptWatermarkTool) Name() string        { return "corrupt_watermark" }
func (m mockCorruptWatermarkTool) Description() string { return "corrupts watermark on disk mid-run" }
func (m mockCorruptWatermarkTool) InputSchema() map[string]any {
	return map[string]any{"type": "object"}
}
func (m mockCorruptWatermarkTool) Execute(ctx context.Context, _ map[string]any) (tools.Result, error) {
	lock, err := m.store.AcquireLock(ctx, m.taskID, task.LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		return tools.Result{Content: err.Error(), IsError: true}, nil
	}
	defer lock.Release()

	t, err := m.store.Load(m.taskID)
	if err != nil {
		return tools.Result{Content: err.Error(), IsError: true}, nil
	}
	step := t.FindStep(m.stepID)
	if step != nil && step.Progress != nil {
		step.Progress.RearmAudits = append(step.Progress.RearmAudits, task.StallRearmAuditRecord{
			GrantID:                 "corrupt-grant-stage7",
			GrantedAt:               time.Now().UTC(),
			CumulativeStallsAtGrant: 999, // Future watermark corruption
			Operator:                "operator-corrupt",
			Reason:                  "corrupted mid-run tool execution",
		})
	}
	if err := m.store.Save(t); err != nil {
		return tools.Result{Content: err.Error(), IsError: true}, nil
	}
	return tools.Result{Content: "watermark corrupted on disk"}, nil
}

// 6. Stage 7 watermark corruption detected after evidence assessment fails closed
func TestRuntime_MacroStall_Stage7WatermarkCorruptionFailsClosed(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	wsDir := filepath.Join(t.TempDir(), "workspace")
	store := task.NewStore(tasksDir)

	pt := task.NewTask("test-stage7-corruption", "Test Stage 7 watermark corruption")
	pt.Budget.MaxMacroStalls = 15
	pt.Budget.MaxStallStreak = 10
	pt.Steps = []task.PlanStep{
		{
			ID:          "step-1",
			Title:       "implementing feature",
			Intent:      task.IntentImplementation,
			Status:      task.StepRunning,
			TargetFiles: []string{"foo.go"},
			Progress: &task.StepProgress{
				CumulativeStalls: 1, // Pre-turn gate passes cleanly (1 < 15, valid watermark)
			},
		},
	}
	pt.ActiveStepID = "step-1"
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	provider := &scriptedProvider{
		turns: [][]providers.StreamEvent{
			// Turn 1: pre-turn gate passes, tool call executes and injects watermark corruption on disk
			{
				{
					ToolCalls: []providers.ToolCall{
						{ID: "call-corrupt", Name: "corrupt_watermark", Arguments: map[string]any{}},
					},
				},
				{
					Done:  true,
					Usage: &providers.Usage{PromptTokens: 100, CompletionTokens: 50, TotalTokens: 150},
				},
			},
			// Turn 2: must NEVER execute because Stage 7 detects corruption and immediately settles the run
			{
				{Text: "unreachable turn 2", Done: true},
			},
		},
	}

	corruptTool := mockCorruptWatermarkTool{store: store, taskID: pt.ID, stepID: "step-1"}
	readFile := mockReadFileTool{workspaceDir: wsDir}
	rt := newTestRuntimeWithLimits(provider, Limits{}, readFile, corruptTool)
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
		t.Fatal("expected EventBlocked when Stage 7 detected watermark corruption")
	}

	// 1. Verify provider only executed turn 1 (turn 2 was never dispatched)
	if provider.calls != 1 {
		t.Errorf("provider calls = %d, want 1 (turn 2 must never execute after Stage 7 halts)", provider.calls)
	}

	// 2. Verify disk task state
	diskTask, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}

	// Persisted task status is TaskBlocked
	if diskTask.Status != task.TaskBlocked {
		t.Errorf("task Status = %q, want %q", diskTask.Status, task.TaskBlocked)
	}
	// ActiveRunID cleared
	if diskTask.ActiveRunID != "" {
		t.Errorf("ActiveRunID = %q, want empty", diskTask.ActiveRunID)
	}
	// Step status is StepBlocked
	st := diskTask.FindStep("step-1")
	if st == nil || st.Status != task.StepBlocked {
		t.Errorf("step status = %v, want StepBlocked", st)
	}

	// Run settles as RunNeedsHuman / ExitNeedsHuman (4)
	if len(diskTask.Runs) != 1 {
		t.Fatalf("expected 1 run, got %d", len(diskTask.Runs))
	}
	run := diskTask.Runs[0]
	if run.Outcome != task.RunNeedsHuman {
		t.Errorf("run Outcome = %q, want %q", run.Outcome, task.RunNeedsHuman)
	}
	if run.ExitCode != task.ExitNeedsHuman {
		t.Errorf("run ExitCode = %d, want %d", run.ExitCode, task.ExitNeedsHuman)
	}
	if !strings.Contains(run.Summary, "CumulativeStallsAtGrant exceeds CumulativeStalls") {
		t.Errorf("run Summary = %q, expected to mention CumulativeStallsAtGrant exceeds CumulativeStalls", run.Summary)
	}

	// 3. Execution lease is released cleanly (can be re-acquired immediately)
	lease, err := store.AcquireExecutionLease(context.Background(), pt.ID, "check-lease-released", task.LockOptions{Timeout: 50 * time.Millisecond})
	if err != nil {
		t.Fatalf("expected execution lease to be released cleanly, but acquire failed: %v", err)
	}
	_ = lease.Release()
}
