package task_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"forcefield/internal/task"
)

// TestLockSubprocessHelper is the subprocess helper executed by cross-process tests.
func TestLockSubprocessHelper(t *testing.T) {
	if os.Getenv("FORCEFIELD_LOCK_HELPER") != "1" {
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
	if splitIdx == -1 || len(args) < splitIdx+4 {
		fmt.Fprintln(os.Stderr, "invalid helper arguments")
		os.Exit(2)
	}

	dir := args[splitIdx+1]
	taskID := args[splitIdx+2]
	action := args[splitIdx+3]

	store := task.NewStore(dir)

	switch action {
	case "lock-and-wait":
		lock, err := store.TryAcquireLock(taskID)
		if err != nil {
			fmt.Fprintf(os.Stdout, "ERROR: %v\n", err)
			os.Exit(1)
		}
		// Notify parent that lock is held
		fmt.Fprintln(os.Stdout, "LOCKED")
		// Wait for parent signal on stdin to release
		buf := make([]byte, 1)
		_, _ = os.Stdin.Read(buf)
		_ = lock.Release()
		fmt.Fprintln(os.Stdout, "RELEASED")
		os.Exit(0)

	case "lock-and-exit":
		lock, err := store.TryAcquireLock(taskID)
		if err != nil {
			fmt.Fprintf(os.Stdout, "ERROR: %v\n", err)
			os.Exit(1)
		}
		_ = lock // Intentionally unreleased in Go code before exit
		fmt.Fprintln(os.Stdout, "LOCKED")
		os.Exit(0)

	case "try-lock":
		lock, err := store.TryAcquireLock(taskID)
		if err != nil {
			fmt.Fprintln(os.Stdout, "CONTENDED")
			os.Exit(1)
		}
		_ = lock.Release()
		fmt.Fprintln(os.Stdout, "ACQUIRED")
		os.Exit(0)

	default:
		fmt.Fprintf(os.Stderr, "unknown helper action %q\n", action)
		os.Exit(2)
	}
}

func startLockHelper(t *testing.T, dir, taskID, action string) (*exec.Cmd, io.WriteCloser, *bufio.Reader) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=TestLockSubprocessHelper", "--", dir, taskID, action)
	cmd.Env = append(os.Environ(), "FORCEFIELD_LOCK_HELPER=1")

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
		t.Fatalf("failed to start subprocess: %v", err)
	}

	reader := bufio.NewReader(stdoutPipe)
	return cmd, stdinPipe, reader
}

func readLineWithTimeout(t *testing.T, reader *bufio.Reader, timeout time.Duration) string {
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
		if r.err != nil {
			t.Fatalf("reading from subprocess failed: %v", r.err)
		}
		return r.line
	case <-time.After(timeout):
		t.Fatal("timed out waiting for subprocess output")
		return ""
	}
}

func TestLock_TwoProcesses_SameTask_MutualExclusion(t *testing.T) {
	tempDir := t.TempDir()
	store := task.NewStore(tempDir)
	taskID := "task-mutex"

	// Subprocess 1 acquires lock and holds it
	cmd1, stdin1, reader1 := startLockHelper(t, tempDir, taskID, "lock-and-wait")
	defer func() {
		_ = stdin1.Close()
		_ = cmd1.Wait()
	}()

	out1 := readLineWithTimeout(t, reader1, 5*time.Second)
	if out1 != "LOCKED" {
		t.Fatalf("expected Subprocess 1 to output LOCKED, got: %q", out1)
	}

	// Subprocess 2 tries to acquire the same lock non-blocking
	cmd2, _, reader2 := startLockHelper(t, tempDir, taskID, "try-lock")
	out2 := readLineWithTimeout(t, reader2, 5*time.Second)
	_ = cmd2.Wait()
	if out2 != "CONTENDED" {
		t.Fatalf("expected Subprocess 2 to output CONTENDED, got: %q", out2)
	}

	// Parent process also attempts to acquire in-process
	_, err := store.TryAcquireLock(taskID)
	if err == nil {
		t.Fatal("expected parent acquisition to fail with contention, but succeeded")
	}
	if !errors.Is(err, task.ErrLockContended) {
		t.Fatalf("expected ErrLockContended, got: %v", err)
	}

	var lockErr *task.TaskLockError
	if errors.As(err, &lockErr) {
		if lockErr.Diagnostic.PID != cmd1.Process.Pid {
			t.Errorf("expected diagnostic PID %d, got %d", cmd1.Process.Pid, lockErr.Diagnostic.PID)
		}
	} else {
		t.Errorf("expected error to be *task.TaskLockError, got %T", err)
	}

	// Signal Subprocess 1 to release
	_, _ = stdin1.Write([]byte("\n"))
	outRelease := readLineWithTimeout(t, reader1, 5*time.Second)
	if outRelease != "RELEASED" {
		t.Errorf("expected Subprocess 1 RELEASED, got: %q", outRelease)
	}
	_ = cmd1.Wait()

	// Parent process now acquires lock cleanly
	lock, err := store.TryAcquireLock(taskID)
	if err != nil {
		t.Fatalf("parent failed to acquire lock after Subprocess 1 released: %v", err)
	}
	defer lock.Release()
}

