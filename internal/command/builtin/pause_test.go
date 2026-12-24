package builtin

import (
	"errors"
	"strings"
	"testing"
)

func TestPauseCommand_DefaultReason(t *testing.T) {
	ctx := &fakeContext{}
	cmd := NewPause()

	if err := cmd.Execute(ctx, nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if ctx.pausedReason != "paused by operator via /pause" {
		t.Fatalf("expected default pause reason, got: %q", ctx.pausedReason)
	}

	joined := strings.Join(ctx.lines, "\n")
	if !strings.Contains(joined, "Task paused: paused by operator via /pause") {
		t.Fatalf("expected confirmation message, got: %s", joined)
	}
}

func TestPauseCommand_CustomReason(t *testing.T) {
	ctx := &fakeContext{}
	cmd := NewPause()

	if err := cmd.Execute(ctx, []string{"waiting", "for", "code", "review"}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if ctx.pausedReason != "waiting for code review" {
		t.Fatalf("expected custom pause reason, got: %q", ctx.pausedReason)
	}

	joined := strings.Join(ctx.lines, "\n")
	if !strings.Contains(joined, "Task paused: waiting for code review") {
		t.Fatalf("expected confirmation message, got: %s", joined)
	}
}

func TestPauseCommand_Error(t *testing.T) {
	ctx := &fakeContext{
		pauseErr: errors.New("no active task to pause"),
	}
	cmd := NewPause()

	if err := cmd.Execute(ctx, nil); err == nil {
		t.Fatal("expected error, got nil")
	}
}
