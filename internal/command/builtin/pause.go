package builtin

import (
	"strings"

	"forcefield/internal/command"
)

// Pause is the /pause command. It pauses execution of the active task.
type Pause struct{}

// NewPause returns a ready-to-register /pause command.
func NewPause() *Pause { return &Pause{} }

func (Pause) Name() string        { return "pause" }
func (Pause) Aliases() []string   { return nil }
func (Pause) Description() string { return "Pause execution of the active task." }
func (Pause) Usage() string       { return "/pause [reason]" }

func (Pause) Execute(ctx command.Context, args []string) error {
	reason := "paused by operator via /pause"
	if len(args) > 0 {
		reason = strings.TrimSpace(strings.Join(args, " "))
	}
	if err := ctx.PauseTask(reason); err != nil {
		return err
	}
	ctx.Println("Task paused: %s", reason)
	return nil
}
