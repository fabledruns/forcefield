//go:build linux

package process

import (
	"errors"
	"os"
	"os/exec"
	"runtime"
	"syscall"
	"testing"
	"time"
)

func TestConfigureLinuxPdeathsig(t *testing.T) {
	cmd := exec.Command("/bin/true")
	Configure(cmd)
	if cmd.SysProcAttr == nil {
		t.Fatal("SysProcAttr is nil after Configure")
	}
	if !cmd.SysProcAttr.Setpgid {
		t.Fatal("Setpgid = false, want true")
	}
	if cmd.SysProcAttr.Pdeathsig != syscall.SIGKILL {
		t.Fatalf("Pdeathsig = %v, want SIGKILL", cmd.SysProcAttr.Pdeathsig)
	}
}

// TestPdeathsigDeliveredWhenParentThreadExits verifies actual kernel delivery,
// not just that SysProcAttr.Pdeathsig is populated. Linux delivers Pdeathsig
// when the parent *thread* that created the child exits. A goroutine that
// returns from runtime.LockOSThread without unlocking causes the runtime to
// terminate its OS thread, which must make the kernel SIGKILL the child.
func TestPdeathsigDeliveredWhenParentThreadExits(t *testing.T) {
	sleepPath, err := exec.LookPath("sleep")
	if err != nil {
		t.Skipf("sleep not available: %v", err)
	}

	cmd := exec.Command(sleepPath, "30")
	Configure(cmd)

	started := make(chan error, 1)
	pinnedMain := make(chan bool, 1)
	releaseMain := make(chan struct{})

	// Start the child from a goroutine locked to a non-main OS thread.
	// Pdeathsig binds to the thread that calls fork/exec, and the Go runtime
	// wedges (does not exit) its main thread, so a child forked from m0 would
	// never observe thread death. If the first attempt lands on m0, hold that
	// thread pinned while a second attempt runs on a different thread.
	startOnLockedThread := func() {
		runtime.LockOSThread()
		if syscall.Gettid() == os.Getpid() {
			pinnedMain <- true
			<-releaseMain
			runtime.UnlockOSThread()
			return
		}
		pinnedMain <- false
		if err := cmd.Start(); err != nil {
			started <- err
			runtime.UnlockOSThread()
			return
		}
		started <- nil
		// Deliberately no UnlockOSThread: Go terminates the underlying OS
		// thread when a locked goroutine exits, which is the event that
		// triggers Pdeathsig delivery.
		runtime.Goexit()
	}

	go startOnLockedThread()
	if <-pinnedMain {
		go startOnLockedThread()
		<-pinnedMain
	}
	if err := <-started; err != nil {
		close(releaseMain)
		t.Fatalf("starting sleep: %v", err)
	}
	close(releaseMain)

	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()

	select {
	case err := <-waitCh:
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			t.Fatalf("Wait() = %v, want *exec.ExitError from SIGKILL", err)
		}
		status, ok := exitErr.Sys().(syscall.WaitStatus)
		if !ok {
			t.Fatalf("WaitStatus type = %T, want syscall.WaitStatus", exitErr.Sys())
		}
		if !status.Signaled() || status.Signal() != syscall.SIGKILL {
			t.Fatalf("child status = %v, want signaled with SIGKILL", status)
		}
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		<-waitCh
		t.Fatal("child was not killed after parent OS thread exited (Pdeathsig not delivered)")
	}
}

func TestStartLinuxLockOSThreadUnlocksOnErrorAndSuccess(t *testing.T) {
	if err := Start(nil); err == nil {
		t.Fatal("Start(nil) = nil, want error")
	}

	missing := exec.Command("/nonexistent-forcefield-binary-15a")
	Configure(missing)
	if err := Start(missing); err == nil {
		t.Fatal("Start(nonexistent) = nil, want error")
	}

	okCmd := exec.Command("/bin/true")
	Configure(okCmd)
	if err := Start(okCmd); err != nil {
		t.Fatalf("Start(/bin/true): %v", err)
	}
	if err := okCmd.Wait(); err != nil {
		t.Fatalf("Wait(/bin/true): %v", err)
	}
}
