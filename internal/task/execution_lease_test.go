package task_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"forcefield/internal/task"
)

// TestExecutionLeaseSubprocessHelper is executed in child processes for cross-process locking tests.
func TestExecutionLeaseSubprocessHelper(t *testing.T) {
	if os.Getenv("FORCEFIELD_LEASE_HELPER") != "1" {
		return
	}

	args := os.Args
	splitIdx := -1
	for i, arg := range args {
		if arg == "--" {
			splitIdx = i
			break
		}
	}
	if splitIdx == -1 || len(args) < splitIdx+5 {
		fmt.Fprintln(os.Stderr, "invalid helper arguments")
		os.Exit(2)
	}

	dir := args[splitIdx+1]
	taskID := args[splitIdx+2]
	runID := args[splitIdx+3]
	action := args[splitIdx+4]

	store := task.NewStore(dir)

	switch action {
	case "lease-and-wait":
		lease, err := store.TryAcquireExecutionLease(taskID, runID)
		if err != nil {
			fmt.Fprintf(os.Stdout, "ERROR: %v\n", err)
			os.Exit(1)
		}
		// Notify parent that lease is held
		fmt.Fprintln(os.Stdout, "LEASED")
		// Wait for parent signal on stdin to release
		buf := make([]byte, 1)
		_, _ = os.Stdin.Read(buf)
		_ = lease.Release()
		fmt.Fprintln(os.Stdout, "RELEASED")
		os.Exit(0)

	case "lease-and-exit":
		lease, err := store.TryAcquireExecutionLease(taskID, runID)
		if err != nil {
			fmt.Fprintf(os.Stdout, "ERROR: %v\n", err)
			os.Exit(1)
		}
		_ = lease // Intentionally unreleased in Go before exiting
		fmt.Fprintln(os.Stdout, "LEASED")
		os.Exit(0)

	case "try-lease":
		lease, err := store.TryAcquireExecutionLease(taskID, runID)
		if err != nil {
			fmt.Fprintln(os.Stdout, "CONTENDED")
			os.Exit(1)
		}
		_ = lease.Release()
		fmt.Fprintln(os.Stdout, "ACQUIRED")
		os.Exit(0)

	case "start-run-and-wait":
		lease, _, err := store.StartRun(context.Background(), taskID, runID, task.LockOptions{Timeout: 2 * time.Second})
		if err != nil {
			fmt.Fprintf(os.Stdout, "ERROR: %v\n", err)
			os.Exit(1)
		}
		fmt.Fprintln(os.Stdout, "RUN_STARTED")
		// Wait for parent signal on stdin to release
		buf := make([]byte, 1)
		_, _ = os.Stdin.Read(buf)
		_, _ = store.FinishRun(context.Background(), lease, task.RunYieldedBudget, 6, "normal budget yield")
		_ = lease.Release()
		fmt.Fprintln(os.Stdout, "RUN_FINISHED")
		os.Exit(0)

	case "sleep-child":
		// Child spawned to test handle inheritance; sleeps then exits
		time.Sleep(3 * time.Second)
		os.Exit(0)

	case "lease-spawn-child-and-exit":
		lease, err := store.TryAcquireExecutionLease(taskID, runID)
		if err != nil {
			fmt.Fprintf(os.Stdout, "ERROR: %v\n", err)
			os.Exit(1)
		}
		_ = lease // will be closed by process exit

		// Spawn a child process running sleep-child
		child := exec.Command(os.Args[0], "-test.run=TestExecutionLeaseSubprocessHelper", "--", dir, taskID, runID, "sleep-child")
		child.Env = append(os.Environ(), "FORCEFIELD_LEASE_HELPER=1")
		if err := child.Start(); err != nil {
			fmt.Fprintf(os.Stdout, "CHILD_START_ERROR: %v\n", err)
			os.Exit(2)
		}
		// Notify parent that lease is held and child is spawned
		fmt.Fprintf(os.Stdout, "LEASED_AND_SPAWNED:%d\n", child.Process.Pid)
		// Exit immediately while child is still sleeping
		os.Exit(0)

	default:
		fmt.Fprintf(os.Stderr, "unknown helper action %q\n", action)
		os.Exit(2)
	}
}

func startLeaseHelper(t *testing.T, dir, taskID, runID, action string) (*exec.Cmd, io.WriteCloser, *bufio.Reader) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=TestExecutionLeaseSubprocessHelper", "--", dir, taskID, runID, action)
	cmd.Env = append(os.Environ(), "FORCEFIELD_LEASE_HELPER=1")

	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	cmd.Stderr = os.Stderr

	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}

	reader := bufio.NewReader(stdoutPipe)
	return cmd, stdinPipe, reader
}

