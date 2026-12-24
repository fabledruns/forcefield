//go:build !windows && !linux

package process

import "os/exec"

func configurePlatform(cmd *exec.Cmd) {}
