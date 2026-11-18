package task

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

// ApplyWorkspaceHooks provides interception hooks for testing and fault injection.
type ApplyWorkspaceHooks struct {
	BeforePreconditionCheck func(item *RollbackJournalItem)
	AfterPreconditionCheck  func(item *RollbackJournalItem)
	BeforeItemApply         func(item *RollbackJournalItem, tmpPath, livePath string)
	AfterItemApply          func(item *RollbackJournalItem, livePath string)
	BeforeJournalCheckpoint func(item *RollbackJournalItem)
	AfterJournalCheckpoint  func(item *RollbackJournalItem)
	AfterItemReconcile      func(item *RollbackJournalItem, res ItemReconciliationResult)
	VerifySameFilesystem    func(pathA, pathB string) error
	Chmod                   func(name string, mode os.FileMode) error

	// Git index restoration hooks
	BeforeIndexStateSave    func(journal *RollbackJournal)
	BeforeIndexRestore      func(journal *RollbackJournal)
	AfterIndexRestore       func(journal *RollbackJournal)
	BeforeIndexCompleteSave func(journal *RollbackJournal)
	IndexRestoreHooks       RestoreIndexHooks
}

func applyChmod(name string, mode os.FileMode, hooks ApplyWorkspaceHooks) error {
	if hooks.Chmod != nil {
		return hooks.Chmod(name, mode)
	}
	return os.Chmod(name, mode)
}

func checkApplySameFilesystem(pathA, pathB string, hooks ApplyWorkspaceHooks) error {
	if hooks.VerifySameFilesystem != nil {
		return hooks.VerifySameFilesystem(pathA, pathB)
	}
	return verifySameFilesystem(pathA, pathB)
}

// ApplyWorkspaceOptions configures the execution of journaled workspace application.
type ApplyWorkspaceOptions struct {
	// TaskLock is the caller-held exclusive task lock. Required.
	TaskLock *TaskLock
	// Hooks provides test injection and fault simulation interception points.
	Hooks ApplyWorkspaceHooks
}

