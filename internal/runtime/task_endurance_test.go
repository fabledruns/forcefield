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

type mockEnduranceShellJobTool struct {
	output string
}

func (m *mockEnduranceShellJobTool) Name() string        { return "shell_job" }
func (m *mockEnduranceShellJobTool) Description() string { return "mock shell_job tool for endurance" }
func (m *mockEnduranceShellJobTool) InputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"action":  map[string]any{"type": "string"},
			"command": map[string]any{"type": "string"},
			"job_id":  map[string]any{"type": "string"},
		},
	}
}

func (m *mockEnduranceShellJobTool) Execute(_ context.Context, args map[string]any) (tools.Result, error) {
	action, _ := args["action"].(string)
	switch action {
	case "start":
		return tools.Result{
			Tool:    "shell_job",
			IsError: false,
			Content: "started job-1 (running): go run examples/httpserver/main.go\npoll with shell_job action=poll job_id=job-1",
		}, nil
	case "poll":
		out := m.output
		if out == "" {
			out = "job-1 [running](no output yet)"
		}
		return tools.Result{
			Tool:    "shell_job",
			IsError: false,
			Content: out,
		}, nil
	default:
		return tools.Result{Tool: "shell_job", IsError: false, Content: "ok"}, nil
	}
}

// TestRuntime_Endurance_MultiTurnMultiRunLifecycle exercises an end-to-end multi-turn,
// multi-run lifecycle:
//  1. Task starts in Pending with an implementation step in dynamic target bootstrap mode.
//  2. Run 1 explores the workspace, writes the implementation file, dynamically adopts targets,
//     starts a background job, and polls it 4 consecutive times (exercising repeatedRunningJobPollLimit).
//  3. Run 1 hits the run turn budget (MaxTurnsPerRun: 7) and yields cleanly with RunYieldedBudget (exit 6).
//  4. Run 2 resumes the task with a fresh execution lease, polls the background job, executes
//     authorized verification (go test), achieves StepComplete, finishes conversing, advances DAG,
//     and achieves terminal TaskComplete with ExitOK (exit 0).
func TestRuntime_Endurance_MultiTurnMultiRunLifecycle(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	wsDir := filepath.Join(t.TempDir(), "workspace")
	if err := os.MkdirAll(filepath.Join(wsDir, "examples", "httpserver"), 0755); err != nil {
		t.Fatal(err)
	}

	// Create a dummy workspace file for initial exploration
	if err := os.WriteFile(filepath.Join(wsDir, "go.mod"), []byte("module testapp\ngo 1.22\n"), 0644); err != nil {
		t.Fatal(err)
	}

	store := task.NewStore(tasksDir)

	pt := task.NewTask("task-endurance-1", "Build a small Go HTTP server")
	pt.Budget.MaxTurnsPerRun = 7
	pt.Budget.MaxRuns = 5
	pt.Budget.MaxIterations = 0
	pt.Steps = []task.PlanStep{
		{
			ID:             "step-1",
			Title:          "Build a small Go HTTP server",
			Intent:         task.IntentImplementation,
			Status:         task.StepReady,
			DynamicTargets: true,
			TargetFiles:    nil, // Awaiting bootstrap adoption
			Evidence: task.StepEvidence{
				VerificationCmd: []string{"go", "test", "./..."},
			},
		},
	}
	pt.ActiveStepID = "step-1"
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	// -------------------------------------------------------------
	// Run 1: 7 Turns
	// -------------------------------------------------------------
	// Turn 1: read_file go.mod (novel exploration)
	// Turn 2: write_file examples/httpserver/main.go (target adoption!)
	// Turn 3: shell_job action=start (start background server)
	// Turn 4: shell_job action=poll (poll 1)
	// Turn 5: shell_job action=poll (poll 2)
	// Turn 6: shell_job action=poll (poll 3)
	// Turn 7: shell_job action=poll (poll 4 - hits MaxTurnsPerRun: 7!)
	run1Events := [][]providers.StreamEvent{
		// Turn 1: explore
		{
			{
				ToolCalls: []providers.ToolCall{
					{
						ID:        "t1-read",
						Name:      "read_file",
						Arguments: map[string]any{"path": "go.mod"},
					},
				},
			},
			{Done: true, Usage: &providers.Usage{PromptTokens: 20, CompletionTokens: 20, TotalTokens: 40}},
		},
		// Turn 2: write file -> dynamic target adopted!
		{
			{
				ToolCalls: []providers.ToolCall{
					{
						ID:        "t2-write",
						Name:      "write_file",
						Arguments: map[string]any{"path": "examples/httpserver/main.go", "content": "package main\nfunc main() {}"},
					},
				},
			},
			{Done: true, Usage: &providers.Usage{PromptTokens: 20, CompletionTokens: 20, TotalTokens: 40}},
		},
		// Turn 3: start background server
		{
			{
				ToolCalls: []providers.ToolCall{
					{
						ID:        "t3-job-start",
						Name:      "shell_job",
						Arguments: map[string]any{"action": "start", "command": "go run examples/httpserver/main.go"},
					},
				},
			},
			{Done: true, Usage: &providers.Usage{PromptTokens: 20, CompletionTokens: 20, TotalTokens: 40}},
		},
		// Turn 4: poll 1
		{
			{
				ToolCalls: []providers.ToolCall{
					{
						ID:        "t4-poll-1",
						Name:      "shell_job",
						Arguments: map[string]any{"action": "poll", "job_id": "job-1"},
					},
				},
			},
			{Done: true, Usage: &providers.Usage{PromptTokens: 20, CompletionTokens: 20, TotalTokens: 40}},
		},
		// Turn 5: poll 2
		{
			{
				ToolCalls: []providers.ToolCall{
					{
						ID:        "t5-poll-2",
						Name:      "shell_job",
						Arguments: map[string]any{"action": "poll", "job_id": "job-1"},
					},
				},
			},
			{Done: true, Usage: &providers.Usage{PromptTokens: 20, CompletionTokens: 20, TotalTokens: 40}},
		},
		// Turn 6: poll 3 (previously would have tripped here!)
		{
			{
				ToolCalls: []providers.ToolCall{
					{
						ID:        "t6-poll-3",
						Name:      "shell_job",
						Arguments: map[string]any{"action": "poll", "job_id": "job-1"},
					},
				},
			},
			{Done: true, Usage: &providers.Usage{PromptTokens: 20, CompletionTokens: 20, TotalTokens: 40}},
		},
		// Turn 7: poll 4 -> hits MaxTurnsPerRun limit (7)!
		{
			{
				ToolCalls: []providers.ToolCall{
					{
						ID:        "t7-poll-4",
						Name:      "shell_job",
						Arguments: map[string]any{"action": "poll", "job_id": "job-1"},
					},
				},
			},
			{Done: true, Usage: &providers.Usage{PromptTokens: 20, CompletionTokens: 20, TotalTokens: 40}},
		},
	}

	jobTool := &mockEnduranceShellJobTool{}
	readFileTool := mockReadFileTool{workspaceDir: wsDir}
	writeFileTool := mockWriteFileTool{workspaceDir: wsDir}
	shellTool := mockShellTool{exitCode: 0, out: "ok\texamples/httpserver\t0.02s\nPASS"}

	p1 := &scriptedProvider{turns: run1Events}
	rt1 := newTestRuntimeWithLimits(p1, Limits{}, readFileTool, writeFileTool, jobTool, shellTool)
	rt1.workspaceRoot = wsDir

	binding1 := TaskBinding{TaskID: pt.ID, StepID: "step-1", Store: store, WorkspaceDir: wsDir}
	ctx1 := WithTaskBinding(context.Background(), binding1)

	events1, err := rt1.StreamChat(ctx1, []providers.Message{{Role: providers.UserRole, Content: "build the server"}})
	if err != nil {
		t.Fatalf("run 1 StreamChat: %v", err)
	}

	var run1Blocked *Event
	for ev := range events1 {
		if ev.Type == EventBlocked {
			evCopy := ev
			run1Blocked = &evCopy
		}
	}

	if run1Blocked == nil {
		t.Fatal("expected run 1 to yield budget at turn 7")
	}

	// Verify state after Run 1
	t1, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("store.Load after run 1: %v", err)
	}

	if t1.Status != task.TaskPaused {
		t.Errorf("after run 1: status = %v, want TaskPaused", t1.Status)
	}
	if len(t1.Runs) != 1 {
		t.Fatalf("after run 1: expected 1 run record, got %d", len(t1.Runs))
	}
	if t1.Runs[0].Outcome != task.RunYieldedBudget {
		t.Errorf("run 1 outcome = %v, want RunYieldedBudget", t1.Runs[0].Outcome)
	}
	if t1.Runs[0].ExitCode != task.ExitYieldedBudget {
		t.Errorf("run 1 exit code = %d, want ExitYieldedBudget (%d)", t1.Runs[0].ExitCode, task.ExitYieldedBudget)
	}

	// Verify dynamic targets adopted!
	stepAfterRun1 := t1.FindStep("step-1")
	if stepAfterRun1 == nil {
		t.Fatal("step-1 not found after run 1")
	}
	if stepAfterRun1.DynamicTargets {
		t.Error("DynamicTargets should be false after target adoption")
	}
	if len(stepAfterRun1.TargetFiles) != 1 || stepAfterRun1.TargetFiles[0] != "examples/httpserver/main.go" {
		t.Errorf("adopted TargetFiles = %v, want [examples/httpserver/main.go]", stepAfterRun1.TargetFiles)
	}

	// -------------------------------------------------------------
	// Run 2: Resume, verify tests, and reach TaskComplete
	// -------------------------------------------------------------
	// Turn 8: shell_job poll with server output
	// Turn 9: shell command="go test ./..." (authorized verification passes!)
	// Turn 10: conversational finish -> DAG complete -> TaskComplete!
	jobTool.output = "job-1 [running]\noutput:\nListening on :8080"

	run2Events := [][]providers.StreamEvent{
		// Turn 8: poll job
		{
			{
				ToolCalls: []providers.ToolCall{
					{
						ID:        "t8-poll-ready",
						Name:      "shell_job",
						Arguments: map[string]any{"action": "poll", "job_id": "job-1"},
					},
				},
			},
			{Done: true, Usage: &providers.Usage{PromptTokens: 20, CompletionTokens: 20, TotalTokens: 40}},
		},
		// Turn 9: authorized verification
		{
			{
				ToolCalls: []providers.ToolCall{
					{
						ID:        "t9-verify",
						Name:      "shell",
						Arguments: map[string]any{"command": "go test ./..."},
					},
				},
			},
			{Done: true, Usage: &providers.Usage{PromptTokens: 50, CompletionTokens: 50, TotalTokens: 100}},
		},
		// Turn 10: complete
		{
			{
				Text: "The Go HTTP server is fully implemented and all tests pass cleanly.",
			},
			{Done: true, Usage: &providers.Usage{PromptTokens: 20, CompletionTokens: 20, TotalTokens: 40}},
		},
	}

	p2 := &scriptedProvider{turns: run2Events}
	rt2 := newTestRuntimeWithLimits(p2, Limits{}, readFileTool, writeFileTool, jobTool, shellTool)
	rt2.workspaceRoot = wsDir

	binding2 := TaskBinding{TaskID: pt.ID, StepID: "step-1", Store: store, WorkspaceDir: wsDir}
	ctx2 := WithTaskBinding(context.Background(), binding2)

	events2, err := rt2.StreamChat(ctx2, []providers.Message{{Role: providers.UserRole, Content: "resume and complete"}})
	if err != nil {
		t.Fatalf("run 2 StreamChat: %v", err)
	}

	var run2Done *Event
	for ev := range events2 {
		if ev.Type == EventDone {
			evCopy := ev
			run2Done = &evCopy
		}
	}

	if run2Done == nil {
		t.Fatal("expected run 2 to emit EventDone")
	}
	if run2Done.Status != task.StatusVerified {
		t.Errorf("run 2 EventDone status = %v, want StatusVerified", run2Done.Status)
	}

	// Verify terminal task state in store
	finalTask, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("store.Load after run 2: %v", err)
	}

	if finalTask.Status != task.TaskComplete {
		t.Errorf("final task status = %v, want TaskComplete", finalTask.Status)
	}
	if len(finalTask.Runs) != 2 {
		t.Fatalf("expected exactly 2 runs, got %d", len(finalTask.Runs))
	}

	run2 := finalTask.Runs[1]
	if run2.Outcome != task.RunCompleted {
		t.Errorf("run 2 outcome = %v, want RunCompleted", run2.Outcome)
	}
	if run2.ExitCode != task.ExitOK {
		t.Errorf("run 2 exit code = %d, want ExitOK (0)", run2.ExitCode)
	}

	finalStep := finalTask.FindStep("step-1")
	if finalStep == nil {
		t.Fatal("step-1 not found in final task")
	}
	if finalStep.Status != task.StepComplete {
		t.Errorf("final step status = %v, want StepComplete", finalStep.Status)
	}
	if len(finalStep.Evidence.FileHashes) != 1 || finalStep.Evidence.FileHashes["examples/httpserver/main.go"] == "" {
		t.Errorf("expected target hash for examples/httpserver/main.go, got: %v", finalStep.Evidence.FileHashes)
	}
	if finalTask.ActiveRunID != "" {
		t.Errorf("final ActiveRunID = %q, want empty", finalTask.ActiveRunID)
	}
}
