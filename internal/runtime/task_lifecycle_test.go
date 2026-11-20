package runtime

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"forcefield/internal/providers"
	"forcefield/internal/task"
)

// TestRuntime_ImplementationStep_CompletesWithAuthorizedVerification verifies that
// an implementation step with declared target files and authorized verification command
// achieves StepComplete upon clean test execution (exit 0), and transitions task to
// TaskComplete with ExitOK (0) upon conversational completion.
func TestRuntime_ImplementationStep_CompletesWithAuthorizedVerification(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	wsDir := filepath.Join(t.TempDir(), "workspace")
	if err := os.MkdirAll(wsDir, 0755); err != nil {
		t.Fatal(err)
	}
	targetFile := filepath.Join(wsDir, "foo.go")
	if err := os.WriteFile(targetFile, []byte("package foo\nfunc Bar() int { return 42 }"), 0644); err != nil {
		t.Fatal(err)
	}

	store := task.NewStore(tasksDir)

	pt := task.NewTask("task-impl-complete", "Implementation completion test")
	pt.Steps = []task.PlanStep{
		{
			ID:          "step-1",
			Title:       "implement foo",
			Intent:      task.IntentImplementation,
			Status:      task.StepReady,
			TargetFiles: []string{"foo.go"},
			Evidence: task.StepEvidence{
				VerificationCmd: []string{"go", "test", "./..."},
			},
		},
	}
	pt.ActiveStepID = "step-1"
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	provider := &scriptedProvider{
		turns: [][]providers.StreamEvent{
			// Turn 1: run verification command
			{
				{
					ToolCalls: []providers.ToolCall{
						{
							ID:        "call-verify",
							Name:      "shell",
							Arguments: map[string]any{"command": "go test ./..."},
						},
					},
				},
				{
					Done: true,
					Usage: &providers.Usage{
						PromptTokens:     50,
						CompletionTokens: 50,
						TotalTokens:      100,
					},
				},
			},
			// Turn 2: conversational completion
			{
				{
					Text: "All tests pass and implementation is verified complete.",
				},
				{
					Done: true,
					Usage: &providers.Usage{
						PromptTokens:     20,
						CompletionTokens: 20,
						TotalTokens:      40,
					},
				},
			},
		},
	}

	shellTool := mockShellTool{exitCode: 0, out: "ok\tfoo\t0.01s\nPASS"}
	rt := newTestRuntimeWithLimits(provider, Limits{}, shellTool)
	rt.workspaceRoot = wsDir

	binding := TaskBinding{
		TaskID:       pt.ID,
		StepID:       "step-1",
		Store:        store,
		WorkspaceDir: wsDir,
	}
	ctx := WithTaskBinding(context.Background(), binding)

	events, err := rt.StreamChat(ctx, []providers.Message{{Role: providers.UserRole, Content: "implement and verify"}})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}

	var doneEvent *Event
	for ev := range events {
		if ev.Type == EventDone {
			evCopy := ev
			doneEvent = &evCopy
		}
	}

	if doneEvent == nil {
		t.Fatal("expected EventDone to be emitted")
	}
	if doneEvent.Status != task.StatusVerified {
		t.Errorf("EventDone status = %v, want StatusVerified", doneEvent.Status)
	}

	// Verify task in store
	loaded, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("store.Load: %v", err)
	}

	if loaded.Status != task.TaskComplete {
		t.Errorf("task Status = %v, want TaskComplete", loaded.Status)
	}
	if len(loaded.Runs) != 1 {
		t.Fatalf("expected 1 run, got %d", len(loaded.Runs))
	}

	run := loaded.Runs[0]
	if run.Outcome != task.RunCompleted {
		t.Errorf("run outcome = %v, want RunCompleted", run.Outcome)
	}
	if run.ExitCode != task.ExitOK {
		t.Errorf("run exit code = %d, want ExitOK (0)", run.ExitCode)
	}

	step := loaded.FindStep("step-1")
	if step == nil {
		t.Fatal("step-1 not found")
	}
	if step.Status != task.StepComplete {
		t.Errorf("step Status = %v, want StepComplete", step.Status)
	}
	if len(step.Evidence.FileHashes) != 1 || step.Evidence.FileHashes["foo.go"] == "" {
		t.Errorf("expected target hash for foo.go, got: %v", step.Evidence.FileHashes)
	}
}