// ApplyWorkspaceRollback executes the forward workspace application protocol:
//
// 1. Validates the caller-held exclusive TaskLock.
// 2. Loads and validates the RollbackJournal.
// 3. Verifies all required backup and staged payload blobs before mutating the workspace.
// 4. Transitions journal state to JournalStateApplyingWorkspace and persists it.
// 5. Applies operations in deterministic alphabetical path order:
//    - OpRestoreFile:   Atomic replace with staged payload, verified against PreRollbackSHA.
//    - OpRecreateFile:  Atomic no-replace recreation, fails if destination already exists.
//    - OpQuarantineFile: Atomic move no-replace to quarantined/, preserves verified backup.
//    - OpNoop:          Zero workspace mutation, verifies snapshot baseline.
// 6. Applies operation-specific preconditions immediately before mutation.
// 7. Uses approved atomic replacement (replaceFile) and no-replace (AtomicMoveNoReplace) primitives.
// 8. Dual post-verification: validates physical SHA-256 and file mode.
// 9. Persists each item's ItemApplied state and AppliedAt timestamp stepwise.
// 10. Transitions journal to JournalStateWorkspaceApplied once all workspace operations succeed.
func ApplyWorkspaceRollback(
	ctx context.Context,
	taskID string,
	workspaceRoot string,
	store *Store,
	opts ApplyWorkspaceOptions,
) (*RollbackJournal, error) {
	// 1. Validate Caller-Owned Task Lock
	if opts.TaskLock == nil {
		return nil, fmt.Errorf("%w: caller must hold exclusive task lock for rollback application", ErrTaskLocked)
	}
	if opts.TaskLock.TaskID() != taskID {
		return nil, fmt.Errorf("%w: task lock belongs to %s, expected %s", ErrTaskLocked, opts.TaskLock.TaskID(), taskID)
	}
	if opts.TaskLock.file == nil {
		return nil, fmt.Errorf("%w: task lock descriptor is not active", ErrTaskLocked)
	}
	if err := CheckLockIdentity(opts.TaskLock.file, opts.TaskLock.path); err != nil {
		return nil, fmt.Errorf("%w: task lock file identity check failed: %w", ErrTaskLocked, err)
	}

	// 2. Validate Inputs & Clean Paths
	if !validID(taskID) {
		return nil, fmt.Errorf("%w: %q", ErrInvalidTaskID, taskID)
	}
	if store == nil {
		return nil, errors.New("cannot run rollback application with nil store")
	}

	cleanRoot, err := filepath.Abs(filepath.Clean(workspaceRoot))
	if err != nil {
		return nil, fmt.Errorf("%w: %s (%v)", ErrInvalidWorkspaceRoot, workspaceRoot, err)
	}
	rootInfo, err := os.Stat(cleanRoot)
	if err != nil || !rootInfo.IsDir() {
		return nil, fmt.Errorf("%w: %s", ErrInvalidWorkspaceRoot, cleanRoot)
	}

	// 3. Load & Validate Rollback Journal
	journal, err := store.LoadJournal(taskID)
	if err != nil {
		return nil, fmt.Errorf("load rollback journal: %w", err)
	}
	if err := journal.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrRollbackJournalValidation, err)
	}

	switch journal.State {
	case JournalStateStaged, JournalStateApplyingWorkspace:
		// Supported initial states for forward application or crash-recovery
	case JournalStateWorkspaceApplied, JournalStateRestoringIndex:
		// Workspace application already succeeded or interrupted during index restoration
		rollbackDir, err := store.RollbackDir(taskID)
		if err != nil {
			return nil, err
		}
		for i := range journal.Items {
			rec := ReconcileRollbackItem(ctx, cleanRoot, rollbackDir, &journal.Items[i])
			if rec.Classification != ItemClassificationProvenApplied {
				return nil, fmt.Errorf("%w: item %s is not physically applied in %s state: %s",
					ErrRollbackConflict, journal.Items[i].Path, journal.State, rec.Reason)
			}
		}
		journalPath, err := store.JournalPath(taskID)
		if err != nil {
			return nil, err
		}
		return restoreGitIndexPhase(ctx, cleanRoot, rollbackDir, journal, store, journalPath, opts)

	case JournalStateCompleted:
		// Idempotent completion check with physical validation
		rollbackDir, err := store.RollbackDir(taskID)
		if err != nil {
			return nil, err
		}
		for i := range journal.Items {
			rec := ReconcileRollbackItem(ctx, cleanRoot, rollbackDir, &journal.Items[i])
			if rec.Classification != ItemClassificationProvenApplied {
				return nil, fmt.Errorf("%w: item %s is not physically applied in %s state: %s",
					ErrRollbackConflict, journal.Items[i].Path, journal.State, rec.Reason)
			}
		}
		if journal.TargetIndexSHA != "" {
			loc, err := DiscoverGitRepo(cleanRoot)
			if err != nil {
				return nil, err
			}
			if !loc.IsGitRepo {
				return nil, fmt.Errorf("%w: workspace is no longer a git repository", ErrGitNotRepo)
			}
			liveBytes, err := os.ReadFile(loc.IndexPath)
			if err != nil {
				return nil, fmt.Errorf("%w: cannot read live git index: %v", ErrRollbackConflict, err)
			}
			h := sha256.Sum256(liveBytes)
			liveSHA := hex.EncodeToString(h[:])
			if !strings.EqualFold(liveSHA, journal.TargetIndexSHA) {
				return nil, fmt.Errorf("%w: live index SHA %s does not match completed target SHA %s",
					ErrRollbackConflict, liveSHA, journal.TargetIndexSHA)
			}
		}
		return journal, nil
	case JournalStateAborted:
		return nil, fmt.Errorf("%w: journal is in aborted state", ErrRollbackConflict)
	case JournalStatePending:
		return nil, fmt.Errorf("%w: journal staging was incomplete (state: %s)", ErrRollbackPreflightFailed, journal.State)
	default:
		return nil, fmt.Errorf("%w: invalid initial journal state for forward application: %s", ErrRollbackConflict, journal.State)
	}

	rollbackDir, err := store.RollbackDir(taskID)
	if err != nil {
		return nil, err
	}
	journalPath, err := store.JournalPath(taskID)
	if err != nil {
		return nil, err
	}

	// 4. Bulk Pre-Verification of Staged Payloads & Live Backups
	for i := range journal.Items {
		item := &journal.Items[i]
		switch item.Op {
		case OpRestoreFile:
			if item.BackupRelPath == "" {
				return nil, fmt.Errorf("%w: restore item %s missing backup relative path", ErrStagingVerificationFailed, item.Path)
			}
			backupPath := filepath.Join(rollbackDir, filepath.FromSlash(item.BackupRelPath))
			if !verifyBlobIntegrity(backupPath, item.PreRollbackSHA) {
				return nil, fmt.Errorf("%w: backup blob for %s corrupted or missing (expected %s)", ErrStagingVerificationFailed, item.Path, item.PreRollbackSHA)
			}
			if item.StagingRelPath == "" {
				return nil, fmt.Errorf("%w: restore item %s missing staging relative path", ErrStagingVerificationFailed, item.Path)
			}
			stagingPath := filepath.Join(rollbackDir, filepath.FromSlash(item.StagingRelPath))
			if !verifyBlobIntegrity(stagingPath, item.TargetSnapshotSHA) {
				return nil, fmt.Errorf("%w: staged payload for %s corrupted or missing (expected %s)", ErrStagingVerificationFailed, item.Path, item.TargetSnapshotSHA)
			}

		case OpRecreateFile:
			if item.StagingRelPath == "" {
				return nil, fmt.Errorf("%w: recreate item %s missing staging relative path", ErrStagingVerificationFailed, item.Path)
			}
			stagingPath := filepath.Join(rollbackDir, filepath.FromSlash(item.StagingRelPath))
			if !verifyBlobIntegrity(stagingPath, item.TargetSnapshotSHA) {
				return nil, fmt.Errorf("%w: staged payload for %s corrupted or missing (expected %s)", ErrStagingVerificationFailed, item.Path, item.TargetSnapshotSHA)
			}

		case OpQuarantineFile:
			if item.BackupRelPath == "" {
				return nil, fmt.Errorf("%w: quarantine item %s missing backup relative path", ErrStagingVerificationFailed, item.Path)
			}
			backupPath := filepath.Join(rollbackDir, filepath.FromSlash(item.BackupRelPath))
			if !verifyBlobIntegrity(backupPath, item.PreRollbackSHA) {
				return nil, fmt.Errorf("%w: backup blob for %s corrupted or missing (expected %s)", ErrStagingVerificationFailed, item.Path, item.PreRollbackSHA)
			}
			if item.QuarantineRelPath == "" {
				return nil, fmt.Errorf("%w: quarantine item %s missing quarantine relative path", ErrRollbackConflict, item.Path)
			}
			if !isValidQuarantineRelPath(item.QuarantineRelPath, item.Path) {
				return nil, fmt.Errorf("%w: quarantine item %s has invalid quarantine relative path %q", ErrRollbackConflict, item.Path, item.QuarantineRelPath)
			}

		case OpNoop:
			// No staged or backup payload required for no-op

		default:
			return nil, fmt.Errorf("%w: unsupported operation %q for %s", ErrRollbackUnsupported, item.Op, item.Path)
		}
	}

	// Verify index backup blob in store if index action is planned
	if journal.TargetIndexSHA != "" {
		if journal.PreRollbackIndexSHA == "" || !isValidSHA256(journal.PreRollbackIndexSHA) {
			return nil, fmt.Errorf("%w: missing or invalid PreRollbackIndexSHA in journal", ErrRollbackJournalValidation)
		}
		if !isValidSHA256(journal.TargetIndexSHA) {
			return nil, fmt.Errorf("%w: invalid TargetIndexSHA in journal", ErrRollbackJournalValidation)
		}
		blobsDir, err := store.BlobsDir(taskID)
		if err != nil {
			return nil, err
		}
		blobPath := filepath.Join(blobsDir, journal.TargetIndexSHA)
		if !verifyBlobIntegrity(blobPath, journal.TargetIndexSHA) {
			if _, statErr := os.Stat(blobPath); errors.Is(statErr, os.ErrNotExist) {
				return nil, fmt.Errorf("%w: git index backup blob %s is missing", ErrIndexBackupMissing, blobPath)
			}
			return nil, fmt.Errorf("%w: git index backup blob %s is corrupt", ErrBlobCorrupt, blobPath)
		}
	}

	// 5. If journal is in ApplyingWorkspace state, enter recovery flow
	if journal.State == JournalStateApplyingWorkspace {
		return recoverApplyingWorkspace(ctx, cleanRoot, rollbackDir, journal, store, journalPath, opts)
	}

	// Otherwise, journal.State == JournalStateStaged:
	// Persist ApplyingWorkspace State
	journal.State = JournalStateApplyingWorkspace
	journal.UpdatedAt = time.Now()
	if err := store.SaveJournal(journal); err != nil {
		return nil, fmt.Errorf("persist applying_workspace journal state: %w", err)
	}
	_ = syncParentDir(journalPath)

	// 6. Stepwise Application Loop (Deterministic Alphabetical Path Order)
	indices := make([]int, len(journal.Items))
	for i := range indices {
		indices[i] = i
	}
	sort.Slice(indices, func(i, j int) bool {
		return journal.Items[indices[i]].Path < journal.Items[indices[j]].Path
	})

	for _, idx := range indices {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		// Ensure lock descriptor remains open and held
		if opts.TaskLock.file == nil {
			return nil, fmt.Errorf("%w: task lock was released during application", ErrTaskLocked)
		}

		item := &journal.Items[idx]
		if item.State == ItemApplied {
			continue
		}

		if opts.Hooks.BeforePreconditionCheck != nil {
			opts.Hooks.BeforePreconditionCheck(item)
		}

		var opErr error
		switch item.Op {
		case OpRestoreFile:
			opErr = applyRestoreFile(cleanRoot, rollbackDir, item, opts.Hooks)
		case OpRecreateFile:
			opErr = applyRecreateFile(cleanRoot, rollbackDir, item, opts.Hooks)
		case OpQuarantineFile:
			opErr = applyQuarantineFile(cleanRoot, rollbackDir, item, opts.Hooks)
		case OpNoop:
			opErr = applyNoop(cleanRoot, item, opts.Hooks)
		default:
			opErr = fmt.Errorf("%w: unsupported operation %q for %s", ErrRollbackUnsupported, item.Op, item.Path)
		}

		if opErr != nil {
			item.Error = opErr.Error()
			journal.UpdatedAt = time.Now()
			_ = store.SaveJournal(journal)
			return nil, opErr
		}

		now := time.Now()
		item.State = ItemApplied
		item.AppliedAt = &now
		item.Error = ""
		journal.UpdatedAt = now

		if opts.Hooks.BeforeJournalCheckpoint != nil {
			opts.Hooks.BeforeJournalCheckpoint(item)
		}

		if err := store.SaveJournal(journal); err != nil {
			return nil, fmt.Errorf("checkpoint journal after applying %s: %w", item.Path, err)
		}
		_ = syncParentDir(journalPath)

		if opts.Hooks.AfterJournalCheckpoint != nil {
			opts.Hooks.AfterJournalCheckpoint(item)
		}
	}

	// 7. Physical verification pass: require every item to be ItemApplied and physically ProvenApplied
	for i := range journal.Items {
		item := &journal.Items[i]
		if item.State != ItemApplied {
			return nil, fmt.Errorf("%w: item %s is in state %q, expected %q before completing workspace application",
				ErrRollbackConflict, item.Path, item.State, ItemApplied)
		}

		rec := ReconcileRollbackItem(ctx, cleanRoot, rollbackDir, item)
		if rec.Classification != ItemClassificationProvenApplied {
			return nil, fmt.Errorf("%w: item %s failed final physical verification before workspace_applied: %s (%s)",
				ErrRollbackConflict, item.Path, rec.Classification, rec.Reason)
		}
	}

	// 8. Persist WorkspaceApplied after all workspace operations succeed
	journal.State = JournalStateWorkspaceApplied
	journal.UpdatedAt = time.Now()
	if err := store.SaveJournal(journal); err != nil {
		return nil, fmt.Errorf("commit workspace_applied journal state: %w", err)
	}
	_ = syncParentDir(journalPath)

	// 9. Proceed to Git index restoration phase
	return restoreGitIndexPhase(ctx, cleanRoot, rollbackDir, journal, store, journalPath, opts)
}