func readHelperLine(t *testing.T, reader *bufio.Reader, timeout time.Duration) string {
	t.Helper()
	type res struct {
		line string
		err  error
	}
	ch := make(chan res, 1)
	go func() {
		line, err := reader.ReadString('\n')
		ch <- res{line: strings.TrimSpace(line), err: err}
	}()

	select {
	case r := <-ch:
		if r.err != nil && r.line == "" {
			t.Fatalf("failed reading line from helper: %v", r.err)
		}
		return r.line
	case <-time.After(timeout):
		t.Fatalf("timeout after %v waiting for helper line", timeout)
		return ""
	}
}

// TestExecutionLease_ExclusiveCrossProcess verifies that two independent processes
// cannot acquire the execution lease concurrently on the same task.
func TestExecutionLease_ExclusiveCrossProcess(t *testing.T) {
	dir := t.TempDir()
	taskID := "task-cross-proc"
	store := task.NewStore(dir)

	// Process 1 acquires lease and waits
	cmd1, stdin1, reader1 := startLeaseHelper(t, dir, taskID, "run-1", "lease-and-wait")
	defer func() {
		_ = stdin1.Close()
		_ = cmd1.Wait()
	}()

	line1 := readHelperLine(t, reader1, 5*time.Second)
	if line1 != "LEASED" {
		t.Fatalf("process 1 failed to acquire lease: %s", line1)
	}

	// Process 2 attempts non-blocking lease acquisition; must fail with ErrExecutionLeaseHeld
	_, err := store.TryAcquireExecutionLease(taskID, "run-2")
	if err == nil {
		t.Fatal("expected process 2 to fail acquiring lease while held by process 1")
	}
	if !errors.Is(err, task.ErrExecutionLeaseHeld) {
		t.Fatalf("expected ErrExecutionLeaseHeld, got: %v", err)
	}
	var lockErr *task.TaskLockError
	if errors.As(err, &lockErr) {
		if lockErr.Diagnostic.RunID != "run-1" {
			t.Errorf("diagnostic RunID = %q, want run-1", lockErr.Diagnostic.RunID)
		}
		if lockErr.Diagnostic.PID != cmd1.Process.Pid {
			t.Errorf("diagnostic PID = %d, want %d", lockErr.Diagnostic.PID, cmd1.Process.Pid)
		}
	} else {
		t.Fatalf("expected *task.TaskLockError, got %T: %v", err, err)
	}

	// Release Process 1
	_, _ = stdin1.Write([]byte("x"))
	lineRelease := readHelperLine(t, reader1, 5*time.Second)
	if lineRelease != "RELEASED" {
		t.Fatalf("process 1 failed to release: %s", lineRelease)
	}
	_ = cmd1.Wait()

	// Process 2 now succeeds
	lease2, err := store.TryAcquireExecutionLease(taskID, "run-2")
	if err != nil {
		t.Fatalf("process 2 failed to acquire lease after release: %v", err)
	}
	defer lease2.Release()
	if lease2.RunID() != "run-2" {
		t.Errorf("lease2 RunID = %q, want run-2", lease2.RunID())
	}
}

// TestExecutionLease_ReleaseOnProcessTermination verifies that if a process terminates
// without calling Release(), the OS kernel automatically releases the execution lock.
func TestExecutionLease_ReleaseOnProcessTermination(t *testing.T) {
	dir := t.TempDir()
	taskID := "task-proc-term"
	store := task.NewStore(dir)

	// Process 1 acquires lease and exits without releasing
	cmd1, stdin1, reader1 := startLeaseHelper(t, dir, taskID, "run-crash", "lease-and-exit")
	_ = stdin1.Close()

	line := readHelperLine(t, reader1, 5*time.Second)
	if line != "LEASED" {
		t.Fatalf("helper failed to acquire lease: %s", line)
	}
	if err := cmd1.Wait(); err != nil {
		t.Fatalf("helper exited with error: %v", err)
	}

	// Parent process must now be able to acquire the lease immediately
	lease, err := store.TryAcquireExecutionLease(taskID, "run-survivor")
	if err != nil {
		t.Fatalf("failed to acquire lease after child process termination: %v", err)
	}
	defer lease.Release()
	if lease.RunID() != "run-survivor" {
		t.Errorf("lease RunID = %q, want run-survivor", lease.RunID())
	}
}

