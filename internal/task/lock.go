package task

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
)

var (
	// ErrTaskLocked indicates that the task lock is held by another process.
	ErrTaskLocked = errors.New("task lock is held by another process")
	// ErrLockContended is an alias for ErrTaskLocked for backwards compatibility.
	ErrLockContended = ErrTaskLocked
	// ErrLockTimeout indicates that acquiring the task lock timed out.
	ErrLockTimeout = errors.New("timed out waiting for task lock")
	// ErrLockFileUnlinked indicates that the lock file was unlinked or replaced concurrently.
	ErrLockFileUnlinked = errors.New("lock file was unlinked or replaced")

	// ErrExecutionLeaseHeld indicates that the task execution lease is held by another process.
	ErrExecutionLeaseHeld = errors.New("task execution lease is held by another process")
	// ErrLeaseTimeout indicates that acquiring the task execution lease timed out.
	ErrLeaseTimeout = errors.New("timed out waiting for task execution lease")
)

// TaskLockError wraps lock failure with diagnostic details about the current lock holder.
type TaskLockError struct {
	TaskID     string
	Diagnostic LockDiagnostic
	Err        error
}

func (e *TaskLockError) Error() string {
	if e.Diagnostic.PID > 0 {
		hostStr := e.Diagnostic.Hostname
		if hostStr == "" {
			hostStr = "localhost"
		}
		timeStr := ""
		if !e.Diagnostic.AcquiredAt.IsZero() {
			timeStr = " at " + e.Diagnostic.AcquiredAt.Format(time.RFC3339)
		}
		runStr := ""
		if e.Diagnostic.RunID != "" {
			runStr = " (run " + e.Diagnostic.RunID + ")"
		}
		return fmt.Sprintf("task %s is locked by PID %d on %s%s%s: %v",
			e.TaskID, e.Diagnostic.PID, hostStr, runStr, timeStr, e.Err)
	}
	return fmt.Sprintf("task %s is locked: %v", e.TaskID, e.Err)
}

func (e *TaskLockError) Unwrap() error {
	return e.Err
}

// LockOptions configures lock acquisition behavior.
type LockOptions struct {
	// Timeout specifies maximum time to wait for the lock. If <= 0, acquisition is non-blocking.
	Timeout time.Duration
	// PollInterval specifies how often to retry when waiting. If <= 0, defaults to 50ms.
	PollInterval time.Duration
	// RunID is an optional identifier for the run acquiring the lock.
	RunID string
}

// TaskLock represents an exclusively held OS advisory lock for a task.
type TaskLock struct {
	mu     sync.Mutex
	taskID string
	file   *os.File
	path   string
	diag   LockDiagnostic
	closed bool
}

// TaskID returns the locked task identifier.
func (l *TaskLock) TaskID() string {
	return l.taskID
}

// Path returns the path of the lock file on disk.
func (l *TaskLock) Path() string {
	return l.path
}

// Diagnostic returns the diagnostic information written upon lock acquisition.
func (l *TaskLock) Diagnostic() LockDiagnostic {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.diag
}

// Release unlocks the file descriptor and closes it.
// The lock file remains on disk as a stable lock node.
func (l *TaskLock) Release() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil
	}
	l.closed = true

	var unlockErr error
	if l.file != nil {
		// Clear diagnostic data before releasing
		_ = l.file.Truncate(0)
		_ = l.file.Sync()

		unlockErr = osUnlock(l.file)
		closeErr := l.file.Close()
		l.file = nil
		if unlockErr == nil {
			unlockErr = closeErr
		}
	}
	return unlockErr
}

func currentHostname() string {
	h, err := os.Hostname()
	if err != nil {
		return "localhost"
	}
	return h
}

func writeDiagnostic(f *os.File, diag LockDiagnostic) error {
	data, err := json.Marshal(diag)
	if err != nil {
		return err
	}
	if _, err := f.Seek(0, 0); err != nil {
		return err
	}
	if err := f.Truncate(int64(len(data))); err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		return err
	}
	return f.Sync()
}

