package task

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// DefaultTasksDir is the default directory where task records live relative
// to the project root.
const DefaultTasksDir = ".forcefield/tasks"

// maxIDLen bounds task ID string lengths to prevent filesystem overflow.
const maxIDLen = 128

// Sentinel errors returned by Task Store operations.
var (
	ErrTaskNotFound       = errors.New("task not found")
	ErrTaskExists         = errors.New("task already exists")
	ErrInvalidTaskID      = errors.New("invalid task id")
	ErrUnsupportedVersion = errors.New("unsupported schema version")
	ErrCorruptTask        = errors.New("corrupt task file")
)

// ValidID reports whether id is safe for use as a task identifier on disk.
func ValidID(id string) bool {
	if id == "" || len(id) > maxIDLen {
		return false
	}
	if strings.ContainsAny(id, "/\\:\x00 \t\r\n") {
		return false
	}
	if strings.Contains(id, "..") {
		return false
	}
	if strings.HasPrefix(id, ".") || strings.HasSuffix(id, ".") {
		return false
	}
	if filepath.Clean(id) != id || filepath.Base(id) != id {
		return false
	}
	return true
}

// validID reports whether id is safe for use as a task identifier on disk.
func validID(id string) bool {
	return ValidID(id)
}

// Corruption describes a task file on disk that could not be read or parsed.
type Corruption struct {
	Path string
	Err  error
}

// Error satisfies the error interface.
func (c Corruption) Error() string {
	return fmt.Sprintf("%s: %v", c.Path, c.Err)
}

// Store manages persistent task storage on disk.
type Store struct {
	dir string

	// saveFailure is a test-only fault-injection seam. When non-nil, Save
	// returns it instead of writing. It is guarded because orchestrator runs
	// and worker goroutines can save concurrently.
	mu          sync.RWMutex
	saveFailure error
}

// NewStore creates a Store rooted at dir.
func NewStore(dir string) *Store {
	return &Store{dir: filepath.Clean(dir)}
}

// DefaultStore returns a Store pointed at the project default tasks directory (.forcefield/tasks).
func DefaultStore() *Store {
	return NewStore(filepath.FromSlash(DefaultTasksDir))
}

// Dir returns the directory where this store persists task records.
func (s *Store) Dir() string {
	return s.dir
}

// SetSaveFailureForTest injects a persistence failure into Save. Passing nil
// restores normal saves. It exists so tests can exercise save-failure paths
// deterministically without depending on filesystem permission semantics.
func (s *Store) SetSaveFailureForTest(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.saveFailure = err
}

func (s *Store) saveFailureForTest() error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.saveFailure
}

// TaskPath returns the file path for a task JSON file.
func (s *Store) TaskPath(id string) (string, error) {
	if !validID(id) {
		return "", fmt.Errorf("%w: %q", ErrInvalidTaskID, id)
	}
	return filepath.Join(s.dir, id+".json"), nil
}

// LockPath returns the file path for a task advisory lock file (.forcefield/tasks/<id>.lock).
func (s *Store) LockPath(id string) (string, error) {
	if !validID(id) {
		return "", fmt.Errorf("%w: %q", ErrInvalidTaskID, id)
	}
	return filepath.Join(s.dir, id+".lock"), nil
}

// RunLockPath returns the file path for a task execution run lease lock file (.forcefield/tasks/<id>.run.lock).
func (s *Store) RunLockPath(id string) (string, error) {
	if !validID(id) {
		return "", fmt.Errorf("%w: %q", ErrInvalidTaskID, id)
	}
	return filepath.Join(s.dir, id+".run.lock"), nil
}

// TaskDir returns the dedicated task subdirectory (for checkpoints, staging, etc.).
func (s *Store) TaskDir(id string) (string, error) {
	if !validID(id) {
		return "", fmt.Errorf("%w: %q", ErrInvalidTaskID, id)
	}
	return filepath.Join(s.dir, id), nil
}

// BlobsDir returns the path to the task's preserved blob directory.
func (s *Store) BlobsDir(id string) (string, error) {
	td, err := s.TaskDir(id)
	if err != nil {
		return "", err
	}
	return filepath.Join(td, "blobs"), nil
}

// TxDir returns the path to the task's atomic write transaction directory.
func (s *Store) TxDir(id string) (string, error) {
	td, err := s.TaskDir(id)
	if err != nil {
		return "", err
	}
	return filepath.Join(td, "tx"), nil
}

// StagingDir returns the path to the task's file write staging directory.
func (s *Store) StagingDir(id string) (string, error) {
	td, err := s.TaskDir(id)
	if err != nil {
		return "", err
	}
	return filepath.Join(td, "staging"), nil
}

func ensureDir(dir string) error {
	if info, err := os.Stat(dir); err == nil {
		if !info.IsDir() {
			return fmt.Errorf("task directory %s is not a directory", dir)
		}
		if info.Mode().Perm() != 0o700 {
			_ = os.Chmod(dir, 0o700)
		}
		return nil
	} else if os.IsNotExist(err) {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create task directory %s: %w", dir, err)
		}
		_ = os.Chmod(dir, 0o700)
		return nil
	} else {
		return fmt.Errorf("stat task directory %s: %w", dir, err)
	}
}

// renameAttempts bounds retry count for atomic replacement on Windows.
const renameAttempts = 10

// replaceFile atomically replaces dst with src, with bounded backoff retry for
// transient Windows file locks.
func replaceFile(src, dst string) error {
	var err error
	for attempt := 0; attempt < renameAttempts; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * 10 * time.Millisecond)
		}
		if err = os.Rename(src, dst); err == nil {
			return nil
		}
	}
	return err
}

// CreateTask persists a new task record, failing closed with ErrTaskExists if a
// task with the same ID already exists on disk. It acquires the Tier 1 task data
// lock to serialize concurrent creation attempts, checks for record existence under
// the lock, and delegates to atomic persistence.
func (s *Store) CreateTask(ctx context.Context, t *PersistentTask) error {
	if t == nil {
		return errors.New("cannot create nil task")
	}
	if !ValidID(t.ID) {
		return fmt.Errorf("%w: %q", ErrInvalidTaskID, t.ID)
	}
	if err := t.Validate(); err != nil {
		return fmt.Errorf("validate task %s before create: %w", t.ID, err)
	}

	if ctx == nil {
		ctx = context.Background()
	}

	path, err := s.TaskPath(t.ID)
	if err != nil {
		return err
	}

	dataLock, err := s.AcquireLock(ctx, t.ID, LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		return fmt.Errorf("acquiring data lock to create task %s: %w", t.ID, err)
	}
	defer dataLock.Release()

	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("%w: %s", ErrTaskExists, t.ID)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("checking task existence for %s: %w", t.ID, err)
	}

	return s.Save(t)
}

// Save persists a task atomically (temp file + sync + atomic rename).
// If the task file is corrupted or belongs to an unsupported future version,
// Save fails closed to prevent overwriting or data loss.
func (s *Store) Save(t *PersistentTask) error {
	if t == nil {
		return errors.New("cannot save nil task")
	}
	if err := s.saveFailureForTest(); err != nil {
		return err
	}
	if !validID(t.ID) {
		return fmt.Errorf("%w: %q", ErrInvalidTaskID, t.ID)
	}

	// Schema version check: never overwrite an unsupported future version.
	if t.Version > CurrentSchemaVersion {
		return fmt.Errorf("%w: task %s has version %d (supported up to %d)",
			ErrUnsupportedVersion, t.ID, t.Version, CurrentSchemaVersion)
	}
	if t.Version <= 0 {
		t.Version = CurrentSchemaVersion
	}

	if err := t.Validate(); err != nil {
		return fmt.Errorf("validate task %s before save: %w", t.ID, err)
	}

	if err := ensureDir(s.dir); err != nil {
		return err
	}

	path, err := s.TaskPath(t.ID)
	if err != nil {
		return err
	}

	// If the file already exists on disk, check if it's corrupt or an unsupported future version
	// before overwriting.
	if existingData, err := os.ReadFile(path); err == nil {
		var probe struct {
			Version int `json:"version"`
		}
		if jsonErr := json.Unmarshal(existingData, &probe); jsonErr != nil {
			return fmt.Errorf("%w: existing file %s is corrupt (%v); refusing to overwrite",
				ErrCorruptTask, path, jsonErr)
		} else if probe.Version > CurrentSchemaVersion {
			return fmt.Errorf("%w: existing file %s has version %d, refusing to overwrite with version %d",
				ErrUnsupportedVersion, path, probe.Version, t.Version)
		}
	}

	t.UpdatedAt = time.Now()

	data, err := json.MarshalIndent(t, "", "  ")
	if err != nil {
		return fmt.Errorf("encode task %s: %w", t.ID, err)
	}

	targetPerm := os.FileMode(0o600)
	if info, err := os.Stat(path); err == nil {
		targetPerm = info.Mode().Perm()
	}

	tmp, err := os.CreateTemp(s.dir, t.ID+".json.tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file for task %s: %w", t.ID, err)
	}
	tmpName := tmp.Name()
	committed := false
	defer func() {
		if !committed {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()

	_ = os.Chmod(tmpName, 0o600)

	if _, err := tmp.Write(data); err != nil {
		return fmt.Errorf("write task %s: %w", t.ID, err)
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("flush task %s: %w", t.ID, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close task temp file %s: %w", t.ID, err)
	}
	if err := os.Chmod(tmpName, targetPerm); err != nil {
		return fmt.Errorf("set permissions on temp task file %s: %w", tmpName, err)
	}

	if err := replaceFile(tmpName, path); err != nil {
		return fmt.Errorf("commit task file %s: %w", path, err)
	}
	committed = true
	return nil
}

// Load reads and parses a task record by ID. Corrupted files are never
// automatically deleted or overwritten.
func (s *Store) Load(id string) (*PersistentTask, error) {
	if !validID(id) {
		return nil, fmt.Errorf("%w: %q", ErrInvalidTaskID, id)
	}

	path, err := s.TaskPath(id)
	if err != nil {
		return nil, err
	}

	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s", ErrTaskNotFound, id)
		}
		return nil, fmt.Errorf("read task file %s: %w", path, err)
	}

	var t PersistentTask
	if err := json.Unmarshal(data, &t); err != nil {
		return nil, fmt.Errorf("%w: %s is corrupt (%v); file left unchanged",
			ErrCorruptTask, path, err)
	}

	// Schema migration and compatibility handling
	if t.Version > CurrentSchemaVersion {
		return nil, fmt.Errorf("%w: task file %s has version %d (supported up to %d)",
			ErrUnsupportedVersion, path, t.Version, CurrentSchemaVersion)
	}
	if t.Version <= 0 || t.Version == 1 {
		// Migrate v0 / v1 records to v2:
		// Steps in v1 have no Progress field and load with Progress == nil until initialized.
		// All existing v1 task data is preserved.
		t.Version = CurrentSchemaVersion
	}

	// Backward compatibility: If an existing task's step was created without declared targets
	// and previously stalled on missing target declarations, enable DynamicTargets on load
	// so that rearming and resuming allows it to adopt targets.
	for i := range t.Steps {
		st := &t.Steps[i]
		if st.Intent == IntentImplementation && len(st.TargetFiles) == 0 && !st.DynamicTargets {
			if (st.Progress != nil && strings.Contains(st.Progress.LastReason, "missing target declarations")) ||
				(t.Status == TaskPending && len(t.Runs) == 0 && st.ID == "step-1" && st.Progress == nil) {
				st.DynamicTargets = true
			}
		}
	}

	// Populate defaults for omitted collections so callers never receive nil slices.
	if t.Steps == nil {
		t.Steps = make([]PlanStep, 0)
	}
	if t.Runs == nil {
		t.Runs = make([]TaskRunRecord, 0)
	}
	for i := range t.Runs {
		if t.Runs[i].TurnsReserved == 0 && t.Runs[i].TurnsUsed > 0 {
			t.Runs[i].TurnsReserved = t.Runs[i].TurnsUsed
		}
	}
	if t.Steering == nil {
		t.Steering = make([]SteeringRecord, 0)
	}
	if t.UnknownTokenAudits == nil {
		t.UnknownTokenAudits = make([]UnknownTokenAuditRecord, 0)
	}
	if t.Usage.ToolCallCounts == nil {
		t.Usage.ToolCallCounts = make(map[string]int)
	}
	if t.Budget.MaxRuns == 0 && t.Budget.MaxTurnsPerRun == 0 {
		t.Budget = DefaultBudget()
	}

	if t.ID == "" {
		t.ID = id
	}

	return &t, nil
}

