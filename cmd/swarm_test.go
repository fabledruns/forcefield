package cmd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"forcefield/internal/providers"
	"forcefield/internal/runtime"
	"forcefield/internal/swarm"
	"forcefield/internal/task"
	"forcefield/internal/tools"
)

type mockScriptedProvider struct {
	events []providers.StreamEvent
}

func (p *mockScriptedProvider) StreamChat(_ context.Context, _ []providers.Message, _ []tools.Definition) (<-chan providers.StreamEvent, error) {
	ch := make(chan providers.StreamEvent, len(p.events)+1)
	for _, ev := range p.events {
		ch <- ev
	}
	ch <- providers.StreamEvent{Done: true}
	close(ch)
	return ch, nil
}

func setupTestSwarmStore(t *testing.T) (*swarm.Store, func()) {
	t.Helper()
	temp := t.TempDir()
	dir := filepath.Join(temp, "tasks")
	wsDir := filepath.Join(temp, "workspace")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wsDir, 0755); err != nil {
		t.Fatal(err)
	}
	taskStore := task.NewStore(dir)
	swarmStore := swarm.NewStore(taskStore)

	oldTaskResolver := taskStoreResolver
	oldSwarmResolver := swarmStoreResolver
	oldRuntimeFactory := swarmRuntimeFactory
	oldWsResolver := swarmWorkspaceResolver
	oldExit := osExit

	var lastExitCode int
	osExit = func(code int) {
		lastExitCode = code
	}
	_ = lastExitCode

	taskStoreResolver = func() (*task.Store, error) {
		return taskStore, nil
	}
	swarmStoreResolver = func() (*swarm.Store, error) {
		return swarmStore, nil
	}
	swarmWorkspaceResolver = func() string {
		return wsDir
	}
	swarmRuntimeFactory = func(agentType string) (*runtime.Runtime, error) {
		p := &mockScriptedProvider{
			events: []providers.StreamEvent{
				{Text: "Swarm mock completed step"},
			},
		}
		return runtime.NewTestRuntime(p), nil
	}

	cleanup := func() {
		taskStoreResolver = oldTaskResolver
		swarmStoreResolver = oldSwarmResolver
		swarmRuntimeFactory = oldRuntimeFactory
		swarmWorkspaceResolver = oldWsResolver
		osExit = oldExit
	}
	return swarmStore, cleanup
}

func TestSwarmCLI_Create(t *testing.T) {
	store, cleanup := setupTestSwarmStore(t)
	defer cleanup()

	var buf bytes.Buffer
	swarmCreateCmd.SetOut(&buf)
	defer swarmCreateCmd.SetOut(nil)

	// Set flags
	_ = swarmCreateCmd.Flags().Set("id", "proj-alpha-1")
	_ = swarmCreateCmd.Flags().Set("title", "Build Distributed KV")
	_ = swarmCreateCmd.Flags().Set("concurrency", "4")
	_ = swarmCreateCmd.Flags().Set("agent", "coding")
	_ = swarmCreateCmd.Flags().Set("verify", "go test -v ./...")

	err := swarmCreateCmd.RunE(swarmCreateCmd, []string{"Build Distributed KV Store"})
	if err != nil {
		t.Fatalf("swarm create failed: %v", err)
	}

	out := buf.String()
	if !strings.Contains(out, "Swarm project created successfully") {
		t.Errorf("expected success message, got: %s", out)
	}
	if !strings.Contains(out, "proj-alpha-1") {
		t.Errorf("expected project ID in output, got: %s", out)
	}
	if !strings.Contains(out, "4 max concurrent workers") {
		t.Errorf("expected concurrency in output, got: %s", out)
	}

	// Verify persistence
	pt, err := store.TaskStore().Load("proj-alpha-1")
	if err != nil {
		t.Fatalf("failed to load created task: %v", err)
	}
	if pt.Title != "Build Distributed KV" {
		t.Errorf("task title = %q, want 'Build Distributed KV'", pt.Title)
	}
	if len(pt.Steps) < 3 {
		t.Errorf("expected >= 3 steps in decomposed DAG, got %d", len(pt.Steps))
	}

	state, err := store.LoadSwarm("proj-alpha-1")
	if err != nil {
		t.Fatalf("failed to load swarm state: %v", err)
	}
	if state.MaxConcurrency != 4 {
		t.Errorf("swarm concurrency = %d, want 4", state.MaxConcurrency)
	}
}

