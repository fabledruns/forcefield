//go:build !linux

package process

import (
	"errors"
	"os/exec"
)

// Start launches cmd. On Linux, Start binds the calling OS thread around cmd.Start
// for Pdeathsig safety; on non-Linux platforms it delegates directly to cmd.Start.
func Start(cmd *exec.Cmd) error {
	if cmd == nil {
		return errors.New("process.Start: nil cmd")
	}
	return cmd.Start()
}
