package builtin

import (
	"strings"
	"testing"

	"forcefield/internal/task"
)

func TestTaskCommand_NoBoundTask(t *testing.T) {
	ctx := &fakeContext{}
	cmd := NewTask()

	if err := cmd.Execute(ctx, nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	joined := strings.Join(ctx.lines, "\n")
	if !strings.Contains(joined, "No active task bound") {
		t.Fatalf("expected message about no active task bound, got: %s", joined)
	}
}

func TestTaskCommand_ActiveTaskDetails(t *testing.T) {
	ctx := &fakeContext{
		taskID: "task-abc",
		tasks: map[string]*task.PersistentTask{
			"task-abc": {
				ID:        "task-abc",
				Title:     "Build Search Feature",
				Objective: "Add full-text search",
				Status:    task.TaskRunning,
				Budget: task.TaskBudget{
					MaxIterations:  50,
					MaxMacroStalls: 15,
				},
				Steps: []task.PlanStep{
					{
						ID:     "step-1",
						Title:  "Setup index",
						Intent: task.IntentImplementation,
						Status: task.StepComplete,
					},
					{
						ID:     "step-2",
						Title:  "Query interface",
						Intent: task.IntentImplementation,
						Status: task.StepRunning,
					},
				},
				ActiveStepID: "step-2",
			},
		},
	}

	cmd := NewTask()
	if err := cmd.Execute(ctx, nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	joined := strings.Join(ctx.lines, "\n")
	if !strings.Contains(joined, "Task:        task-abc") {
		t.Errorf("missing task ID, got: %s", joined)
	}
	if !strings.Contains(joined, "Title:       Build Search Feature") {
		t.Errorf("missing title, got: %s", joined)
	}
	if !strings.Contains(joined, "Objective:   Add full-text search") {
		t.Errorf("missing objective, got: %s", joined)
	}
	if !strings.Contains(joined, "Status:      running") {
		t.Errorf("missing status, got: %s", joined)
	}
	if !strings.Contains(joined, "*[2] step-2") {
		t.Errorf("missing active step marker for step-2, got: %s", joined)
	}
}

func TestTaskCommand_List(t *testing.T) {
	ctx := &fakeContext{
		taskID: "task-1",
		tasks: map[string]*task.PersistentTask{
			"task-1": {ID: "task-1", Title: "Task One", Status: task.TaskRunning},
			"task-2": {ID: "task-2", Title: "Task Two", Status: task.TaskPaused},
		},
	}

	cmd := NewTask()
	if err := cmd.Execute(ctx, []string{"list"}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	joined := strings.Join(ctx.lines, "\n")
	if !strings.Contains(joined, "Tasks (2):") {
		t.Errorf("missing task count, got: %s", joined)
	}
	if !strings.Contains(joined, "* task-1") {
		t.Errorf("expected task-1 to have active marker, got: %s", joined)
	}
	if !strings.Contains(joined, "  task-2") {
		t.Errorf("expected task-2 in list, got: %s", joined)
	}
}

func TestTaskCommand_ListEmpty(t *testing.T) {
	ctx := &fakeContext{tasks: map[string]*task.PersistentTask{}}
	cmd := NewTask()

	if err := cmd.Execute(ctx, []string{"list"}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	joined := strings.Join(ctx.lines, "\n")
	if !strings.Contains(joined, "No tasks found.") {
		t.Fatalf("expected 'No tasks found.', got: %s", joined)
	}
}

func TestTaskCommand_InspectID(t *testing.T) {
	ctx := &fakeContext{
		tasks: map[string]*task.PersistentTask{
			"task-target": {
				ID:     "task-target",
				Title:  "Target Task",
				Status: task.TaskComplete,
			},
		},
	}

	cmd := NewTask()
	if err := cmd.Execute(ctx, []string{"task-target"}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	joined := strings.Join(ctx.lines, "\n")
	if !strings.Contains(joined, "Task:        task-target") {
		t.Errorf("missing task ID, got: %s", joined)
	}
	if !strings.Contains(joined, "Status:      complete") {
		t.Errorf("missing status, got: %s", joined)
	}
}

func TestTaskCommand_Errors(t *testing.T) {
	ctx := &fakeContext{}
	cmd := NewTask()

	// Too many arguments
	if err := cmd.Execute(ctx, []string{"too", "many"}); err == nil {
		t.Fatal("expected error for multiple arguments")
	}

	// Task not found
	if err := cmd.Execute(ctx, []string{"nonexistent"}); err == nil {
		t.Fatal("expected error when task not found")
	}
}
