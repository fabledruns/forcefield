package runtime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"forcefield/internal/providers"
	"forcefield/internal/task"
	"forcefield/internal/tools"
)

type mockShellTool struct {
	exitCode int
	out      string
}

func (m mockShellTool) Name() string        { return "shell" }
func (m mockShellTool) Description() string { return "mock shell tool" }
func (m mockShellTool) InputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"command": map[string]any{"type": "string"},
		},
	}
}
func (m mockShellTool) Execute(_ context.Context, args map[string]any) (tools.Result, error) {
	isErr := m.exitCode != 0
	return tools.Result{
		Tool:           "shell",
		IsError:        isErr,
		CommandFailure: isErr,
		ExitCode:       m.exitCode,
		Stdout:         m.out,
		Content:        m.out,
	}, nil
}

type mockWriteFileTool struct {
	workspaceDir string
}

func (m mockWriteFileTool) Name() string        { return "write_file" }
func (m mockWriteFileTool) Description() string { return "mock write_file tool" }
func (m mockWriteFileTool) InputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path":    map[string]any{"type": "string"},
			"content": map[string]any{"type": "string"},
		},
	}
}
func (m mockWriteFileTool) Execute(_ context.Context, args map[string]any) (tools.Result, error) {
	rel, _ := args["path"].(string)
	content, _ := args["content"].(string)
	abs := filepath.Join(m.workspaceDir, rel)
	if err := os.MkdirAll(filepath.Dir(abs), 0755); err != nil {
		return tools.Result{IsError: true, Content: err.Error()}, nil
	}
	if err := os.WriteFile(abs, []byte(content), 0644); err != nil {
		return tools.Result{IsError: true, Content: err.Error()}, nil
	}
	return tools.Result{Content: "written"}, nil
}

type mockIntentMutatingTool struct {
	store  *task.Store
	taskID string
	stepID string
}

func (m mockIntentMutatingTool) Name() string        { return "mutate_intent" }
func (m mockIntentMutatingTool) Description() string { return "mutates step intent on disk" }
func (m mockIntentMutatingTool) InputSchema() map[string]any {
	return map[string]any{"type": "object"}
}
func (m mockIntentMutatingTool) Execute(_ context.Context, _ map[string]any) (tools.Result, error) {
	t, err := m.store.Load(m.taskID)
	if err != nil {
		return tools.Result{IsError: true, Content: err.Error()}, nil
	}
	step := t.FindStep(m.stepID)
	if step != nil {
		step.Intent = task.IntentVerification // change intent from Implementation to Verification
	}
	if err := m.store.Save(t); err != nil {
		return tools.Result{IsError: true, Content: err.Error()}, nil
	}
	return tools.Result{Content: "mutated"}, nil
}

func collectEvents(events <-chan Event) (all []Event, done *Event, errEvent *Event) {
	for e := range events {
		e := e
		all = append(all, e)
		switch e.Type {
		case EventDone:
			done = &e
		case EventError:
			errEvent = &e
		}
	}
	return all, done, errEvent
}

func TestRuntime_TaskBinding_ContextPropagation(t *testing.T) {
	store := task.NewStore(t.TempDir())
	binding := TaskBinding{
		TaskID: "task-123",
		StepID: "step-456",
		Store:  store,
	}

	ctx := WithTaskBinding(context.Background(), binding)
	recovered, ok := TaskBindingFrom(ctx)
	if !ok {
		t.Fatal("expected TaskBinding to be found in ctx")
	}
	if recovered.TaskID != "task-123" || recovered.StepID != "step-456" {
		t.Fatalf("unexpected TaskBinding: %+v", recovered)
	}
	if recovered.ResolveStore() != store {
		t.Fatalf("unexpected store returned by ResolveStore")
	}

	// Unbound context
	_, ok = TaskBindingFrom(context.Background())
	if ok {
		t.Fatal("expected TaskBinding to be false for empty ctx")
	}

	// Binding with nil store falls back to DefaultStore
	nilStoreBinding := TaskBinding{TaskID: "task-1"}
	if nilStoreBinding.ResolveStore() == nil {
		t.Fatal("expected non-nil default store from ResolveStore")
	}
}