// Delete removes a task record and its associated directory from disk.
// Deletion requires exclusive task-lock ownership to prevent deleting
// a task out from under an active worker process or creating lock-file deletion races.
func (s *Store) Delete(id string) error {
	if !validID(id) {
		return fmt.Errorf("%w: %q", ErrInvalidTaskID, id)
	}

	path, err := s.TaskPath(id)
	if err != nil {
		return err
	}

	// Verify task exists before locking
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("%w: %s", ErrTaskNotFound, id)
		}
		return fmt.Errorf("stat task file %s: %w", path, err)
	}

	// 1. Acquire execution lease first (Tier 2): cannot delete a task currently being executed
	lease, err := s.TryAcquireExecutionLease(id, "delete")
	if err != nil {
		if errors.Is(err, ErrExecutionLeaseHeld) {
			return fmt.Errorf("cannot delete running task %s: %w", id, err)
		}
		return fmt.Errorf("lease task for deletion %s: %w", id, err)
	}
	defer lease.Release()

	// 2. Acquire exclusive data lock second (Tier 1) before touching task data
	lock, err := s.TryAcquireLock(id)
	if err != nil {
		if errors.Is(err, ErrTaskLocked) {
			return fmt.Errorf("cannot delete task %s: %w", id, err)
		}
		return fmt.Errorf("lock task for deletion %s: %w", id, err)
	}
	defer lock.Release()

	// Re-verify task data file exists under lock
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("%w: %s", ErrTaskNotFound, id)
		}
		return fmt.Errorf("stat task file %s: %w", path, err)
	}

	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("delete task file %s: %w", path, err)
	}

	// Note: We do NOT remove the .lock file. The stable filesystem identity of
	// .forcefield/tasks/<id>.lock is part of the locking invariant and prevents
	// inode recycling races.

	// Best-effort cleanup of auxiliary directory if present (.forcefield/tasks/<id>/)
	taskSubdir, _ := s.TaskDir(id)
	if taskSubdir != "" {
		_ = os.RemoveAll(taskSubdir)
	}

	return nil
}

// List returns all valid tasks in the store. Corrupted or unparseable files
// are skipped without failing the entire listing.
func (s *Store) List() ([]PersistentTask, error) {
	tasks, _, err := s.ListCorrupt()
	return tasks, err
}

// ListCorrupt returns all valid tasks along with detailed records of any
// corrupted files that were skipped.
func (s *Store) ListCorrupt() ([]PersistentTask, []Corruption, error) {
	entries, err := os.ReadDir(s.dir)
	if os.IsNotExist(err) {
		return []PersistentTask{}, nil, nil
	} else if err != nil {
		return nil, nil, fmt.Errorf("list tasks directory %s: %w", s.dir, err)
	}

	tasks := make([]PersistentTask, 0)
	var corrupt []Corruption

	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		// Skip temporary files left by active or interrupted writes
		if strings.Contains(entry.Name(), ".tmp-") {
			continue
		}

		path := filepath.Join(s.dir, entry.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			corrupt = append(corrupt, Corruption{Path: path, Err: err})
			continue
		}

		var t PersistentTask
		if err := json.Unmarshal(data, &t); err != nil {
			corrupt = append(corrupt, Corruption{
				Path: path,
				Err:  fmt.Errorf("%w: %v", ErrCorruptTask, err),
			})
			continue
		}

		if t.Version > CurrentSchemaVersion {
			corrupt = append(corrupt, Corruption{
				Path: path,
				Err:  fmt.Errorf("%w: version %d (supported up to %d)", ErrUnsupportedVersion, t.Version, CurrentSchemaVersion),
			})
			continue
		}

		// Ensure defaults on listing
		if t.Version <= 0 || t.Version == 1 {
			t.Version = CurrentSchemaVersion
		}
		if t.Steps == nil {
			t.Steps = make([]PlanStep, 0)
		}
		if t.Runs == nil {
			t.Runs = make([]TaskRunRecord, 0)
		}
		if t.Steering == nil {
			t.Steering = make([]SteeringRecord, 0)
		}
		if t.Usage.ToolCallCounts == nil {
			t.Usage.ToolCallCounts = make(map[string]int)
		}
		if t.ID == "" {
			t.ID = strings.TrimSuffix(entry.Name(), ".json")
		}

		tasks = append(tasks, t)
	}

	return tasks, corrupt, nil
}

// Probe verifies that the task storage directory is writable.
func (s *Store) Probe() error {
	if err := ensureDir(s.dir); err != nil {
		return err
	}
	f, err := os.CreateTemp(s.dir, ".task-probe-*")
	if err != nil {
		return fmt.Errorf("create probe in task directory: %w", err)
	}
	name := f.Name()
	defer func() { _ = os.Remove(name) }()

	if _, err := f.Write([]byte("probe")); err != nil {
		_ = f.Close()
		return fmt.Errorf("write probe in task directory: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close probe in task directory: %w", err)
	}
	return nil
}

// RecordAssessment loads the task under an exclusive advisory lock, applies the
// assessment to the target step, and persists the updated task atomically to disk.
//
// Concurrency & Safety:
// - Uses exclusive task locking (s.AcquireLock).
// - Re-loads latest authoritative task state under lock (s.Load).
// - Validates that the target step exists.
// - Delegates to step.RecordAssessment for bounded replay protection and streak transitions.
// - Persists atomically via temp-file, sync, and atomic rename (s.Save).
// - If the assessment was a duplicate replay, the task is not re-saved to disk.
func (s *Store) RecordAssessment(
	ctx context.Context,
	taskID, stepID, assessmentID string,
	assessment ProgressAssessment,
	evidence TurnEvidence,
	evaluatedAt time.Time,
) (*PersistentTask, error) {
	if !validID(taskID) {
		return nil, fmt.Errorf("%w: %q", ErrInvalidTaskID, taskID)
	}

	lock, err := s.AcquireLock(ctx, taskID, LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		return nil, fmt.Errorf("acquiring task lock for assessment %s: %w", taskID, err)
	}
	defer lock.Release()

	t, err := s.Load(taskID)
	if err != nil {
		return nil, fmt.Errorf("loading task for assessment %s: %w", taskID, err)
	}

	applied, err := t.RecordStepAssessment(stepID, assessmentID, assessment, evidence, evaluatedAt)
	if err != nil {
		return nil, fmt.Errorf("recording assessment on step %s in task %s: %w", stepID, taskID, err)
	}

	if applied {
		if err := s.Save(t); err != nil {
			return nil, fmt.Errorf("saving task after assessment %s: %w", taskID, err)
		}
	}

	return t, nil
}

