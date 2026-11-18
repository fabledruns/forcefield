package task

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

// TestStore_FinishRun_RepeatedCalls_NoDuplicateRecord verifies that multiple FinishRun calls
// for the same RunID never create duplicate TaskRunRecords on disk.
func TestStore_FinishRun_RepeatedCalls_NoDuplicateRecord(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	store := NewStore(tasksDir)
	ctx := context.Background()

	pt := NewTask("task-dup-test", "Duplicate FinishRun prevention")
	if err := store.Save(pt); err != nil {
		t.Fatalf("store.Save: %v", err)
	}

	lease, pt, err := store.StartRun(ctx, pt.ID, "run-1", LockOptions{Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	defer func() { _ = lease.Release() }()

	// First settlement with ExitPaused
	_, err = store.FinishRun(ctx, lease, RunInterrupted, ExitPaused, "first settlement")
	if err != nil {
		t.Fatalf("FinishRun (1): %v", err)
	}

	// Second settlement with generic cancellation
	_, err = store.FinishRun(ctx, lease, RunInterrupted, ExitNeedsHuman, "second settlement")
	if err != nil {
		t.Fatalf("FinishRun (2): %v", err)
	}

	// Third settlement attempt
	_, err = store.FinishRun(ctx, lease, RunFailed, ExitTerminal, "third settlement")
	if err != nil {
		t.Fatalf("FinishRun (3): %v", err)
	}

	loaded, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("store.Load: %v", err)
	}

	if len(loaded.Runs) != 1 {
		t.Fatalf("expected exactly 1 run record, got %d", len(loaded.Runs))
	}
	if loaded.Runs[0].RunID != "run-1" {
		t.Errorf("RunID = %q, want run-1", loaded.Runs[0].RunID)
	}
	if loaded.Runs[0].ExitCode != ExitPaused {
		t.Errorf("ExitCode = %d, want ExitPaused (%d)", loaded.Runs[0].ExitCode, ExitPaused)
	}
	if loaded.Runs[0].Outcome != RunInterrupted {
		t.Errorf("Outcome = %v, want RunInterrupted", loaded.Runs[0].Outcome)
	}
}

// TestStore_PauseRace_StorePauseFirst simulates Race B where Store.PauseTask acquires
// the data lock first and settles with ExitPaused, followed by runtime calling FinishRun.
func TestStore_PauseRace_StorePauseFirst(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	store := NewStore(tasksDir)
	ctx := context.Background()

	pt := NewTask("task-race-b", "Race B: PauseTask wins lock")
	if err := store.Save(pt); err != nil {
		t.Fatalf("store.Save: %v", err)
	}

	lease, pt, err := store.StartRun(ctx, pt.ID, "run-race-b", LockOptions{Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	defer func() { _ = lease.Release() }()

	// 1. Store.PauseTask runs first
	if err := store.PauseTask(ctx, pt.ID, "operator requested pause"); err != nil {
		t.Fatalf("PauseTask: %v", err)
	}

	// 2. Runtime subsequently calls FinishRun (e.g. from context cancellation)
	_, err = store.FinishRun(ctx, lease, RunInterrupted, ExitNeedsHuman, "context canceled")
	if err != nil {
		t.Fatalf("FinishRun: %v", err)
	}

	loaded, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("store.Load: %v", err)
	}

	if len(loaded.Runs) != 1 {
		t.Fatalf("expected exactly 1 run record, got %d (duplicate appended!)", len(loaded.Runs))
	}
	if loaded.Runs[0].ExitCode != ExitPaused {
		t.Errorf("ExitCode = %d, want ExitPaused (%d) (authoritative pause overwritten!)", loaded.Runs[0].ExitCode, ExitPaused)
	}
	if loaded.Runs[0].Outcome != RunInterrupted {
		t.Errorf("Outcome = %v, want RunInterrupted", loaded.Runs[0].Outcome)
	}
	if loaded.ActiveRunID != "" {
		t.Errorf("ActiveRunID = %q, want empty", loaded.ActiveRunID)
	}
	if loaded.Status != TaskPaused {
		t.Errorf("Status = %v, want TaskPaused", loaded.Status)
	}
}

// TestStore_PauseRace_RuntimeFinishRunFirst_WithPauseCause simulates Race A where the runtime
// recognizes pause cancellation, calls FinishRun first with ExitPaused, followed by Store.PauseTask.
func TestStore_PauseRace_RuntimeFinishRunFirst_WithPauseCause(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	store := NewStore(tasksDir)
	ctx := context.Background()

	pt := NewTask("task-race-a-cause", "Race A: Runtime FinishRun with pause cause wins lock")
	if err := store.Save(pt); err != nil {
		t.Fatalf("store.Save: %v", err)
	}

	lease, pt, err := store.StartRun(ctx, pt.ID, "run-race-a", LockOptions{Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	defer func() { _ = lease.Release() }()

	// 1. Runtime FinishRun runs first with ExitPaused
	_, err = store.FinishRun(ctx, lease, RunInterrupted, ExitPaused, "task paused by operator")
	if err != nil {
		t.Fatalf("FinishRun: %v", err)
	}

	// 2. Store.PauseTask runs subsequently
	if err := store.PauseTask(ctx, pt.ID, "operator requested pause"); err != nil {
		t.Fatalf("PauseTask: %v", err)
	}

	loaded, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("store.Load: %v", err)
	}

	if len(loaded.Runs) != 1 {
		t.Fatalf("expected exactly 1 run record, got %d", len(loaded.Runs))
	}
	if loaded.Runs[0].ExitCode != ExitPaused {
		t.Errorf("ExitCode = %d, want ExitPaused (%d)", loaded.Runs[0].ExitCode, ExitPaused)
	}
	if loaded.Runs[0].Outcome != RunInterrupted {
		t.Errorf("Outcome = %v, want RunInterrupted", loaded.Runs[0].Outcome)
	}
	if loaded.ActiveRunID != "" {
		t.Errorf("ActiveRunID = %q, want empty", loaded.ActiveRunID)
	}
	if loaded.Status != TaskPaused {
		t.Errorf("Status = %v, want TaskPaused", loaded.Status)
	}
}

// TestStore_PauseRace_RuntimeFinishRunFirst_GenericCancellationUpgraded simulates Race A where
// the runtime settles first with generic cancellation (ExitNeedsHuman), followed by Store.PauseTask.
// Store.PauseTask must upgrade the generic cancellation to ExitPaused.
func TestStore_PauseRace_RuntimeFinishRunFirst_GenericCancellationUpgraded(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	store := NewStore(tasksDir)
	ctx := context.Background()

	pt := NewTask("task-race-a-upg", "Race A: Generic cancellation upgraded by PauseTask")
	if err := store.Save(pt); err != nil {
		t.Fatalf("store.Save: %v", err)
	}

	lease, pt, err := store.StartRun(ctx, pt.ID, "run-race-upg", LockOptions{Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	defer func() { _ = lease.Release() }()

	// 1. Runtime FinishRun runs first with generic cancellation
	_, err = store.FinishRun(ctx, lease, RunInterrupted, ExitNeedsHuman, "context canceled")
	if err != nil {
		t.Fatalf("FinishRun: %v", err)
	}

	// 2. Store.PauseTask runs subsequently
	if err := store.PauseTask(ctx, pt.ID, "operator requested pause"); err != nil {
		t.Fatalf("PauseTask: %v", err)
	}

	loaded, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("store.Load: %v", err)
	}

	if len(loaded.Runs) != 1 {
		t.Fatalf("expected exactly 1 run record, got %d", len(loaded.Runs))
	}
	if loaded.Runs[0].ExitCode != ExitPaused {
		t.Errorf("ExitCode = %d, want ExitPaused (%d)", loaded.Runs[0].ExitCode, ExitPaused)
	}
	if loaded.Runs[0].Outcome != RunInterrupted {
		t.Errorf("Outcome = %v, want RunInterrupted", loaded.Runs[0].Outcome)
	}
	if loaded.ActiveRunID != "" {
		t.Errorf("ActiveRunID = %q, want empty", loaded.ActiveRunID)
	}
	if loaded.Status != TaskPaused {
		t.Errorf("Status = %v, want TaskPaused", loaded.Status)
	}
}

// TestStore_PauseRace_ResumeAfterPauseWithFreshLease verifies that a task paused through
// either race order is immediately resumable with a fresh execution lease.
func TestStore_PauseRace_ResumeAfterPauseWithFreshLease(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	store := NewStore(tasksDir)
	ctx := context.Background()

	pt := NewTask("task-race-resume", "Resume after pause with fresh lease")
	if err := store.Save(pt); err != nil {
		t.Fatalf("store.Save: %v", err)
	}

	// Run 1: start and pause
	lease1, pt, err := store.StartRun(ctx, pt.ID, "run-1", LockOptions{Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("StartRun 1: %v", err)
	}

	if err := store.PauseTask(ctx, pt.ID, "pause for resume test"); err != nil {
		t.Fatalf("PauseTask: %v", err)
	}
	_ = lease1.Release()

	// Verify task is paused and ready for resume
	pausedTask, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("store.Load: %v", err)
	}
	if pausedTask.Status != TaskPaused {
		t.Fatalf("task status = %v, want TaskPaused", pausedTask.Status)
	}

	// Run 2: resume with fresh lease
	lease2, resumedTask, err := store.StartRunWithSession(ctx, pt.ID, "run-2", "sess-2", "", LockOptions{Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("StartRunWithSession (resume) failed: %v", err)
	}
	defer func() { _ = lease2.Release() }()

	if resumedTask.ActiveRunID != "run-2" {
		t.Errorf("ActiveRunID = %q, want run-2", resumedTask.ActiveRunID)
	}
	if resumedTask.Status != TaskRunning {
		t.Errorf("Status = %v, want TaskRunning", resumedTask.Status)
	}
	if len(resumedTask.Runs) != 2 {
		t.Fatalf("expected 2 runs, got %d", len(resumedTask.Runs))
	}
	if resumedTask.Runs[0].ExitCode != ExitPaused {
		t.Errorf("Run 0 ExitCode = %d, want ExitPaused (%d)", resumedTask.Runs[0].ExitCode, ExitPaused)
	}
	if resumedTask.Runs[1].RunID != "run-2" {
		t.Errorf("Run 1 RunID = %q, want run-2", resumedTask.Runs[1].RunID)
	}
}
