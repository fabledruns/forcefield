package swarm

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"forcefield/internal/task"
)

func setupTestSwarmStore(t *testing.T) (*Store, *task.Store, func()) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "tasks")
	taskStore := task.NewStore(dir)
	swarmStore := NewStore(taskStore)
	return swarmStore, taskStore, func() {}
}

func TestSwarm_AtomicClaimAndWorkerLease(t *testing.T) {
	swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
	defer cleanup()

	pt := task.NewTask("proj-atomic-claim", "Atomic claim test")
	pt.Steps = []task.PlanStep{
		{
			ID:            "step-1",
			Title:         "Build API",
			Intent:        task.IntentImplementation,
			Status:        task.StepReady,
			AssignedAgent: "coding",
			TargetFiles:   []string{"api.go"},
			MaxRetries:    3,
		},
	}
	state := NewSwarmState(pt.ID, 3)
	if err := swarmStore.CreateProject(context.Background(), pt, state); err != nil {
		t.Fatalf("CreateProject failed: %v", err)
	}

	// Concurrent claim attempts by two workers
	var wg sync.WaitGroup
	var lease1, lease2 *task.WorkerLease
	var err1, err2 error

	wg.Add(2)
	go func() {
		defer wg.Done()
		lease1, _, _, err1 = swarmStore.ClaimStep(context.Background(), pt.ID, "step-1", "worker-1", "coding")
	}()
	go func() {
		defer wg.Done()
		lease2, _, _, err2 = swarmStore.ClaimStep(context.Background(), pt.ID, "step-1", "worker-2", "coding")
	}()
	wg.Wait()

	// Exactly one must succeed
	successCount := 0
	if err1 == nil && lease1 != nil {
		successCount++
		defer lease1.Release()
	}
	if err2 == nil && lease2 != nil {
		successCount++
		defer lease2.Release()
	}

	if successCount != 1 {
		t.Fatalf("expected exactly 1 worker to claim step, got %d (err1=%v, err2=%v)", successCount, err1, err2)
	}

	// Verify on-disk task and swarm state
	loadedTask, err := taskStore.Load(pt.ID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}
	step := loadedTask.FindStep("step-1")
	if step == nil || step.Status != task.StepRunning {
		t.Fatalf("expected step Status=StepRunning, got %+v", step)
	}
	if step.AssignedWorker == "" {
		t.Error("expected AssignedWorker to be non-empty")
	}

	loadedSwarm, err := swarmStore.LoadSwarm(pt.ID)
	if err != nil {
		t.Fatalf("load swarm: %v", err)
	}
	if len(loadedSwarm.Assignments) != 1 {
		t.Fatalf("expected 1 assignment, got %d", len(loadedSwarm.Assignments))
	}
	if loadedSwarm.Assignments[0].Status != AssignmentActive {
		t.Errorf("assignment status = %v, want active", loadedSwarm.Assignments[0].Status)
	}
}

func TestSwarm_DuplicateClaimPrevention(t *testing.T) {
	swarmStore, _, cleanup := setupTestSwarmStore(t)
	defer cleanup()

	pt := task.NewTask("proj-dup-claim", "Duplicate claim test")
	pt.Steps = []task.PlanStep{
		{
			ID:            "step-1",
			Title:         "Build Auth",
			Intent:        task.IntentImplementation,
			Status:        task.StepReady,
			AssignedAgent: "coding",
			TargetFiles:   []string{"auth.go"},
			MaxRetries:    3,
		},
	}
	state := NewSwarmState(pt.ID, 3)
	if err := swarmStore.CreateProject(context.Background(), pt, state); err != nil {
		t.Fatalf("CreateProject failed: %v", err)
	}

	// First claim succeeds
	lease, _, _, err := swarmStore.ClaimStep(context.Background(), pt.ID, "step-1", "worker-1", "coding")
	if err != nil {
		t.Fatalf("first claim failed: %v", err)
	}
	defer lease.Release()

	// Second claim for same step must fail closed with ErrStepNotReady
	_, _, _, err2 := swarmStore.ClaimStep(context.Background(), pt.ID, "step-1", "worker-2", "coding")
	if err2 == nil {
		t.Fatal("expected second claim to fail, got nil")
	}
	if !errors.Is(err2, ErrStepNotReady) {
		t.Errorf("expected ErrStepNotReady, got: %v", err2)
	}
}