// TestExecutionLease_StaleActiveRunReconciliation verifies that when a new runner acquires
// the execution lease, any stale unclosed ActiveRunID is reconciled to RunInterrupted.
func TestExecutionLease_StaleActiveRunReconciliation(t *testing.T) {
	dir := t.TempDir()
	taskID := "task-stale-reconcile"
	store := task.NewStore(dir)

	// Create task with an unclosed crashed run
	pt := task.NewTaskWithID(taskID, "Stale Run Task", "Objective")
	crashedRunID := "crashed-run-123"
	pt.ActiveRunID = crashedRunID
	pt.Status = task.TaskRunning
	pt.Runs = []task.TaskRunRecord{
		{
			RunID:       crashedRunID,
			StartedAt:   time.Now().Add(-5 * time.Minute),
			StartStepID: "step-1",
		},
	}
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	// New runner calls StartRun with new run ID
	newRunID := "new-run-456"
	lease, updatedTask, err := store.StartRun(context.Background(), taskID, newRunID, task.LockOptions{Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("StartRun failed: %v", err)
	}
	defer lease.Release()

	// Verify updated in-memory task
	if updatedTask.ActiveRunID != newRunID {
		t.Errorf("ActiveRunID = %q, want %q", updatedTask.ActiveRunID, newRunID)
	}
	if len(updatedTask.Runs) != 2 {
		t.Fatalf("len(Runs) = %d, want 2", len(updatedTask.Runs))
	}
	crashed := updatedTask.Runs[0]
	if crashed.Outcome != task.RunInterrupted {
		t.Errorf("crashed run outcome = %q, want %q", crashed.Outcome, task.RunInterrupted)
	}
	if crashed.ExitCode != 2 {
		t.Errorf("crashed run exit code = %d, want 2", crashed.ExitCode)
	}
	if crashed.CompletedAt.IsZero() {
		t.Error("expected non-zero CompletedAt on reconciled crashed run")
	}

	// Verify newly active run record
	newRun := updatedTask.Runs[1]
	if newRun.RunID != newRunID {
		t.Errorf("new run ID = %q, want %q", newRun.RunID, newRunID)
	}
	if !newRun.CompletedAt.IsZero() {
		t.Error("expected zero CompletedAt on newly started run")
	}

	// Verify task on disk matches
	diskTask, err := store.Load(taskID)
	if err != nil {
		t.Fatalf("load task from disk: %v", err)
	}
	if diskTask.ActiveRunID != newRunID {
		t.Errorf("disk ActiveRunID = %q, want %q", diskTask.ActiveRunID, newRunID)
	}
	if diskTask.Runs[0].Outcome != task.RunInterrupted {
		t.Errorf("disk crashed run outcome = %q, want %q", diskTask.Runs[0].Outcome, task.RunInterrupted)
	}
}

// TestExecutionLease_NoStaleReconciliationWhenActiveRunnerHoldsLease verifies that
// if an active runner currently owns the execution lease, a competing process cannot
// acquire ownership or mutate/reconcile the active run.
func TestExecutionLease_NoStaleReconciliationWhenActiveRunnerHoldsLease(t *testing.T) {
	dir := t.TempDir()
	taskID := "task-active-no-reconcile"
	store := task.NewStore(dir)

	// Initialize task
	pt := task.NewTaskWithID(taskID, "Active Task", "Objective")
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	// Process 1 starts run-1 and holds the lease
	cmd1, stdin1, reader1 := startLeaseHelper(t, dir, taskID, "run-1", "start-run-and-wait")
	defer func() {
		_ = stdin1.Close()
		_ = cmd1.Wait()
	}()

	line1 := readHelperLine(t, reader1, 5*time.Second)
	if line1 != "RUN_STARTED" {
		t.Fatalf("helper failed to start run: %s", line1)
	}

	// Process 2 attempts to call StartRun; must be rejected with ErrExecutionLeaseHeld
	_, _, err := store.StartRun(context.Background(), taskID, "run-2", task.LockOptions{Timeout: 0})
	if err == nil {
		t.Fatal("expected StartRun by process 2 to fail while process 1 holds lease")
	}
	if !errors.Is(err, task.ErrExecutionLeaseHeld) {
		t.Fatalf("expected ErrExecutionLeaseHeld, got: %v", err)
	}

	// Verify task state on disk: run-1 must still be active and NOT marked interrupted
	diskTask, err := store.Load(taskID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}
	if diskTask.ActiveRunID != "run-1" {
		t.Errorf("ActiveRunID = %q, want run-1", diskTask.ActiveRunID)
	}
	if len(diskTask.Runs) != 1 {
		t.Fatalf("len(Runs) = %d, want 1", len(diskTask.Runs))
	}
	if !diskTask.Runs[0].CompletedAt.IsZero() {
		t.Errorf("active run CompletedAt was prematurely set: %v", diskTask.Runs[0].CompletedAt)
	}
	if diskTask.Runs[0].Outcome != "" {
		t.Errorf("active run Outcome was prematurely set: %v", diskTask.Runs[0].Outcome)
	}

	// Settle process 1 cleanly
	_, _ = stdin1.Write([]byte("x"))
	lineEnd := readHelperLine(t, reader1, 5*time.Second)
	if lineEnd != "RUN_FINISHED" {
		t.Fatalf("process 1 failed to finish run: %s", lineEnd)
	}
	_ = cmd1.Wait()
}

// TestExecutionLease_ConcurrentTaskInspection verifies that while a runner holds the execution
// lease (<task-id>.run.lock), concurrent callers can freely inspect task state (Load, List,
// AcquireLock) without blocking or lock contention.
func TestExecutionLease_ConcurrentTaskInspection(t *testing.T) {
	dir := t.TempDir()
	taskID := "task-concurrent-inspect"
	store := task.NewStore(dir)

	// Initialize task
	pt := task.NewTaskWithID(taskID, "Inspection Task", "Objective")
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	// Process 1 acquires execution lease
	cmd1, stdin1, reader1 := startLeaseHelper(t, dir, taskID, "run-1", "lease-and-wait")
	defer func() {
		_ = stdin1.Close()
		_ = cmd1.Wait()
	}()

	line1 := readHelperLine(t, reader1, 5*time.Second)
	if line1 != "LEASED" {
		t.Fatalf("helper failed to acquire lease: %s", line1)
	}

	// 1. Concurrent Load must succeed immediately
	loaded, err := store.Load(taskID)
	if err != nil {
		t.Fatalf("concurrent Load failed: %v", err)
	}
	if loaded.ID != taskID {
		t.Errorf("loaded ID = %q, want %q", loaded.ID, taskID)
	}

	// 2. Concurrent List must succeed immediately
	all, err := store.List()
	if err != nil {
		t.Fatalf("concurrent List failed: %v", err)
	}
	if len(all) != 1 || all[0].ID != taskID {
		t.Fatalf("unexpected List result: %+v", all)
	}

	// 3. Concurrent Tier 1 data lock acquisition must succeed immediately
	dataLock, err := store.TryAcquireLock(taskID)
	if err != nil {
		t.Fatalf("concurrent data lock acquisition failed: %v", err)
	}
	_ = dataLock.Release()

	// Release Process 1
	_, _ = stdin1.Write([]byte("x"))
	_ = readHelperLine(t, reader1, 5*time.Second)
	_ = cmd1.Wait()
}

// TestExecutionLease_ChildProcessHandleInheritance verifies that child processes spawned
// by the runner cannot accidentally inherit the lock handle and extend its lifetime.
func TestExecutionLease_ChildProcessHandleInheritance(t *testing.T) {
	dir := t.TempDir()
	taskID := "task-handle-inherit"
	store := task.NewStore(dir)

	// Process 1 acquires lease, spawns sleeping child, and exits immediately
	cmd1, stdin1, reader1 := startLeaseHelper(t, dir, taskID, "run-parent", "lease-spawn-child-and-exit")
	_ = stdin1.Close()

	line := readHelperLine(t, reader1, 5*time.Second)
	if !strings.HasPrefix(line, "LEASED_AND_SPAWNED:") {
		t.Fatalf("unexpected output from helper: %s", line)
	}
	var childPID int
	_, _ = fmt.Sscanf(line, "LEASED_AND_SPAWNED:%d", &childPID)
	if childPID > 0 {
		if childProc, err := os.FindProcess(childPID); err == nil {
			defer func() { _ = childProc.Kill() }()
		}
	}

	// Ensure parent process has exited
	if err := cmd1.Wait(); err != nil {
		t.Fatalf("parent helper exited with error: %v", err)
	}

	// The child process is still sleeping in background.
	// Because handle inheritance was disabled, the lock was released when the parent exited!
	// The parent test process MUST be able to acquire the lease immediately.
	lease, err := store.TryAcquireExecutionLease(taskID, "run-immediate-successor")
	if err != nil {
		t.Fatalf("failed to acquire lease while child process %d is still running (handle was leaked!): %v", childPID, err)
	}
	defer lease.Release()

	if lease.RunID() != "run-immediate-successor" {
		t.Errorf("lease RunID = %q, want run-immediate-successor", lease.RunID())
	}
}

// TestExecutionLease_TimeoutAndFailure verifies timeout and parameter validation.
func TestExecutionLease_TimeoutAndFailure(t *testing.T) {
	dir := t.TempDir()
	taskID := "task-timeout"
	store := task.NewStore(dir)

	// Process 1 holds lease
	cmd1, stdin1, reader1 := startLeaseHelper(t, dir, taskID, "run-1", "lease-and-wait")
	defer func() {
		_ = stdin1.Close()
		_ = cmd1.Wait()
	}()

	line1 := readHelperLine(t, reader1, 5*time.Second)
	if line1 != "LEASED" {
		t.Fatalf("helper failed to acquire lease: %s", line1)
	}

	// Acquisition with short timeout must time out
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err := store.AcquireExecutionLease(ctx, taskID, "run-2", task.LockOptions{
		Timeout:      150 * time.Millisecond,
		PollInterval: 20 * time.Millisecond,
	})
	if err == nil {
		t.Fatal("expected timeout acquiring execution lease")
	}
	if !errors.Is(err, task.ErrLeaseTimeout) && !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected ErrLeaseTimeout or DeadlineExceeded, got: %v", err)
	}

	// Empty run ID fails closed
	_, err = store.TryAcquireExecutionLease(taskID, "")
	if err == nil {
		t.Fatal("expected error on empty run ID")
	}

	// Invalid task ID fails closed
	_, err = store.TryAcquireExecutionLease("../invalid", "run-1")
	if err == nil {
		t.Fatal("expected error on invalid task ID")
	}
}

