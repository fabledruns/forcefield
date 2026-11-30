//go:build linux

package process

import (
	"errors"
	"os/exec"
	"runtime"
	"syscall"
)

// configurePlatform sets Linux Pdeathsig = SIGKILL so the direct child is
// terminated if the spawning parent thread exits. Pdeathsig does not reach
// grandchildren; process.Kill reaches the wider tree by signalling the process
// group.
//
// Kernel delivery is covered by TestPdeathsigDeliveredWhenParentThreadExits,
// which terminates the spawning OS thread and asserts the child dies from
// SIGKILL. TestConfigureLinuxPdeathsig covers the attribute wiring.
func configurePlatform(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Pdeathsig = syscall.SIGKILL
}

// Start launches cmd with the calling goroutine locked to its OS thread on Linux
// so Pdeathsig binds deterministically during fork/exec, with guaranteed unlock.
func Start(cmd *exec.Cmd) error {
	if cmd == nil {
		return errors.New("process.Start: nil cmd")
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	return cmd.Start()
}
