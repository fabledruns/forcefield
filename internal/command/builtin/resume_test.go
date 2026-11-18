package builtin

import (
	"errors"
	"testing"
)

func TestResumeCommand_NoArgs(t *testing.T) {
	ctx := &fakeContext{taskID: "task-1"}
	cmd := NewResume()

	if err := cmd.Execute(ctx, nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !ctx.resumed {
		t.Fatal("expected ResumeTask to be called")
	}
	if ctx.bindTaskID != "" {
		t.Fatalf("expected no bind call, got: %s", ctx.bindTaskID)
	}
}

func TestResumeCommand_WithTaskID(t *testing.T) {
	ctx := &fakeContext{}
	cmd := NewResume()

	if err := cmd.Execute(ctx, []string{"task-explicit"}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if ctx.bindTaskID != "task-explicit" {
		t.Fatalf("expected BindTask with task-explicit, got: %q", ctx.bindTaskID)
	}
	if !ctx.resumed {
		t.Fatal("expected ResumeTask to be called")
	}
}

func TestResumeCommand_Errors(t *testing.T) {
	ctx := &fakeContext{}
	cmd := NewResume()

	// Too many args
	if err := cmd.Execute(ctx, []string{"a", "b"}); err == nil {
		t.Fatal("expected error for multiple arguments")
	}

	// BindTask error
	ctx2 := &fakeContext{bindErr: errors.New("cannot bind")}
	if err := cmd.Execute(ctx2, []string{"task-bad"}); err == nil {
		t.Fatal("expected error from BindTask")
	}

	// ResumeTask error
	ctx3 := &fakeContext{resumeErr: errors.New("cannot resume")}
	if err := cmd.Execute(ctx3, nil); err == nil {
		t.Fatal("expected error from ResumeTask")
	}
}