// EvaluateAndRecordAssessment performs atomic, lock-protected progress evaluation
// and persistence under a single exclusive task advisory lock.
//
// By evaluating progress under the lock after reloading the latest task state,
// this method guarantees that evaluation always executes against the freshest
// StepEvaluationHistory, completely preventing concurrent execution skew or stale
// evaluation history.
//
// Invariants enforced:
//  1. Task Lock: Exclusive advisory lock acquired before reading or modifying task state.
//  2. Fresh State: Latest authoritative PersistentTask is loaded from disk under lock.
//  3. Step & Intent Pinning: Confirms target step exists and its intent matches pinnedIntent.
//     Never redirects evidence to another step.
//  4. Target Scoping: Uses declared step.TargetFiles as authoritative scope. Unrelated
//     modifications do not count as active-step progress. Missing targets fail closed.
//  5. Verification Authorization: Verification and test execution evidence are sanitized
//     against trusted step.Evidence.VerificationCmd. Unauthorized commands are stripped
//     before progress evaluation so model claims cannot self-authorize.
//  6. Verification Freshness: Hashed at verification time via safe path traversal (openPathBeneath).
//     Invalidated if relevant target files change afterward. Unrelated changes do not invalidate.
//  7. Pure Evaluation: EvaluateTurnProgress runs as a pure function over the step history.
//  8. Terminal Step Protection: Terminal steps (complete, done, failed, skipped) never
//     accumulate stall streaks; audit evidence is still recorded.
//  9. Atomic Persistence: Changes are written via temp-file, sync, and atomic rename.
func (s *Store) EvaluateAndRecordAssessment(
	ctx context.Context,
	taskID, stepID, assessmentID string,
	pinnedIntent StepIntent,
	evidence TurnEvidence,
	evaluatedAt time.Time,
	workspaceRoot ...string,
) (ProgressAssessment, *PersistentTask, bool, error) {
	if !validID(taskID) {
		return ProgressAssessment{}, nil, false, fmt.Errorf("%w: %q", ErrInvalidTaskID, taskID)
	}
	if strings.TrimSpace(stepID) == "" {
		return ProgressAssessment{}, nil, false, fmt.Errorf("%w: empty step id", ErrStepNotFound)
	}

	ws := ""
	if len(workspaceRoot) > 0 {
		ws = strings.TrimSpace(workspaceRoot[0])
	}

	lock, err := s.AcquireLock(ctx, taskID, LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		return ProgressAssessment{}, nil, false, fmt.Errorf("acquiring task lock for evaluation %s: %w", taskID, err)
	}
	defer lock.Release()

	t, err := s.Load(taskID)
	if err != nil {
		return ProgressAssessment{}, nil, false, fmt.Errorf("loading task for evaluation %s: %w", taskID, err)
	}

	step := t.FindStep(stepID)
	if step == nil {
		return ProgressAssessment{}, nil, false, fmt.Errorf("%w: step %q in task %s", ErrStepNotFound, stepID, taskID)
	}

	if pinnedIntent != "" && step.Intent != pinnedIntent {
		return ProgressAssessment{}, nil, false, fmt.Errorf("%w: step %s has intent %q, expected pinned intent %q",
			ErrIntentMismatch, stepID, step.Intent, pinnedIntent)
	}

	if step.Progress == nil {
		step.Progress = &StepProgress{
			History: NewStepEvaluationHistory(),
		}
	}
	if step.Progress.History == nil {
		step.Progress.History = NewStepEvaluationHistory()
	}

	// Bounded idempotency check
	cleanID := strings.TrimSpace(assessmentID)
	if cleanID != "" {
		if step.Progress.LastAssessmentID == cleanID {
			return ProgressAssessment{
				Verdict: step.Progress.LastVerdict,
				Reason:  step.Progress.LastReason,
			}, t, false, nil
		}
		for _, id := range step.Progress.RecentAssessmentIDs {
			if id == cleanID {
				return ProgressAssessment{
					Verdict: step.Progress.LastVerdict,
					Reason:  step.Progress.LastReason,
				}, t, false, nil
			}
		}
	}

	// Verification Freshness Invalidation:
	// Before applying the terminal-step shortcut, verify whether an already-completed step's
	// verification result remains fresh. If a relevant target file changed or cannot be inspected,
	// invalidate the current completion state.
	var invalidationAuditReason string
	if step.Status == StepComplete {
		if len(step.Evidence.FileHashes) > 0 && ws != "" {
			invalidated := false
			for targetPath, expectedHash := range step.Evidence.FileHashes {
				currentHash, err := HashTargetFile(ws, targetPath)
				if err != nil {
					invalidated = true
					invalidationAuditReason = fmt.Sprintf("verification invalidated at %s: target file %q inspection failed: %v",
						evaluatedAt.UTC().Format(time.RFC3339), targetPath, err)
					break
				}
				if currentHash != expectedHash {
					invalidated = true
					invalidationAuditReason = fmt.Sprintf("verification invalidated at %s: relevant target file %q changed after verification",
						evaluatedAt.UTC().Format(time.RFC3339), targetPath)
					break
				}
			}
			if invalidated {
				// 1. Archive prior verification completion as historical audit evidence
				var hashesCopy map[string]string
				if step.Evidence.FileHashes != nil {
					hashesCopy = make(map[string]string, len(step.Evidence.FileHashes))
					for k, v := range step.Evidence.FileHashes {
						hashesCopy[k] = v
					}
				}
				var cmdCopy []string
				if step.Evidence.VerificationCmd != nil {
					cmdCopy = append([]string(nil), step.Evidence.VerificationCmd...)
				}
				var argsCopy []string
				if step.Evidence.ExecutedArgs != nil {
					argsCopy = append([]string(nil), step.Evidence.ExecutedArgs...)
				}

				auditRecord := VerificationAuditRecord{
					CompletedAt:      step.Evidence.CompletedAt,
					InvalidatedAt:    evaluatedAt,
					InvalidReason:    invalidationAuditReason,
					VerificationCmd:  cmdCopy,
					ExecutedCmd:      step.Evidence.ExecutedCmd,
					ExecutedArgs:     argsCopy,
					VerificationExit: step.Evidence.VerificationExit,
					VerificationOut:  step.Evidence.VerificationOut,
					FileHashes:       hashesCopy,
				}

				// Retain in bounded historical log without mutating prior records
				step.Evidence.HistoricalVerifications = append(
					append([]VerificationAuditRecord(nil), step.Evidence.HistoricalVerifications...),
					auditRecord,
				)
				if len(step.Evidence.HistoricalVerifications) > MaxHistoricalVerifications {
					step.Evidence.HistoricalVerifications = step.Evidence.HistoricalVerifications[len(step.Evidence.HistoricalVerifications)-MaxHistoricalVerifications:]
				}

				// 2. Clear active completion fields
				step.Status = StepRunning
				step.Progress.LastReason = invalidationAuditReason
				step.Evidence.CompletedAt = time.Time{}
				step.Evidence.CommittedTreeHash = ""
				step.Evidence.VerificationExit = -1
				step.Evidence.VerificationOut = ""
				step.Evidence.ExecutedCmd = ""
				step.Evidence.ExecutedArgs = nil
				step.Evidence.FileHashes = nil
			}
		}
	}

	// Sanitize verification evidence against trusted step configuration
	evalEvidence := evidence
	authorizedVerification := false
	if evalEvidence.Verification.Executed {
		if step.IsVerificationAuthorized(evalEvidence.Verification.Command, evalEvidence.Verification.Args) {
			authorizedVerification = true
		} else {
			// Unauthorized verification: strip verification and test results
			evalEvidence.Verification = VerificationExecution{}
			evalEvidence.Tests = nil
		}
	}

	// Dynamic Target Bootstrap:
	// If the implementation step is awaiting target adoption (DynamicTargets == true and TargetFiles is empty):
	var dynamicAdoptionErr error
	if step.Intent == IntentImplementation && step.DynamicTargets && len(step.TargetFiles) == 0 {
		if len(evalEvidence.FilesModified) > 0 {
			candidatePaths := make([]string, 0, len(evalEvidence.FilesModified))
			for p := range evalEvidence.FilesModified {
				candidatePaths = append(candidatePaths, p)
			}
			sort.Strings(candidatePaths)

			adoptedTargets, adoptErr := ValidateAdoptableTargetPaths(candidatePaths, ws)
			if adoptErr != nil {
				dynamicAdoptionErr = adoptErr
			} else if len(adoptedTargets) > 0 {
				step.TargetFiles = adoptedTargets
				step.DynamicTargets = false
			}
		}
	}

	var assessment ProgressAssessment
	hasNovelExploration := false
	if dynamicAdoptionErr != nil {
		assessment = ProgressAssessment{
			Verdict: VerdictStalled,
			Intent:  step.Intent,
			Reason:  fmt.Sprintf("target adoption failed: %v", dynamicAdoptionErr),
		}
	} else if step.Intent == IntentImplementation && step.DynamicTargets && len(step.TargetFiles) == 0 {
		// Awaiting target adoption, but no files were modified in this turn.
		// Check whether this turn performed legitimate workspace exploration.
		for _, f := range evalEvidence.FilesVisited {
			clean := normalizePath(f)
			if clean != "" && !step.Progress.History.VisitedFiles[clean] {
				hasNovelExploration = true
				break
			}
		}
		if !hasNovelExploration {
			for _, sym := range evalEvidence.SymbolsVisited {
				s := strings.TrimSpace(sym)
				if s != "" && !step.Progress.History.VisitedSymbols[s] {
					hasNovelExploration = true
					break
				}
			}
		}
		if !hasNovelExploration {
			for _, disc := range evalEvidence.Discoveries {
				d := strings.TrimSpace(disc)
				if d != "" && !step.Progress.History.KnownDiscoveries[d] {
					hasNovelExploration = true
					break
				}
			}
		}

		if hasNovelExploration {
			assessment = ProgressAssessment{
				Verdict:          VerdictInconclusive,
				Intent:           step.Intent,
				Reason:           "workspace exploration in bootstrap mode; awaiting file modifications",
				ResetStallStreak: true,
			}
		} else {
			assessment = ProgressAssessment{
				Verdict: VerdictStalled,
				Intent:  step.Intent,
				Reason:  "no novel files, symbols, or discoveries during workspace exploration in bootstrap mode",
			}
		}
	} else {
		// Pure progress evaluation with target scoping
		assessment = EvaluateTurnProgress(step.Intent, step.Progress.History, evalEvidence, step.TargetFiles)
	}
	if invalidationAuditReason != "" {
		if assessment.Reason != "" {
			assessment.Reason = invalidationAuditReason + "; " + assessment.Reason
		} else {
			assessment.Reason = invalidationAuditReason
		}
	}

	// Apply assessment (respecting terminal steps and streak rules)
	applied, err := step.RecordAssessment(assessmentID, assessment, evalEvidence, evaluatedAt)
	if err != nil {
		return ProgressAssessment{}, nil, false, fmt.Errorf("recording assessment on step %s in task %s: %w", stepID, taskID, err)
	}

	if applied && hasNovelExploration && step.Intent == IntentImplementation && step.DynamicTargets && len(step.TargetFiles) == 0 {
		step.Progress.StallStreak = 0
		step.Progress.OscillationStreak = 0
	}

	// If authorized verification step succeeded, establish target file hashes before marking complete
	if (step.Intent == IntentVerification || step.Intent == IntentImplementation) &&
		authorizedVerification &&
		evalEvidence.Verification.Executed &&
		evalEvidence.Verification.HasExitCode &&
		evalEvidence.Verification.ExitCode == 0 &&
		assessment.Verdict == VerdictProgress {

		if len(step.TargetFiles) == 0 {
			// Missing target declarations: cannot establish verification state
			assessment.Verdict = VerdictStalled
			assessment.Reason = "verification command succeeded, but no target files declared; verification state cannot be established"
			step.Progress.LastVerdict = VerdictStalled
			step.Progress.LastReason = assessment.Reason
		} else if ws == "" {
			assessment.Verdict = VerdictStalled
			assessment.Reason = "verification command succeeded, but workspace root missing; cannot verify target file hashes"
			step.Progress.LastVerdict = VerdictStalled
			step.Progress.LastReason = assessment.Reason
		} else {
			targetHashes := make(map[string]string)
			allTargetsOK := true
			for _, tPath := range step.TargetFiles {
				h, err := HashTargetFile(ws, tPath)
				if err != nil {
					allTargetsOK = false
					assessment.Verdict = VerdictStalled
					assessment.Reason = fmt.Sprintf("verification command succeeded, but target file %q inspection failed: %v", tPath, err)
					step.Progress.LastVerdict = VerdictStalled
					step.Progress.LastReason = assessment.Reason
					break
				}
				cleanPath, _ := CleanWorkspacePath(tPath)
				targetHashes[cleanPath] = h
			}

			if allTargetsOK {
				step.Status = StepComplete
				step.Evidence.CompletedAt = evaluatedAt
				step.Evidence.ExecutedCmd = evalEvidence.Verification.Command
				if len(evalEvidence.Verification.Args) > 0 {
					step.Evidence.ExecutedArgs = append([]string(nil), evalEvidence.Verification.Args...)
				} else {
					step.Evidence.ExecutedArgs = nil
				}
				step.Evidence.VerificationExit = evalEvidence.Verification.ExitCode
				step.Evidence.VerificationOut = evalEvidence.Verification.Output
				step.Evidence.FileHashes = targetHashes
			}
		}
	}

	if applied {
		t.UpdatedAt = evaluatedAt
		if err := s.Save(t); err != nil {
			return ProgressAssessment{}, nil, false, fmt.Errorf("saving task after evaluation %s: %w", taskID, err)
		}
	}

	return assessment, t, applied, nil
}

// -------------------------------------------------------------------------
// Run Lifecycle & Execution Ownership (Checkpoint 1)
// -------------------------------------------------------------------------

// StartRun acquires exclusive execution ownership on taskID (<task-id>.run.lock),
// reconciles any stale unclosed run recorded in PersistentTask, assigns newRunID as
// ActiveRunID, records a new TaskRunRecord, and atomically saves the task under the
// short-lived data lock (<task-id>.lock).
//
// Invariants enforced:
//  1. Hierarchical Locking Order: Tier 2 Execution Lease (<task-id>.run.lock) is acquired FIRST.
//     Tier 1 Data Lock (<task-id>.lock) is acquired SECOND, held only during atomic JSON
//     mutation, and released immediately. The execution lease is NEVER acquired while holding
//     the data lock.
//  2. Exclusive Stale Run Reconciliation: Because the execution lease is held exclusively,
//     if PersistentTask.ActiveRunID is non-empty, the prior runner has provably terminated or crashed.
//     That dangling run's TaskRunRecord is reconciled with Outcome: RunInterrupted,
//     ExitCode: ExitTerminal (2), and CompletedAt: time.Now().
//  3. Atomic Activation: Sets t.ActiveRunID = newRunID, t.Status = TaskRunning, increments
//     t.Usage.TotalRuns, appends open TaskRunRecord with StartedAt: time.Now(), and saves atomically.
func (s *Store) StartRun(ctx context.Context, taskID, newRunID string, opts LockOptions) (*ExecutionLease, *PersistentTask, error) {
	return s.StartRunWithSession(ctx, taskID, newRunID, "", "", opts)
}

// StartRunWithSession acquires an exclusive ExecutionLease, reconciles any stale active run,
// and initializes a new run record stamped with sessionID and startStepID.
func (s *Store) StartRunWithSession(
	ctx context.Context,
	taskID, newRunID, sessionID, startStepID string,
	opts LockOptions,
) (*ExecutionLease, *PersistentTask, error) {
	lease, err := s.AcquireExecutionLease(ctx, taskID, newRunID, opts)
	if err != nil {
		return nil, nil, err
	}

	t, err := s.ReconcileAndStartRun(ctx, lease, sessionID, startStepID)
	if err != nil {
		_ = lease.Release()
		return nil, nil, err
	}
	return lease, t, nil
}