// TestRuntime_ImplementationStep_FailedVerification_DoesNotComplete verifies that
// when an authorized verification command fails (exit code != 0), the step is NOT
// marked StepComplete, and conversational finish yields StatusPartial (exit 5).
func TestRuntime_ImplementationStep_FailedVerification_DoesNotComplete(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	wsDir := filepath.Join(t.TempDir(), "workspace")
	if err := os.MkdirAll(wsDir, 0755); err != nil {
		t.Fatal(err)
	}
	targetFile := filepath.Join(wsDir, "foo.go")
	if err := os.WriteFile(targetFile, []byte("package foo\nfunc Bar() int { return 0 }"), 0644); err != nil {
		t.Fatal(err)
	}

	store := task.NewStore(tasksDir)

	pt := task.NewTask("task-impl-fail", "Implementation failed verification test")
	pt.Steps = []task.PlanStep{
		{
			ID:          "step-1",
			Title:       "implement foo",
			Intent:      task.IntentImplementation,
			Status:      task.StepReady,
			TargetFiles: []string{"foo.go"},
			Evidence: task.StepEvidence{
				VerificationCmd: []string{"go", "test", "./..."},
			},
		},
	}
	pt.ActiveStepID = "step-1"
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	provider := &scriptedProvider{
		turns: [][]providers.StreamEvent{
			// Turn 1: run verification command which fails
			{
				{
					ToolCalls: []providers.ToolCall{
						{
							ID:        "call-verify-fail",
							Name:      "shell",
							Arguments: map[string]any{"command": "go test ./..."},
						},
					},
				},
				{
					Done: true,
					Usage: &providers.Usage{
						PromptTokens:     50,
						CompletionTokens: 50,
						TotalTokens:      100,
					},
				},
			},
			// Turn 2: conversational completion prematurely
			{
				{
					Text: "I am done even though tests failed.",
				},
				{
					Done: true,
					Usage: &providers.Usage{
						PromptTokens:     20,
						CompletionTokens: 20,
						TotalTokens:      40,
					},
				},
			},
		},
	}

	shellTool := mockShellTool{exitCode: 1, out: "--- FAIL: TestFoo\nFAIL"}
	rt := newTestRuntimeWithLimits(provider, Limits{}, shellTool)
	rt.workspaceRoot = wsDir

	binding := TaskBinding{
		TaskID:       pt.ID,
		StepID:       "step-1",
		Store:        store,
		WorkspaceDir: wsDir,
	}
	ctx := WithTaskBinding(context.Background(), binding)

	events, err := rt.StreamChat(ctx, []providers.Message{{Role: providers.UserRole, Content: "implement and verify"}})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}

	var doneEvent *Event
	for ev := range events {
		if ev.Type == EventDone {
			evCopy := ev
			doneEvent = &evCopy
		}
	}

	if doneEvent == nil {
		t.Fatal("expected EventDone to be emitted")
	}
	if doneEvent.Status != task.StatusPartial {
		t.Errorf("EventDone status = %v, want StatusPartial (unverified)", doneEvent.Status)
	}

	loaded, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("store.Load: %v", err)
	}

	step := loaded.FindStep("step-1")
	if step == nil {
		t.Fatal("step-1 not found")
	}
	if step.Status == task.StepComplete {
		t.Errorf("step Status must not be StepComplete when tests fail")
	}

	run := loaded.Runs[0]
	if run.ExitCode != task.ExitUnverified {
		t.Errorf("run exit code = %d, want ExitUnverified (%d)", run.ExitCode, task.ExitUnverified)
	}
}

// TestRuntime_ImplementationStep_MissingVerification_YieldsUnverified verifies that
// an implementation step without configured verification yields ExitUnverified (5)
// when conversational completion occurs without verification.
func TestRuntime_ImplementationStep_MissingVerification_YieldsUnverified(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	wsDir := filepath.Join(t.TempDir(), "workspace")
	if err := os.MkdirAll(wsDir, 0755); err != nil {
		t.Fatal(err)
	}
	store := task.NewStore(tasksDir)

	pt := task.NewTask("task-impl-noverify", "Implementation without verification")
	pt.Steps = []task.PlanStep{
		{
			ID:          "step-1",
			Title:       "implement foo",
			Intent:      task.IntentImplementation,
			Status:      task.StepReady,
			TargetFiles: []string{"foo.go"},
			// VerificationCmd is intentionally nil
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
					Text: "All done without verification.",
				},
				{
					Done: true,
					Usage: &providers.Usage{
						PromptTokens:     20,
						CompletionTokens: 20,
						TotalTokens:      40,
					},
				},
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

	events, err := rt.StreamChat(ctx, []providers.Message{{Role: providers.UserRole, Content: "work"}})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}

	var doneEvent *Event
	for ev := range events {
		if ev.Type == EventDone {
			evCopy := ev
			doneEvent = &evCopy
		}
	}

	if doneEvent == nil {
		t.Fatal("expected EventDone to be emitted")
	}
	if doneEvent.Status != task.StatusPartial {
		t.Errorf("EventDone status = %v, want StatusPartial", doneEvent.Status)
	}

	loaded, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("store.Load: %v", err)
	}

	run := loaded.Runs[0]
	if run.ExitCode != task.ExitUnverified {
		t.Errorf("run exit code = %d, want ExitUnverified (%d)", run.ExitCode, task.ExitUnverified)
	}
}