func TestSwarmCLI_Status_EmptyAndList(t *testing.T) {
	store, cleanup := setupTestSwarmStore(t)
	defer cleanup()

	var buf bytes.Buffer
	swarmStatusCmd.SetOut(&buf)
	defer swarmStatusCmd.SetOut(nil)

	// 1. Empty list
	if err := swarmStatusCmd.RunE(swarmStatusCmd, []string{}); err != nil {
		t.Fatalf("status empty: %v", err)
	}
	if !strings.Contains(buf.String(), "No swarm projects found.") {
		t.Errorf("expected empty message, got: %s", buf.String())
	}

	// 2. Create projects and list
	buf.Reset()
	pt1 := task.NewTaskWithID("proj-001", "Project 1", "Objective 1")
	pt1.Status = task.TaskPending
	_ = store.TaskStore().CreateTask(context.Background(), pt1)
	s1 := swarm.NewSwarmState("proj-001", 3)
	_ = store.SaveSwarm(s1)

	pt2 := task.NewTaskWithID("proj-002", "Project 2", "Objective 2")
	pt2.Status = task.TaskRunning
	_ = store.TaskStore().CreateTask(context.Background(), pt2)
	s2 := swarm.NewSwarmState("proj-002", 2)
	s2.Status = swarm.SwarmRunning
	_ = store.SaveSwarm(s2)

	if err := swarmStatusCmd.RunE(swarmStatusCmd, []string{}); err != nil {
		t.Fatalf("status list: %v", err)
	}
	out := buf.String()
	for _, want := range []string{"proj-001", "proj-002", "pending", "running", "Project 1", "Project 2"} {
		if !strings.Contains(out, want) {
			t.Errorf("status list missing %q:\n%s", want, out)
		}
	}
}

func TestSwarmCLI_Status_Detail(t *testing.T) {
	store, cleanup := setupTestSwarmStore(t)
	defer cleanup()

	pt := task.NewTaskWithID("proj-detail-1", "Authentication System", "Build oauth system")
	pt.Status = task.TaskRunning
	pt.Steps = []task.PlanStep{
		{
			ID:            "step-1",
			Title:         "Design models",
			Intent:        task.IntentResearch,
			Status:        task.StepComplete,
			AssignedAgent: "research",
		},
		{
			ID:             "step-2",
			Title:          "Implement endpoints",
			Intent:         task.IntentImplementation,
			Status:         task.StepRunning,
			AssignedAgent:  "coding",
			AssignedWorker: "worker-coding-step-2",
			Dependencies:   []string{"step-1"},
			TargetFiles:    []string{"auth/handler.go"},
		},
	}
	_ = store.TaskStore().CreateTask(context.Background(), pt)

	state := swarm.NewSwarmState("proj-detail-1", 3)
	state.Status = swarm.SwarmRunning
	state.Workers["worker-coding-step-2"] = swarm.WorkerRecord{
		WorkerID:      "worker-coding-step-2",
		AgentType:     "coding",
		Status:        swarm.WorkerBusy,
		CurrentStepID: "step-2",
		LastHeartbeat: time.Now(),
	}
	state.Assignments = append(state.Assignments, swarm.AssignmentRecord{
		AssignmentID: "asgn-1",
		StepID:       "step-1",
		WorkerID:     "worker-research-step-1",
		AgentType:    "research",
		Status:       swarm.AssignmentCompleted,
		StartedAt:    time.Now().Add(-5 * time.Minute),
	})
	_ = store.SaveSwarm(state)

	var buf bytes.Buffer
	swarmStatusCmd.SetOut(&buf)
	defer swarmStatusCmd.SetOut(nil)

	if err := swarmStatusCmd.RunE(swarmStatusCmd, []string{"proj-detail-1"}); err != nil {
		t.Fatalf("status detail: %v", err)
	}
	out := buf.String()
	for _, want := range []string{
		"Swarm Project:    proj-detail-1",
		"Authentication System",
		"Swarm Status:   running",
		"step-1",
		"step-2",
		"worker-coding-step-2",
		"auth/handler.go",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("status detail missing %q:\n%s", want, out)
		}
	}
}

func TestSwarmCLI_Workers(t *testing.T) {
	store, cleanup := setupTestSwarmStore(t)
	defer cleanup()

	pt := task.NewTaskWithID("proj-workers-1", "Workers Test", "Test worker list")
	_ = store.TaskStore().CreateTask(context.Background(), pt)

	state := swarm.NewSwarmState("proj-workers-1", 3)
	state.Workers["worker-1"] = swarm.WorkerRecord{
		WorkerID:      "worker-1",
		AgentType:     "coding",
		Status:        swarm.WorkerBusy,
		CurrentStepID: "step-1",
		LastHeartbeat: time.Now(),
	}
	_ = store.SaveSwarm(state)

	var buf bytes.Buffer
	swarmWorkersCmd.SetOut(&buf)
	defer swarmWorkersCmd.SetOut(nil)

	if err := swarmWorkersCmd.RunE(swarmWorkersCmd, []string{"proj-workers-1"}); err != nil {
		t.Fatalf("workers cmd: %v", err)
	}
	out := buf.String()
	for _, want := range []string{"worker-1", "coding", "busy", "step-1", "OK"} {
		if !strings.Contains(out, want) {
			t.Errorf("workers output missing %q:\n%s", want, out)
		}
	}
}

