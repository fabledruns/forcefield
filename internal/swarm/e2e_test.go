package swarm

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"forcefield/internal/providers"
	"forcefield/internal/recovery"
	"forcefield/internal/runtime"
	"forcefield/internal/task"
)

func TestSwarmE2E_FullLifecycle_MultiStepDAG(t *testing.T) {
	wsDir := filepath.Join(t.TempDir(), "workspace")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
	defer cleanup()

	completedSteps := make([]string, 0)
	runtimeFactory := func(agentType string) (*runtime.Runtime, error) {
		p := &mockScriptedProvider{
			events: []providers.StreamEvent{
				{Text: "Step executed successfully"},
			},
		}
		return runtime.NewTestRuntime(p), nil
	}

	cfg := DefaultConfig()
	cfg.MaxConcurrency = 2
	orch := NewOrchestrator(swarmStore, wsDir, runtimeFactory, cfg)

	projectID := "e2e-dag-proj"
	pt := task.NewTaskWithID(projectID, "E2E DAG Project", "Full lifecycle test")
	pt.Steps = []task.PlanStep{
		{
			ID:            "step-1",
			Title:         "Research Architecture",
			Intent:        task.IntentResearch,
			Status:        task.StepReady,
			AssignedAgent: "research",
			TargetFiles:   []string{"docs/arch.md"},
		},
		{
			ID:            "step-2",
			Title:         "Implement Core",
			Intent:        task.IntentImplementation,
			Status:        task.StepPending,
			Dependencies:  []string{"step-1"},
			AssignedAgent: "coding",
			TargetFiles:   []string{"pkg/core.go"},
		},
		{
			ID:            "step-3",
			Title:         "Verify Conformance",
			Intent:        task.IntentVerification,
			Status:        task.StepPending,
			Dependencies:  []string{"step-2"},
			AssignedAgent: "coding",
			TargetFiles:   []string{"tests/e2e_test.go"},
		},
	}

	state := NewSwarmState(projectID, cfg.MaxConcurrency)
	if err := swarmStore.CreateProject(context.Background(), pt, state); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	code, err := orch.Run(ctx, projectID)
	if err != nil {
		t.Fatalf("orch.Run failed: code=%d, err=%v", code, err)
	}
	if code != recovery.ExitOK {
		t.Fatalf("expected ExitOK (0), got %d", code)
	}

	// Verify PersistentTask state on disk
	finalTask, err := taskStore.Load(projectID)
	if err != nil {
		t.Fatalf("Load final task: %v", err)
	}
	if finalTask.Status != task.TaskComplete {
		t.Errorf("expected final task status complete, got %s", finalTask.Status)
	}
	for _, step := range finalTask.Steps {
		if step.Status != task.StepComplete {
			t.Errorf("step %s status=%s, want complete", step.ID, step.Status)
		}
		completedSteps = append(completedSteps, step.ID)
	}
	if len(completedSteps) != 3 {
		t.Errorf("expected 3 completed steps, got %d", len(completedSteps))
	}

	// Verify SwarmState on disk
	finalState, err := swarmStore.LoadSwarm(projectID)
	if err != nil {
		t.Fatalf("Load final swarm state: %v", err)
	}
	if finalState.Status != SwarmComplete {
		t.Errorf("expected final swarm status complete, got %s", finalState.Status)
	}
	if len(finalState.Assignments) != 3 {
		t.Errorf("expected 3 assignment records, got %d", len(finalState.Assignments))
	}
	for _, asgn := range finalState.Assignments {
		if asgn.Status != AssignmentCompleted {
			t.Errorf("assignment %s status=%s, want completed", asgn.AssignmentID, asgn.Status)
		}
	}
}

