package runtime

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"forcefield/internal/providers"
	"forcefield/internal/task"
)

// TestRuntime_LoopDetection_SettlesBlockedWithoutGenericFallback verifies that when
// repeated tool execution is detected by loopDetector, the runtime settles the run
// as RunNeedsHuman with ExitNeedsHuman (4), sets task status to StatusBlocked and
// step status to StepBlocked, preserves the loop detection summary, and prevents
// the deferred cleanup from overwriting settlement with generic RunFailed (2).
func TestRuntime_LoopDetection_SettlesBlockedWithoutGenericFallback(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	wsDir := filepath.Join(t.TempDir(), "workspace")
	store := task.NewStore(tasksDir)

	pt := task.NewTask("test-loop-settlement", "Test loop detection settlement")
	pt.Steps = []task.PlanStep{
		{
			ID:          "step-1",
			Title:       "implement feature",
			Intent:      task.IntentImplementation,
			Status:      task.StepReady,
			TargetFiles: []string{"foo.go"},
		},
	}
	pt.ActiveStepID = "step-1"
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	// Provider returns the identical tool call consecutively with fresh call IDs per turn
	makeTurn := func(callID string) []providers.StreamEvent {
		return []providers.StreamEvent{
			{
				ToolCalls: []providers.ToolCall{
					{
						ID:        callID,
						Name:      "read_file",
						Arguments: map[string]any{"path": "foo.go"},
					},
				},
			},
			{
				Done: true,
				Usage: &providers.Usage{
					PromptTokens:     10,
					CompletionTokens: 10,
					TotalTokens:      20,
				},
			},
		}
	}

	provider := &scriptedProvider{
		turns: [][]providers.StreamEvent{
			makeTurn("call-1"), // Turn 1: count = 1
			makeTurn("call-2"), // Turn 2: count = 2
			makeTurn("call-3"), // Turn 3: count = 3 -> loop detected!
		},
	}

	rt := newTestRuntimeWithLimits(provider, Limits{}, mockReadFileTool{workspaceDir: wsDir})
	rt.workspaceRoot = wsDir

	binding := TaskBinding{
		TaskID:       pt.ID,
		StepID:       "step-1",
		Store:        store,
		WorkspaceDir: wsDir,
	}
	ctx := WithTaskBinding(context.Background(), binding)

	events, err := rt.StreamChat(ctx, []providers.Message{{Role: providers.UserRole, Content: "start"}})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}

	var blockedEvent *Event
	for ev := range events {
		if ev.Type == EventBlocked {
			evCopy := ev
			blockedEvent = &evCopy
		}
	}

	if blockedEvent == nil {
		t.Fatal("expected EventBlocked to be emitted when loop detected")
	}
	if blockedEvent.Err == nil || !strings.Contains(blockedEvent.Err.Error(), "repeated tool execution detected") {
		t.Errorf("expected EventBlocked reason to mention repeated tool execution, got: %v", blockedEvent.Err)
	}

	// Verify persisted task in store
	loaded, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("store.Load: %v", err)
	}

	if loaded.Status != task.TaskBlocked {
		t.Errorf("task Status = %v, want TaskBlocked", loaded.Status)
	}
	if loaded.ActiveRunID != "" {
		t.Errorf("ActiveRunID = %q, want empty (lease settled)", loaded.ActiveRunID)
	}
	if len(loaded.Runs) != 1 {
		t.Fatalf("expected 1 run record, got %d", len(loaded.Runs))
	}

	run := loaded.Runs[0]
	if run.Outcome != task.RunNeedsHuman {
		t.Errorf("run outcome = %v, want RunNeedsHuman", run.Outcome)
	}
	if run.ExitCode != task.ExitNeedsHuman {
		t.Errorf("run exit code = %d, want ExitNeedsHuman (%d)", run.ExitCode, task.ExitNeedsHuman)
	}
	wantSummary := "Agent stopped: repeated tool execution detected without meaningful progress."
	if run.Summary != wantSummary {
		t.Errorf("run summary = %q, want %q", run.Summary, wantSummary)
	}

	// Verify step status
	step := loaded.FindStep("step-1")
	if step == nil {
		t.Fatal("step-1 not found")
	}
	if step.Status != task.StepBlocked {
		t.Errorf("step Status = %v, want StepBlocked", step.Status)
	}
}