// ReconcileAndStartRun reconciles any stale ActiveRunID and initializes a new run under
// the protection of an already-held ExecutionLease.
//
// Precondition: caller must supply an active, unreleased ExecutionLease for taskID.
// If lease is nil, released, or mismatched, returns an error without touching task state.
func (s *Store) ReconcileAndStartRun(
	ctx context.Context,
	lease *ExecutionLease,
	sessionID, startStepID string,
) (*PersistentTask, error) {
	if lease == nil || !lease.IsValid() {
		return nil, errors.New("exclusive execution lease required to start run")
	}
	taskID := lease.TaskID()
	newRunID := lease.RunID()

	// Tier 1 Data Lock acquired SECOND
	dataLock, err := s.AcquireLock(ctx, taskID, LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		return nil, fmt.Errorf("acquiring data lock to start run on %s: %w", taskID, err)
	}
	defer dataLock.Release()

	t, err := s.Load(taskID)
	if err != nil {
		return nil, fmt.Errorf("loading task %s to start run: %w", taskID, err)
	}

	// Reject starting a run on terminal tasks
	if t.Status == TaskComplete || t.Status == TaskFailed || t.Status == TaskCancelled {
		return nil, fmt.Errorf("%w: cannot start run on task %s with status %q", ErrTerminalTask, taskID, t.Status)
	}

	// Budget check: TotalRuns ceiling
	if t.Budget.MaxRuns > 0 && t.Usage.TotalRuns >= t.Budget.MaxRuns {
		return nil, fmt.Errorf("%w: current %d >= max %d", ErrRunBudgetExhausted, t.Usage.TotalRuns, t.Budget.MaxRuns)
	}

	now := time.Now()

	// Reconcile dangling stale reservation if present
	if t.ActiveReservation != nil && !t.ActiveReservation.Reconciled {
		t.Usage.UnknownTokens = true
		t.Usage.UnmeteredIterations++
		for i := range t.Runs {
			if t.Runs[i].RunID == t.ActiveReservation.RunID {
				t.Runs[i].TokensUnknown = true
				break
			}
		}
		t.ActiveReservation = nil
	}

	// Reconcile dangling stale run if present
	if t.ActiveRunID != "" {
		staleRunID := t.ActiveRunID
		for i := range t.Runs {
			if t.Runs[i].RunID == staleRunID && t.Runs[i].CompletedAt.IsZero() {
				t.Runs[i].CompletedAt = now
				t.Runs[i].Outcome = RunInterrupted
				t.Runs[i].ExitCode = 2 // ExitTerminal
				if t.Runs[i].Duration == 0 {
					t.Runs[i].Duration = now.Sub(t.Runs[i].StartedAt)
				}
				if t.Runs[i].Summary == "" {
					t.Runs[i].Summary = fmt.Sprintf("run %s interrupted by process crash or kill; reconciled by run %s", staleRunID, newRunID)
				}
				break
			}
		}
		t.ActiveRunID = ""
	}

	// Initialize new run
	if startStepID == "" {
		startStepID = t.ActiveStepID
	}
	newRunRecord := TaskRunRecord{
		RunID:       newRunID,
		SessionID:   sessionID,
		StartedAt:   now,
		StartStepID: startStepID,
	}
	t.Runs = append(t.Runs, newRunRecord)
	t.ActiveRunID = newRunID
	t.Status = TaskRunning
	t.Usage.TotalRuns++
	t.UpdatedAt = now

	if err := s.Save(t); err != nil {
		return nil, fmt.Errorf("saving task %s after run start: %w", taskID, err)
	}

	return t, nil
}

// StartWorkerRun initializes a TaskRunRecord for a swarm worker under the protection of
// a WorkerLease and the Tier 1 data lock.
func (s *Store) StartWorkerRun(
	ctx context.Context,
	lease *WorkerLease,
	sessionID, stepID string,
) (*PersistentTask, error) {
	if lease == nil || !lease.IsValid() {
		return nil, errors.New("exclusive worker lease required to start worker run")
	}
	taskID := lease.TaskID()
	runID := lease.RunID()
	if strings.TrimSpace(runID) == "" {
		return nil, errors.New("empty run id on worker lease")
	}

	dataLock, err := s.AcquireLock(ctx, taskID, LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		return nil, fmt.Errorf("acquiring data lock to start worker run on %s: %w", taskID, err)
	}
	defer dataLock.Release()

	t, err := s.Load(taskID)
	if err != nil {
		return nil, fmt.Errorf("loading task %s to start worker run: %w", taskID, err)
	}

	if t.Status == TaskComplete || t.Status == TaskFailed || t.Status == TaskCancelled {
		return nil, fmt.Errorf("%w: cannot start worker run on task %s with status %q", ErrTerminalTask, taskID, t.Status)
	}

	for i := range t.Runs {
		if t.Runs[i].RunID == runID {
			if t.Runs[i].CompletedAt.IsZero() {
				return t, nil
			}
			return nil, fmt.Errorf("%w: run %s", ErrRunClosed, runID)
		}
	}

	if t.Budget.MaxRuns > 0 && t.Usage.TotalRuns >= t.Budget.MaxRuns {
		return nil, fmt.Errorf("%w: current %d >= max %d", ErrRunBudgetExhausted, t.Usage.TotalRuns, t.Budget.MaxRuns)
	}

	now := time.Now()
	startStep := stepID
	if startStep == "" {
		startStep = lease.StepID()
	}
	newRunRecord := TaskRunRecord{
		RunID:            runID,
		SessionID:        sessionID,
		StartedAt:        now,
		StartStepID:      startStep,
		WorkerID:         lease.WorkerID(),
		WorkerInstanceID: lease.WorkerInstanceID(),
		WorkerEpoch:      lease.WorkerEpoch(),
		AssignmentID:     lease.AssignmentID(),
	}
	t.Runs = append(t.Runs, newRunRecord)
	t.Usage.TotalRuns++
	t.UpdatedAt = now

	if err := s.Save(t); err != nil {
		return nil, fmt.Errorf("saving task %s after worker run start: %w", taskID, err)
	}

	return t, nil
}

// FinishRun settles the active TaskRunRecord and clears ActiveRunID in PersistentTask
// under the Tier 1 data lock.
//
// Invariant: Does NOT release the lease; the caller must retain the lease
// until all runner execution and task state access have completely terminated.
func (s *Store) FinishRun(
	ctx context.Context,
	lease Lease,
	outcome RunOutcome,
	exitCode int,
	summary string,
) (*PersistentTask, error) {
	if lease == nil || !lease.IsValid() {
		return nil, errors.New("valid execution lease required to finish run")
	}
	taskID := lease.TaskID()
	runID := lease.RunID()
	_, isWorker := lease.(*WorkerLease)

	dataLock, err := s.AcquireLock(ctx, taskID, LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		return nil, fmt.Errorf("acquiring data lock to finish run on %s: %w", taskID, err)
	}
	defer dataLock.Release()

	t, err := s.Load(taskID)
	if err != nil {
		return nil, fmt.Errorf("loading task %s to finish run: %w", taskID, err)
	}

	now := time.Now()

	// Settle dangling active reservation if any was left un-reconciled
	settledUnmetered := false
	if t.ActiveReservations != nil {
		if res, ok := t.ActiveReservations[runID]; ok {
			if res != nil && !res.Reconciled {
				t.Usage.UnknownTokens = true
				t.Usage.UnmeteredIterations++
				settledUnmetered = true
			}
			delete(t.ActiveReservations, runID)
		}
	}
	if t.ActiveReservation != nil && t.ActiveReservation.RunID == runID {
		if !t.ActiveReservation.Reconciled && !settledUnmetered {
			t.Usage.UnknownTokens = true
			t.Usage.UnmeteredIterations++
			settledUnmetered = true
		}
		t.ActiveReservation = nil
	}
	if settledUnmetered {
		for i := range t.Runs {
			if t.Runs[i].RunID == runID {
				t.Runs[i].TokensUnknown = true
				break
			}
		}
	}

	found := false
	for i := range t.Runs {
		if t.Runs[i].RunID == runID {
			found = true
			if t.Runs[i].CompletedAt.IsZero() {
				t.Runs[i].CompletedAt = now
				t.Runs[i].Outcome = outcome
				t.Runs[i].ExitCode = exitCode
				if t.Runs[i].Duration == 0 {
					t.Runs[i].Duration = now.Sub(t.Runs[i].StartedAt)
				}
				if summary != "" {
					t.Runs[i].Summary = summary
				}
				t.Runs[i].EndStepID = t.ActiveStepID
				if isWorker {
					t.Runs[i].EndStepID = lease.(*WorkerLease).StepID()
				}
			} else if t.Runs[i].ExitCode == ExitPaused {
				// Authoritative pause outcome established first (e.g. by PauseTask):
				// preserve ExitPaused and do not overwrite with generic cancellation.
			} else if outcome == RunInterrupted && exitCode == ExitPaused {
				// If previously settled with generic interruption, upgrade to ExitPaused.
				t.Runs[i].Outcome = RunInterrupted
				t.Runs[i].ExitCode = ExitPaused
				if summary != "" {
					t.Runs[i].Summary = summary
				}
			}
			break
		}
	}
	if !found {
		endStep := t.ActiveStepID
		if isWorker {
			endStep = lease.(*WorkerLease).StepID()
		}
		t.Runs = append(t.Runs, TaskRunRecord{
			RunID:       runID,
			StartedAt:   now,
			CompletedAt: now,
			Outcome:     outcome,
			ExitCode:    exitCode,
			Summary:     summary,
			EndStepID:   endStep,
		})
	}

	if t.ActiveRunID == runID {
		t.ActiveRunID = ""
	}
	t.UpdatedAt = now

	// Only single-agent runs transition t.Status at run completion.
	// In swarm mode, the Swarm Orchestrator owns project lifecycle transitions.
	if !isWorker {
		switch outcome {
		case RunCompleted:
			if len(t.Steps) > 0 {
				if complete, incomplete := IsDAGComplete(t.Steps); !complete {
					return nil, fmt.Errorf("%w: steps %v are not complete", ErrIncompletePlanCompletion, incomplete)
				}
			}
			t.Status = TaskComplete
		case RunYieldedBudget, RunYieldedStalled:
			t.Status = TaskPaused
		case RunInterrupted:
			t.Status = TaskPaused
		case RunFailed:
			t.Status = TaskFailed
		case RunNeedsHuman:
			t.Status = TaskBlocked
			stepID := t.ActiveStepID
			if stepID == "" && len(t.Runs) > 0 {
				stepID = t.Runs[len(t.Runs)-1].StartStepID
			}
			if stepID != "" {
				if st := t.FindStep(stepID); st != nil && (st.Status == StepRunning || st.Status == StepReady) {
					st.Status = StepBlocked
				}
			}
		}
	}

	if err := s.Save(t); err != nil {
		return nil, fmt.Errorf("saving task %s after run finish: %w", taskID, err)
	}

	return t, nil
}

// -------------------------------------------------------------------------
// Turn Accounting & Reservation (Checkpoint 2)
// -------------------------------------------------------------------------

