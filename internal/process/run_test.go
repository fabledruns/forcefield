package process

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestExitCodeMapping(t *testing.T) {
	if got := exitCode(nil); got != 0 {
		t.Errorf("exitCode(nil) = %d, want 0", got)
	}
	// A signaled process never produced a code: callers (e.g. the
	// supervisor's classifyChildWait) must see -1, not a plausible
	// success or contract code.
	if got := exitCode(&exec.ExitError{}); got != -1 {
		t.Errorf("exitCode(empty ExitError) = %d, want -1", got)
	}
	if got := exitCode(errors.New("boom")); got != -1 {
		t.Errorf("exitCode(generic) = %d, want -1", got)
	}
}

func TestRunDir_HonorsDirectoryAndSupervision(t *testing.T) {
	tempDir := t.TempDir()
	realTemp, err := filepath.EvalSymlinks(tempDir)
	if err == nil {
		tempDir = realTemp
	}

	var exe string
	var args []string
	if runtime.GOOS == "windows" {
		exe = "cmd.exe"
		args = []string{"/c", "cd"}
	} else {
		exe = "pwd"
		args = nil
	}

	var stdout, stderr bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	code, err := RunDir(ctx, tempDir, exe, args, &stdout, &stderr, nil)
	if err != nil {
		t.Fatalf("RunDir failed: %v", err)
	}
	if code != 0 {
		t.Fatalf("RunDir exit code = %d, want 0", code)
	}

	out := strings.TrimSpace(stdout.String())
	if !strings.EqualFold(filepath.Clean(out), filepath.Clean(tempDir)) {
		t.Errorf("RunDir cwd = %q, want %q", out, tempDir)
	}
}
