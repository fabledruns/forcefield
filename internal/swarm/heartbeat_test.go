package swarm

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"forcefield/internal/task"
)

func TestHeartbeat_ClockJumpSafety_LeaseHeld(t *testing.T) {
	dir := t.TempDir()
	taskStore := task.NewStore(dir)
	swarmStore := NewStore(taskStore)
	ctx := context.Background()

	projectID := "proj-clock-jump"
	pt := task.NewTaskWithID(projectID, "Clock Jump Project", "Test Clock Jump")
	pt.Steps = []task.PlanStep{
		{ID: "step-1", Title: "Step 1", Status: task.StepReady},
	}
	state := NewSwarmState(projectID, 3)
	if err := swarmStore.CreateProject(ctx, pt, state); err != nil {
		t.Fatalf("create project: %v", err)
	}

	// Worker claims step-1, acquiring live Tier 3 WorkerLease
	lease, pt, state, err := swarmStore.ClaimStep(ctx, projectID, "step-1", "worker-1", "coding")
	if err != nil {
		t.Fatalf("claim step: %v", err)
	}
	defer lease.Release()

	// Initial heartbeat
	if err := swarmStore.Heartbeat(ctx, projectID, "worker-1"); err != nil {
		t.Fatalf("heartbeat: %v", err)
	}

	// 1. Simulate forward wall-clock step: worker's LastHeartbeat recorded as 2 hours in the past
	reloadedState, err := swarmStore.LoadSwarm(projectID)
	if err != nil {
		t.Fatalf("load swarm: %v", err)
	}
	wRec := reloadedState.Workers["worker-1"]
	wRec.LastHeartbeat = time.Now().Add(-2 * time.Hour)
	reloadedState.Workers["worker-1"] = wRec
	if err := swarmStore.SaveSwarm(reloadedState); err != nil {
		t.Fatalf("save swarm: %v", err)
	}

	// Reconcile with 30s timeout while worker lease is actively held
	reclaimed, err := swarmStore.ReconcileAbandoned(ctx, projectID, 30*time.Second)
	if err != nil {
		t.Fatalf("reconcile abandoned: %v", err)
	}

	// Under lease-validity primacy, the active worker holding the kernel lease must NOT be reclaimed!
	if len(reclaimed) != 0 {
		t.Fatalf("worker was falsely reclaimed on forward clock jump: %v", reclaimed)
	}

	checkState, err := swarmStore.LoadSwarm(projectID)
	if err != nil {
		t.Fatalf("load swarm: %v", err)
	}
	if len(checkState.Assignments) == 0 || checkState.Assignments[0].Status != AssignmentActive {
		t.Fatalf("assignment status changed on forward clock jump: %+v", checkState.Assignments)
	}

	// 2. Simulate backward wall-clock step: worker's LastHeartbeat in the future
	wRec.LastHeartbeat = time.Now().Add(2 * time.Hour)
	checkState.Workers["worker-1"] = wRec
	if err := swarmStore.SaveSwarm(checkState); err != nil {
		t.Fatalf("save swarm: %v", err)
	}

	reclaimed, err = swarmStore.ReconcileAbandoned(ctx, projectID, 30*time.Second)
	if err != nil {
		t.Fatalf("reconcile abandoned: %v", err)
	}
	if len(reclaimed) != 0 {
		t.Fatalf("worker was falsely reclaimed on backward clock jump: %v", reclaimed)
	}
}