// recoverApplyingWorkspace reconciles and safely resumes an in-flight rollback journal
// interrupted during JournalStateApplyingWorkspace.
func recoverApplyingWorkspace(
	ctx context.Context,
	cleanRoot, rollbackDir string,
	journal *RollbackJournal,
	store *Store,
	journalPath string,
	opts ApplyWorkspaceOptions,
) (*RollbackJournal, error) {
	indices := make([]int, len(journal.Items))
	for i := range indices {
		indices[i] = i
	}
	sort.Slice(indices, func(i, j int) bool {
		return journal.Items[indices[i]].Path < journal.Items[indices[j]].Path
	})

	type itemApplyStatus int
	const (
		statusAlreadyApplied itemApplyStatus = iota
		statusNeedsApply
	)

	applyPlan := make(map[int]itemApplyStatus, len(journal.Items))

	for _, idx := range indices {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if opts.TaskLock.file == nil {
			return nil, fmt.Errorf("%w: task lock was released during recovery reconciliation", ErrTaskLocked)
		}

		item := &journal.Items[idx]
		rec := ReconcileRollbackItem(ctx, cleanRoot, rollbackDir, item)

		if opts.Hooks.AfterItemReconcile != nil {
			opts.Hooks.AfterItemReconcile(item, rec)
		}

		switch rec.Classification {
		case ItemClassificationProvenApplied:
			// If not yet recorded as ItemApplied, record and checkpoint immediately
			if item.State != ItemApplied {
				now := time.Now()
				item.State = ItemApplied
				if item.AppliedAt == nil {
					item.AppliedAt = &now
				}
				journal.UpdatedAt = now
				if err := store.SaveJournal(journal); err != nil {
					return nil, fmt.Errorf("persist journal after reconciling applied %s: %w", item.Path, err)
				}
				_ = syncParentDir(journalPath)
			}
			applyPlan[idx] = statusAlreadyApplied

		case ItemClassificationProvenUnapplied:
			// If item has a recorded error from a prior failure, halt immediately! Never retry automatically.
			if item.Error != "" {
				return nil, fmt.Errorf("%w: item %s has persisted error and is unapplied (retry disallowed): %s",
					ErrRollbackConflict, item.Path, item.Error)
			}
			applyPlan[idx] = statusNeedsApply

		case ItemClassificationConflict:
			return nil, fmt.Errorf("%w: conflict during recovery reconciliation of %s: %s",
				ErrRollbackConflict, item.Path, rec.Reason)

		case ItemClassificationAmbiguous:
			return nil, fmt.Errorf("%w: ambiguous state during recovery reconciliation of %s: %s",
				ErrRollbackAmbiguous, item.Path, rec.Reason)

		case ItemClassificationInvalidJournal:
			return nil, fmt.Errorf("%w: invalid journal for %s: %s",
				ErrRollbackJournalValidation, item.Path, rec.Reason)

		default:
			return nil, fmt.Errorf("%w: unexpected reconciliation classification %q for %s: %s",
				ErrRollbackConflict, rec.Classification, item.Path, rec.Reason)
		}
	}

	for _, idx := range indices {
		if applyPlan[idx] != statusNeedsApply {
			continue
		}

		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if opts.TaskLock.file == nil {
			return nil, fmt.Errorf("%w: task lock was released during recovery application", ErrTaskLocked)
		}

		item := &journal.Items[idx]

		if opts.Hooks.BeforePreconditionCheck != nil {
			opts.Hooks.BeforePreconditionCheck(item)
		}

		var opErr error
		switch item.Op {
		case OpRestoreFile:
			opErr = applyRestoreFile(cleanRoot, rollbackDir, item, opts.Hooks)
		case OpRecreateFile:
			opErr = applyRecreateFile(cleanRoot, rollbackDir, item, opts.Hooks)
		case OpQuarantineFile:
			opErr = applyQuarantineFile(cleanRoot, rollbackDir, item, opts.Hooks)
		case OpNoop:
			opErr = applyNoop(cleanRoot, item, opts.Hooks)
		default:
			opErr = fmt.Errorf("%w: unsupported operation %q for %s", ErrRollbackUnsupported, item.Op, item.Path)
		}

		if opErr != nil {
			item.Error = opErr.Error()
			journal.UpdatedAt = time.Now()
			_ = store.SaveJournal(journal)
			return nil, opErr
		}

		now := time.Now()
		item.State = ItemApplied
		item.AppliedAt = &now
		item.Error = ""
		journal.UpdatedAt = now

		if opts.Hooks.BeforeJournalCheckpoint != nil {
			opts.Hooks.BeforeJournalCheckpoint(item)
		}

		if err := store.SaveJournal(journal); err != nil {
			return nil, fmt.Errorf("checkpoint journal after applying %s: %w", item.Path, err)
		}
		_ = syncParentDir(journalPath)

		if opts.Hooks.AfterJournalCheckpoint != nil {
			opts.Hooks.AfterJournalCheckpoint(item)
		}
	}

	for i := range journal.Items {
		item := &journal.Items[i]
		if item.State != ItemApplied {
			return nil, fmt.Errorf("%w: item %s is in state %q, expected %q before completing recovery workspace application",
				ErrRollbackConflict, item.Path, item.State, ItemApplied)
		}

		rec := ReconcileRollbackItem(ctx, cleanRoot, rollbackDir, item)
		if rec.Classification != ItemClassificationProvenApplied {
			return nil, fmt.Errorf("%w: item %s failed final physical verification before workspace_applied: %s (%s)",
				ErrRollbackConflict, item.Path, rec.Classification, rec.Reason)
		}
	}

	journal.State = JournalStateWorkspaceApplied
	journal.UpdatedAt = time.Now()
	if err := store.SaveJournal(journal); err != nil {
		return nil, fmt.Errorf("commit workspace_applied journal state: %w", err)
	}
	_ = syncParentDir(journalPath)

	// Proceed to Git index restoration phase
	return restoreGitIndexPhase(ctx, cleanRoot, rollbackDir, journal, store, journalPath, opts)
}