func readDiagnostic(path string) LockDiagnostic {
	data, err := os.ReadFile(path)
	if err != nil || len(data) == 0 {
		return LockDiagnostic{}
	}
	var diag LockDiagnostic
	_ = json.Unmarshal(data, &diag)
	return diag
}

// maxUnlinkRetries defines how many times tryAcquireOnce retries when detecting
// that a lock file was unlinked or replaced between Open and Flock.
const maxUnlinkRetries = 3

// tryAcquireOnce performs a single non-blocking acquisition attempt.
func (s *Store) tryAcquireOnce(taskID string, runID string) (*TaskLock, error) {
	if !validID(taskID) {
		return nil, fmt.Errorf("%w: %q", ErrInvalidTaskID, taskID)
	}

	if err := ensureDir(s.dir); err != nil {
		return nil, err
	}

	lockPath, err := s.LockPath(taskID)
	if err != nil {
		return nil, err
	}

	for attempt := 0; attempt < maxUnlinkRetries; attempt++ {
		// Open or create lock file without O_TRUNC to avoid racing other readers
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return nil, fmt.Errorf("open lock file %s: %w", lockPath, err)
		}
		if err := disableHandleInheritance(f); err != nil {
			_ = f.Close()
			return nil, fmt.Errorf("disable handle inheritance on %s: %w", lockPath, err)
		}

		if err := osLock(f, lockPath, true, true); err != nil {
			_ = f.Close()
			if errors.Is(err, ErrLockFileUnlinked) {
				// Lock file was unlinked/replaced; retry opening current path
				continue
			}
			return nil, err
		}

		diag := LockDiagnostic{
			PID:        os.Getpid(),
			Hostname:   currentHostname(),
			AcquiredAt: time.Now(),
			RunID:      runID,
		}

		// Write diagnostics to the lock file
		_ = writeDiagnostic(f, diag)

		return &TaskLock{
			taskID: taskID,
			file:   f,
			path:   lockPath,
			diag:   diag,
		}, nil
	}

	return nil, fmt.Errorf("%w: path %s was concurrently replaced %d times",
		ErrLockFileUnlinked, lockPath, maxUnlinkRetries)
}

// AcquireLock acquires an exclusive advisory lock on taskID.
// If opts.Timeout <= 0, it behaves non-blocking and returns immediately if contended.
// If opts.Timeout > 0, it polls until the lock is acquired, the timeout expires, or ctx is cancelled.
func (s *Store) AcquireLock(ctx context.Context, taskID string, opts LockOptions) (*TaskLock, error) {
	if !validID(taskID) {
		return nil, fmt.Errorf("%w: %q", ErrInvalidTaskID, taskID)
	}

	if opts.Timeout <= 0 {
		lock, err := s.tryAcquireOnce(taskID, opts.RunID)
		if err != nil {
			if errors.Is(err, ErrLockContended) {
				path, _ := s.LockPath(taskID)
				diag := readDiagnostic(path)
				return nil, &TaskLockError{TaskID: taskID, Diagnostic: diag, Err: ErrLockContended}
			}
			return nil, err
		}
		return lock, nil
	}

	pollInterval := opts.PollInterval
	if pollInterval <= 0 {
		pollInterval = 50 * time.Millisecond
	}

	deadline := time.Now().Add(opts.Timeout)

	for {
		if err := ctx.Err(); err != nil {
			path, _ := s.LockPath(taskID)
			diag := readDiagnostic(path)
			return nil, &TaskLockError{TaskID: taskID, Diagnostic: diag, Err: err}
		}

		lock, err := s.tryAcquireOnce(taskID, opts.RunID)
		if err == nil {
			return lock, nil
		}
		if !errors.Is(err, ErrLockContended) {
			return nil, err
		}

		if time.Now().After(deadline) {
			path, _ := s.LockPath(taskID)
			diag := readDiagnostic(path)
			return nil, &TaskLockError{TaskID: taskID, Diagnostic: diag, Err: ErrLockTimeout}
		}

		select {
		case <-ctx.Done():
			path, _ := s.LockPath(taskID)
			diag := readDiagnostic(path)
			return nil, &TaskLockError{TaskID: taskID, Diagnostic: diag, Err: ctx.Err()}
		case <-time.After(pollInterval):
		}
	}
}

