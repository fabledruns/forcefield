package runtime

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"forcefield/internal/providers"
	"forcefield/internal/task"
	"forcefield/internal/tools"
)

type cancelBlockingProvider struct {
	started   chan struct{}
	startOnce sync.Once
}

func (p *cancelBlockingProvider) StreamChat(ctx context.Context, _ []providers.Message, _ []tools.Definition) (<-chan providers.StreamEvent, error) {
	ch := make(chan providers.StreamEvent)
	go func() {
		defer close(ch)
		p.startOnce.Do(func() {
			if p.started != nil {
				close(p.started)
			}
		})
		<-ctx.Done()
	}()
	return ch, nil
}

// TestRuntime_PauseCancellation_SettlesAsExitPaused verifies that when an active run is cancelled
// with task.ErrPauseRequested, runtime settlement distinguishes it from ordinary cancellation and
// records RunInterrupted with ExitPaused (7).
func TestRuntime_PauseCancellation_SettlesAsExitPaused(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	wsDir := filepath.Join(t.TempDir(), "workspace")
	store := task.NewStore(tasksDir)

	pt := task.NewTask("task-pause-runtime-paused", "Test pause cancellation settlement")
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	startedCh := make(chan struct{})
	provider := &cancelBlockingProvider{started: startedCh}
	rt := newTestRuntimeWithLimits(provider, Limits{})
	rt.workspaceRoot = wsDir

	binding := TaskBinding{
		TaskID:       pt.ID,
		Store:        store,
		WorkspaceDir: wsDir,
	}

	streamCtx, cancel := context.WithCancelCause(context.Background())
	ctx := WithTaskBinding(streamCtx, binding)

	events, err := rt.StreamChat(ctx, []providers.Message{{Role: providers.UserRole, Content: "start work"}})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}

	// Wait until provider starts streaming
	select {
	case <-startedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for provider to start")
	}

	// Trigger operator pause cancellation
	cancel(task.ErrPauseRequested)

	// Drain events until stream terminates
	for range events {
	}

	// Verify disk task state
	loaded, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("store.Load: %v", err)
	}

	if loaded.Status != task.TaskPaused {
		t.Errorf("task Status = %v, want TaskPaused", loaded.Status)
	}
	if loaded.ActiveRunID != "" {
		t.Errorf("ActiveRunID = %q, want empty", loaded.ActiveRunID)
	}
	if len(loaded.Runs) != 1 {
		t.Fatalf("expected exactly 1 run record, got %d", len(loaded.Runs))
	}
	run := loaded.Runs[0]
	if run.Outcome != task.RunInterrupted {
		t.Errorf("run outcome = %v, want RunInterrupted", run.Outcome)
	}
	if run.ExitCode != task.ExitPaused {
		t.Errorf("run exit code = %d, want ExitPaused (%d)", run.ExitCode, task.ExitPaused)
	}
}

// TestRuntime_OrdinaryCancellation_RetainsExitNeedsHuman verifies that ordinary cancellation
// (without ErrPauseRequested, such as /cancel or Ctrl+C) retains its existing semantics
// and settles with ExitNeedsHuman (4).
func TestRuntime_OrdinaryCancellation_RetainsExitNeedsHuman(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	wsDir := filepath.Join(t.TempDir(), "workspace")
	store := task.NewStore(tasksDir)

	pt := task.NewTask("task-pause-runtime-cancel", "Test ordinary cancellation settlement")
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	startedCh := make(chan struct{})
	provider := &cancelBlockingProvider{started: startedCh}
	rt := newTestRuntimeWithLimits(provider, Limits{})
	rt.workspaceRoot = wsDir

	binding := TaskBinding{
		TaskID:       pt.ID,
		Store:        store,
		WorkspaceDir: wsDir,
	}

	streamCtx, cancel := context.WithCancelCause(context.Background())
	ctx := WithTaskBinding(streamCtx, binding)

	events, err := rt.StreamChat(ctx, []providers.Message{{Role: providers.UserRole, Content: "start work"}})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}

	select {
	case <-startedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for provider to start")
	}

	// Trigger standard cancellation (no pause cause)
	cancel(nil)

	for range events {
	}

	loaded, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("store.Load: %v", err)
	}

	if loaded.Status != task.TaskPaused {
		t.Errorf("task Status = %v, want TaskPaused", loaded.Status)
	}
	if loaded.ActiveRunID != "" {
		t.Errorf("ActiveRunID = %q, want empty", loaded.ActiveRunID)
	}
	if len(loaded.Runs) != 1 {
		t.Fatalf("expected exactly 1 run record, got %d", len(loaded.Runs))
	}
	run := loaded.Runs[0]
	if run.Outcome != task.RunInterrupted {
		t.Errorf("run outcome = %v, want RunInterrupted", run.Outcome)
	}
	if run.ExitCode != task.ExitNeedsHuman {
		t.Errorf("run exit code = %d, want ExitNeedsHuman (%d), not ExitPaused", run.ExitCode, task.ExitNeedsHuman)
	}
}