// restoreGitIndexPhase coordinates the guarded restoration and physical verification of .git/index.
func restoreGitIndexPhase(
	ctx context.Context,
	cleanRoot, rollbackDir string,
	journal *RollbackJournal,
	store *Store,
	journalPath string,
	opts ApplyWorkspaceOptions,
) (*RollbackJournal, error) {
	// If no Git index backup exists in journal, complete workspace application
	if journal.TargetIndexSHA == "" {
		if journal.State == JournalStateRestoringIndex {
			return nil, fmt.Errorf("%w: journal in restoring_index state but missing TargetIndexSHA", ErrRollbackJournalValidation)
		}
		return journal, nil
	}

	// 1. Validate mandatory index fields in journal
	if journal.PreRollbackIndexSHA == "" || !isValidSHA256(journal.PreRollbackIndexSHA) {
		return nil, fmt.Errorf("%w: missing or invalid PreRollbackIndexSHA in journal", ErrRollbackJournalValidation)
	}
	if !isValidSHA256(journal.TargetIndexSHA) {
		return nil, fmt.Errorf("%w: invalid TargetIndexSHA in journal", ErrRollbackJournalValidation)
	}

	// 2. Double-check all workspace items are physically applied
	for i := range journal.Items {
		item := &journal.Items[i]
		if item.State != ItemApplied {
			return nil, fmt.Errorf("%w: workspace item %s not applied (state: %s)", ErrRollbackConflict, item.Path, item.State)
		}
		rec := ReconcileRollbackItem(ctx, cleanRoot, rollbackDir, item)
		if rec.Classification != ItemClassificationProvenApplied {
			return nil, fmt.Errorf("%w: workspace item %s not physically applied before index restoration: %s (%s)",
				ErrRollbackConflict, item.Path, rec.Classification, rec.Reason)
		}
	}

	// 3. Verify backup blob integrity in store before touching Git state
	blobsDir, err := store.BlobsDir(journal.TaskID)
	if err != nil {
		return nil, err
	}
	blobPath := filepath.Join(blobsDir, journal.TargetIndexSHA)
	blobBytes, err := os.ReadFile(blobPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: cannot read index backup blob %s: %v", ErrIndexBackupMissing, blobPath, err)
		}
		return nil, fmt.Errorf("%w: cannot read index backup blob %s: %v", ErrBlobCorrupt, blobPath, err)
	}
	bSum := sha256.Sum256(blobBytes)
	blobSHA := hex.EncodeToString(bSum[:])
	if !strings.EqualFold(blobSHA, journal.TargetIndexSHA) {
		return nil, fmt.Errorf("%w: index backup blob SHA mismatch (got %s, expected %s)",
			ErrBlobCorrupt, blobSHA, journal.TargetIndexSHA)
	}

	// 4. Discover Git repository and confinement
	loc, err := DiscoverGitRepo(cleanRoot)
	if err != nil {
		return nil, err
	}
	if !loc.IsGitRepo {
		return nil, fmt.Errorf("%w: %s is not a git repository", ErrGitNotRepo, cleanRoot)
	}

	// 5. Check foreign .git/index.lock (Never overwrite or remove foreign locks)
	lockPath := filepath.Join(loc.GitDir, "index.lock")
	if _, statErr := os.Stat(lockPath); statErr == nil {
		return nil, fmt.Errorf("%w: %s exists; active git operation holds lock", ErrIndexLocked, lockPath)
	}

	// 6. Inspect current live index
	liveBytes, err := os.ReadFile(loc.IndexPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: live git index missing at %s", ErrRollbackConflict, loc.IndexPath)
		}
		return nil, fmt.Errorf("read live git index: %w", err)
	}
	lSum := sha256.Sum256(liveBytes)
	liveSHA := hex.EncodeToString(lSum[:])

	// Case A: Live index already matches TargetIndexSHA (recognized as already restored)
	if strings.EqualFold(liveSHA, journal.TargetIndexSHA) {
		journal.GitIndexRestored = true
		journal.State = JournalStateCompleted
		now := time.Now()
		journal.CompletedAt = &now
		journal.UpdatedAt = now
		if opts.Hooks.BeforeIndexCompleteSave != nil {
			opts.Hooks.BeforeIndexCompleteSave(journal)
		}
		if err := store.SaveJournal(journal); err != nil {
			return nil, fmt.Errorf("persist completed journal state: %w", err)
		}
		_ = syncParentDir(journalPath)
		return journal, nil
	}

	// Case B: Live index matches PreRollbackIndexSHA -> restoration must proceed
	if strings.EqualFold(liveSHA, journal.PreRollbackIndexSHA) {
		if journal.State != JournalStateRestoringIndex {
			journal.State = JournalStateRestoringIndex
			journal.UpdatedAt = time.Now()
			if opts.Hooks.BeforeIndexStateSave != nil {
				opts.Hooks.BeforeIndexStateSave(journal)
			}
			if err := store.SaveJournal(journal); err != nil {
				return nil, fmt.Errorf("persist restoring_index journal state: %w", err)
			}
			_ = syncParentDir(journalPath)
		}

		if opts.Hooks.BeforeIndexRestore != nil {
			opts.Hooks.BeforeIndexRestore(journal)
		}

		snap, err := store.LoadSnapshot(journal.TaskID, journal.SnapshotID)
		if err != nil {
			snap = &WorkspaceSnapshot{
				TaskID: journal.TaskID,
				Git: GitSnapshotMetadata{
					IsGitRepo:      true,
					IndexSHA256:    journal.TargetIndexSHA,
					IndexBackupRel: "blobs/" + journal.TargetIndexSHA,
				},
			}
		}
		if snap.Git.IndexSHA256 == "" {
			snap.Git.IndexSHA256 = journal.TargetIndexSHA
		}
		if snap.Git.IndexBackupRel == "" {
			snap.Git.IndexBackupRel = "blobs/" + journal.TargetIndexSHA
		}
		snap.Git.IsGitRepo = true

		_, err = RestoreGitIndex(ctx, store, snap, cleanRoot, RestoreIndexOptions{
			TaskLock:       opts.TaskLock,
			ExpectedSHA256: journal.PreRollbackIndexSHA,
			Hooks:          opts.Hooks.IndexRestoreHooks,
		})
		if err != nil {
			return nil, err
		}

		if opts.Hooks.AfterIndexRestore != nil {
			opts.Hooks.AfterIndexRestore(journal)
		}

		// Physical verification pass
		postBytes, err := os.ReadFile(loc.IndexPath)
		if err != nil {
			return nil, fmt.Errorf("physical verification of restored git index failed: %w", err)
		}
		pSum := sha256.Sum256(postBytes)
		postSHA := hex.EncodeToString(pSum[:])
		if !strings.EqualFold(postSHA, journal.TargetIndexSHA) {
			return nil, fmt.Errorf("%w: restored index SHA mismatch (got %s, expected %s)",
				ErrRollbackConflict, postSHA, journal.TargetIndexSHA)
		}

		journal.GitIndexRestored = true
		journal.State = JournalStateCompleted
		now := time.Now()
		journal.CompletedAt = &now
		journal.UpdatedAt = now
		if opts.Hooks.BeforeIndexCompleteSave != nil {
			opts.Hooks.BeforeIndexCompleteSave(journal)
		}
		if err := store.SaveJournal(journal); err != nil {
			return nil, fmt.Errorf("persist completed journal state: %w", err)
		}
		_ = syncParentDir(journalPath)
		return journal, nil
	}

	// Case C: Live index matches neither PreRollbackIndexSHA nor TargetIndexSHA
	return nil, fmt.Errorf("%w: live index SHA %s does not match expected pre-rollback SHA %s or target SHA %s",
		ErrRollbackConflict, liveSHA, journal.PreRollbackIndexSHA, journal.TargetIndexSHA)
}

