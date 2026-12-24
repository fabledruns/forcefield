package runtime

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"forcefield/internal/signals"
	"forcefield/internal/task"
)

// TestRuntime_Signals_FirstInterrupt_GracefulPause verifies that a first SIGINT
// handled by signals.Coordinator pauses the active task, stamps ExitPaused (7),
// clears ActiveRunID, releases the Tier 2 execution lease, and leaves the task
// resumable with a fresh lease.
func TestRuntime_Signals_FirstInterrupt_GracefulPause(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	wsDir := filepath.Join(t.TempDir(), "workspace")
	store := task.NewStore(tasksDir)

	pt := task.NewTask("task-sigint-graceful", "Test first SIGINT graceful pause")
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	startedCh := make(chan struct{})
	provider := &cancelBlockingProvider{started: startedCh}
	rt := newTestRuntimeWithLimits(provider, Limits{})
	rt.workspaceRoot = wsDir

	sigChan := make(chan os.Signal, 2)
	coord := signals.NewCoordinator(
		context.Background(),
		signals.WithSignalChannel(sigChan),
		signals.WithGracePeriod(5*time.Second),
	)
	defer coord.Close()

	binding := TaskBinding{
		TaskID:       pt.ID,
		Store:        store,
		WorkspaceDir: wsDir,
	}

	ctx := WithTaskBinding(coord.Context(), binding)

	events, err := rt.StreamChat(ctx, nil)
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}

	// Wait until provider starts streaming
	select {
	case <-startedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("provider did not start within timeout")
	}

	// Trigger First SIGINT
	state := coord.Trigger(os.Interrupt)
	if state != signals.StatePausing {
		t.Fatalf("expected coordinator state StatePausing, got %v", state)
	}

	// Drain stream events until cancelled event arrives and channel closes
	var cancelledSeen bool
	for ev := range events {
		if ev.Type == EventCancelled {
			cancelledSeen = true
		}
	}
	if !cancelledSeen {
		t.Fatal("expected EventCancelled from stream")
	}

	// Verify task store state
	tUpdated, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}

	if tUpdated.Status != task.TaskPaused {
		t.Errorf("task status = %q, want %q", tUpdated.Status, task.TaskPaused)
	}
	if tUpdated.ActiveRunID != "" {
		t.Errorf("expected ActiveRunID to be cleared, got %q", tUpdated.ActiveRunID)
	}
	if len(tUpdated.Runs) != 1 {
		t.Fatalf("expected exactly 1 run record, got %d", len(tUpdated.Runs))
	}

	runRec := tUpdated.Runs[0]
	if runRec.Outcome != task.RunInterrupted {
		t.Errorf("run outcome = %q, want %q", runRec.Outcome, task.RunInterrupted)
	}
	if runRec.ExitCode != task.ExitPaused {
		t.Errorf("run exit_code = %d, want %d (ExitPaused)", runRec.ExitCode, task.ExitPaused)
	}
	if runRec.CompletedAt.IsZero() {
		t.Errorf("expected non-zero CompletedAt on settled run")
	}

	// Verify Tier 2 execution lease was cleanly released and can be acquired by a successor run
	resumedLease, _, resumeErr := store.StartRunWithSession(
		context.Background(),
		pt.ID,
		"resumed-run-2",
		"session-2",
		"",
		task.LockOptions{Timeout: time.Second},
	)
	if resumeErr != nil {
		t.Fatalf("expected clean lease acquisition on resume, got error: %v", resumeErr)
	}
	defer resumedLease.Release()

	tResumed, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("load resumed task: %v", err)
	}
	if tResumed.Status != task.TaskRunning {
		t.Errorf("resumed task status = %q, want %q", tResumed.Status, task.TaskRunning)
	}
	if tResumed.ActiveRunID != "resumed-run-2" {
		t.Errorf("resumed task ActiveRunID = %q, want 'resumed-run-2'", tResumed.ActiveRunID)
	}
	if len(tResumed.Runs) != 2 {
		t.Errorf("expected 2 total run records, got %d", len(tResumed.Runs))
	}
}

// TestRuntime_Signals_SecondInterrupt_TriggersEmergencyEscalation verifies that
// a second SIGINT received during graceful pause immediately invokes emergency hooks.
func TestRuntime_Signals_SecondInterrupt_TriggersEmergencyEscalation(t *testing.T) {
	sigChan := make(chan os.Signal, 2)
	var emergencyFired int32
	coord := signals.NewCoordinator(
		context.Background(),
		signals.WithSignalChannel(sigChan),
		signals.WithGracePeriod(5*time.Second),
		signals.WithDebounceWindow(0), // zero debounce for testing immediate second signal
		signals.WithEmergencyAction(func(code int) {
			atomic.StoreInt32(&emergencyFired, int32(code))
		}),
	)
	defer coord.Close()

	// First interrupt
	s1 := coord.Trigger(os.Interrupt)
	if s1 != signals.StatePausing {
		t.Fatalf("expected state StatePausing, got %v", s1)
	}

	// Second interrupt
	s2 := coord.Trigger(os.Interrupt)
	if s2 != signals.StateAborting {
		t.Fatalf("expected state StateAborting, got %v", s2)
	}

	if code := atomic.LoadInt32(&emergencyFired); code != int32(task.ExitTerminal) {
		t.Fatalf("expected emergency exit code %d, got %d", task.ExitTerminal, code)
	}
}

// TestRuntime_Signals_GraceTimeout_EscalatesToEmergency verifies that
// when graceful shutdown does not settle within the grace timeout, emergency escalation fires.
func TestRuntime_Signals_GraceTimeout_EscalatesToEmergency(t *testing.T) {
	sigChan := make(chan os.Signal, 2)
	var emergencyFired int32
	escalatedCh := make(chan struct{})

	coord := signals.NewCoordinator(
		context.Background(),
		signals.WithSignalChannel(sigChan),
		signals.WithGracePeriod(25*time.Millisecond),
		signals.WithEmergencyAction(func(code int) {
			atomic.StoreInt32(&emergencyFired, int32(code))
			close(escalatedCh)
		}),
	)
	defer coord.Close()

	coord.Trigger(os.Interrupt)

	select {
	case <-escalatedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("grace timeout did not trigger emergency escalation")
	}

	if code := atomic.LoadInt32(&emergencyFired); code != int32(task.ExitTerminal) {
		t.Fatalf("expected emergency exit code %d, got %d", task.ExitTerminal, code)
	}
}