func TestLock_TwoProcesses_DifferentTasks_ConcurrentSuccess(t *testing.T) {
	tempDir := t.TempDir()
	taskA := "task-alpha"
	taskB := "task-beta"

	// Subprocess 1 locks Task A
	cmd1, stdin1, reader1 := startLockHelper(t, tempDir, taskA, "lock-and-wait")
	defer func() {
		_ = stdin1.Close()
		_ = cmd1.Wait()
	}()
	out1 := readLineWithTimeout(t, reader1, 5*time.Second)
	if out1 != "LOCKED" {
		t.Fatalf("Subprocess 1 output: %q", out1)
	}

	// Subprocess 2 locks Task B concurrently
	cmd2, stdin2, reader2 := startLockHelper(t, tempDir, taskB, "lock-and-wait")
	defer func() {
		_ = stdin2.Close()
		_ = cmd2.Wait()
	}()
	out2 := readLineWithTimeout(t, reader2, 5*time.Second)
	if out2 != "LOCKED" {
		t.Fatalf("Subprocess 2 output: %q", out2)
	}

	// Both processes hold different locks simultaneously. Release both.
	_, _ = stdin1.Write([]byte("\n"))
	_, _ = stdin2.Write([]byte("\n"))
	_ = readLineWithTimeout(t, reader1, 5*time.Second)
	_ = readLineWithTimeout(t, reader2, 5*time.Second)
}

func TestLock_ContentionAndTimeout(t *testing.T) {
	tempDir := t.TempDir()
	store := task.NewStore(tempDir)
	taskID := "task-timeout"

	// Subprocess holds lock
	cmd, stdin, reader := startLockHelper(t, tempDir, taskID, "lock-and-wait")
	defer func() {
		_ = stdin.Close()
		_ = cmd.Wait()
	}()
	_ = readLineWithTimeout(t, reader, 5*time.Second)

	// Parent attempts to acquire with bounded timeout
	start := time.Now()
	_, err := store.AcquireLock(context.Background(), taskID, task.LockOptions{
		Timeout:      150 * time.Millisecond,
		PollInterval: 25 * time.Millisecond,
	})
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected timeout error, got nil")
	}
	if !errors.Is(err, task.ErrLockTimeout) {
		t.Fatalf("expected ErrLockTimeout, got: %v", err)
	}
	if elapsed < 120*time.Millisecond {
		t.Errorf("timeout returned too early: %v", elapsed)
	}

	// Release subprocess
	_, _ = stdin.Write([]byte("\n"))
}

func TestLock_ReleaseOnNormalExit(t *testing.T) {
	tempDir := t.TempDir()
	store := task.NewStore(tempDir)
	taskID := "task-normal-exit"

	// Subprocess acquires lock and terminates normally (exit code 0) without explicit Release()
	cmd, _, reader := startLockHelper(t, tempDir, taskID, "lock-and-exit")
	out := readLineWithTimeout(t, reader, 5*time.Second)
	if out != "LOCKED" {
		t.Fatalf("expected LOCKED, got %q", out)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("subprocess wait failed: %v", err)
	}

	// Parent process must immediately be able to acquire lock
	lock, err := store.TryAcquireLock(taskID)
	if err != nil {
		t.Fatalf("failed to acquire lock after normal process exit: %v", err)
	}
	_ = lock.Release()
}