func TestHeartbeat_WorkerDeath_ReclaimedImmediately(t *testing.T) {
	dir := t.TempDir()
	taskStore := task.NewStore(dir)
	swarmStore := NewStore(taskStore)
	ctx := context.Background()

	projectID := "proj-worker-death"
	pt := task.NewTaskWithID(projectID, "Worker Death Project", "Test Death Recovery")
	pt.Steps = []task.PlanStep{
		{ID: "step-1", Title: "Step 1", Status: task.StepReady, MaxRetries: 3},
	}
	state := NewSwarmState(projectID, 3)
	if err := swarmStore.CreateProject(ctx, pt, state); err != nil {
		t.Fatalf("create project: %v", err)
	}

	// Worker claims step-1
	lease, _, _, err := swarmStore.ClaimStep(ctx, projectID, "step-1", "worker-dead", "coding")
	if err != nil {
		t.Fatalf("claim step: %v", err)
	}

	// Simulate sudden process termination: lease is released/unlocked by OS kernel
	if err := lease.Release(); err != nil {
		t.Fatalf("release lease: %v", err)
	}

	// Reconcile immediately detects dead worker because the OS execution lease is NOT locked
	reclaimed, err := swarmStore.ReconcileAbandoned(ctx, projectID, 30*time.Second)
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	if len(reclaimed) != 1 || reclaimed[0] != "step-1" {
		t.Fatalf("expected step-1 to be reclaimed, got: %v", reclaimed)
	}

	// Verify step status was safely reset to StepReady
	reloadedTask, err := taskStore.Load(projectID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}
	step := reloadedTask.FindStep("step-1")
	if step.Status != task.StepReady {
		t.Errorf("expected StepReady, got %s", step.Status)
	}
	if step.AssignedWorker != "" {
		t.Errorf("expected empty assigned worker, got %s", step.AssignedWorker)
	}

	// Verify assignment is marked abandoned
	reloadedState, err := swarmStore.LoadSwarm(projectID)
	if err != nil {
		t.Fatalf("load swarm: %v", err)
	}
	if len(reloadedState.Assignments) == 0 || reloadedState.Assignments[0].Status != AssignmentAbandoned {
		t.Errorf("expected AssignmentAbandoned, got %+v", reloadedState.Assignments)
	}
}

func TestHeartbeat_SequenceNumberAdvancement(t *testing.T) {
	dir := t.TempDir()
	taskStore := task.NewStore(dir)
	swarmStore := NewStore(taskStore)
	ctx := context.Background()

	projectID := "proj-hb-seq"
	pt := task.NewTaskWithID(projectID, "HB Seq Project", "Test HB Seq")
	pt.Steps = []task.PlanStep{
		{ID: "step-1", Title: "Step 1", Status: task.StepReady},
	}
	state := NewSwarmState(projectID, 3)
	if err := swarmStore.CreateProject(ctx, pt, state); err != nil {
		t.Fatalf("create project: %v", err)
	}

	lease, _, _, err := swarmStore.ClaimStep(ctx, projectID, "step-1", "worker-seq", "coding")
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	defer lease.Release()

	// Heartbeat 1
	if err := swarmStore.Heartbeat(ctx, projectID, "worker-seq"); err != nil {
		t.Fatalf("heartbeat 1: %v", err)
	}

	hbPath := filepath.Join(dir, projectID+".worker-seq.hb")
	hbData1, err := os.ReadFile(hbPath)
	if err != nil {
		t.Fatalf("read hb: %v", err)
	}
	if !strings.HasSuffix(strings.TrimSpace(string(hbData1)), "|1") {
		t.Errorf("expected sequence 1, got %s", string(hbData1))
	}

	// Heartbeat 2
	if err := swarmStore.Heartbeat(ctx, projectID, "worker-seq"); err != nil {
		t.Fatalf("heartbeat 2: %v", err)
	}
	hbData2, err := os.ReadFile(hbPath)
	if err != nil {
		t.Fatalf("read hb: %v", err)
	}
	if !strings.HasSuffix(strings.TrimSpace(string(hbData2)), "|2") {
		t.Errorf("expected sequence 2, got %s", string(hbData2))
	}

	// Heartbeat 3
	if err := swarmStore.Heartbeat(ctx, projectID, "worker-seq"); err != nil {
		t.Fatalf("heartbeat 3: %v", err)
	}

	// Verify LoadSwarm reads sequence number
	loadedState, err := swarmStore.LoadSwarm(projectID)
	if err != nil {
		t.Fatalf("load swarm: %v", err)
	}
	wRec := loadedState.Workers["worker-seq"]
	if wRec.HeartbeatSeq != 3 {
		t.Errorf("expected HeartbeatSeq=3 in loaded state, got %d", wRec.HeartbeatSeq)
	}
}