func applyRestoreFile(cleanRoot, rollbackDir string, item *RollbackJournalItem, hooks ApplyWorkspaceHooks) error {
	livePath := filepath.Join(cleanRoot, filepath.FromSlash(item.Path))
	stagingPath := filepath.Join(rollbackDir, filepath.FromSlash(item.StagingRelPath))

	// Pre-mutation filesystem identity verification
	if err := checkApplySameFilesystem(cleanRoot, livePath, hooks); err != nil {
		return err
	}
	if err := checkApplySameFilesystem(livePath, stagingPath, hooks); err != nil {
		return err
	}

	// Precondition Revalidation: live file must exist and match PreRollbackSHA
	liveSHA, _, _, err := computePhysicalFileSHA(cleanRoot, item.Path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: restore target %s does not exist on disk", ErrRollbackConflict, item.Path)
		}
		return fmt.Errorf("%w: failed to inspect restore target %s: %v", ErrRollbackConflict, item.Path, err)
	}

	if !strings.EqualFold(liveSHA, item.PreRollbackSHA) {
		return fmt.Errorf("%w: restore target %s content has changed (got %s, expected %s)",
			ErrRollbackConflict, item.Path, liveSHA, item.PreRollbackSHA)
	}

	if hooks.AfterPreconditionCheck != nil {
		hooks.AfterPreconditionCheck(item)
	}

	parentDir := filepath.Dir(livePath)
	tmpFile, err := os.CreateTemp(parentDir, ".tmp-apply-*")
	if err != nil {
		return fmt.Errorf("create temp file in %s: %w", parentDir, err)
	}
	tmpName := tmpFile.Name()

	var appliedCommitted bool
	defer func() {
		if !appliedCommitted {
			_ = tmpFile.Close()
			_ = os.Remove(tmpName)
		}
	}()

	stagingF, err := os.Open(stagingPath)
	if err != nil {
		return fmt.Errorf("open staged payload %s: %w", stagingPath, err)
	}
	defer stagingF.Close()

	if _, err := io.Copy(tmpFile, stagingF); err != nil {
		return fmt.Errorf("copy staged payload to %s: %w", tmpName, err)
	}

	targetMode := item.TargetMode
	if targetMode == 0 {
		targetMode = 0644
	}
	if err := applyChmod(tmpName, targetMode, hooks); err != nil {
		return fmt.Errorf("chmod temp file %s: %w", tmpName, err)
	}

	if err := tmpFile.Sync(); err != nil {
		return fmt.Errorf("sync temp file %s: %w", tmpName, err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close temp file %s: %w", tmpName, err)
	}

	if hooks.BeforeItemApply != nil {
		hooks.BeforeItemApply(item, tmpName, livePath)
	}

	// Atomic replacement
	if err := replaceFile(tmpName, livePath); err != nil {
		return fmt.Errorf("atomic replace file %s: %w", livePath, err)
	}
	appliedCommitted = true
	_ = syncParentDir(livePath)

	if hooks.AfterItemApply != nil {
		hooks.AfterItemApply(item, livePath)
	}

	// Dual Post-Verification: SHA-256 and File Mode
	postSHA, _, postMode, err := computePhysicalFileSHA(cleanRoot, item.Path)
	if err != nil {
		return fmt.Errorf("%w: post-verification failed to read %s: %v", ErrRollbackConflict, item.Path, err)
	}
	if !strings.EqualFold(postSHA, item.TargetSnapshotSHA) {
		return fmt.Errorf("%w: post-verification SHA mismatch for %s (got %s, expected %s)",
			ErrRollbackConflict, item.Path, postSHA, item.TargetSnapshotSHA)
	}

	if runtime.GOOS != "windows" {
		expectedPerm := targetMode.Perm()
		if expectedPerm != 0 && postMode.Perm() != expectedPerm {
			return fmt.Errorf("%w: post-verification mode mismatch for %s (got %v, expected %v)",
				ErrRollbackConflict, item.Path, postMode.Perm(), expectedPerm)
		}
	}

	return nil
}

