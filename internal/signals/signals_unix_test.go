//go:build !windows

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

func TestUnix_RegisterConsoleCtrlHandler_Noop(t *testing.T) {
	coord := NewCoordinator(context.Background())
	defer coord.Close()

	cleanup, err := RegisterConsoleCtrlHandler(coord)
	if err != nil {
		t.Fatalf("expected nil err, got %v", err)
	}
	cleanup()
}

func TestUnix_SIGTERM_InitiatesGracefulPause(t *testing.T) {
	customSig := make(chan os.Signal, 2)
	coord := NewCoordinator(
		context.Background(),
		WithSignalChannel(customSig),
		WithGracePeriod(2*time.Second),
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
		t.Fatal("context was not cancelled within timeout")
	}

	cause := context.Cause(ctx)
	if !errors.Is(cause, task.ErrPauseRequested) {
		t.Fatalf("expected cause task.ErrPauseRequested, got %v", cause)
	}
}