// TryAcquireLock attempts a non-blocking lock acquisition on taskID.
func (s *Store) TryAcquireLock(taskID string) (*TaskLock, error) {
	return s.AcquireLock(context.Background(), taskID, LockOptions{Timeout: 0})
}

// -------------------------------------------------------------------------
// Default Package-Level Locking Functions
// -------------------------------------------------------------------------

// AcquireTaskLock acquires an exclusive lock using the DefaultStore.
func AcquireTaskLock(ctx context.Context, taskID string, opts LockOptions) (*TaskLock, error) {
	return DefaultStore().AcquireLock(ctx, taskID, opts)
}

// TryAcquireTaskLock attempts a non-blocking lock acquisition using the DefaultStore.
func TryAcquireTaskLock(taskID string) (*TaskLock, error) {
	return DefaultStore().TryAcquireLock(taskID)
}

// -------------------------------------------------------------------------
// Execution Run Lease (Tier 2 Execution Lock)
// -------------------------------------------------------------------------

// ExecutionLease represents exclusive execution ownership of a task run.
// It holds an OS-level advisory lock on <task-id>.run.lock for the duration of a run.
type ExecutionLease struct {
	mu       sync.Mutex
	taskID   string
	runID    string
	file     *os.File
	path     string
	diag     LockDiagnostic
	released bool
}

// TaskID returns the locked task identifier.
func (l *ExecutionLease) TaskID() string {
	return l.taskID
}

// RunID returns the run identifier owning the lease.
func (l *ExecutionLease) RunID() string {
	return l.runID
}

// Path returns the path of the execution lock file on disk.
func (l *ExecutionLease) Path() string {
	return l.path
}

// Diagnostic returns the diagnostic information written upon lease acquisition.
func (l *ExecutionLease) Diagnostic() LockDiagnostic {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.diag
}

// IsValid reports whether the lease is still active and unreleased.
func (l *ExecutionLease) IsValid() bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return !l.released && l.file != nil
}

// Release unlocks the execution lease file descriptor and closes it.
// The .run.lock file remains on disk as a stable lock node.
func (l *ExecutionLease) Release() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.released {
		return nil
	}
	l.released = true

	var unlockErr error
	if l.file != nil {
		_ = l.file.Truncate(0)
		_ = l.file.Sync()

		unlockErr = osUnlock(l.file)
		closeErr := l.file.Close()
		l.file = nil
		if unlockErr == nil {
			unlockErr = closeErr
		}
	}
	return unlockErr
}

// tryAcquireExecutionLeaseOnce performs a single non-blocking lease acquisition attempt.
func (s *Store) tryAcquireExecutionLeaseOnce(taskID, runID string) (*ExecutionLease, error) {
	if !validID(taskID) {
		return nil, fmt.Errorf("%w: %q", ErrInvalidTaskID, taskID)
	}
	if strings.TrimSpace(runID) == "" {
		return nil, errors.New("empty run id for execution lease")
	}

	if err := ensureDir(s.dir); err != nil {
		return nil, err
	}

	lockPath, err := s.RunLockPath(taskID)
	if err != nil {
		return nil, err
	}

	for attempt := 0; attempt < maxUnlinkRetries; attempt++ {
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return nil, fmt.Errorf("open execution lease file %s: %w", lockPath, err)
		}
		if err := disableHandleInheritance(f); err != nil {
			_ = f.Close()
			return nil, fmt.Errorf("disable handle inheritance on %s: %w", lockPath, err)
		}

		if err := osLock(f, lockPath, true, true); err != nil {
			_ = f.Close()
			if errors.Is(err, ErrLockFileUnlinked) {
				continue
			}
			return nil, err
		}

		diag := LockDiagnostic{
			PID:        os.Getpid(),
			Hostname:   currentHostname(),
			AcquiredAt: time.Now(),
			RunID:      runID,
		}

		_ = writeDiagnostic(f, diag)

		return &ExecutionLease{
			taskID: taskID,
			runID:  runID,
			file:   f,
			path:   lockPath,
			diag:   diag,
		}, nil
	}

	return nil, fmt.Errorf("%w: path %s was concurrently replaced %d times",
		ErrLockFileUnlinked, lockPath, maxUnlinkRetries)
}

