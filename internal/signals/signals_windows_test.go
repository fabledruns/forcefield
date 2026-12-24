//go:build windows

package signals

import (
	"context"
	"errors"
	"os"
	"syscall"
	"testing"
	"time"

	"forcefield/internal/task"
)

func TestWindows_RegisterConsoleCtrlHandler_CapturesEvents(t *testing.T) {
	customSig := make(chan os.Signal, 4)
	coord := NewCoordinator(
		context.Background(),
		WithSignalChannel(customSig),
		WithGracePeriod(2*time.Second),
	)
	defer coord.Close()

	cleanup, err := RegisterConsoleCtrlHandler(coord)
	if err != nil {
		t.Fatalf("RegisterConsoleCtrlHandler failed: %v", err)
	}
	defer cleanup()

	ctx := coord.Context()

	// Trigger simulated CTRL_C_EVENT
	state := coord.Trigger(os.Interrupt)
	if state != StatePausing {
		t.Fatalf("expected state %v, got %v", StatePausing, state)
	}

	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("context was not cancelled within timeout")
	}

	cause := context.Cause(ctx)
	if !errors.Is(cause, task.ErrPauseRequested) {
		t.Fatalf("expected cause task.ErrPauseRequested, got %v", cause)
	}
}

func TestWindows_CloseEvent_TriggersPause(t *testing.T) {
	customSig := make(chan os.Signal, 4)
	coord := NewCoordinator(
		context.Background(),
		WithSignalChannel(customSig),
		WithGracePeriod(2*time.Second),
	)
	defer coord.Close()

	ctx := coord.Context()
	state := coord.Trigger(syscall.SIGTERM) // mapped from CTRL_CLOSE_EVENT
	if state != StatePausing {
		t.Fatalf("expected state %v, got %v", StatePausing, state)
	}

	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for context cancel on SIGTERM")
	}

	cause := context.Cause(ctx)
	if !errors.Is(cause, task.ErrPauseRequested) {
		t.Fatalf("expected cause task.ErrPauseRequested, got %v", cause)
	}
}

func TestWindows_RegisterConsoleCtrlHandler_ReusesCallbackSlot(t *testing.T) {
	first := getConsoleCtrlCallback()
	for i := 0; i < 10; i++ {
		customSig := make(chan os.Signal, 2)
		coord := NewCoordinator(
			context.Background(),
			WithSignalChannel(customSig),
			WithGracePeriod(time.Second),
		)
		cleanup, err := RegisterConsoleCtrlHandler(coord)
		if err != nil {
			coord.Close()
			t.Fatalf("iteration %d: RegisterConsoleCtrlHandler failed: %v", i, err)
		}
		if got := getConsoleCtrlCallback(); got != first {
			cleanup()
			coord.Close()
			t.Fatalf("iteration %d: callback pointer changed (%v != %v)", i, got, first)
		}
		cleanup()
		coord.Close()
	}
}