// ReserveNextTurnIteration atomically derives the next sequential turn index for the
// active run from persisted state, verifies budget limits, settles any prior un-reconciled
// reservation as unmetered, increments the turn and iteration counters, and durably records
// the new TurnReservation under the Tier 1 data lock.
//
// Invariants enforced:
//  1. Authorization Gate: Returns ReservationCreated ONLY when a new reservation was committed.
//     If a reservation is already in flight for this run, returns ReservationAlreadyReserved.
//     The caller must NEVER dispatch a provider call unless ReservationCreated is returned.
//  2. Budget Verification: Checks MaxIterations, MaxTurnsPerRun, and MaxTokens against fresh
//     persisted state before committing.
//  3. Unknown-Token Policy: If MaxTokens > 0 and Usage.UnknownTokens is true, immediately rejects
//     with ErrUnknownTokenUsageUnderBudget to prevent unverified model execution.
func (s *Store) ReserveNextTurnIteration(ctx context.Context, lease Lease) (ReservationResult, error) {
	if lease == nil || !lease.IsValid() {
		return ReservationResult{}, errors.New("valid execution lease required to reserve turn iteration")
	}
	taskID := lease.TaskID()
	runID := lease.RunID()
	_, isWorker := lease.(*WorkerLease)

	dataLock, err := s.AcquireLock(ctx, taskID, LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		return ReservationResult{}, fmt.Errorf("acquiring data lock to reserve turn on %s: %w", taskID, err)
	}
	defer dataLock.Release()

	t, err := s.Load(taskID)
	if err != nil {
		return ReservationResult{}, fmt.Errorf("loading task %s to reserve turn: %w", taskID, err)
	}

	// Verify active run
	runIdx := -1
	for i := range t.Runs {
		if t.Runs[i].RunID == runID {
			runIdx = i
			break
		}
	}
	if runIdx == -1 || !t.Runs[runIdx].CompletedAt.IsZero() {
		return ReservationResult{}, fmt.Errorf("%w: run %s", ErrRunClosed, runID)
	}

	run := &t.Runs[runIdx]

	// 1. In-flight reservation check:
	// If a reservation is already active and un-reconciled for this run, report already reserved.
	if isWorker && t.ActiveReservations != nil {
		if res := t.ActiveReservations[runID]; res != nil && !res.Reconciled {
			return ReservationResult{
				Status:    ReservationAlreadyReserved,
				Task:      t,
				TurnID:    res.TurnID,
				TurnIndex: res.TurnIndex,
			}, nil
		}
	}
	if t.ActiveReservation != nil && t.ActiveReservation.RunID == runID && !t.ActiveReservation.Reconciled {
		return ReservationResult{
			Status:    ReservationAlreadyReserved,
			Task:      t,
			TurnID:    t.ActiveReservation.TurnID,
			TurnIndex: t.ActiveReservation.TurnIndex,
		}, nil
	}

	// 2. Derive next turn index atomically from persisted run record
	nextTurnIndex := run.TurnsReserved + 1

	// 3. Evaluate pre-turn budget boundaries
	if err := t.Budget.CheckPreTurn(t.Usage, run.TurnsReserved); err != nil {
		return ReservationResult{}, err
	}

	// 4. Settle dangling prior reservation if any was left un-reconciled
	if !isWorker && t.ActiveReservation != nil && !t.ActiveReservation.Reconciled {
		if t.ActiveReservation.RunID == runID {
			t.Usage.UnknownTokens = true
			t.Usage.UnmeteredIterations++
			run.TokensUnknown = true
		} else {
			// In single-agent mode (ExecutionLease), an un-reconciled reservation from any other run is dangling/crashed
			t.Usage.UnknownTokens = true
			t.Usage.UnmeteredIterations++
			for i := range t.Runs {
				if t.Runs[i].RunID == t.ActiveReservation.RunID {
					t.Runs[i].TokensUnknown = true
					break
				}
			}
		}
	}

	// 5. Commit reservation
	run.TurnsReserved = nextTurnIndex
	run.TurnsUsed = nextTurnIndex
	t.Usage.TotalIterations++

	turnID := fmt.Sprintf("%s:turn:%d", runID, nextTurnIndex)
	newReservation := &TurnReservation{
		TurnID:     turnID,
		RunID:      runID,
		TurnIndex:  nextTurnIndex,
		ReservedAt: time.Now(),
		Reconciled: false,
	}
	if isWorker {
		if t.ActiveReservations == nil {
			t.ActiveReservations = make(map[string]*TurnReservation)
		}
		t.ActiveReservations[runID] = newReservation
	} else {
		t.ActiveReservation = newReservation
	}
	t.UpdatedAt = time.Now()

	if err := s.Save(t); err != nil {
		return ReservationResult{}, fmt.Errorf("saving task %s after turn reservation: %w", taskID, err)
	}

	return ReservationResult{
		Status:    ReservationCreated,
		Task:      t,
		TurnID:    turnID,
		TurnIndex: nextTurnIndex,
	}, nil
}

// ReconcileTurnUsage settles actual token consumption and duration for a completed model turn
// under the Tier 1 data lock.
//
// Invariants enforced:
//  1. Monotonic Idempotency: If turnIndex <= run.LastReconciledTurn, returns immediately as an idempotent no-op.
//  2. Ambiguity & Unmetered Token Accounting: If hasAmbiguousAttempts is true, or if reported tokens
//     are zero, marks UnknownTokens: true, UnmeteredIterations++, and run.TokensUnknown: true.
//  3. Clears ActiveReservation: Transitions the turn reservation out of pending status.
func (s *Store) ReconcileTurnUsage(
	ctx context.Context,
	lease Lease,
	turnIndex int,
	promptTokens, completionTokens int64,
	duration time.Duration,
	hasAmbiguousAttempts bool,
) (*PersistentTask, error) {
	if lease == nil || !lease.IsValid() {
		return nil, errors.New("valid execution lease required to reconcile turn usage")
	}
	if turnIndex <= 0 {
		return nil, fmt.Errorf("invalid turn index %d: must be positive", turnIndex)
	}
	if promptTokens < 0 || completionTokens < 0 || duration < 0 {
		return nil, fmt.Errorf("invalid turn usage for turn %d: prompt_tokens=%d completion_tokens=%d duration=%s must be non-negative",
			turnIndex, promptTokens, completionTokens, duration)
	}
	taskID := lease.TaskID()
	runID := lease.RunID()

	dataLock, err := s.AcquireLock(ctx, taskID, LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		return nil, fmt.Errorf("acquiring data lock to reconcile turn usage on %s: %w", taskID, err)
	}
	defer dataLock.Release()

	t, err := s.Load(taskID)
	if err != nil {
		return nil, fmt.Errorf("loading task %s to reconcile turn usage: %w", taskID, err)
	}

	runIdx := -1
	for i := range t.Runs {
		if t.Runs[i].RunID == runID {
			runIdx = i
			break
		}
	}
	if runIdx == -1 {
		return nil, fmt.Errorf("%w: run %s", ErrRunClosed, runID)
	}
	run := &t.Runs[runIdx]

	// Idempotency check: already reconciled turns are no-ops
	if turnIndex <= run.LastReconciledTurn {
		return t, nil
	}

	if turnIndex > run.TurnsReserved {
		return nil, fmt.Errorf("turn index %d exceeds reserved turns %d for run %s",
			turnIndex, run.TurnsReserved, runID)
	}

	// If an active un-reconciled reservation exists for this run, verify turnIndex matches.
	if _, isWorker := lease.(*WorkerLease); isWorker {
		if t.ActiveReservations != nil {
			if res, ok := t.ActiveReservations[runID]; ok && res != nil && res.TurnIndex != turnIndex {
				return nil, fmt.Errorf("turn index mismatch for run %s: active reservation is for turn %d, got %d",
					runID, res.TurnIndex, turnIndex)
			}
		}
	} else {
		if t.ActiveReservation != nil && t.ActiveReservation.RunID == runID && t.ActiveReservation.TurnIndex != turnIndex {
			return nil, fmt.Errorf("turn index mismatch for run %s: active reservation is for turn %d, got %d",
				runID, t.ActiveReservation.TurnIndex, turnIndex)
		}
	}

	// Accumulate metrics
	totalTokens := promptTokens + completionTokens
	run.TokensUsed += totalTokens
	t.Usage.PromptTokens += promptTokens
	t.Usage.CompletionTokens += completionTokens
	t.Usage.TotalTokens += totalTokens

	run.Duration += duration
	t.Usage.TotalDuration += duration

	if hasAmbiguousAttempts || (totalTokens == 0 && promptTokens == 0 && completionTokens == 0) {
		t.Usage.UnknownTokens = true
		t.Usage.UnmeteredIterations++
		run.TokensUnknown = true
	}

	run.LastReconciledTurn = turnIndex

	if t.ActiveReservations != nil {
		if res, ok := t.ActiveReservations[runID]; ok && res != nil && res.TurnIndex == turnIndex {
			delete(t.ActiveReservations, runID)
		}
	}
	if t.ActiveReservation != nil && t.ActiveReservation.RunID == runID && t.ActiveReservation.TurnIndex == turnIndex {
		t.ActiveReservation = nil
	}
	t.UpdatedAt = time.Now()

	if err := s.Save(t); err != nil {
		return nil, fmt.Errorf("saving task %s after turn usage reconciliation: %w", taskID, err)
	}

	return t, nil
}

// AcknowledgeUnknownTokens allows an operator to explicitly acknowledge prior unmetered
// token consumption and re-enable automated execution under a configured MaxTokens ceiling.
// A permanent audit record is appended to t.UnknownTokenAudits under the Tier 1 data lock.
func (s *Store) AcknowledgeUnknownTokens(
	ctx context.Context,
	lease Lease,
	operator, reason string,
) (*PersistentTask, error) {
	if lease == nil || !lease.IsValid() {
		return nil, errors.New("valid execution lease required to acknowledge unknown tokens")
	}
	if strings.TrimSpace(operator) == "" {
		return nil, errors.New("operator identifier cannot be empty")
	}
	if strings.TrimSpace(reason) == "" {
		return nil, errors.New("acknowledgement reason cannot be empty")
	}

	taskID := lease.TaskID()
	dataLock, err := s.AcquireLock(ctx, taskID, LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		return nil, fmt.Errorf("acquiring data lock to acknowledge unknown tokens on %s: %w", taskID, err)
	}
	defer dataLock.Release()

	t, err := s.Load(taskID)
	if err != nil {
		return nil, fmt.Errorf("loading task %s to acknowledge unknown tokens: %w", taskID, err)
	}

	audit := UnknownTokenAuditRecord{
		ResetAt:                  time.Now(),
		Operator:                 strings.TrimSpace(operator),
		Reason:                   strings.TrimSpace(reason),
		PriorUnmeteredIterations: t.Usage.UnmeteredIterations,
		TotalTokensAtReset:       t.Usage.TotalTokens,
	}
	t.UnknownTokenAudits = append(t.UnknownTokenAudits, audit)
	t.Usage.UnknownTokens = false
	for i := range t.Runs {
		if t.Runs[i].RunID == lease.RunID() {
			t.Runs[i].TokensUnknown = false
		}
	}
	t.UpdatedAt = time.Now()

	if err := s.Save(t); err != nil {
		return nil, fmt.Errorf("saving task %s after acknowledging unknown tokens: %w", taskID, err)
	}

	return t, nil
}

// RearmStepProgress allows an operator or supervisor to grant bounded continuation
// on a stalled plan step under an active, exclusive Tier 2 ExecutionLease.
//
// Invariants enforced:
//  1. Parameter Validation: Rejects invalid or empty stepID, operator, and reason before locks.
//  2. Lease Verification: Requires a valid, active ExecutionLease.
//  3. Data Lock: Acquires exclusive Tier 1 data lock on the task before state access.
//  4. Authoritative State: Loads fresh PersistentTask from disk under lock.
//  5. Terminal State Protection: Rejects terminal task states (TaskComplete, TaskFailed, TaskCancelled)
//     and terminal step states (StepComplete, StepDone, StepFailed, StepSkipped) before mutation.
//  6. Safe Initialization: Defensively initializes step.Progress if nil before reading cumulative stalls.
//  7. Non-Destructive Audit: Appends a new StallRearmAuditRecord with a unique GrantID;
//     never overwrites or clears existing audit records or CumulativeStalls.
//  8. Streak Reset: Resets transient StallStreak and OscillationStreak to 0.
//  9. Status Transitions: Transitions StepBlocked -> StepRunning and TaskBlocked/TaskNeedsHuman -> TaskPaused.
//  10. History Preservation: Preserves all historical TaskRunRecords and token usage intact.
func (s *Store) RearmStepProgress(
	ctx context.Context,
	lease Lease,
	stepID, operator, reason string,
) (*PersistentTask, error) {
	if lease == nil || !lease.IsValid() {
		return nil, errors.New("valid execution lease required to rearm step progress")
	}
	cleanStepID := strings.TrimSpace(stepID)
	if cleanStepID == "" {
		return nil, fmt.Errorf("%w: empty step id", ErrStepNotFound)
	}
	cleanOperator := strings.TrimSpace(operator)
	if cleanOperator == "" {
		return nil, errors.New("operator identifier cannot be empty")
	}
	cleanReason := strings.TrimSpace(reason)
	if cleanReason == "" {
		return nil, errors.New("rearm reason cannot be empty")
	}

	taskID := lease.TaskID()
	dataLock, err := s.AcquireLock(ctx, taskID, LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		return nil, fmt.Errorf("acquiring data lock to rearm step on %s: %w", taskID, err)
	}
	defer dataLock.Release()

	t, err := s.Load(taskID)
	if err != nil {
		return nil, fmt.Errorf("loading task %s to rearm step: %w", taskID, err)
	}

	// Reject terminal task states before mutation
	if t.Status == TaskComplete || t.Status == TaskFailed || t.Status == TaskCancelled {
		return nil, fmt.Errorf("%w: task %s has status %q", ErrTerminalTask, taskID, t.Status)
	}

	step := t.FindStep(cleanStepID)
	if step == nil {
		return nil, fmt.Errorf("%w: step %q in task %s", ErrStepNotFound, cleanStepID, taskID)
	}

	// Reject terminal step states
	if step.Status == StepComplete || step.Status == StepDone || step.Status == StepFailed || step.Status == StepSkipped || step.Status == StepCancelled {
		return nil, fmt.Errorf("cannot rearm terminal step %s (status: %q)", cleanStepID, step.Status)
	}

	// Defensive progress initialization
	if step.Progress == nil {
		step.Progress = &StepProgress{
			History: NewStepEvaluationHistory(),
		}
	}
	if step.Progress.History == nil {
		step.Progress.History = NewStepEvaluationHistory()
	}

	now := time.Now()
	grantID := "grant-" + uuid.NewString()
	audit := StallRearmAuditRecord{
		GrantID:                 grantID,
		GrantedAt:               now,
		Operator:                cleanOperator,
		Reason:                  cleanReason,
		CumulativeStallsAtGrant: step.Progress.CumulativeStalls,
		PreviousTaskStatus:      t.Status,
		PreviousStepStatus:      step.Status,
	}

	step.Progress.RearmAudits = append(step.Progress.RearmAudits, audit)
	if err := step.Progress.ValidateWatermarks(); err != nil {
		return nil, fmt.Errorf("validating watermarks after rearm: %w", err)
	}
	step.Progress.StallStreak = 0
	step.Progress.OscillationStreak = 0
	step.Progress.LastReason = fmt.Sprintf("rearmed by operator %s: %s", cleanOperator, cleanReason)

	if step.Status == StepBlocked {
		step.Status = StepRunning
	}
	if t.Status == TaskBlocked || t.Status == TaskNeedsHuman {
		t.Status = TaskPaused
	}
	t.UpdatedAt = now

	if err := t.Validate(); err != nil {
		return nil, fmt.Errorf("validating task %s after rearm: %w", taskID, err)
	}

	if err := s.Save(t); err != nil {
		return nil, fmt.Errorf("saving task %s after rearm: %w", taskID, err)
	}

	return t, nil
}