// AcquireExecutionLease acquires an exclusive execution lease on taskID.
// If opts.Timeout <= 0, it behaves non-blocking and returns immediately if held by another process.
// If opts.Timeout > 0, it polls until the lease is acquired, the timeout expires, or ctx is cancelled.
func (s *Store) AcquireExecutionLease(ctx context.Context, taskID, runID string, opts LockOptions) (*ExecutionLease, error) {
	if !validID(taskID) {
		return nil, fmt.Errorf("%w: %q", ErrInvalidTaskID, taskID)
	}
	if strings.TrimSpace(runID) == "" {
		return nil, errors.New("empty run id for execution lease")
	}

	if opts.Timeout <= 0 {
		lease, err := s.tryAcquireExecutionLeaseOnce(taskID, runID)
		if err != nil {
			if errors.Is(err, ErrLockContended) {
				path, _ := s.RunLockPath(taskID)
				diag := readDiagnostic(path)
				return nil, &TaskLockError{TaskID: taskID, Diagnostic: diag, Err: ErrExecutionLeaseHeld}
			}
			return nil, err
		}
		return lease, nil
	}

	pollInterval := opts.PollInterval
	if pollInterval <= 0 {
		pollInterval = 50 * time.Millisecond
	}

	deadline := time.Now().Add(opts.Timeout)

	for {
		if err := ctx.Err(); err != nil {
			path, _ := s.RunLockPath(taskID)
			diag := readDiagnostic(path)
			return nil, &TaskLockError{TaskID: taskID, Diagnostic: diag, Err: err}
		}

		lease, err := s.tryAcquireExecutionLeaseOnce(taskID, runID)
		if err == nil {
			return lease, nil
		}
		if !errors.Is(err, ErrLockContended) {
			return nil, err
		}

		if time.Now().After(deadline) {
			path, _ := s.RunLockPath(taskID)
			diag := readDiagnostic(path)
			return nil, &TaskLockError{TaskID: taskID, Diagnostic: diag, Err: ErrLeaseTimeout}
		}

		select {
		case <-ctx.Done():
			path, _ := s.RunLockPath(taskID)
			diag := readDiagnostic(path)
			return nil, &TaskLockError{TaskID: taskID, Diagnostic: diag, Err: ctx.Err()}
		case <-time.After(pollInterval):
		}
	}
}

// TryAcquireExecutionLease attempts a non-blocking execution lease acquisition on taskID.
func (s *Store) TryAcquireExecutionLease(taskID, runID string) (*ExecutionLease, error) {
	return s.AcquireExecutionLease(context.Background(), taskID, runID, LockOptions{Timeout: 0})
}

// AcquireTaskExecutionLease acquires an exclusive execution lease using the DefaultStore.
func AcquireTaskExecutionLease(ctx context.Context, taskID, runID string, opts LockOptions) (*ExecutionLease, error) {
	return DefaultStore().AcquireExecutionLease(ctx, taskID, runID, opts)
}

// TryAcquireTaskExecutionLease attempts a non-blocking execution lease acquisition using the DefaultStore.
func TryAcquireTaskExecutionLease(taskID, runID string) (*ExecutionLease, error) {
	return DefaultStore().TryAcquireExecutionLease(taskID, runID)
}