func TestSwarmE2E_CorruptionRepairAndResume(t *testing.T) {
	wsDir := filepath.Join(t.TempDir(), "workspace")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
	defer cleanup()

	runtimeFactory := func(agentType string) (*runtime.Runtime, error) {
		p := &mockScriptedProvider{
			events: []providers.StreamEvent{
				{Text: "Step executed successfully"},
			},
		}
		return runtime.NewTestRuntime(p), nil
	}

	cfg := DefaultConfig()
	cfg.MaxConcurrency = 2
	orch := NewOrchestrator(swarmStore, wsDir, runtimeFactory, cfg)

	projectID := "e2e-repair-proj"
	pt := task.NewTaskWithID(projectID, "E2E Repair Project", "Corruption recovery test")
	pt.Steps = []task.PlanStep{
		{
			ID:            "step-1",
			Title:         "Step 1 Complete",
			Intent:        task.IntentResearch,
			Status:        task.StepComplete,
			AssignedAgent: "research",
		},
		{
			ID:             "step-2",
			Title:          "Step 2 Stranded",
			Intent:         task.IntentImplementation,
			Status:         task.StepRunning,
			AssignedAgent:  "coding",
			AssignedWorker: "crashed-worker-77",
			RetryCount:     1,
			MaxRetries:     3,
		},
		{
			ID:            "step-3",
			Title:         "Step 3 Pending",
			Intent:        task.IntentVerification,
			Status:        task.StepPending,
			Dependencies:  []string{"step-2"},
			AssignedAgent: "coding",
		},
	}

	state := NewSwarmState(projectID, cfg.MaxConcurrency)
	// Swarm state has no active assignment for step-2 (simulating write-gap crash)
	state.Status = SwarmRunning
	if err := swarmStore.CreateProject(context.Background(), pt, state); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	// Create an orphan heartbeat file
	orphanHB := filepath.Join(taskStore.Dir(), projectID+".crashed-worker-77.hb")
	_ = os.WriteFile(orphanHB, []byte(time.Now().Format(time.RFC3339Nano)), 0o600)

	// Create a leftover stale .swarm.tmp-* file (modified in the past)
	leftoverTmp := filepath.Join(taskStore.Dir(), projectID+".swarm.tmp-998877")
	_ = os.WriteFile(leftoverTmp, []byte("garbage"), 0o600)
	past := time.Now().Add(-1 * time.Minute)
	_ = os.Chtimes(leftoverTmp, past, past)

	// Execute RepairSwarm
	report, err := swarmStore.RepairSwarm(context.Background(), projectID, false)
	if err != nil {
		t.Fatalf("RepairSwarm failed: %v", err)
	}
	if !report.Repaired {
		t.Error("expected Repaired=true")
	}

	// Verify anomalies were detected and fixed
	if len(report.TmpFilesRemoved) != 1 {
		t.Errorf("expected 1 tmp file removed, got %d", len(report.TmpFilesRemoved))
	}
	if _, err := os.Stat(orphanHB); !os.IsNotExist(err) {
		t.Error("orphan heartbeat file was not removed")
	}

	// Verify step-2 is now StepReady
	repairedTask, err := taskStore.Load(projectID)
	if err != nil {
		t.Fatalf("load repaired task: %v", err)
	}
	s2 := repairedTask.FindStep("step-2")
	if s2.Status != task.StepReady {
		t.Errorf("step-2 status=%s, want StepReady", s2.Status)
	}

	// Now RESUME orchestrator - it must pick up step-2, then step-3, and complete!
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	code, err := orch.Resume(ctx, projectID)
	if err != nil {
		t.Fatalf("orch.Resume failed: code=%d, err=%v", code, err)
	}
	if code != recovery.ExitOK {
		t.Fatalf("expected ExitOK (0), got %d", code)
	}

	// Final verification
	finalTask, err := taskStore.Load(projectID)
	if err != nil {
		t.Fatalf("load final task: %v", err)
	}
	if finalTask.Status != task.TaskComplete {
		t.Errorf("expected final task complete, got %s", finalTask.Status)
	}
	finalState, err := swarmStore.LoadSwarm(projectID)
	if err != nil {
		t.Fatalf("load final swarm state: %v", err)
	}
	if finalState.Status != SwarmComplete {
		t.Errorf("expected final swarm complete, got %s", finalState.Status)
	}
}

func TestSwarmE2E_ConfigurableHeartbeatExecution(t *testing.T) {
	wsDir := filepath.Join(t.TempDir(), "workspace")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	swarmStore, _, cleanup := setupTestSwarmStore(t)
	defer cleanup()

	runtimeFactory := func(agentType string) (*runtime.Runtime, error) {
		p := &mockScriptedProvider{
			events: []providers.StreamEvent{
				{Text: "Heartbeat execution completed"},
			},
		}
		return runtime.NewTestRuntime(p), nil
	}

	// Custom valid heartbeat configuration: 1s interval, 15s timeout
	cfg := SwarmConfig{
		MaxConcurrency:    2,
		DefaultAgent:      "coding",
		MaxTurnsPerStep:   10,
		MaxRetriesPerStep: 3,
		HeartbeatInterval: 1 * time.Second,
		HeartbeatTimeout:  15 * time.Second,
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("custom cfg invalid: %v", err)
	}

	orch := NewOrchestrator(swarmStore, wsDir, runtimeFactory, cfg)

	projectID := "e2e-hb-config-proj"
	pt := task.NewTaskWithID(projectID, "E2E HB Config", "Heartbeat test")
	pt.Steps = []task.PlanStep{
		{
			ID:            "step-1",
			Title:         "Task Step",
			Intent:        task.IntentImplementation,
			Status:        task.StepReady,
			AssignedAgent: "coding",
		},
	}
	state := NewSwarmState(projectID, cfg.MaxConcurrency)
	if err := swarmStore.CreateProject(context.Background(), pt, state); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	code, err := orch.Run(ctx, projectID)
	if err != nil || code != recovery.ExitOK {
		t.Fatalf("Run failed: code=%d err=%v", code, err)
	}
}
