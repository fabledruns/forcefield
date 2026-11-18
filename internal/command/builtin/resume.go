package builtin

import (
	"errors"
	"fmt"
	"strings"

	"forcefield/internal/command"
)

// Resume is the /resume command. It resumes execution of a paused or yielding task.
type Resume struct{}

// NewResume returns a ready-to-register /resume command.
func NewResume() *Resume { return &Resume{} }

func (Resume) Name() string        { return "resume" }
func (Resume) Aliases() []string   { return nil }
func (Resume) Description() string { return "Resume execution of a paused or yielding task." }
func (Resume) Usage() string       { return "/resume [task-id]" }

func (Resume) Execute(ctx command.Context, args []string) error {
	if len(args) > 1 {
		return errors.New("usage: /resume [task-id]")
	}
	if len(args) == 1 {
		taskID := strings.TrimSpace(args[0])
		if taskID == "" {
			return errors.New("usage: /resume [task-id]")
		}
		if err := ctx.BindTask(taskID); err != nil {
			return fmt.Errorf("binding task %s: %w", taskID, err)
		}
	}
	return ctx.ResumeTask()
}