func TestRuntime_TurnPinnedStepIdentity_IgnoresMidTurnStepSwitch(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	wsDir := filepath.Join(t.TempDir(), "workspace")
	store := task.NewStore(tasksDir)

	pt := task.NewTask("test", "test objective")
	pt.Steps = []task.PlanStep{
		{
			ID:          "step-1",
			Title:       "implementing feature",
			Intent:      task.IntentImplementation,
			Status:      task.StepRunning,
			TargetFiles: []string{"foo.go"},
		},
		{
			ID:     "step-2",
			Title:  "verifying feature",
			Intent: task.IntentVerification,
			Status: task.StepReady,
		},
	}
	if err := store.Save(pt); err != nil {
		t.Fatalf("save task: %v", err)
	}

	// Turn 1: Model issues write_file
	// Turn 2: Model finishes with 0 tool calls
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
								"content": "package foo\n",
							},
						},
					},
				},
				{Done: true},
			},
			{
				{Text: "I completed the implementation.", Done: true},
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

	events, err := rt.StreamChat(ctx, []providers.Message{{Role: providers.UserRole, Content: "implement foo"}})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}

	_, done, errEvent := collectEvents(events)
	if errEvent != nil {
		t.Fatalf("unexpected error event: %v", errEvent.Err)
	}
	if done == nil {
		t.Fatal("expected EventDone")
	}

	// Inspect persisted steps
	loaded, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}
	s1 := loaded.FindStep("step-1")
	if s1 == nil || s1.Progress == nil {
		t.Fatal("step-1 progress missing")
	}
	if s1.Progress.LastVerdict != task.VerdictProgress {
		t.Errorf("step-1 verdict = %v, want %v", s1.Progress.LastVerdict, task.VerdictProgress)
	}
	if s1.Progress.StallStreak != 0 {
		t.Errorf("step-1 stall streak = %d, want 0", s1.Progress.StallStreak)
	}

	// Step-2 was NOT pinned and must have received NO assessment
	s2 := loaded.FindStep("step-2")
	if s2.Progress != nil {
		t.Errorf("step-2 progress should be nil, got: %+v", s2.Progress)
	}
}

func TestRuntime_ModelAuthoredVerification_CannotAuthorize(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	store := task.NewStore(tasksDir)

	pt := task.NewTask("test", "test objective")
	pt.Steps = []task.PlanStep{
		{
			ID:     "step-1",
			Title:  "verify",
			Intent: task.IntentVerification,
			Status: task.StepRunning,
			Evidence: task.StepEvidence{
				VerificationCmd: []string{"go", "test", "./..."},
			},
		},
	}
	if err := store.Save(pt); err != nil {
		t.Fatalf("save task: %v", err)
	}

	// Model outputs conversational text with 0 tool calls claiming verification passed
	provider := &scriptedProvider{
		turns: [][]providers.StreamEvent{
			{
				{Text: "Everything is verified and passed!", Done: true},
			},
		},
	}

	rt := newTestRuntimeWithLimits(provider, Limits{})
	binding := TaskBinding{
		TaskID: pt.ID,
		StepID: "step-1",
		Store:  store,
	}
	ctx := WithTaskBinding(context.Background(), binding)

	events, err := rt.StreamChat(ctx, []providers.Message{{Role: providers.UserRole, Content: "verify"}})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}

	_, done, _ := collectEvents(events)
	if done == nil {
		t.Fatal("expected EventDone")
	}

	// Because step-1 was never completed with authorized verification,
	// bounded run must report StatusPartial (which maps to ExitUnverified=5)
	if done.Status != task.StatusPartial {
		t.Errorf("done.Status = %q, want %q (StatusPartial/ExitUnverified)", done.Status, task.StatusPartial)
	}

	loaded, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}
	s1 := loaded.FindStep("step-1")
	if s1.Status == task.StepComplete {
		t.Fatal("step-1 must not become StepComplete without authorized verification execution")
	}
}

func TestRuntime_AuthorizedVerification_StepComplete_EmitsVerified(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	wsDir := filepath.Join(t.TempDir(), "workspace")
	if err := os.MkdirAll(wsDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "main.go"), []byte("package main\n"), 0644); err != nil {
		t.Fatal(err)
	}
	store := task.NewStore(tasksDir)

	pt := task.NewTask("test", "test objective")
	pt.Steps = []task.PlanStep{
		{
			ID:          "step-1",
			Title:       "run verification",
			Intent:      task.IntentVerification,
			Status:      task.StepRunning,
			TargetFiles: []string{"main.go"},
			Evidence: task.StepEvidence{
				VerificationCmd: []string{"go", "test", "./..."},
			},
		},
	}
	if err := store.Save(pt); err != nil {
		t.Fatalf("save task: %v", err)
	}

	// Turn 1: Model runs shell "go test ./..."
	// Turn 2: Model finishes with 0 tool calls
	provider := &scriptedProvider{
		turns: [][]providers.StreamEvent{
			{
				{
					ToolCalls: []providers.ToolCall{
						{
							ID:   "call-1",
							Name: "shell",
							Arguments: map[string]any{
								"command": "go test ./...",
							},
						},
					},
				},
				{Done: true},
			},
			{
				{Text: "All tests pass successfully.", Done: true},
			},
		},
	}

	shellTool := mockShellTool{exitCode: 0, out: "ok\tpkg\t0.01s\nPASS"}
	rt := newTestRuntimeWithLimits(provider, Limits{}, shellTool)
	rt.workspaceRoot = wsDir

	binding := TaskBinding{
		TaskID:       pt.ID,
		StepID:       "step-1",
		Store:        store,
		WorkspaceDir: wsDir,
	}
	ctx := WithTaskBinding(context.Background(), binding)

	events, err := rt.StreamChat(ctx, []providers.Message{{Role: providers.UserRole, Content: "run tests"}})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}

	_, done, errEvent := collectEvents(events)
	if errEvent != nil {
		t.Fatalf("unexpected error event: %v", errEvent.Err)
	}
	if done == nil {
		t.Fatal("expected EventDone")
	}

	// Step is complete on disk -> runtime emits StatusVerified (maps to ExitOK=0)
	if done.Status != task.StatusVerified {
		t.Errorf("done.Status = %q, want %q (StatusVerified)", done.Status, task.StatusVerified)
	}

	loaded, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}
	s1 := loaded.FindStep("step-1")
	if s1.Status != task.StepComplete {
		t.Errorf("step-1 status = %v, want %v", s1.Status, task.StepComplete)
	}
}

