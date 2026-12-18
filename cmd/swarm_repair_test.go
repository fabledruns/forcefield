package cmd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"forcefield/internal/swarm"
	"forcefield/internal/task"
)

func TestSwarmCLI_Repair_DryRunAndLive(t *testing.T) {
	swarmStore, cleanup := setupTestSwarmStore(t)
	defer cleanup()

	projectID := "test-cli-repair"
	pt := task.NewTaskWithID(projectID, "CLI Repair Test", "Objective")
	pt.Steps = []task.PlanStep{
		{
			ID:             "s1",
			Title:          "Step 1",
			Status:         task.StepRunning,
			AssignedWorker: "dead-worker",
			RetryCount:     1,
			MaxRetries:     3,
		},
	}
	state := swarm.NewSwarmState(projectID, 2)
	if err := swarmStore.CreateProject(context.Background(), pt, state); err != nil {
		t.Fatalf("create project: %v", err)
	}

	// 1. Dry run via CLI
	var buf bytes.Buffer
	rootCmd.SetOut(&buf)
	rootCmd.SetErr(&buf)
	rootCmd.SetArgs([]string{"swarm", "repair", projectID, "--dry-run"})

	if err := rootCmd.Execute(); err != nil {
		t.Fatalf("dry-run repair command failed: %v", err)
	}

	output := buf.String()
	if !strings.Contains(output, "Mode: dry-run") {
		t.Errorf("expected dry-run mode in output, got: %s", output)
	}
	if !strings.Contains(output, "STRANDED_RUNNING_STEP") {
		t.Errorf("expected STRANDED_RUNNING_STEP in output, got: %s", output)
	}

	// Step must STILL be StepRunning after dry run
	loadedTask, err := swarmStore.TaskStore().Load(projectID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}
	if loadedTask.FindStep("s1").Status != task.StepRunning {
		t.Errorf("step modified during dry run: status=%s", loadedTask.FindStep("s1").Status)
	}

	// 2. Live repair via CLI
	buf.Reset()
	rootCmd.SetArgs([]string{"swarm", "repair", projectID})

	if err := rootCmd.Execute(); err != nil {
		t.Fatalf("live repair command failed: %v", err)
	}

	output = buf.String()
	if !strings.Contains(output, "Mode: live") {
		t.Errorf("expected live mode in output, got: %s", output)
	}
	if !strings.Contains(output, "Remediation successful") {
		t.Errorf("expected success in output, got: %s", output)
	}

	// Step must now be StepReady
	reloadedTask, err := swarmStore.TaskStore().Load(projectID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}
	if reloadedTask.FindStep("s1").Status != task.StepReady {
		t.Errorf("expected s1 status StepReady after repair, got %s", reloadedTask.FindStep("s1").Status)
	}
}

func TestSwarmCLI_Repair_ActiveOrchestrator(t *testing.T) {
	swarmStore, cleanup := setupTestSwarmStore(t)
	defer cleanup()

	projectID := "test-cli-repair-active"
	pt := task.NewTaskWithID(projectID, "Active Orch Test", "Objective")
	pt.Steps = []task.PlanStep{
		{ID: "s1", Title: "Step 1", Status: task.StepReady},
	}
	state := swarm.NewSwarmState(projectID, 2)
	if err := swarmStore.CreateProject(context.Background(), pt, state); err != nil {
		t.Fatalf("create project: %v", err)
	}

	// Hold execution lease
	lease, err := swarmStore.TaskStore().TryAcquireExecutionLease(projectID, "orch-runner")
	if err != nil {
		t.Fatalf("acquire execution lease: %v", err)
	}
	defer lease.Release()

	var buf bytes.Buffer
	rootCmd.SetOut(&buf)
	rootCmd.SetErr(&buf)
	rootCmd.SetArgs([]string{"swarm", "repair", projectID})

	err = rootCmd.Execute()
	if err == nil {
		t.Fatal("expected repair to fail when orchestrator is active")
	}
	if !strings.Contains(err.Error(), "orchestrator is currently active") {
		t.Errorf("unexpected error message: %v", err)
	}
}

func TestSwarmCLI_Repair_StaleTmpFiles(t *testing.T) {
	swarmStore, cleanup := setupTestSwarmStore(t)
	defer cleanup()

	projectID := "test-cli-repair-tmp"
	pt := task.NewTaskWithID(projectID, "Tmp Test", "Objective")
	pt.Steps = []task.PlanStep{
		{ID: "s1", Title: "Step 1", Status: task.StepReady},
	}
	state := swarm.NewSwarmState(projectID, 2)
	if err := swarmStore.CreateProject(context.Background(), pt, state); err != nil {
		t.Fatalf("create project: %v", err)
	}

	// Drop stale tmp file (mtime in the past to satisfy age threshold)
	staleTmp := filepath.Join(swarmStore.TaskStore().Dir(), projectID+".swarm.tmp-999")
	_ = os.WriteFile(staleTmp, []byte("stale"), 0o600)
	past := time.Now().Add(-1 * time.Minute)
	_ = os.Chtimes(staleTmp, past, past)

	// Drop fresh tmp file (mtime = now, should be preserved by age threshold)
	freshTmp := filepath.Join(swarmStore.TaskStore().Dir(), projectID+".swarm.tmp-fresh")
	_ = os.WriteFile(freshTmp, []byte("fresh"), 0o600)

	var buf bytes.Buffer
	rootCmd.SetOut(&buf)
	rootCmd.SetErr(&buf)
	rootCmd.SetArgs([]string{"swarm", "repair", projectID})

	if err := rootCmd.Execute(); err != nil {
		t.Fatalf("repair command failed: %v", err)
	}

	if _, err := os.Stat(staleTmp); !os.IsNotExist(err) {
		t.Error("stale tmp file was not removed")
	}
	if _, err := os.Stat(freshTmp); os.IsNotExist(err) {
		t.Error("fresh tmp file was unexpectedly removed")
	}
}