func applyRecreateFile(cleanRoot, rollbackDir string, item *RollbackJournalItem, hooks ApplyWorkspaceHooks) error {
	livePath := filepath.Join(cleanRoot, filepath.FromSlash(item.Path))
	stagingPath := filepath.Join(rollbackDir, filepath.FromSlash(item.StagingRelPath))
	parentDir := filepath.Dir(livePath)

	// Pre-mutation filesystem identity verification
	if err := checkApplySameFilesystem(cleanRoot, parentDir, hooks); err != nil {
		return err
	}
	if err := checkApplySameFilesystem(parentDir, stagingPath, hooks); err != nil {
		return err
	}

	// Precondition: Live file must NOT exist
	if _, err := os.Lstat(livePath); err == nil {
		return fmt.Errorf("%w: recreate target %s already exists on disk", ErrRollbackConflict, livePath)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: failed to inspect recreate target %s: %v", ErrRollbackConflict, livePath, err)
	}

	if hooks.AfterPreconditionCheck != nil {
		hooks.AfterPreconditionCheck(item)
	}

	if err := os.MkdirAll(parentDir, 0755); err != nil {
		return fmt.Errorf("create parent directory for %s: %w", item.Path, err)
	}

	tmpFile, err := os.CreateTemp(parentDir, ".tmp-recreate-*")
	if err != nil {
		return fmt.Errorf("create temp file in %s: %w", parentDir, err)
	}
	tmpName := tmpFile.Name()

	var recreateCommitted bool
	defer func() {
		if !recreateCommitted {
			_ = tmpFile.Close()
			_ = os.Remove(tmpName)
		}
	}()

	stagingF, err := os.Open(stagingPath)
	if err != nil {
		return fmt.Errorf("open staged payload %s: %w", stagingPath, err)
	}
	defer stagingF.Close()

	if _, err := io.Copy(tmpFile, stagingF); err != nil {
		return fmt.Errorf("copy staged payload to %s: %w", tmpName, err)
	}

	targetMode := item.TargetMode
	if targetMode == 0 {
		targetMode = 0644
	}
	if err := applyChmod(tmpName, targetMode, hooks); err != nil {
		return fmt.Errorf("chmod temp file %s: %w", tmpName, err)
	}

	if err := tmpFile.Sync(); err != nil {
		return fmt.Errorf("sync temp file %s: %w", tmpName, err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close temp file %s: %w", tmpName, err)
	}

	if hooks.BeforeItemApply != nil {
		hooks.BeforeItemApply(item, tmpName, livePath)
	}

	// Kernel-level atomic no-replace move
	if err := AtomicMoveNoReplace(tmpName, livePath); err != nil {
		if errors.Is(err, ErrDestinationExists) || errors.Is(err, os.ErrExist) {
			return fmt.Errorf("%w: destination appeared concurrently at %s: %w", ErrRollbackConflict, livePath, err)
		}
		return fmt.Errorf("atomic no-replace recreate %s: %w", livePath, err)
	}
	recreateCommitted = true
	_ = syncParentDir(livePath)

	if hooks.AfterItemApply != nil {
		hooks.AfterItemApply(item, livePath)
	}

	// Dual Post-Verification: SHA-256 and File Mode
	postSHA, _, postMode, err := computePhysicalFileSHA(cleanRoot, item.Path)
	if err != nil {
		return fmt.Errorf("%w: post-verification failed to read %s: %v", ErrRollbackConflict, item.Path, err)
	}
	if !strings.EqualFold(postSHA, item.TargetSnapshotSHA) {
		return fmt.Errorf("%w: post-verification SHA mismatch for %s (got %s, expected %s)",
			ErrRollbackConflict, item.Path, postSHA, item.TargetSnapshotSHA)
	}

	if runtime.GOOS != "windows" {
		expectedPerm := targetMode.Perm()
		if expectedPerm != 0 && postMode.Perm() != expectedPerm {
			return fmt.Errorf("%w: post-verification mode mismatch for %s (got %v, expected %v)",
				ErrRollbackConflict, item.Path, postMode.Perm(), expectedPerm)
		}
	}

	return nil
}

func applyQuarantineFile(cleanRoot, rollbackDir string, item *RollbackJournalItem, hooks ApplyWorkspaceHooks) error {
	if item.QuarantineRelPath == "" {
		return fmt.Errorf("%w: quarantine item %s missing quarantine relative path", ErrRollbackConflict, item.Path)
	}
	if !isValidQuarantineRelPath(item.QuarantineRelPath, item.Path) {
		return fmt.Errorf("%w: quarantine item %s has invalid quarantine relative path %q", ErrRollbackConflict, item.Path, item.QuarantineRelPath)
	}

	livePath := filepath.Join(cleanRoot, filepath.FromSlash(item.Path))
	backupPath := filepath.Join(rollbackDir, filepath.FromSlash(item.BackupRelPath))
	quarantineDest := filepath.Join(rollbackDir, filepath.FromSlash(item.QuarantineRelPath))

	relToRollback, err := filepath.Rel(rollbackDir, quarantineDest)
	if err != nil || strings.HasPrefix(relToRollback, "..") || relToRollback == "." {
		return fmt.Errorf("%w: quarantine destination %s escapes rollback directory", ErrRollbackConflict, quarantineDest)
	}

	// Mandatory Invariant: Backup MUST exist and match PreRollbackSHA
	if !verifyBlobIntegrity(backupPath, item.PreRollbackSHA) {
		return fmt.Errorf("%w: quarantine backup verification failed for %s", ErrStagingVerificationFailed, item.Path)
	}

	// Live file precondition: must exist and match PreRollbackSHA
	liveSHA, _, _, err := computePhysicalFileSHA(cleanRoot, item.Path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: quarantine target %s is missing from live workspace", ErrRollbackConflict, item.Path)
		}
		return fmt.Errorf("%w: failed to inspect quarantine target %s: %v", ErrRollbackConflict, item.Path, err)
	}

	if !strings.EqualFold(liveSHA, item.PreRollbackSHA) {
		return fmt.Errorf("%w: quarantine target %s was modified after agent execution (got %s, expected %s)",
			ErrRollbackConflict, item.Path, liveSHA, item.PreRollbackSHA)
	}

	if hooks.AfterPreconditionCheck != nil {
		hooks.AfterPreconditionCheck(item)
	}

	if err := os.MkdirAll(filepath.Dir(quarantineDest), 0700); err != nil {
		return fmt.Errorf("create quarantine directory for %s: %w", item.Path, err)
	}

	// Filesystem identity check between live file and quarantine destination
	if err := checkApplySameFilesystem(livePath, quarantineDest, hooks); err != nil {
		return err
	}

	if hooks.BeforeItemApply != nil {
		hooks.BeforeItemApply(item, livePath, quarantineDest)
	}

	// Atomic no-replace move into quarantine holding directory
	if err := AtomicMoveNoReplace(livePath, quarantineDest); err != nil {
		if errors.Is(err, ErrDestinationExists) || errors.Is(err, os.ErrExist) {
			return fmt.Errorf("%w: quarantine destination already exists at %s: %w", ErrRollbackConflict, quarantineDest, err)
		}
		return fmt.Errorf("quarantine atomic move %s -> %s: %w", livePath, quarantineDest, err)
	}

	_ = syncParentDir(livePath)
	_ = syncParentDir(quarantineDest)

	if hooks.AfterItemApply != nil {
		hooks.AfterItemApply(item, livePath)
	}

	// Post-Condition & Physical Evidence Audit:
	// 1. livePath must be absent
	if _, err := os.Lstat(livePath); err == nil || !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: live file %s still exists after quarantine relocation", ErrRollbackConflict, livePath)
	}

	// 2. quarantineDest must exist and match PreRollbackSHA
	if !verifyBlobIntegrity(quarantineDest, item.PreRollbackSHA) {
		return fmt.Errorf("%w: quarantine destination %s corrupt or missing", ErrRollbackConflict, quarantineDest)
	}

	return nil
}

func applyNoop(cleanRoot string, item *RollbackJournalItem, hooks ApplyWorkspaceHooks) error {
	// Precondition: compute live file SHA-256
	liveSHA, _, _, err := computePhysicalFileSHA(cleanRoot, item.Path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: noop target %s does not exist on disk", ErrRollbackConflict, item.Path)
		}
		return fmt.Errorf("%w: failed to inspect noop target %s: %v", ErrRollbackConflict, item.Path, err)
	}

	if !strings.EqualFold(liveSHA, item.TargetSnapshotSHA) {
		return fmt.Errorf("%w: noop target %s differs from snapshot baseline (got %s, expected %s)",
			ErrRollbackConflict, item.Path, liveSHA, item.TargetSnapshotSHA)
	}

	if hooks.AfterPreconditionCheck != nil {
		hooks.AfterPreconditionCheck(item)
	}

	// Zero workspace mutations / zero disk I/O
	return nil
}