// RearmTaskStep is the administrative wrapper for out-of-band operator execution.
// It acquires an exclusive Tier 2 execution lease for the administrative intervention,
// executes the shared RearmStepProgress mutation, and releases the lease upon completion.
func (s *Store) RearmTaskStep(
	ctx context.Context,
	taskID, stepID, operator, reason string,
) (*PersistentTask, error) {
	if !validID(taskID) {
		return nil, fmt.Errorf("%w: %q", ErrInvalidTaskID, taskID)
	}
	if strings.TrimSpace(stepID) == "" {
		return nil, fmt.Errorf("%w: empty step id", ErrStepNotFound)
	}
	if strings.TrimSpace(operator) == "" {
		return nil, errors.New("operator identifier cannot be empty")
	}
	if strings.TrimSpace(reason) == "" {
		return nil, errors.New("rearm reason cannot be empty")
	}

	adminRunID := "admin-rearm-" + uuid.NewString()[:8]
	lease, err := s.AcquireExecutionLease(ctx, taskID, adminRunID, LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		return nil, fmt.Errorf("acquiring administrative execution lease on %s: %w", taskID, err)
	}
	defer lease.Release()

	return s.RearmStepProgress(ctx, lease, stepID, operator, reason)
}

// -------------------------------------------------------------------------
// Steering & Task Lifecycle Control (Stage 5.1)
// -------------------------------------------------------------------------

// EnqueueSteering adds an operator steering directive to the task's durable queue.
// Invariants enforced:
// 1. Requires only the Tier 1 data lock; never requires the Tier 2 execution lease.
// 2. Can be safely invoked while an active runner holds the execution lease.
// 3. Rejects terminal tasks (TaskComplete, TaskFailed, TaskCancelled).
// 4. Assigns a unique UUID, timestamp, and SteeringPending status.
// 5. Append-only: never mutates or overwrites historical steering records.
// 6. Never resets CumulativeStalls, TotalIterations, TotalTokens, or TotalRuns.
func (s *Store) EnqueueSteering(ctx context.Context, taskID, directive string) (*SteeringRecord, error) {
	if !validID(taskID) {
		return nil, fmt.Errorf("%w: %q", ErrInvalidTaskID, taskID)
	}
	cleanDirective := strings.TrimSpace(directive)
	if cleanDirective == "" {
		return nil, ErrEmptyDirective
	}

	dataLock, err := s.AcquireLock(ctx, taskID, LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		return nil, fmt.Errorf("acquiring data lock to enqueue steering on %s: %w", taskID, err)
	}
	defer dataLock.Release()

	t, err := s.Load(taskID)
	if err != nil {
		return nil, fmt.Errorf("loading task %s to enqueue steering: %w", taskID, err)
	}

	if t.Status == TaskComplete || t.Status == TaskFailed || t.Status == TaskCancelled {
		return nil, fmt.Errorf("%w: cannot enqueue steering on task %s in status %q", ErrTerminalTask, taskID, t.Status)
	}

	if t.Steering == nil {
		t.Steering = make([]SteeringRecord, 0)
	}

	now := time.Now().UTC()
	rec := SteeringRecord{
		ID:        uuid.NewString(),
		TaskID:    taskID,
		Directive: cleanDirective,
		Status:    SteeringPending,
		IssuedAt:  now,
	}

	t.Steering = append(t.Steering, rec)
	t.UpdatedAt = now

	if err := s.Save(t); err != nil {
		return nil, fmt.Errorf("saving task %s after enqueueing steering: %w", taskID, err)
	}

	return &rec, nil
}

// GetPendingSteering returns all un-injected operator directives for a task.
// Requires only the Tier 1 data lock.
func (s *Store) GetPendingSteering(ctx context.Context, taskID string) ([]SteeringRecord, error) {
	if !validID(taskID) {
		return nil, fmt.Errorf("%w: %q", ErrInvalidTaskID, taskID)
	}

	dataLock, err := s.AcquireLock(ctx, taskID, LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		return nil, fmt.Errorf("acquiring data lock to get pending steering on %s: %w", taskID, err)
	}
	defer dataLock.Release()

	t, err := s.Load(taskID)
	if err != nil {
		return nil, fmt.Errorf("loading task %s to get pending steering: %w", taskID, err)
	}

	var pending []SteeringRecord
	for _, rec := range t.Steering {
		if rec.Status == SteeringPending {
			pending = append(pending, rec)
		}
	}
	return pending, nil
}

// ClaimPendingSteering atomically transitions pending and unacknowledged delivered directives
// to SteeringDelivered, associating them with the active RunID.
// For callers holding an execution lease, prefer ClaimPendingSteeringWithLease, which
// enforces lease validity and run ownership.
// Invariant: Leaves InjectedAt unset (nil); InjectedAt is recorded when directives are
// actually inserted into model context before provider dispatch (see RecordSteeringInjected).
func (s *Store) ClaimPendingSteering(ctx context.Context, taskID, runID string) ([]SteeringRecord, error) {
	return s.claimPendingSteering(ctx, taskID, runID, nil)
}

// ClaimPendingSteeringWithLease claims pending steering directives only when backed by a
// valid execution lease whose RunID matches runID and whose epoch/identity matches disk state.
func (s *Store) ClaimPendingSteeringWithLease(ctx context.Context, lease Lease, runID string) ([]SteeringRecord, error) {
	if lease == nil || !lease.IsValid() {
		return nil, errors.New("valid execution lease required to claim steering")
	}
	cleanRunID := strings.TrimSpace(runID)
	if cleanRunID == "" {
		cleanRunID = lease.RunID()
	} else if cleanRunID != lease.RunID() {
		return nil, fmt.Errorf("steering claim runID %q does not match lease runID %q", cleanRunID, lease.RunID())
	}
	return s.claimPendingSteering(ctx, lease.TaskID(), cleanRunID, lease)
}

// verifyTaskLease validates that a non-nil lease still matches the on-disk task
// ownership and fencing epoch under the Tier 1 data lock.
func verifyTaskLease(t *PersistentTask, lease Lease) error {
	if lease == nil {
		return nil
	}
	if !lease.IsValid() {
		return errors.New("execution lease is no longer valid")
	}
	leaseRunID := lease.RunID()
	if t.ActiveRunID != "" && t.ActiveRunID != leaseRunID {
		return fmt.Errorf("task %s is owned by active run %s, not lease run %s", t.ID, t.ActiveRunID, leaseRunID)
	}
	if wl, ok := lease.(*WorkerLease); ok {
		for i := range t.Runs {
			if t.Runs[i].RunID != leaseRunID {
				continue
			}
			rec := &t.Runs[i]
			if !rec.CompletedAt.IsZero() {
				return fmt.Errorf("%w: worker lease run %s is already closed", ErrRunClosed, leaseRunID)
			}
			if rec.WorkerEpoch != wl.WorkerEpoch() {
				return fmt.Errorf("worker lease epoch %d does not match persisted epoch %d for run %s",
					wl.WorkerEpoch(), rec.WorkerEpoch, leaseRunID)
			}
			if rec.WorkerID != wl.WorkerID() {
				return fmt.Errorf("worker lease id %q does not match persisted id %q for run %s",
					wl.WorkerID(), rec.WorkerID, leaseRunID)
			}
			if rec.WorkerInstanceID != wl.WorkerInstanceID() {
				return fmt.Errorf("worker lease instance %q does not match persisted instance %q for run %s",
					wl.WorkerInstanceID(), rec.WorkerInstanceID, leaseRunID)
			}
			if rec.AssignmentID != wl.AssignmentID() {
				return fmt.Errorf("worker lease assignment %q does not match persisted assignment %q for run %s",
					wl.AssignmentID(), rec.AssignmentID, leaseRunID)
			}
			return nil
		}
		return nil
	}
	for i := range t.Runs {
		if t.Runs[i].RunID == leaseRunID && !t.Runs[i].CompletedAt.IsZero() {
			return fmt.Errorf("%w: lease run %s is already closed", ErrRunClosed, leaseRunID)
		}
	}
	return nil
}

func (s *Store) claimPendingSteering(ctx context.Context, taskID, runID string, lease Lease) ([]SteeringRecord, error) {
	if !validID(taskID) {
		return nil, fmt.Errorf("%w: %q", ErrInvalidTaskID, taskID)
	}
	cleanRunID := strings.TrimSpace(runID)
	if cleanRunID == "" {
		return nil, errors.New("claim requires non-empty runID")
	}

	dataLock, err := s.AcquireLock(ctx, taskID, LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		return nil, fmt.Errorf("acquiring data lock to claim steering on %s: %w", taskID, err)
	}
	defer dataLock.Release()

	t, err := s.Load(taskID)
	if err != nil {
		return nil, fmt.Errorf("loading task %s to claim steering: %w", taskID, err)
	}

	if err := verifyTaskLease(t, lease); err != nil {
		return nil, err
	}

	// Execution lease ownership check: do not allow a run to claim or recover directives
	// if another run is recorded as the active owner.
	if t.ActiveRunID != "" && t.ActiveRunID != cleanRunID {
		return nil, fmt.Errorf("task %s is owned by active run %s, cannot claim with %s", taskID, t.ActiveRunID, cleanRunID)
	}

	now := time.Now().UTC()
	var claimed []SteeringRecord
	for i := range t.Steering {
		// 1. New pending directives
		if t.Steering[i].Status == SteeringPending {
			t.Steering[i].Status = SteeringDelivered
			t.Steering[i].RunID = cleanRunID
			t.Steering[i].InjectedAt = nil // Unset at claim time
			claimed = append(claimed, t.Steering[i])
			continue
		}
		// 2. Previously delivered but unacknowledged directives from prior runs
		if t.Steering[i].Status == SteeringDelivered && t.Steering[i].AcknowledgedAt == nil {
			if t.Steering[i].RunID != cleanRunID {
				// Re-attribute to active run and reset InjectedAt until context insertion
				t.Steering[i].RunID = cleanRunID
				t.Steering[i].InjectedAt = nil
				claimed = append(claimed, t.Steering[i])
			}
		}
		// 3. Acknowledged directives (Status == SteeringAcknowledged) are never reclaimed.
	}

	if len(claimed) > 0 {
		t.UpdatedAt = now
		if err := s.Save(t); err != nil {
			return nil, fmt.Errorf("saving task %s after claiming steering: %w", taskID, err)
		}
	}

	return claimed, nil
}