func TestSwarmCLI_PauseAndCancel(t *testing.T) {
	store, cleanup := setupTestSwarmStore(t)
	defer cleanup()

	pt := task.NewTaskWithID("proj-ctl-1", "Control Test", "Test pause and cancel")
	pt.Status = task.TaskRunning
	_ = store.TaskStore().CreateTask(context.Background(), pt)
	state := swarm.NewSwarmState("proj-ctl-1", 2)
	state.Status = swarm.SwarmRunning
	_ = store.SaveSwarm(state)

	var buf bytes.Buffer
	swarmPauseCmd.SetOut(&buf)
	defer swarmPauseCmd.SetOut(nil)

	// Pause
	if err := swarmPauseCmd.RunE(swarmPauseCmd, []string{"proj-ctl-1", "operator shift change"}); err != nil {
		t.Fatalf("pause cmd: %v", err)
	}
	if !strings.Contains(buf.String(), "Swarm project proj-ctl-1 paused") {
		t.Errorf("unexpected pause output: %s", buf.String())
	}

	st, err := store.LoadSwarm("proj-ctl-1")
	if err != nil || st.Status != swarm.SwarmPaused {
		t.Errorf("swarm state status = %v, want paused", st.Status)
	}

	// Cancel
	buf.Reset()
	swarmCancelCmd.SetOut(&buf)
	defer swarmCancelCmd.SetOut(nil)

	if err := swarmCancelCmd.RunE(swarmCancelCmd, []string{"proj-ctl-1", "deprecated project"}); err != nil {
		t.Fatalf("cancel cmd: %v", err)
	}
	if !strings.Contains(buf.String(), "Swarm project proj-ctl-1 cancelled") {
		t.Errorf("unexpected cancel output: %s", buf.String())
	}

	st, err = store.LoadSwarm("proj-ctl-1")
	if err != nil || st.Status != swarm.SwarmCancelled {
		t.Errorf("swarm state status = %v, want cancelled", st.Status)
	}
}

func TestSwarmCLI_Integration(t *testing.T) {
	store, cleanup := setupTestSwarmStore(t)
	defer cleanup()

	pt := task.NewTaskWithID("proj-integ-1", "Integration Test", "Test integration checks")
	_ = store.TaskStore().CreateTask(context.Background(), pt)

	state := swarm.NewSwarmState("proj-integ-1", 2)
	state.Integration = append(state.Integration, swarm.IntegrationCheckRecord{
		StepID:     "step-3",
		Command:    []string{"go", "test", "./..."},
		ExitCode:   0,
		Output:     "ok forcefield/internal/swarm 0.1s",
		Passed:     true,
		VerifiedAt: time.Now(),
	})
	_ = store.SaveSwarm(state)

	var buf bytes.Buffer
	swarmIntegrationCmd.SetOut(&buf)
	defer swarmIntegrationCmd.SetOut(nil)

	if err := swarmIntegrationCmd.RunE(swarmIntegrationCmd, []string{"proj-integ-1"}); err != nil {
		t.Fatalf("integration cmd: %v", err)
	}
	out := buf.String()
	for _, want := range []string{"step-3", "go test ./...", "YES", "0"} {
		if !strings.Contains(out, want) {
			t.Errorf("integration output missing %q:\n%s", want, out)
		}
	}
}

func TestSwarmCLI_RunAndResume(t *testing.T) {
	store, cleanup := setupTestSwarmStore(t)
	defer cleanup()

	// 1. Create a project
	var createBuf bytes.Buffer
	swarmCreateCmd.SetOut(&createBuf)
	_ = swarmCreateCmd.Flags().Set("id", "proj-run-1")
	_ = swarmCreateCmd.Flags().Set("title", "Run Test Project")
	_ = swarmCreateCmd.Flags().Set("verify", "go version")
	if err := swarmCreateCmd.RunE(swarmCreateCmd, []string{"Run Test Project"}); err != nil {
		t.Fatalf("create failed: %v", err)
	}

	// 2. Execute run via CLI
	if err := swarmRunCmd.RunE(swarmRunCmd, []string{"proj-run-1"}); err != nil {
		t.Fatalf("swarm run failed: %v", err)
	}

	// Verify project status
	state, err := store.LoadSwarm("proj-run-1")
	if err != nil {
		t.Fatalf("failed to load swarm state: %v", err)
	}
	if state.Status != swarm.SwarmComplete {
		t.Errorf("swarm status = %v, want complete", state.Status)
	}

	// 3. Test resume on completed project
	var exitCalled int = -1
	osExit = func(code int) {
		exitCalled = code
	}
	err = swarmResumeCmd.RunE(swarmResumeCmd, []string{"proj-run-1"})
	if err != nil {
		t.Fatalf("unexpected error on resume: %v", err)
	}
	if exitCalled != 0 {
		t.Errorf("expected exit code 0, got: %d", exitCalled)
	}
}