func TestLock_ReleaseOnProcessTermination_Kill(t *testing.T) {
	tempDir := t.TempDir()
	store := task.NewStore(tempDir)
	taskID := "task-kill"

	// Subprocess acquires lock and waits
	cmd, stdin, reader := startLockHelper(t, tempDir, taskID, "lock-and-wait")
	out := readLineWithTimeout(t, reader, 5*time.Second)
	if out != "LOCKED" {
		t.Fatalf("expected LOCKED, got %q", out)
	}

	// Forcefully kill the subprocess (SIGKILL / TerminateProcess)
	if err := cmd.Process.Kill(); err != nil {
		t.Fatalf("failed to kill subprocess: %v", err)
	}
	_ = stdin.Close()
	_ = cmd.Wait()

	// Operating system kernel must have automatically closed the handle and released the lock
	lock, err := store.TryAcquireLock(taskID)
	if err != nil {
		t.Fatalf("failed to acquire lock after forced process kill: %v", err)
	}
	_ = lock.Release()
}

func TestLock_RepeatedAcquireReleaseCycles(t *testing.T) {
	tempDir := t.TempDir()
	store := task.NewStore(tempDir)
	taskID := "task-cycle"

	for i := 0; i < 50; i++ {
		lock, err := store.TryAcquireLock(taskID)
		if err != nil {
			t.Fatalf("cycle %d: acquire failed: %v", i, err)
		}
		if lock.TaskID() != taskID {
			t.Fatalf("cycle %d: task ID mismatch: %s", i, lock.TaskID())
		}
		if err := lock.Release(); err != nil {
			t.Fatalf("cycle %d: release failed: %v", i, err)
		}
	}
}

func TestLock_InvalidTaskIDAndInaccessibleDir(t *testing.T) {
	tempDir := t.TempDir()
	store := task.NewStore(tempDir)

	invalidIDs := []string{
		"",
		"../escape",
		"foo/bar",
		`foo\bar`,
		"task:colon",
		".",
		"..",
	}

	for _, id := range invalidIDs {
		t.Run("invalid_id_"+id, func(t *testing.T) {
			_, err := store.TryAcquireLock(id)
			if err == nil {
				t.Errorf("expected error for invalid ID %q, got nil", id)
			}
			if !errors.Is(err, task.ErrInvalidTaskID) {
				t.Errorf("expected ErrInvalidTaskID for %q, got %v", id, err)
			}
		})
	}

	// Inaccessible directory
	badStore := task.NewStore(filepath.Join(tempDir, "nonexistent", "nested", "deep"))
	// Make parent a file to prevent mkdir
	blocker := filepath.Join(tempDir, "nonexistent")
	_ = os.WriteFile(blocker, []byte("blocker"), 0o600)

	_, err := badStore.TryAcquireLock("task-fail")
	if err == nil {
		t.Fatal("expected error on inaccessible directory, got nil")
	}
}

func TestLock_ReleaseIdempotence(t *testing.T) {
	tempDir := t.TempDir()
	store := task.NewStore(tempDir)

	lock, err := store.TryAcquireLock("task-idempotent")
	if err != nil {
		t.Fatalf("acquire failed: %v", err)
	}

	// First release
	if err := lock.Release(); err != nil {
		t.Fatalf("first release failed: %v", err)
	}

	// Second release must succeed cleanly as no-op
	if err := lock.Release(); err != nil {
		t.Fatalf("second release failed: %v", err)
	}
}

func TestLock_DiagnosticMetadata(t *testing.T) {
	tempDir := t.TempDir()
	store := task.NewStore(tempDir)
	taskID := "task-diag"

	lock, err := store.AcquireLock(context.Background(), taskID, task.LockOptions{
		RunID: "run-xyz-999",
	})
	if err != nil {
		t.Fatalf("acquire failed: %v", err)
	}
	defer lock.Release()

	diag := lock.Diagnostic()
	if diag.PID != os.Getpid() {
		t.Errorf("expected PID %d, got %d", os.Getpid(), diag.PID)
	}
	if diag.Hostname == "" {
		t.Error("expected non-empty hostname")
	}
	if diag.RunID != "run-xyz-999" {
		t.Errorf("expected RunID %q, got %q", "run-xyz-999", diag.RunID)
	}
	if diag.AcquiredAt.IsZero() {
		t.Error("expected non-zero AcquiredAt timestamp")
	}
}

