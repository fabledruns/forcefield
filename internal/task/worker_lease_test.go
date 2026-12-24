package task

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestWorkerLease_AcquireAndRelease(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "tasks")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	store := NewStore(dir)

	ctx := context.Background()
	taskID := "task-lease-1"
	stepID := "step-1"
	workerID := "worker-coding-step-1"

	lease, err := store.AcquireWorkerLease(ctx, taskID, stepID, workerID, LockOptions{Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("failed to acquire worker lease: %v", err)
	}
	defer func() { _ = lease.Release() }()

	if !lease.IsValid() {
		t.Errorf("expected lease to be valid")
	}
	if lease.TaskID() != taskID {
		t.Errorf("task ID = %q, want %q", lease.TaskID(), taskID)
	}
	if lease.StepID() != stepID {
		t.Errorf("step ID = %q, want %q", lease.StepID(), stepID)
	}
	if lease.WorkerID() != workerID {
		t.Errorf("worker ID = %q, want %q", lease.WorkerID(), workerID)
	}

	// Another worker cannot acquire the lease on the same step
	_, err = store.TryAcquireWorkerLease(taskID, stepID, "worker-other")
	if !errors.Is(err, ErrExecutionLeaseHeld) {
		t.Errorf("expected ErrExecutionLeaseHeld for concurrent claim, got: %v", err)
	}

	// Release lease
	if err := lease.Release(); err != nil {
		t.Fatalf("failed to release worker lease: %v", err)
	}
	if lease.IsValid() {
		t.Errorf("expected lease to be invalid after release")
	}

	// Now another worker can acquire the lease
	lease2, err := store.TryAcquireWorkerLease(taskID, stepID, "worker-other")
	if err != nil {
		t.Fatalf("failed to acquire lease after release: %v", err)
	}
	defer func() { _ = lease2.Release() }()

	if lease2.WorkerID() != "worker-other" {
		t.Errorf("worker ID = %q, want 'worker-other'", lease2.WorkerID())
	}
}

func TestWorkerLease_MultipleStepsIndependent(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "tasks")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	store := NewStore(dir)

	taskID := "task-multi-step"
	lease1, err := store.TryAcquireWorkerLease(taskID, "step-1", "worker-1")
	if err != nil {
		t.Fatalf("failed to acquire lease on step-1: %v", err)
	}
	defer func() { _ = lease1.Release() }()

	// Step-2 can be acquired concurrently on the same task by a different worker
	lease2, err := store.TryAcquireWorkerLease(taskID, "step-2", "worker-2")
	if err != nil {
		t.Fatalf("failed to acquire lease on step-2 concurrently: %v", err)
	}
	defer func() { _ = lease2.Release() }()

	if !lease1.IsValid() || !lease2.IsValid() {
		t.Errorf("both worker leases must be valid simultaneously")
	}
}