func TestRuntime_ZeroToolCalls_TaskBound_IncompleteStep_EmitsPartial(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	store := task.NewStore(tasksDir)

	pt := task.NewTask("test", "test objective")
	pt.Steps = []task.PlanStep{
		{
			ID:     "step-1",
			Title:  "incomplete step",
			Intent: task.IntentImplementation,
			Status: task.StepRunning,
		},
	}
	if err := store.Save(pt); err != nil {
		t.Fatalf("save task: %v", err)
	}

	provider := &scriptedProvider{
		turns: [][]providers.StreamEvent{
			{
				{Text: "I'm not doing any tools.", Done: true},
			},
		},
	}

	rt := newTestRuntimeWithLimits(provider, Limits{})
	binding := TaskBinding{
		TaskID: pt.ID,
		StepID: "step-1",
		Store:  store,
	}
	ctx := WithTaskBinding(context.Background(), binding)

	events, err := rt.StreamChat(ctx, []providers.Message{{Role: providers.UserRole, Content: "hi"}})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}

	_, done, _ := collectEvents(events)
	if done == nil {
		t.Fatal("expected EventDone")
	}
	if done.Status != task.StatusPartial {
		t.Errorf("done.Status = %q, want %q (StatusPartial)", done.Status, task.StatusPartial)
	}
}

func TestRuntime_ZeroToolCalls_StandaloneChat_EmitsVerified(t *testing.T) {
	provider := &scriptedProvider{
		turns: [][]providers.StreamEvent{
			{
				{Text: "Hello! How can I help you today?", Done: true},
			},
		},
	}

	rt := newTestRuntimeWithLimits(provider, Limits{})

	// Standalone chat without TaskBinding
	events, err := rt.StreamChat(context.Background(), []providers.Message{{Role: providers.UserRole, Content: "hello"}})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}

	_, done, _ := collectEvents(events)
	if done == nil {
		t.Fatal("expected EventDone")
	}
	// Standalone chat with no tool calls must preserve StatusVerified (ExitOK=0)
	if done.Status != task.StatusVerified {
		t.Errorf("done.Status = %q, want %q (StatusVerified)", done.Status, task.StatusVerified)
	}
}

func TestRuntime_ChangedPinnedIntent_FailsClosed(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	store := task.NewStore(tasksDir)

	pt := task.NewTask("test", "test objective")
	pt.Steps = []task.PlanStep{
		{
			ID:     "step-1",
			Title:  "implementing",
			Intent: task.IntentImplementation,
			Status: task.StepRunning,
		},
	}
	if err := store.Save(pt); err != nil {
		t.Fatalf("save task: %v", err)
	}

	// Model calls a tool that mutates step-1 intent to Verification on disk
	provider := &scriptedProvider{
		turns: [][]providers.StreamEvent{
			{
				{
					ToolCalls: []providers.ToolCall{
						{
							ID:   "call-1",
							Name: "mutate_intent",
						},
					},
				},
				{Done: true},
			},
			{
				{Text: "done", Done: true},
			},
		},
	}

	mutator := mockIntentMutatingTool{store: store, taskID: pt.ID, stepID: "step-1"}
	rt := newTestRuntimeWithLimits(provider, Limits{}, mutator)

	binding := TaskBinding{
		TaskID: pt.ID,
		StepID: "step-1",
		Store:  store,
	}
	ctx := WithTaskBinding(context.Background(), binding)

	events, err := rt.StreamChat(ctx, []providers.Message{{Role: providers.UserRole, Content: "mutate"}})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}

	_, done, errEvent := collectEvents(events)
	if done != nil {
		t.Fatalf("expected run to fail closed, but got EventDone: %+v", done)
	}
	if errEvent == nil {
		t.Fatal("expected EventError when pinned intent mismatched")
	}
	if !errors.Is(errEvent.Err, task.ErrIntentMismatch) {
		t.Errorf("error = %v, want ErrIntentMismatch", errEvent.Err)
	}
}