// TestRuntime_MultiStepDAG_AdvancesOnStepCompletion verifies that when step-1 completes,
// DAG advances step-1 to StepComplete and step-2 to StepReady, and yields cleanly
// with ExitOK (0) and task status TaskPaused awaiting the next step execution.
func TestRuntime_MultiStepDAG_AdvancesOnStepCompletion(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	wsDir := filepath.Join(t.TempDir(), "workspace")
	if err := os.MkdirAll(wsDir, 0755); err != nil {
		t.Fatal(err)
	}
	targetFile := filepath.Join(wsDir, "foo.go")
	if err := os.WriteFile(targetFile, []byte("package foo\nfunc Bar() int { return 42 }"), 0644); err != nil {
		t.Fatal(err)
	}

	store := task.NewStore(tasksDir)

	pt := task.NewTask("task-multi-dag", "Multi-step DAG completion test")
	pt.Steps = []task.PlanStep{
		{
			ID:          "step-1",
			Title:       "implement foo",
			Intent:      task.IntentImplementation,
			Status:      task.StepReady,
			TargetFiles: []string{"foo.go"},
			Evidence: task.StepEvidence{
				VerificationCmd: []string{"go", "test", "./..."},
			},
		},
		{
			ID:           "step-2",
			Title:        "integration verification",
			Intent:       task.IntentVerification,
			Status:       task.StepPending,
			Dependencies: []string{"step-1"},
			Evidence: task.StepEvidence{
				VerificationCmd: []string{"go", "test", "-tags=integration", "./..."},
			},
		},
	}
	pt.ActiveStepID = "step-1"
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	provider := &scriptedProvider{
		turns: [][]providers.StreamEvent{
			// Turn 1: run verification command for step-1
			{
				{
					ToolCalls: []providers.ToolCall{
						{
							ID:        "call-verify-step1",
							Name:      "shell",
							Arguments: map[string]any{"command": "go test ./..."},
						},
					},
				},
				{
					Done: true,
					Usage: &providers.Usage{
						PromptTokens:     50,
						CompletionTokens: 50,
						TotalTokens:      100,
					},
				},
			},
			// Turn 2: conversational completion for step-1
			{
				{
					Text: "Step 1 implementation is verified complete.",
				},
				{
					Done: true,
					Usage: &providers.Usage{
						PromptTokens:     20,
						CompletionTokens: 20,
						TotalTokens:      40,
					},
				},
			},
		},
	}

	shellTool := mockShellTool{exitCode: 0, out: "ok\tfoo\t0.01s\nPASS"}
	rt := newTestRuntimeWithLimits(provider, Limits{}, shellTool)
	rt.workspaceRoot = wsDir

	binding := TaskBinding{
		TaskID:       pt.ID,
		StepID:       "step-1",
		Store:        store,
		WorkspaceDir: wsDir,
	}
	ctx := WithTaskBinding(context.Background(), binding)

	events, err := rt.StreamChat(ctx, []providers.Message{{Role: providers.UserRole, Content: "implement step 1"}})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}

	var doneEvent *Event
	for ev := range events {
		if ev.Type == EventDone {
			evCopy := ev
			doneEvent = &evCopy
		}
	}

	if doneEvent == nil {
		t.Fatal("expected EventDone to be emitted")
	}
	if doneEvent.Status != task.StatusVerified {
		t.Errorf("EventDone status = %v, want StatusVerified", doneEvent.Status)
	}

	loaded, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("store.Load: %v", err)
	}

	// Task must be TaskPaused because step-2 is still pending/ready, not complete
	if loaded.Status != task.TaskPaused {
		t.Errorf("task Status = %v, want TaskPaused", loaded.Status)
	}

	// Step-1 must be Complete
	step1 := loaded.FindStep("step-1")
	if step1 == nil || step1.Status != task.StepComplete {
		t.Errorf("step-1 Status = %v, want StepComplete", step1.Status)
	}

	// Step-2 must now be Ready!
	step2 := loaded.FindStep("step-2")
	if step2 == nil || step2.Status != task.StepReady {
		t.Errorf("step-2 Status = %v, want StepReady", step2.Status)
	}

	// Run outcome: yielded budget to advance to next step
	run := loaded.Runs[0]
	if run.Outcome != task.RunYieldedBudget {
		t.Errorf("run outcome = %v, want RunYieldedBudget", run.Outcome)
	}
	if run.ExitCode != task.ExitOK {
		t.Errorf("run exit code = %d, want ExitOK (0)", run.ExitCode)
	}
}
