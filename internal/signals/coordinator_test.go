package signals

import (
	"bytes"
	"context"
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"forcefield/internal/task"
)

func TestCoordinator_InitialState(t *testing.T) {
	customSig := make(chan os.Signal, 2)
	coord := NewCoordinator(
		context.Background(),
		WithSignalChannel(customSig),
	)
	defer coord.Close()

	if state := coord.State(); state != StateNormal {
		t.Fatalf("expected state %v, got %v", StateNormal, state)
	}

	ctx := coord.Context()
	if ctx == nil {
		t.Fatal("expected non-nil context")
	}
	if ctx.Err() != nil {
		t.Fatalf("expected active context, got %v", ctx.Err())
	}
}

func TestCoordinator_FirstSignal_GracefulPauseWithCause(t *testing.T) {
	customSig := make(chan os.Signal, 2)
	coord := NewCoordinator(
		context.Background(),
		WithSignalChannel(customSig),
		WithGracePeriod(5*time.Second),
	)
	defer coord.Close()

	ctx := coord.Context()
	gracefulCalled := make(chan struct{})
	coord.RegisterGracefulHook(func() {
		close(gracefulCalled)
	})

	state := coord.Trigger(os.Interrupt)
	if state != StatePausing {
		t.Fatalf("expected state %v, got %v", StatePausing, state)
	}

	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("context was not cancelled after first interrupt")
	}

	cause := context.Cause(ctx)
	if !errors.Is(cause, task.ErrPauseRequested) {
		t.Fatalf("expected cause %v, got %v", task.ErrPauseRequested, cause)
	}

	select {
	case <-gracefulCalled:
	case <-time.After(time.Second):
		t.Fatal("graceful hook was not executed")
	}
}

func TestCoordinator_DebounceWindow_SuppressesRapidDuplicates(t *testing.T) {
	customSig := make(chan os.Signal, 2)
	var emergencyCount int32
	coord := NewCoordinator(
		context.Background(),
		WithSignalChannel(customSig),
		WithGracePeriod(5*time.Second),
		WithDebounceWindow(500*time.Millisecond),
		WithEmergencyAction(func(code int) {
			atomic.AddInt32(&emergencyCount, 1)
		}),
	)
	defer coord.Close()

	// First interrupt
	s1 := coord.Trigger(os.Interrupt)
	if s1 != StatePausing {
		t.Fatalf("expected state %v, got %v", StatePausing, s1)
	}

	// Immediate duplicate interrupt within debounce window (e.g. simulated 2ms later)
	s2 := coord.Trigger(os.Interrupt)
	if s2 != StatePausing {
		t.Fatalf("expected state %v (suppressed duplicate), got %v", StatePausing, s2)
	}

	if count := atomic.LoadInt32(&emergencyCount); count != 0 {
		t.Fatalf("expected 0 emergency escalations, got %d", count)
	}
}

func TestCoordinator_SecondSignal_TriggersEmergencyEscalation(t *testing.T) {
	customSig := make(chan os.Signal, 2)
	var emergencyCode int32 = -1
	emergencyCalled := make(chan struct{})
	var buf bytes.Buffer

	coord := NewCoordinator(
		context.Background(),
		WithSignalChannel(customSig),
		WithGracePeriod(5*time.Second),
		WithDebounceWindow(0), // zero debounce to test immediate second signal
		WithEmergencyAction(func(code int) {
			atomic.StoreInt32(&emergencyCode, int32(code))
			close(emergencyCalled)
		}),
		WithStderr(&buf),
	)
	defer coord.Close()

	hookRan := false
	coord.RegisterEmergencyHook(func() {
		hookRan = true
	})

	s1 := coord.Trigger(os.Interrupt)
	if s1 != StatePausing {
		t.Fatalf("expected state %v, got %v", StatePausing, s1)
	}

	s2 := coord.Trigger(os.Interrupt)
	if s2 != StateAborting {
		t.Fatalf("expected state %v, got %v", StateAborting, s2)
	}

	select {
	case <-emergencyCalled:
	case <-time.After(time.Second):
		t.Fatal("emergency action was not invoked")
	}

	if code := atomic.LoadInt32(&emergencyCode); code != int32(task.ExitTerminal) {
		t.Fatalf("expected exit code %d, got %d", task.ExitTerminal, code)
	}

	if !hookRan {
		t.Fatal("expected emergency hook to run")
	}

	if !bytes.Contains(buf.Bytes(), []byte("Emergency escalation")) {
		t.Fatalf("expected emergency diagnostic output, got: %s", buf.String())
	}
}

