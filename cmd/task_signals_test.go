package cmd

import (
	"context"
	"testing"

	"forcefield/internal/recovery"
	"forcefield/internal/task"
)

func TestTaskRun_SignalPause_ExitsWithExitPaused(t *testing.T) {
	store, cleanup := setupTestTaskStore(t)
	defer cleanup()

	pt := task.NewTaskWithID("task-sig-test", "Signal Test", "Test taskRun pause")
	pt.Status = task.TaskRunning
	if err := store.Save(pt); err != nil {
		t.Fatal(err)
	}

	var exitCodeCalled int = -1
	oldExit := osExit
	osExit = func(code int) {
		exitCodeCalled = code
	}
	defer func() { osExit = oldExit }()

	oldRunner := taskRunRunner
	taskRunRunner = func(ctx context.Context, taskID, prompt string, maxTurns int) (int, error) {
		return recovery.ExitPaused, nil
	}
	defer func() { taskRunRunner = oldRunner }()

	err := taskRunCmd.RunE(taskRunCmd, []string{"task-sig-test"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if exitCodeCalled != recovery.ExitPaused {
		t.Fatalf("expected osExit(%d), got %d", recovery.ExitPaused, exitCodeCalled)
	}
}

func TestTaskResume_SignalPause_ExitsWithExitPaused(t *testing.T) {
	store, cleanup := setupTestTaskStore(t)
	defer cleanup()

	pt := task.NewTaskWithID("task-sig-resume", "Signal Resume Test", "Test taskResume pause")
	pt.Status = task.TaskPaused
	if err := store.Save(pt); err != nil {
		t.Fatal(err)
	}

	var exitCodeCalled int = -1
	oldExit := osExit
	osExit = func(code int) {
		exitCodeCalled = code
	}
	defer func() { osExit = oldExit }()

	oldRunner := taskResumeRunner
	taskResumeRunner = func(ctx context.Context, taskID string, maxTurns int) (int, error) {
		return recovery.ExitPaused, nil
	}
	defer func() { taskResumeRunner = oldRunner }()

	err := taskResumeCmd.RunE(taskResumeCmd, []string{"task-sig-resume"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if exitCodeCalled != recovery.ExitPaused {
		t.Fatalf("expected osExit(%d), got %d", recovery.ExitPaused, exitCodeCalled)
	}
}