func TestSwarm_WorkerHeartbeatAndRelease(t *testing.T) {
	swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
	defer cleanup()

	pt := task.NewTask("proj-release", "Release step test")
	pt.Steps = []task.PlanStep{
		{
			ID:            "step-1",
			Title:         "Implement feature",
			Intent:        task.IntentImplementation,
			Status:        task.StepReady,
			AssignedAgent: "coding",
			TargetFiles:   []string{"feature.go"},
			MaxRetries:    3,
		},
	}
	state := NewSwarmState(pt.ID, 3)
	if err := swarmStore.CreateProject(context.Background(), pt, state); err != nil {
		t.Fatalf("CreateProject failed: %v", err)
	}

	lease, _, _, err := swarmStore.ClaimStep(context.Background(), pt.ID, "step-1", "worker-1", "coding")
	if err != nil {
		t.Fatalf("ClaimStep failed: %v", err)
	}

	// Heartbeat updates LastHeartbeat
	time.Sleep(10 * time.Millisecond)
	if err := swarmStore.Heartbeat(context.Background(), pt.ID, "worker-1"); err != nil {
		t.Fatalf("Heartbeat failed: %v", err)
	}

	sw, err := swarmStore.LoadSwarm(pt.ID)
	if err != nil {
		t.Fatalf("LoadSwarm: %v", err)
	}
	if sw.Workers["worker-1"].Status != WorkerBusy {
		t.Errorf("worker status = %v, want busy", sw.Workers["worker-1"].Status)
	}

	// Release step on completion
	updatedTask, updatedSwarm, err := swarmStore.ReleaseStep(context.Background(), lease, task.StepComplete, "")
	if err != nil {
		t.Fatalf("ReleaseStep failed: %v", err)
	}

	step := updatedTask.FindStep("step-1")
	if step == nil || step.Status != task.StepComplete {
		t.Errorf("step status = %v, want StepComplete", step.Status)
	}
	if step.AssignedWorker != "" {
		t.Errorf("step AssignedWorker = %q, want empty", step.AssignedWorker)
	}

	if updatedSwarm.Workers["worker-1"].Status != WorkerIdle {
		t.Errorf("worker status = %v, want idle", updatedSwarm.Workers["worker-1"].Status)
	}

	// Verify lease is now released on disk: can be re-acquired
	testLease, err := taskStore.TryAcquireWorkerLease(pt.ID, "step-1", "probe")
	if err != nil {
		t.Fatalf("expected worker lease to be released after ReleaseStep, got: %v", err)
	}
	_ = testLease.Release()
}

func TestSwarm_ConcurrentWorkerHeartbeats_ZeroLockContention(t *testing.T) {
	swarmStore, _, cleanup := setupTestSwarmStore(t)
	defer cleanup()

	pt := task.NewTask("proj-concurrent-hb", "Concurrent heartbeat test")
	pt.Steps = []task.PlanStep{
		{
			ID:            "step-1",
			Title:         "Step 1",
			Intent:        task.IntentImplementation,
			Status:        task.StepReady,
			AssignedAgent: "coding",
			TargetFiles:   []string{"foo.go"},
			MaxRetries:    2,
		},
	}
	state := NewSwarmState(pt.ID, 15)
	const workers = 15
	for i := 0; i < workers; i++ {
		wID := fmt.Sprintf("worker-%d", i)
		state.Workers[wID] = WorkerRecord{
			WorkerID:      wID,
			AgentType:     "coding",
			Status:        WorkerBusy,
			CurrentStepID: "step-1",
			AssignedAt:    time.Now(),
			LastHeartbeat: time.Now(),
		}
	}
	if err := swarmStore.CreateProject(context.Background(), pt, state); err != nil {
		t.Fatalf("CreateProject failed: %v", err)
	}
	var wg sync.WaitGroup
	errCh := make(chan error, workers)

	start := time.Now()
	for i := 0; i < workers; i++ {
		wg.Add(1)
		wID := fmt.Sprintf("worker-%d", i)
		go func(workerID string) {
			defer wg.Done()
			for iter := 0; iter < 5; iter++ {
				if err := swarmStore.Heartbeat(context.Background(), pt.ID, workerID); err != nil {
					errCh <- err
					return
				}
				time.Sleep(2 * time.Millisecond)
			}
		}(wID)
	}

	wg.Wait()
	close(errCh)
	duration := time.Since(start)

	for err := range errCh {
		t.Fatalf("concurrent heartbeat error: %v", err)
	}

	// Should finish quickly without serialized lock queuing overhead
	if duration > 5*time.Second {
		t.Errorf("heartbeats took excessive time (%v), indicating lock serialization", duration)
	}
}
