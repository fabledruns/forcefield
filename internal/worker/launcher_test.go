package worker

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

func TestWorkerHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_WORKER_HELPER") != "1" {
		return
	}
	mode := os.Getenv("GO_WORKER_HELPER_MODE")
	switch mode {
	case "crash_after_ready":
		_ = RunStdio(context.Background(), StdioConfig{
			Stdin:  os.Stdin,
			Stdout: os.Stdout,
			Stderr: os.Stderr,
			PID:    os.Getpid(),
			Handler: func(ctx context.Context, _ FencingHeader, req ExecutePayload) ResultPayload {
				fmt.Fprintln(os.Stderr, "fatal worker crash diagnostic")
				os.Exit(42)
				return ResultPayload{}
			},
		})
	case "hang_on_shutdown":
		// Ignore stdin completely so MsgShutdown times out and launcher kills the process.
		fmt.Fprintln(os.Stderr, "hanging worker started")
		time.Sleep(30 * time.Second)
	case "stderr_flood":
		fmt.Fprint(os.Stderr, strings.Repeat("x", 1024))
		fmt.Fprint(os.Stderr, "TAIL_MARKER")
		_ = RunStdio(context.Background(), StdioConfig{
			Stdin:  os.Stdin,
			Stdout: os.Stdout,
			Stderr: os.Stderr,
			PID:    os.Getpid(),
		})
	default:
		err := RunStdio(context.Background(), StdioConfig{
			Stdin:  os.Stdin,
			Stdout: os.Stdout,
			Stderr: os.Stderr,
			PID:    os.Getpid(),
			Handler: func(ctx context.Context, f FencingHeader, req ExecutePayload) ResultPayload {
				if req.StepID == "cancel-step" {
					<-ctx.Done()
					return ResultPayload{StepID: req.StepID, Success: false, Error: "cancelled", ExitCode: 1}
				}
				return ResultPayload{StepID: req.StepID, Success: true, Summary: "helper-ok:" + f.WorkerID, ExitCode: 0}
			},
		})
		if err != nil {
			os.Exit(1)
		}
	}
	os.Exit(0)
}

func helperLaunchConfig(mode string) LaunchConfig {
	env := append(os.Environ(),
		"GO_WANT_WORKER_HELPER=1",
		"GO_WORKER_HELPER_MODE="+mode,
	)
	return LaunchConfig{
		BinaryPath:    os.Args[0],
		Args:          []string{"-test.run=TestWorkerHelperProcess"},
		Env:           env,
		StderrLimit:   256,
		ShutdownGrace: 300 * time.Millisecond,
	}
}

func TestLauncher_GracefulLifecycle(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	mw, err := Launch(ctx, helperLaunchConfig("normal"))
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	if mw.PID() <= 0 {
		t.Fatalf("expected valid PID, got %d", mw.PID())
	}

	f := validFencing()
	bound, _, err := mw.Client.Handshake(ctx, f, HelloPayload{AgentType: "coding"})
	if err != nil {
		_ = mw.Shutdown(context.Background(), "cleanup")
		t.Fatalf("Handshake: %v", err)
	}
	if bound.PID != mw.PID() {
		t.Fatalf("bound PID %d != spawned PID %d", bound.PID, mw.PID())
	}

	if _, err := mw.Client.Ping(ctx, time.Now().Unix()); err != nil {
		_ = mw.Shutdown(context.Background(), "cleanup")
		t.Fatalf("Ping: %v", err)
	}

	res, err := mw.Client.Execute(ctx, ExecutePayload{StepID: "step-subproc"})
	if err != nil || !res.Success || !strings.Contains(res.Summary, "helper-ok:") {
		_ = mw.Shutdown(context.Background(), "cleanup")
		t.Fatalf("Execute: res=%+v err=%v stderr=%q", res, err, mw.Stderr())
	}

	if err := mw.Shutdown(ctx, "done"); err != nil {
		t.Fatalf("Shutdown: %v (stderr=%q)", err, mw.Stderr())
	}
	select {
	case <-mw.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("mw.Done() not closed after Shutdown")
	}
}

func TestLauncher_ForcedKillOnUnresponsiveWorker(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	mw, err := Launch(ctx, helperLaunchConfig("hang_on_shutdown"))
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}

	shutCtx, shutCancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer shutCancel()
	err = mw.Shutdown(shutCtx, "stop")
	if err == nil {
		t.Fatal("expected shutdown timeout/kill error for unresponsive worker")
	}
	select {
	case <-mw.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("unresponsive worker was not reaped after forced kill")
	}
}

func TestLauncher_CrashReapingAndBoundedStderr(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	mw, err := Launch(ctx, helperLaunchConfig("crash_after_ready"))
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}

	if _, _, err := mw.Client.Handshake(ctx, validFencing(), HelloPayload{}); err != nil {
		_ = mw.Shutdown(context.Background(), "cleanup")
		t.Fatalf("Handshake: %v", err)
	}

	_, execErr := mw.Client.Execute(ctx, ExecutePayload{StepID: "boom"})
	if execErr == nil {
		t.Fatal("expected error when worker crashes during Execute")
	}
	select {
	case <-mw.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("crashed worker was not reaped")
	}
	if !strings.Contains(mw.Stderr(), "fatal worker crash diagnostic") {
		t.Fatalf("expected crash stderr diagnostic, got %q", mw.Stderr())
	}

	// Bounded stderr keeps tail when output exceeds limit.
	mw2, err := Launch(ctx, helperLaunchConfig("stderr_flood"))
	if err != nil {
		t.Fatalf("Launch stderr_flood: %v", err)
	}
	_, _, _ = mw2.Client.Handshake(ctx, validFencing(), HelloPayload{})
	_ = mw2.Shutdown(ctx, "done")
	gotStderr := mw2.Stderr()
	if len(gotStderr) > 256 {
		t.Fatalf("stderr exceeded cap: len=%d > 256", len(gotStderr))
	}
	if !strings.Contains(gotStderr, "TAIL_MARKER") {
		t.Fatalf("expected tail marker preserved in bounded stderr, got %q", gotStderr)
	}
}