func TestLock_DeleteWhileLocked_MutualExclusion(t *testing.T) {
	tempDir := t.TempDir()
	store := task.NewStore(tempDir)
	taskItem := task.NewTask("Deletion Under Lock", "Test mutual exclusion on delete")
	taskID := taskItem.ID
	if err := store.Save(taskItem); err != nil {
		t.Fatalf("save failed: %v", err)
	}

	taskPath, err := store.TaskPath(taskID)
	if err != nil {
		t.Fatalf("TaskPath failed: %v", err)
	}
	lockPath, err := store.LockPath(taskID)
	if err != nil {
		t.Fatalf("LockPath failed: %v", err)
	}

	// 1. Subprocess acquires lock and holds it
	cmd, stdin, reader := startLockHelper(t, tempDir, taskID, "lock-and-wait")
	defer func() {
		_ = stdin.Close()
		_ = cmd.Wait()
	}()

	out := readLineWithTimeout(t, reader, 5*time.Second)
	if out != "LOCKED" {
		t.Fatalf("expected LOCKED, got %q", out)
	}

	// 2. Parent attempts to delete the locked task. Must fail with ErrTaskLocked.
	delErr := store.Delete(taskID)
	if delErr == nil {
		t.Fatal("expected Delete to fail on locked task, but it succeeded")
	}
	if !errors.Is(delErr, task.ErrTaskLocked) {
		t.Fatalf("expected ErrTaskLocked, got: %v", delErr)
	}

	// Verify task data file and lock file are still intact on disk
	if _, err := os.Stat(taskPath); err != nil {
		t.Fatalf("task data file was improperly removed during locked delete: %v", err)
	}
	if _, err := os.Stat(lockPath); err != nil {
		t.Fatalf("lock file was improperly removed during locked delete: %v", err)
	}

	// 3. Subprocess releases the lock
	_, _ = stdin.Write([]byte("\n"))
	outRel := readLineWithTimeout(t, reader, 5*time.Second)
	if outRel != "RELEASED" {
		t.Errorf("expected RELEASED, got: %q", outRel)
	}
	_ = cmd.Wait()

	// 4. Parent deletes the unlocked task. Must succeed.
	if err := store.Delete(taskID); err != nil {
		t.Fatalf("expected delete to succeed after unlock, got: %v", err)
	}

	// Verify task data file is gone
	if _, err := os.Stat(taskPath); !os.IsNotExist(err) {
		t.Errorf("expected task data file to be deleted, but stat returned: %v", err)
	}

	// Invariant: Lock file MUST remain on disk as a stable lock node
	if _, err := os.Stat(lockPath); err != nil {
		t.Errorf("expected lock file %s to be preserved as stable lock node, got: %v", lockPath, err)
	}
}

func TestLock_ReplacedLockFileDetection(t *testing.T) {
	tempDir := t.TempDir()
	path := filepath.Join(tempDir, "test.lock")

	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatalf("OpenFile failed: %v", err)
	}
	defer f.Close()

	// Initially, descriptor matches disk path
	if err := task.CheckLockIdentity(f, path); err != nil {
		t.Fatalf("CheckLockIdentity failed unexpectedly: %v", err)
	}

	// On windows, we cannot remove an open file without FILE_SHARE_DELETE flag,
	// which demonstrates Windows OS-level deletion prevention while locked.
	if runtime.GOOS != "windows" {
		// Remove the file from disk while descriptor remains open
		if err := os.Remove(path); err != nil {
			t.Fatalf("remove file failed: %v", err)
		}

		// On unix, removing the disk entry makes CheckLockIdentity detect ErrLockFileUnlinked
		err = task.CheckLockIdentity(f, path)
		if !errors.Is(err, task.ErrLockFileUnlinked) {
			t.Fatalf("expected ErrLockFileUnlinked when unlinked, got: %v", err)
		}

		// Recreate file with new inode at same path
		if err := os.WriteFile(path, []byte("new-inode"), 0o600); err != nil {
			t.Fatalf("WriteFile failed: %v", err)
		}

		// Descriptor f points to old inode, path points to new inode -> mismatch!
		err = task.CheckLockIdentity(f, path)
		if !errors.Is(err, task.ErrLockFileUnlinked) {
			t.Fatalf("expected ErrLockFileUnlinked when replaced with new inode, got: %v", err)
		}
	}
}

func TestWorkerLockPath_AllowsSingleDotAndRejectsTraversal(t *testing.T) {
	store := task.NewStore(t.TempDir())

	got, err := store.WorkerLockPath("task-1", "step.1")
	if err != nil {
		t.Fatalf("expected step.1 to be accepted, got error: %v", err)
	}
	if filepath.Base(got) != "task-1.step.1.worker.lock" {
		t.Fatalf("unexpected lock path base: %q", filepath.Base(got))
	}

	for _, bad := range []string{"", "..", "step..1", "a/b", `a\b`, ".hidden", "step."} {
		if _, err := store.WorkerLockPath("task-1", bad); err == nil {
			t.Errorf("expected error for invalid step id %q, got nil", bad)
		}
	}
}
