package builtin

import (
	"errors"
	"fmt"
	"strings"

	"forcefield/internal/command"
	"forcefield/internal/task"
)

// Task is the /task command. It inspects the active task, lists all tasks,
// or displays details for a specified task.
type Task struct{}

// NewTask returns a ready-to-register /task command.
func NewTask() *Task { return &Task{} }

func (Task) Name() string        { return "task" }
func (Task) Aliases() []string   { return nil }
func (Task) Description() string { return "Show details of the active task, inspect a task, or list all tasks." }
func (Task) Usage() string       { return "/task [list | <task-id>]" }

func (Task) Execute(ctx command.Context, args []string) error {
	if len(args) > 1 {
		return errors.New("usage: /task [list | <task-id>]")
	}

	if len(args) == 0 {
		taskID := ctx.TaskID()
		if taskID == "" {
			ctx.Println("No active task bound to this session.")
			ctx.Println("Use '/task list' to see all tasks, or '/task <id>' to inspect a specific task.")
			return nil
		}
		t, err := ctx.TaskDetails(taskID)
		if err != nil {
			return fmt.Errorf("loading active task %s: %w", taskID, err)
		}
		printTask(ctx, t)
		return nil
	}

	arg := strings.TrimSpace(args[0])
	if arg == "list" {
		tasks, err := ctx.ListTasks()
		if err != nil {
			return fmt.Errorf("listing tasks: %w", err)
		}
		if len(tasks) == 0 {
			ctx.Println("No tasks found.")
			return nil
		}
		ctx.Println("Tasks (%d):", len(tasks))
		activeID := ctx.TaskID()
		for _, t := range tasks {
			mark := " "
			if t.ID == activeID {
				mark = "*"
			}
			ctx.Println(" %s %s  [%s]  %s", mark, t.ID, t.Status, t.Title)
		}
		return nil
	}

	t, err := ctx.TaskDetails(arg)
	if err != nil {
		return fmt.Errorf("loading task %s: %w", arg, err)
	}
	printTask(ctx, t)
	return nil
}

func printTask(ctx command.Context, t *task.PersistentTask) {
	if t == nil {
		return
	}
	ctx.Println("Task:        %s", t.ID)
	ctx.Println("Title:       %s", t.Title)
	if t.Objective != "" {
		ctx.Println("Objective:   %s", t.Objective)
	}
	ctx.Println("Status:      %s", t.Status)
	if t.ActiveStepID != "" {
		ctx.Println("Active Step: %s", t.ActiveStepID)
	}
	if t.ActiveRunID != "" {
		ctx.Println("Active Run:  %s", t.ActiveRunID)
	}
	iterBudget := "unlimited"
	if t.Budget.MaxIterations > 0 {
		iterBudget = fmt.Sprintf("%d", t.Budget.MaxIterations)
	}
	runBudget := "unlimited"
	if t.Budget.MaxRuns > 0 {
		runBudget = fmt.Sprintf("%d", t.Budget.MaxRuns)
	}
	ctx.Println("Budget:      iterations %d/%s, runs %d/%s, ceiling %d stalls",
		t.Usage.TotalIterations, iterBudget, t.Usage.TotalRuns, runBudget, t.Budget.EffectiveMaxMacroStalls())

	if len(t.Steps) > 0 {
		ctx.Println("Steps (%d):", len(t.Steps))
		for i, s := range t.Steps {
			mark := " "
			if s.ID == t.ActiveStepID {
				mark = "*"
			}
			ctx.Println(" %s[%d] %s (%s, %s): %s", mark, i+1, s.ID, s.Intent, s.Status, s.Title)
		}
	}
	if len(t.Steering) > 0 {
		pending := 0
		for _, s := range t.Steering {
			if s.Status == task.SteeringPending {
				pending++
			}
		}
		ctx.Println("Steering:    %d directives (%d pending)", len(t.Steering), pending)
	}
	if t.Status == task.TaskBlocked {
		ctx.Println("Notice:      Task is blocked due to macro-stall ceiling. Rearm required to continue.")
	}
}