// RecordSteeringInjected updates InjectedAt on disk for the specified directive IDs
// under the Tier 1 data lock when directives are incorporated into model context.
// What InjectedAt guarantees: The directive was formatted with its attribution marker
// and inserted into the model message context for this turn. It does NOT guarantee
// provider network receipt (which is proved by turn completion and AcknowledgeSteering).
func (s *Store) RecordSteeringInjected(ctx context.Context, taskID string, directiveIDs []string, injectedAt time.Time) error {
	return s.recordSteeringInjected(ctx, taskID, directiveIDs, injectedAt, "", nil)
}

// RecordSteeringInjectedWithLease records InjectedAt only when backed by a valid execution
// lease matching on-disk epoch/identity and every targeted directive belongs to lease.RunID().
func (s *Store) RecordSteeringInjectedWithLease(ctx context.Context, lease Lease, directiveIDs []string, injectedAt time.Time) error {
	if lease == nil || !lease.IsValid() {
		return errors.New("valid execution lease required to record steering injection")
	}
	return s.recordSteeringInjected(ctx, lease.TaskID(), directiveIDs, injectedAt, lease.RunID(), lease)
}

func (s *Store) recordSteeringInjected(ctx context.Context, taskID string, directiveIDs []string, injectedAt time.Time, expectedRunID string, lease Lease) error {
	if !validID(taskID) {
		return fmt.Errorf("%w: %q", ErrInvalidTaskID, taskID)
	}
	if len(directiveIDs) == 0 {
		return nil
	}

	targets := make(map[string]struct{}, len(directiveIDs))
	for _, id := range directiveIDs {
		clean := strings.TrimSpace(id)
		if clean != "" {
			targets[clean] = struct{}{}
		}
	}
	if len(targets) == 0 {
		return nil
	}

	dataLock, err := s.AcquireLock(ctx, taskID, LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		return fmt.Errorf("acquiring data lock to record steering injection on %s: %w", taskID, err)
	}
	defer dataLock.Release()

	t, err := s.Load(taskID)
	if err != nil {
		return fmt.Errorf("loading task %s to record steering injection: %w", taskID, err)
	}

	if err := verifyTaskLease(t, lease); err != nil {
		return err
	}

	updatedCount := 0
	for i := range t.Steering {
		if _, ok := targets[t.Steering[i].ID]; ok {
			if expectedRunID != "" && t.Steering[i].RunID != expectedRunID {
				return fmt.Errorf("directive %s belongs to run %q, not lease run %q",
					t.Steering[i].ID, t.Steering[i].RunID, expectedRunID)
			}
			ts := injectedAt.UTC()
			t.Steering[i].InjectedAt = &ts
			updatedCount++
		}
	}

	if updatedCount > 0 {
		t.UpdatedAt = time.Now().UTC()
		if err := s.Save(t); err != nil {
			return fmt.Errorf("saving task %s after recording steering injection: %w", taskID, err)
		}
	}

	return nil
}

// AcknowledgeSteering atomically marks specified directives as SteeringAcknowledged.
// Invariants enforced:
// 1. Only updates matching directive IDs; non-matching records are preserved untouched.
// 2. Unknown or duplicate IDs in directiveIDs are handled deterministically and safely.
// 3. Sets AcknowledgedAt timestamp on transitioned records.
// 4. Sets InjectedAt if it was not already set.
func (s *Store) AcknowledgeSteering(ctx context.Context, taskID string, directiveIDs []string) error {
	return s.acknowledgeSteering(ctx, taskID, directiveIDs, "", nil)
}

// AcknowledgeSteeringWithLease marks specified directives as SteeringAcknowledged only when
// backed by a valid execution lease matching on-disk epoch/identity and every targeted directive
// belongs to lease.RunID().
func (s *Store) AcknowledgeSteeringWithLease(ctx context.Context, lease Lease, directiveIDs []string) error {
	if lease == nil || !lease.IsValid() {
		return errors.New("valid execution lease required to acknowledge steering")
	}
	return s.acknowledgeSteering(ctx, lease.TaskID(), directiveIDs, lease.RunID(), lease)
}

func (s *Store) acknowledgeSteering(ctx context.Context, taskID string, directiveIDs []string, expectedRunID string, lease Lease) error {
	if !validID(taskID) {
		return fmt.Errorf("%w: %q", ErrInvalidTaskID, taskID)
	}
	if len(directiveIDs) == 0 {
		return nil
	}

	targets := make(map[string]struct{}, len(directiveIDs))
	for _, id := range directiveIDs {
		clean := strings.TrimSpace(id)
		if clean != "" {
			targets[clean] = struct{}{}
		}
	}
	if len(targets) == 0 {
		return nil
	}

	dataLock, err := s.AcquireLock(ctx, taskID, LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		return fmt.Errorf("acquiring data lock to acknowledge steering on %s: %w", taskID, err)
	}
	defer dataLock.Release()

	t, err := s.Load(taskID)
	if err != nil {
		return fmt.Errorf("loading task %s to acknowledge steering: %w", taskID, err)
	}

	if err := verifyTaskLease(t, lease); err != nil {
		return err
	}

	now := time.Now().UTC()
	updatedCount := 0
	for i := range t.Steering {
		if _, ok := targets[t.Steering[i].ID]; ok {
			if expectedRunID != "" && t.Steering[i].RunID != expectedRunID {
				return fmt.Errorf("directive %s belongs to run %q, not lease run %q",
					t.Steering[i].ID, t.Steering[i].RunID, expectedRunID)
			}
			if t.Steering[i].Status != SteeringAcknowledged {
				t.Steering[i].Status = SteeringAcknowledged
				ackAt := now
				t.Steering[i].AcknowledgedAt = &ackAt
				if t.Steering[i].InjectedAt == nil {
					t.Steering[i].InjectedAt = &ackAt
				}
				updatedCount++
			}
		}
	}

	if updatedCount > 0 {
		t.UpdatedAt = now
		if err := s.Save(t); err != nil {
			return fmt.Errorf("saving task %s after acknowledging steering: %w", taskID, err)
		}
	}

	return nil
}

// PauseTask transitions an active task to TaskPaused.
// Invariants enforced:
// 1. Rejects terminal tasks (TaskComplete, TaskFailed, TaskCancelled).
// 2. Rejects TaskBlocked (must be resolved or re-armed).
// 3. Idempotent if task is already TaskPaused.
// 4. Settles any dangling active run record as RunInterrupted with ExitPaused (7).
func (s *Store) PauseTask(ctx context.Context, taskID, reason string) error {
	if !validID(taskID) {
		return fmt.Errorf("%w: %q", ErrInvalidTaskID, taskID)
	}

	dataLock, err := s.AcquireLock(ctx, taskID, LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		return fmt.Errorf("acquiring data lock to pause task %s: %w", taskID, err)
	}
	defer dataLock.Release()

	t, err := s.Load(taskID)
	if err != nil {
		return fmt.Errorf("loading task %s to pause: %w", taskID, err)
	}

	if t.Status == TaskComplete || t.Status == TaskFailed || t.Status == TaskCancelled {
		return fmt.Errorf("%w: cannot pause terminal task %s in status %q", ErrTerminalTask, taskID, t.Status)
	}
	if t.Status == TaskBlocked {
		return fmt.Errorf("cannot pause blocked task %s: task is awaiting operator intervention", taskID)
	}

	targetRunID := t.ActiveRunID
	if targetRunID == "" && len(t.Runs) > 0 && t.Runs[len(t.Runs)-1].Outcome == RunInterrupted {
		targetRunID = t.Runs[len(t.Runs)-1].RunID
	}

	// Idempotent if task is already paused and has no open or generically-interrupted run requiring ExitPaused.
	if t.Status == TaskPaused && (targetRunID == "" || (len(t.Runs) > 0 && t.Runs[len(t.Runs)-1].ExitCode == ExitPaused)) {
		return nil
	}

	now := time.Now().UTC()
	t.Status = TaskPaused
	t.UpdatedAt = now

	if targetRunID != "" {
		for i := range t.Runs {
			if t.Runs[i].RunID == targetRunID {
				if t.Runs[i].CompletedAt.IsZero() {
					t.Runs[i].CompletedAt = now
					if t.Runs[i].Duration == 0 {
						t.Runs[i].Duration = now.Sub(t.Runs[i].StartedAt)
					}
				}
				t.Runs[i].Outcome = RunInterrupted
				t.Runs[i].ExitCode = ExitPaused
				pauseSummary := "task paused by operator"
				if strings.TrimSpace(reason) != "" {
					pauseSummary = fmt.Sprintf("task paused by operator: %s", strings.TrimSpace(reason))
				}
				t.Runs[i].Summary = pauseSummary
				break
			}
		}
		t.ActiveRunID = ""
	}

	if err := s.Save(t); err != nil {
		return fmt.Errorf("saving task %s after pause: %w", taskID, err)
	}

	return nil
}

// CancelTask transitions a task to TaskCancelled.
// Invariants enforced:
// 1. Rejects completed tasks (TaskComplete is terminal success).
// 2. Idempotent if task is already TaskCancelled.
// 3. Settles any dangling active run record as RunInterrupted with ExitTerminal (2).
// 4. Sets active step to StepSkipped if it was running or ready.
// 5. Irreversible: cancelled tasks cannot be restarted or rearmed.
func (s *Store) CancelTask(ctx context.Context, taskID, reason string) error {
	if !validID(taskID) {
		return fmt.Errorf("%w: %q", ErrInvalidTaskID, taskID)
	}

	dataLock, err := s.AcquireLock(ctx, taskID, LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		return fmt.Errorf("acquiring data lock to cancel task %s: %w", taskID, err)
	}
	defer dataLock.Release()

	t, err := s.Load(taskID)
	if err != nil {
		return fmt.Errorf("loading task %s to cancel: %w", taskID, err)
	}

	if t.Status == TaskCancelled {
		return nil
	}
	if t.Status == TaskComplete {
		return fmt.Errorf("%w: cannot cancel completed task %s", ErrTerminalTask, taskID)
	}

	now := time.Now().UTC()
	t.Status = TaskCancelled
	t.UpdatedAt = now

	if t.ActiveRunID != "" {
		staleRunID := t.ActiveRunID
		for i := range t.Runs {
			if t.Runs[i].RunID == staleRunID && t.Runs[i].CompletedAt.IsZero() {
				t.Runs[i].CompletedAt = now
				t.Runs[i].Outcome = RunInterrupted
				t.Runs[i].ExitCode = ExitTerminal
				if t.Runs[i].Duration == 0 {
					t.Runs[i].Duration = now.Sub(t.Runs[i].StartedAt)
				}
				cancelSummary := "task cancelled by operator"
				if strings.TrimSpace(reason) != "" {
					cancelSummary = fmt.Sprintf("task cancelled by operator: %s", strings.TrimSpace(reason))
				}
				t.Runs[i].Summary = cancelSummary
				break
			}
		}
		t.ActiveRunID = ""
	}

	if t.ActiveStepID != "" {
		if st := t.FindStep(t.ActiveStepID); st != nil && (st.Status == StepRunning || st.Status == StepReady) {
			st.Status = StepSkipped
		}
	}

	if err := s.Save(t); err != nil {
		return fmt.Errorf("saving task %s after cancellation: %w", taskID, err)
	}

	return nil
}

// ReserveNextTaskTurnIteration reserves the next turn using DefaultStore.
func ReserveNextTaskTurnIteration(ctx context.Context, lease Lease) (ReservationResult, error) {
	return DefaultStore().ReserveNextTurnIteration(ctx, lease)
}

// ReconcileTaskTurnUsage reconciles turn usage using DefaultStore.
func ReconcileTaskTurnUsage(ctx context.Context, lease Lease, turnIndex int, promptTokens, completionTokens int64, duration time.Duration, hasAmbiguousAttempts bool) (*PersistentTask, error) {
	return DefaultStore().ReconcileTurnUsage(ctx, lease, turnIndex, promptTokens, completionTokens, duration, hasAmbiguousAttempts)
}