func TestCoordinator_GraceTimeout_TriggersEmergencyEscalation(t *testing.T) {
	customSig := make(chan os.Signal, 2)
	emergencyCalled := make(chan struct{})
	var emergencyCode int32 = -1

	// Fast grace period for deterministic testing without sleeps
	coord := NewCoordinator(
		context.Background(),
		WithSignalChannel(customSig),
		WithGracePeriod(20*time.Millisecond),
		WithEmergencyAction(func(code int) {
			atomic.StoreInt32(&emergencyCode, int32(code))
			close(emergencyCalled)
		}),
	)
	defer coord.Close()

	coord.Trigger(os.Interrupt)

	select {
	case <-emergencyCalled:
	case <-time.After(2 * time.Second):
		t.Fatal("grace timeout did not trigger emergency escalation")
	}

	if code := atomic.LoadInt32(&emergencyCode); code != int32(task.ExitTerminal) {
		t.Fatalf("expected exit code %d, got %d", task.ExitTerminal, code)
	}

	if state := coord.State(); state != StateAborting {
		t.Fatalf("expected state %v, got %v", StateAborting, state)
	}
}

func TestCoordinator_Close_CleanlyCompletes(t *testing.T) {
	customSig := make(chan os.Signal, 2)
	var emergencyCount int32

	coord := NewCoordinator(
		context.Background(),
		WithSignalChannel(customSig),
		WithGracePeriod(30*time.Millisecond),
		WithEmergencyAction(func(code int) {
			atomic.AddInt32(&emergencyCount, 1)
		}),
	)

	// Trigger pause
	coord.Trigger(os.Interrupt)

	// Clean completion before grace timeout
	if err := coord.Close(); err != nil {
		t.Fatalf("unexpected close error: %v", err)
	}

	if state := coord.State(); state != StateCompleted {
		t.Fatalf("expected state %v, got %v", StateCompleted, state)
	}

	// Verify grace timer was cancelled and emergency action is never invoked
	timerBarrier := make(chan struct{})
	time.AfterFunc(60*time.Millisecond, func() {
		close(timerBarrier)
	})
	<-timerBarrier

	if count := atomic.LoadInt32(&emergencyCount); count != 0 {
		t.Fatalf("expected 0 emergency escalations after clean close, got %d", count)
	}
}

func TestCoordinator_SIGTERM_TriggersPause(t *testing.T) {
	customSig := make(chan os.Signal, 2)
	coord := NewCoordinator(
		context.Background(),
		WithSignalChannel(customSig),
		WithGracePeriod(5*time.Second),
	)
	defer coord.Close()

	ctx := coord.Context()
	state := coord.Trigger(syscall.SIGTERM)
	if state != StatePausing {
		t.Fatalf("expected state %v, got %v", StatePausing, state)
	}

	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("context not cancelled on SIGTERM")
	}
}

func TestCoordinator_ConcurrentTriggers_ZeroRace(t *testing.T) {
	customSig := make(chan os.Signal, 2)
	var emergencyCount int32

	coord := NewCoordinator(
		context.Background(),
		WithSignalChannel(customSig),
		WithGracePeriod(500*time.Millisecond),
		WithDebounceWindow(10*time.Millisecond),
		WithEmergencyAction(func(code int) {
			atomic.AddInt32(&emergencyCount, 1)
		}),
	)
	defer coord.Close()

	var wg sync.WaitGroup
	const goroutines = 50

	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			coord.Trigger(os.Interrupt)
		}()
	}

	wg.Wait()

	finalState := coord.State()
	if finalState != StatePausing && finalState != StateAborting {
		t.Fatalf("unexpected state after concurrent triggers: %v", finalState)
	}
}