// TestExecutionLease_FinishRunLifecycle verifies the normal StartRun -> FinishRun -> Release sequence.
func TestExecutionLease_FinishRunLifecycle(t *testing.T) {
	dir := t.TempDir()
	taskID := "task-finish-lifecycle"
	store := task.NewStore(dir)

	pt := task.NewTaskWithID(taskID, "Lifecycle Task", "Objective")
	pt.ActiveStepID = "step-1"
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	runID := "run-lifecycle-1"
	lease, startedTask, err := store.StartRun(context.Background(), taskID, runID, task.LockOptions{Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("StartRun failed: %v", err)
	}
	defer lease.Release()

	if startedTask.Status != task.TaskRunning {
		t.Errorf("task status = %q, want %q", startedTask.Status, task.TaskRunning)
	}
	if startedTask.ActiveRunID != runID {
		t.Errorf("active run ID = %q, want %q", startedTask.ActiveRunID, runID)
	}

	// Finish run with RunCompleted and ExitOK (0)
	finishedTask, err := store.FinishRun(context.Background(), lease, task.RunCompleted, 0, "all steps verified")
	if err != nil {
		t.Fatalf("FinishRun failed: %v", err)
	}

	if finishedTask.ActiveRunID != "" {
		t.Errorf("ActiveRunID after finish = %q, want empty", finishedTask.ActiveRunID)
	}
	if finishedTask.Status != task.TaskComplete {
		t.Errorf("task status after finish = %q, want %q", finishedTask.Status, task.TaskComplete)
	}
	if len(finishedTask.Runs) != 1 {
		t.Fatalf("len(Runs) = %d, want 1", len(finishedTask.Runs))
	}
	rec := finishedTask.Runs[0]
	if rec.Outcome != task.RunCompleted {
		t.Errorf("outcome = %q, want %q", rec.Outcome, task.RunCompleted)
	}
	if rec.ExitCode != 0 {
		t.Errorf("exit code = %d, want 0", rec.ExitCode)
	}
	if rec.CompletedAt.IsZero() {
		t.Error("expected non-zero CompletedAt on finished run")
	}

	// Verify lease is still valid until explicitly released
	if !lease.IsValid() {
		t.Error("lease was prematurely invalidated by FinishRun; caller must control lease release")
	}

	// Release lease
	if err := lease.Release(); err != nil {
		t.Fatalf("release lease failed: %v", err)
	}
	if lease.IsValid() {
		t.Error("lease should be invalid after Release()")
	}
}