// AcknowledgeTaskUnknownTokens records operator acknowledgement using DefaultStore.
func AcknowledgeTaskUnknownTokens(ctx context.Context, lease Lease, operator, reason string) (*PersistentTask, error) {
	return DefaultStore().AcknowledgeUnknownTokens(ctx, lease, operator, reason)
}

// RearmTaskStep rearms a plan step using DefaultStore.
func RearmTaskStep(ctx context.Context, taskID, stepID, operator, reason string) (*PersistentTask, error) {
	return DefaultStore().RearmTaskStep(ctx, taskID, stepID, operator, reason)
}

// StartTaskRun acquires an execution lease and starts a run using the DefaultStore.
func StartTaskRun(ctx context.Context, taskID, newRunID string, opts LockOptions) (*ExecutionLease, *PersistentTask, error) {
	return DefaultStore().StartRun(ctx, taskID, newRunID, opts)
}

// FinishTaskRun finishes a run and settles task state using the DefaultStore.
func FinishTaskRun(ctx context.Context, lease Lease, outcome RunOutcome, exitCode int, summary string) (*PersistentTask, error) {
	return DefaultStore().FinishRun(ctx, lease, outcome, exitCode, summary)
}

// EnqueueSteering adds an operator steering directive using DefaultStore.
func EnqueueSteering(ctx context.Context, taskID, directive string) (*SteeringRecord, error) {
	return DefaultStore().EnqueueSteering(ctx, taskID, directive)
}

// GetPendingSteering returns all un-injected operator directives using DefaultStore.
func GetPendingSteering(ctx context.Context, taskID string) ([]SteeringRecord, error) {
	return DefaultStore().GetPendingSteering(ctx, taskID)
}

// ClaimPendingSteering claims all pending directives using DefaultStore.
func ClaimPendingSteering(ctx context.Context, taskID, runID string) ([]SteeringRecord, error) {
	return DefaultStore().ClaimPendingSteering(ctx, taskID, runID)
}

// RecordSteeringInjected records the time directives were inserted into model context using DefaultStore.
func RecordSteeringInjected(ctx context.Context, taskID string, directiveIDs []string, injectedAt time.Time) error {
	return DefaultStore().RecordSteeringInjected(ctx, taskID, directiveIDs, injectedAt)
}

// AcknowledgeSteering marks specified directives as acknowledged using DefaultStore.
func AcknowledgeSteering(ctx context.Context, taskID string, directiveIDs []string) error {
	return DefaultStore().AcknowledgeSteering(ctx, taskID, directiveIDs)
}

// PauseTask pauses a task using DefaultStore.
func PauseTask(ctx context.Context, taskID, reason string) error {
	return DefaultStore().PauseTask(ctx, taskID, reason)
}

// CancelTask cancels a task using DefaultStore.
func CancelTask(ctx context.Context, taskID, reason string) error {
	return DefaultStore().CancelTask(ctx, taskID, reason)
}

// -------------------------------------------------------------------------
// Plan Repair & DAG Engine (Stage 6)
// -------------------------------------------------------------------------

// RepairPlan applies an evaluated RepairDecision to a task under Tier 1 lock.
func (s *Store) RepairPlan(
	ctx context.Context,
	taskID string,
	decision RepairDecision,
	newSteps []PlanStep,
) (*PersistentTask, error) {
	if !validID(taskID) {
		return nil, fmt.Errorf("%w: %q", ErrInvalidTaskID, taskID)
	}
	dataLock, err := s.AcquireLock(ctx, taskID, LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		return nil, fmt.Errorf("acquiring data lock to repair plan on %s: %w", taskID, err)
	}
	defer dataLock.Release()

	t, err := s.Load(taskID)
	if err != nil {
		return nil, fmt.Errorf("loading task %s to repair plan: %w", taskID, err)
	}

	repaired, err := ApplyPlanRepair(t, decision, newSteps)
	if err != nil {
		return nil, err
	}

	if err := s.Save(repaired); err != nil {
		return nil, fmt.Errorf("saving repaired task %s: %w", taskID, err)
	}
	return repaired, nil
}

// RepairPlanWithLease applies an evaluated RepairDecision to a task using an existing execution lease.
func (s *Store) RepairPlanWithLease(
	ctx context.Context,
	lease *ExecutionLease,
	decision RepairDecision,
	newSteps []PlanStep,
) (*PersistentTask, error) {
	if lease == nil || !lease.IsValid() {
		return nil, errors.New("valid execution lease required to repair plan")
	}
	taskID := lease.TaskID()

	dataLock, err := s.AcquireLock(ctx, taskID, LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		return nil, fmt.Errorf("acquiring data lock to repair plan on %s: %w", taskID, err)
	}
	defer dataLock.Release()

	t, err := s.Load(taskID)
	if err != nil {
		return nil, fmt.Errorf("loading task %s to repair plan: %w", taskID, err)
	}

	repaired, err := ApplyPlanRepair(t, decision, newSteps)
	if err != nil {
		return nil, err
	}

	if err := s.Save(repaired); err != nil {
		return nil, fmt.Errorf("saving repaired task %s: %w", taskID, err)
	}
	return repaired, nil
}

// AdvanceDAG recalculates step readiness and advances the active step to the next ready step.
func (s *Store) AdvanceDAG(
	ctx context.Context,
	taskID string,
) (*PersistentTask, error) {
	if !validID(taskID) {
		return nil, fmt.Errorf("%w: %q", ErrInvalidTaskID, taskID)
	}
	dataLock, err := s.AcquireLock(ctx, taskID, LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		return nil, fmt.Errorf("acquiring data lock to advance DAG on %s: %w", taskID, err)
	}
	defer dataLock.Release()

	t, err := s.Load(taskID)
	if err != nil {
		return nil, fmt.Errorf("loading task %s to advance DAG: %w", taskID, err)
	}

	updatedSteps, err := RecalculateStepReadiness(t.Steps)
	if err != nil {
		return nil, fmt.Errorf("recalculating readiness on %s: %w", taskID, err)
	}
	t.Steps = updatedSteps

	nextReady := FindNextReadyStep(t.Steps)
	if nextReady != nil {
		t.ActiveStepID = nextReady.ID
		if t.Status == TaskPending {
			t.Status = TaskRunning
		}
	} else {
		if complete, _ := IsDAGComplete(t.Steps); complete {
			t.Status = TaskComplete
			t.ActiveStepID = ""
		}
	}

	t.UpdatedAt = time.Now()
	if err := s.Save(t); err != nil {
		return nil, fmt.Errorf("saving advanced task %s: %w", taskID, err)
	}
	return t, nil
}

// AdvanceDAGWithLease recalculates step readiness and advances active step using an existing lease.
func (s *Store) AdvanceDAGWithLease(
	ctx context.Context,
	lease *ExecutionLease,
) (*PersistentTask, error) {
	if lease == nil || !lease.IsValid() {
		return nil, errors.New("valid execution lease required to advance DAG")
	}
	taskID := lease.TaskID()

	dataLock, err := s.AcquireLock(ctx, taskID, LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		return nil, fmt.Errorf("acquiring data lock to advance DAG on %s: %w", taskID, err)
	}
	defer dataLock.Release()

	t, err := s.Load(taskID)
	if err != nil {
		return nil, fmt.Errorf("loading task %s to advance DAG: %w", taskID, err)
	}

	updatedSteps, err := RecalculateStepReadiness(t.Steps)
	if err != nil {
		return nil, fmt.Errorf("recalculating readiness on %s: %w", taskID, err)
	}
	t.Steps = updatedSteps

	nextReady := FindNextReadyStep(t.Steps)
	if nextReady != nil {
		t.ActiveStepID = nextReady.ID
		if t.Status == TaskPending {
			t.Status = TaskRunning
		}
	} else {
		if complete, _ := IsDAGComplete(t.Steps); complete {
			t.Status = TaskComplete
			t.ActiveStepID = ""
		}
	}

	t.UpdatedAt = time.Now()
	if err := s.Save(t); err != nil {
		return nil, fmt.Errorf("saving advanced task %s: %w", taskID, err)
	}
	return t, nil
}

// DiagnoseAndRepairStep diagnoses a step failure, evaluates a repair strategy, and applies the repair.
func (s *Store) DiagnoseAndRepairStep(
	ctx context.Context,
	taskID, stepID string,
	ev TurnEvidence,
	newSteps []PlanStep,
) (RepairDecision, *PersistentTask, error) {
	if !validID(taskID) {
		return RepairDecision{}, nil, fmt.Errorf("%w: %q", ErrInvalidTaskID, taskID)
	}
	dataLock, err := s.AcquireLock(ctx, taskID, LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		return RepairDecision{}, nil, fmt.Errorf("acquiring data lock to diagnose and repair on %s: %w", taskID, err)
	}
	defer dataLock.Release()

	t, err := s.Load(taskID)
	if err != nil {
		return RepairDecision{}, nil, fmt.Errorf("loading task %s to diagnose and repair: %w", taskID, err)
	}

	step, _ := FindStepByID(t.Steps, stepID)
	if step == nil {
		return RepairDecision{}, nil, fmt.Errorf("%w: %s", ErrStepNotFound, stepID)
	}

	diag := DiagnoseStepFailure(step, ev, nil, nil, t.Steps, &t.Budget)
	decision := EvaluateRepairStrategy(diag, t)

	repaired, err := ApplyPlanRepair(t, decision, newSteps)
	if err != nil {
		return decision, nil, err
	}

	if err := s.Save(repaired); err != nil {
		return decision, nil, fmt.Errorf("saving repaired task %s: %w", taskID, err)
	}
	return decision, repaired, nil
}

// DiagnoseAndRepairStepWithLease diagnoses and repairs a step using an existing execution lease.
func (s *Store) DiagnoseAndRepairStepWithLease(
	ctx context.Context,
	lease *ExecutionLease,
	stepID string,
	ev TurnEvidence,
	newSteps []PlanStep,
) (RepairDecision, *PersistentTask, error) {
	if lease == nil || !lease.IsValid() {
		return RepairDecision{}, nil, errors.New("valid execution lease required to diagnose and repair step")
	}
	taskID := lease.TaskID()

	dataLock, err := s.AcquireLock(ctx, taskID, LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		return RepairDecision{}, nil, fmt.Errorf("acquiring data lock to diagnose and repair on %s: %w", taskID, err)
	}
	defer dataLock.Release()

	t, err := s.Load(taskID)
	if err != nil {
		return RepairDecision{}, nil, fmt.Errorf("loading task %s to diagnose and repair: %w", taskID, err)
	}

	step, _ := FindStepByID(t.Steps, stepID)
	if step == nil {
		return RepairDecision{}, nil, fmt.Errorf("%w: %s", ErrStepNotFound, stepID)
	}

	diag := DiagnoseStepFailure(step, ev, nil, nil, t.Steps, &t.Budget)
	decision := EvaluateRepairStrategy(diag, t)

	repaired, err := ApplyPlanRepair(t, decision, newSteps)
	if err != nil {
		return decision, nil, err
	}

	if err := s.Save(repaired); err != nil {
		return decision, nil, fmt.Errorf("saving repaired task %s: %w", taskID, err)
	}
	return decision, repaired, nil
}

// -------------------------------------------------------------------------
// Default Package-Level Convenience Functions
// -------------------------------------------------------------------------

// LoadTask loads a PersistentTask using the DefaultStore.
func LoadTask(id string) (*PersistentTask, error) {
	return DefaultStore().Load(id)
}

// SaveTask persists a PersistentTask using the DefaultStore.
func SaveTask(t *PersistentTask) error {
	return DefaultStore().Save(t)
}

// DeleteTask removes a PersistentTask using the DefaultStore.
func DeleteTask(id string) error {
	return DefaultStore().Delete(id)
}

// ListTasks lists all valid tasks using the DefaultStore.
func ListTasks() ([]PersistentTask, error) {
	return DefaultStore().List()
}

// ListCorruptTasks lists all tasks and corruptions using the DefaultStore.
func ListCorruptTasks() ([]PersistentTask, []Corruption, error) {
	return DefaultStore().ListCorrupt()
}
