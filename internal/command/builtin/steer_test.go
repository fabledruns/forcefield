package builtin

import (
	"errors"
	"strings"
	"testing"
)

func TestSteerCommand_Success(t *testing.T) {
	ctx := &fakeContext{}
	cmd := NewSteer()

	if err := cmd.Execute(ctx, []string{"focus", "on", "unit", "tests"}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	joined := strings.Join(ctx.lines, "\n")
	if !strings.Contains(joined, "Steering directive enqueued (steer-123): focus on unit tests") {
		t.Fatalf("expected enqueued message, got: %s", joined)
	}
}

func TestSteerCommand_Errors(t *testing.T) {
	ctx := &fakeContext{}
	cmd := NewSteer()

	// Missing directive
	if err := cmd.Execute(ctx, nil); err == nil {
		t.Fatal("expected error when no args provided")
	}

	// Empty directive
	if err := cmd.Execute(ctx, []string{"   "}); err == nil {
		t.Fatal("expected error when directive is empty")
	}

	// Underlying SteerTask error
	ctx2 := &fakeContext{steerErr: errors.New("no active task")}
	if err := cmd.Execute(ctx2, []string{"do", "something"}); err == nil {
		t.Fatal("expected error when SteerTask returns error")
	}
}
