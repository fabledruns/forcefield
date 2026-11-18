package builtin

import (
	"errors"
	"strings"

	"forcefield/internal/command"
)

// Steer is the /steer command. It enqueues an operator directive into the
// active task's durable steering queue.
type Steer struct{}

// NewSteer returns a ready-to-register /steer command.
func NewSteer() *Steer { return &Steer{} }

func (Steer) Name() string        { return "steer" }
func (Steer) Aliases() []string   { return nil }
func (Steer) Description() string { return "Enqueue a steering directive for the active task." }
func (Steer) Usage() string       { return "/steer <directive>" }

func (Steer) Execute(ctx command.Context, args []string) error {
	if len(args) == 0 {
		return errors.New("usage: /steer <directive>")
	}
	directive := strings.TrimSpace(strings.Join(args, " "))
	if directive == "" {
		return errors.New("directive cannot be empty")
	}
	rec, err := ctx.SteerTask(directive)
	if err != nil {
		return err
	}
	ctx.Println("Steering directive enqueued (%s): %s", rec.ID, rec.Directive)
	return nil
}
