package swarm

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"testing"
	"time"

	"forcefield/internal/task"
)

// TestHelperProcess serves as the child subprocess target for process-boundary testing.
func TestHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_PROCESS") != "1" {
		return
	}

	// Find the "--" separator
	args := os.Args
	splitIdx := -1
	for i, arg := range args {
		if arg == "--" {
			splitIdx = i
			break
		}
	}
	if splitIdx == -1 || len(args[splitIdx+1:]) < 5 {
		fmt.Fprintf(os.Stderr, "insufficient helper args: %v\n", args)
		os.Exit(2)
	}

	subArgs := args[splitIdx+1:]
	taskDir := subArgs[0]
	projectID := subArgs[1]
	stepID := subArgs[2]
	workerID := subArgs[3]
	mode := subArgs[4]

	taskStore := task.NewStore(taskDir)
	swarmStore := NewStore(taskStore)

	lease, err := taskStore.TryAcquireWorkerLease(projectID, stepID, workerID)
	if err != nil {
		fmt.Fprintf(os.Stderr, "helper failed to acquire worker lease: %v\n", err)
		os.Exit(1)
	}
	defer lease.Release()

	if err := swarmStore.Heartbeat(context.Background(), projectID, workerID); err != nil {
		fmt.Fprintf(os.Stderr, "helper failed heartbeat: %v\n", err)
		os.Exit(1)
	}

	// Signal to parent that lease is actively held
	fmt.Println("READY")

	if mode == "hold" {
		// Sleep and hold the kernel file lock until killed by parent
		time.Sleep(30 * time.Second)
	}
	os.Exit(0)
}

func TestSubprocess_WorkerProcessBoundaryAndKill(t *testing.T) {
	dir := t.TempDir()
	taskStore := task.NewStore(dir)
	swarmStore := NewStore(taskStore)
	ctx := context.Background()

	projectID := "proj-subprocess-e2e"
	pt := task.NewTaskWithID(projectID, "Subprocess Project", "Test Real Process Boundary")
	pt.Steps = []task.PlanStep{
		{ID: "step-1", Title: "Subprocess Step", Status: task.StepRunning, AssignedWorker: "child-worker-1", MaxRetries: 3},
	}
	state := NewSwarmState(projectID, 3)
	state.Assignments = append(state.Assignments, AssignmentRecord{
		AssignmentID: "asgn-child-1",
		StepID:       "step-1",
		WorkerID:     "child-worker-1",
		Status:       AssignmentActive,
		StartedAt:    time.Now(),
	})
	state.Workers["child-worker-1"] = WorkerRecord{
		WorkerID:      "child-worker-1",
		Status:        WorkerBusy,
		CurrentStepID: "step-1",
		AssignedAt:    time.Now(),
		LastHeartbeat: time.Now(),
	}

	if err := swarmStore.CreateProject(ctx, pt, state); err != nil {
		t.Fatalf("create project: %v", err)
	}

	// Spawn real OS child subprocess holding the worker lease
	cmd := exec.Command(os.Args[0], "-test.run=TestHelperProcess", "--", dir, projectID, "step-1", "child-worker-1", "hold")
	cmd.Env = append(os.Environ(), "GO_WANT_HELPER_PROCESS=1")

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	cmd.Stderr = os.Stderr

	if err := cmd.Start(); err != nil {
		t.Fatalf("start child helper process: %v", err)
	}

	// Wait for child process to acquire lease and signal READY
	scanner := bufio.NewScanner(stdout)
	ready := false
	for scanner.Scan() {
		line := scanner.Text()
		if line == "READY" {
			ready = true
			break
		}
	}
	if !ready {
		_ = cmd.Process.Kill()
		t.Fatal("child process did not signal READY")
	}

	// 1. Verify from parent that the lease is locked at the OS kernel level
	probeLease, err := taskStore.TryAcquireWorkerLease(projectID, "step-1", "parent-probe")
	if err == nil {
		_ = probeLease.Release()
		_ = cmd.Process.Kill()
		t.Fatal("expected lease acquisition to fail while child process holds it")
	}
	if !errors.Is(err, task.ErrExecutionLeaseHeld) {
		_ = cmd.Process.Kill()
		t.Fatalf("expected ErrExecutionLeaseHeld from child, got: %v", err)
	}

	// 2. Kill the child process (simulating hard crash/SIGKILL)
	if err := cmd.Process.Kill(); err != nil {
		t.Fatalf("kill child process: %v", err)
	}
	_ = cmd.Wait()

	// Brief pause to allow OS kernel to clean up file table locks
	time.Sleep(50 * time.Millisecond)

	// 3. Parent verifies that the OS kernel released the lease lock
	reclaimed, err := swarmStore.ReconcileAbandoned(ctx, projectID, 30*time.Second)
	if err != nil {
		t.Fatalf("reconcile after child kill: %v", err)
	}
	if len(reclaimed) != 1 || reclaimed[0] != "step-1" {
		t.Fatalf("expected step-1 to be reclaimed after child kill, got %v", reclaimed)
	}

	// 4. Verify step status reset to StepReady
	reloadedTask, err := taskStore.Load(projectID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}
	step := reloadedTask.FindStep("step-1")
	if step.Status != task.StepReady {
		t.Errorf("expected StepReady, got %s", step.Status)
	}

	// 5. Verify a new worker can immediately claim the reclaimed step without contention
	newLease, _, _, err := swarmStore.ClaimStep(ctx, projectID, "step-1", "new-worker-2", "coding")
	if err != nil {
		t.Fatalf("new worker claim step: %v", err)
	}
	defer newLease.Release()
	if !newLease.IsValid() {
		t.Error("new lease is not valid")
	}
}
