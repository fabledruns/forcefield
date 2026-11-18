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
	"strings"
	"time"
)

// resolveExistingAncestor walks up from path until an existing directory is found.
func resolveExistingAncestor(path string) string {
	clean := filepath.Clean(path)
	current := clean
	for {
		if _, err := os.Stat(current); err == nil {
			return current
		}
		parent := filepath.Dir(current)
		if parent == current || parent == "." || parent == "/" || parent == "\\" {
			return parent
		}
		current = parent
	}
}

// StagingLimits defines bounds for rollback staging to prevent disk exhaustion.
type StagingLimits struct {
	// MaxStagingBytes bounds aggregate staged and backup bytes. Default: 1 GiB.
	MaxStagingBytes int64
	// MaxStagingFiles bounds total staged and backup file count. Default: 50,000.
	MaxStagingFiles int
}

// DefaultStagingLimits returns standard default limits.
func DefaultStagingLimits() StagingLimits {
	return StagingLimits{
		MaxStagingBytes: 1 << 30, // 1 GiB
		MaxStagingFiles: 50000,
	}
}

// StagingHooks provides test interception points for crash injection and verification.
type StagingHooks struct {
	BeforeBackupWrite    func(relPath, srcPath, dstPath string)
	AfterBackupWrite     func(relPath, dstPath string)
	BeforeSyncBackup     func(relPath string)
	AfterSyncBackup      func(relPath string)
	BeforeStageTarget    func(relPath string)
	AfterStageTarget     func(relPath string)
	BeforeSyncParentDir  func(dirPath string)
	BeforeJournalSave    func(journal *RollbackJournal)
	VerifySameFilesystem func(pathA, pathB string) error
}

func checkSameFilesystem(pathA, pathB string, hooks StagingHooks) error {
	if hooks.VerifySameFilesystem != nil {
		return hooks.VerifySameFilesystem(pathA, pathB)
	}
	return verifySameFilesystem(pathA, pathB)
}

// StagingOptions configures the execution of rollback staging.
type StagingOptions struct {
	// TaskLock is the caller-held exclusive task lock. Required.
	TaskLock *TaskLock
	// Limits overrides staging resource bounds.
	Limits StagingLimits
	// Hooks provides test injection hooks.
	Hooks StagingHooks
}

// StageRollback executes durable, operation-specific rollback staging.
//
// Invariants Enforced:
// 1. Caller MUST hold exclusive TaskLock for plan.TaskID.
// 2. Verified same-filesystem/volume boundary for all paths before writing.
// 3. Staging payload operations strictly follow the matrix:
//    - OpRestoreFile:   Live backup required, snapshot payload required.
//    - OpRecreateFile:  Live backup forbidden, snapshot payload required.
//    - OpQuarantineFile: Live backup required, snapshot payload forbidden.
//    - OpNoop:          Live backup forbidden, snapshot payload forbidden (zero I/O).
// 4. Temporary files are synced before atomic rename.
// 5. Parent directories are synced on supported POSIX platforms.
// 6. Zero workspace file replacement or mutation occurs during this phase.
func StageRollback(
	ctx context.Context,
	plan *RollbackPlan,
	snap *WorkspaceSnapshot,
	workspaceRoot string,
	store *Store,
	opts StagingOptions,
) (*RollbackJournal, error) {
	// 1. Validate Caller-Owned Task Lock
	if opts.TaskLock == nil {
		return nil, fmt.Errorf("%w: caller must hold exclusive task lock for rollback staging", ErrTaskLocked)
	}
	if opts.TaskLock.TaskID() != plan.TaskID {
		return nil, fmt.Errorf("%w: task lock belongs to %s, expected %s", ErrTaskLocked, opts.TaskLock.TaskID(), plan.TaskID)
	}

	// 2. Validate Inputs & Preflight Eligibility
	if plan == nil {
		return nil, fmt.Errorf("%w: nil plan", ErrRollbackPlanValidation)
	}
	if err := plan.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrRollbackPlanValidation, err)
	}
	if !plan.IsEligible {
		return nil, fmt.Errorf("%w: %s", ErrRollbackPreflightFailed, plan.IneligibleReason)
	}
	if store == nil {
		return nil, errors.New("cannot run staging with nil store")
	}

	cleanRoot := filepath.Clean(workspaceRoot)
	if info, err := os.Stat(cleanRoot); err != nil || !info.IsDir() {
		return nil, fmt.Errorf("%w: %s", ErrInvalidWorkspaceRoot, cleanRoot)
	}

	// Apply default limits if unconfigured
	if opts.Limits.MaxStagingBytes <= 0 {
		opts.Limits.MaxStagingBytes = DefaultStagingLimits().MaxStagingBytes
	}
	if opts.Limits.MaxStagingFiles <= 0 {
		opts.Limits.MaxStagingFiles = DefaultStagingLimits().MaxStagingFiles
	}

	rollbackDir, err := store.RollbackDir(plan.TaskID)
	if err != nil {
		return nil, err
	}
	if err := ensureDir(rollbackDir); err != nil {
		return nil, fmt.Errorf("ensure rollback dir %s: %w", rollbackDir, err)
	}

	// 3. Verify Filesystem / Volume Identity for Task Rollback Directory
	if err := checkSameFilesystem(cleanRoot, rollbackDir, opts.Hooks); err != nil {
		return nil, err
	}

	backupBaseDir := filepath.Join(rollbackDir, "backup")
	stagingBaseDir := filepath.Join(rollbackDir, "staging")
	if err := ensureDir(backupBaseDir); err != nil {
		return nil, fmt.Errorf("ensure backup dir: %w", err)
	}
	if err := ensureDir(stagingBaseDir); err != nil {
		return nil, fmt.Errorf("ensure staging dir: %w", err)
	}

	// 4. Construct Initial Journal Record
	now := time.Now()
	journal := &RollbackJournal{
		Version:        CurrentJournalSchemaVersion,
		TaskID:         plan.TaskID,
		SnapshotID:     plan.SnapshotID,
		PlanCreatedAt:  plan.CreatedAt,
		StartedAt:      now,
		UpdatedAt:      now,
		State:          JournalStatePending,
		LockPID:        opts.TaskLock.Diagnostic().PID,
		LockRunID:      opts.TaskLock.Diagnostic().RunID,
		LockAcquiredAt: opts.TaskLock.Diagnostic().AcquiredAt,
		Items:          make([]RollbackJournalItem, 0, len(plan.Actions)),
	}

	if plan.IndexAction != nil && plan.IndexAction.Classification == ActionClassificationSafe && plan.IndexAction.Op == OpRestoreIndex {
		journal.PreRollbackIndexSHA = plan.IndexAction.CurrentSHA256
		journal.TargetIndexSHA = plan.IndexAction.TargetSHA256
	}

	for _, action := range plan.Actions {
		item := RollbackJournalItem{
			Path:              action.Path,
			Op:                action.Op,
			PreRollbackSHA:    action.CurrentSHA256,
			TargetSnapshotSHA: action.TargetSHA256,
			PreRollbackSize:   action.CurrentSize,
			PreRollbackMode:   action.CurrentMode,
		}

		if action.Op == OpNoop {
			item.State = ItemSkippedNoop
		} else {
			item.State = ItemPending
		}

		if action.Op == OpQuarantineFile {
			item.QuarantineRelPath = "quarantined/" + action.Path
		}

		if snap != nil && snap.Files != nil {
			if snapRec, hasSnap := snap.Files[action.Path]; hasSnap {
				item.TargetSize = snapRec.Size
				item.TargetMode = snapRec.Mode
			}
		}

		journal.Items = append(journal.Items, item)
	}

	if opts.Hooks.BeforeJournalSave != nil {
		opts.Hooks.BeforeJournalSave(journal)
	}
	if err := store.SaveJournal(journal); err != nil {
		return nil, fmt.Errorf("save initial journal: %w", err)
	}
	journalPath, _ := store.JournalPath(plan.TaskID)
	_ = syncParentDir(journalPath)

	// 5. Staging Execution Loop
	var totalStagedBytes int64
	var totalStagedFiles int

	for i := range journal.Items {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		item := &journal.Items[i]

		// Zero I/O for OpNoop
		if item.Op == OpNoop {
			item.State = ItemSkippedNoop
			continue
		}

		// Enforce resource count limit
		if totalStagedFiles+1 > opts.Limits.MaxStagingFiles {
			return nil, fmt.Errorf("%w: file count %d exceeds limit %d",
				ErrStagingLimitsExceeded, totalStagedFiles+1, opts.Limits.MaxStagingFiles)
		}

		// -------------------------------------------------------------
		// LIVE BACKUP (Required for OpRestoreFile and OpQuarantineFile)
		// -------------------------------------------------------------
		if item.Op == OpRestoreFile || item.Op == OpQuarantineFile {
			backupTarget := filepath.Join(backupBaseDir, filepath.FromSlash(item.Path))
			liveSource := filepath.Join(cleanRoot, filepath.FromSlash(item.Path))

			// Verify source and destination are on the same filesystem/volume
			if err := checkSameFilesystem(liveSource, backupTarget, opts.Hooks); err != nil {
				return nil, err
			}

			var backupReused bool
			if _, statErr := os.Stat(backupTarget); statErr == nil {
				// Existing backup present: verify hash before reusing
				if verifyBlobIntegrity(backupTarget, item.PreRollbackSHA) {
					backupReused = true
					item.BackupRelPath = "backup/" + item.Path
					item.State = ItemBackedUp
				} else {
					// Mismatch on existing backup! Check if live file still matches
					currentLiveSHA, _, _, shaErr := computePhysicalFileSHA(cleanRoot, item.Path)
					if shaErr != nil || !strings.EqualFold(currentLiveSHA, item.PreRollbackSHA) {
						return nil, fmt.Errorf("%w: live file %s changed or corrupted during staging",
							ErrStagingVerificationFailed, item.Path)
					}
					_ = os.Remove(backupTarget)
				}
			}

			if !backupReused {
				if totalStagedBytes+item.PreRollbackSize > opts.Limits.MaxStagingBytes {
					return nil, fmt.Errorf("%w: aggregate bytes %d exceeds limit %d",
						ErrStagingLimitsExceeded, totalStagedBytes+item.PreRollbackSize, opts.Limits.MaxStagingBytes)
				}

				if err := os.MkdirAll(filepath.Dir(backupTarget), 0700); err != nil {
					return nil, fmt.Errorf("create backup parent dir for %s: %w", item.Path, err)
				}

				if opts.Hooks.BeforeBackupWrite != nil {
					opts.Hooks.BeforeBackupWrite(item.Path, liveSource, backupTarget)
				}

				tmpFile, err := os.CreateTemp(filepath.Dir(backupTarget), ".tmp-backup-*")
				if err != nil {
					return nil, fmt.Errorf("create temp backup for %s: %w", item.Path, err)
				}
				tmpName := tmpFile.Name()

				var writeCommitted bool
				defer func(p string) {
					if !writeCommitted {
						_ = os.Remove(p)
					}
				}(tmpName)

				srcFile, openErr := openPathBeneath(cleanRoot, item.Path)
				if openErr != nil {
					_ = tmpFile.Close()
					return nil, fmt.Errorf("open live file %s for backup: %w", item.Path, openErr)
				}

				hasher := sha256.New()
				multiWriter := io.MultiWriter(tmpFile, hasher)
				buf := make([]byte, 64*1024)
				copied, copyErr := io.CopyBuffer(multiWriter, srcFile, buf)
				_ = srcFile.Close()

				if copyErr != nil {
					_ = tmpFile.Close()
					return nil, fmt.Errorf("stream live file %s to backup: %w", item.Path, copyErr)
				}

				if opts.Hooks.AfterBackupWrite != nil {
					opts.Hooks.AfterBackupWrite(item.Path, backupTarget)
				}

				if opts.Hooks.BeforeSyncBackup != nil {
					opts.Hooks.BeforeSyncBackup(item.Path)
				}
				if syncErr := tmpFile.Sync(); syncErr != nil {
					_ = tmpFile.Close()
					return nil, fmt.Errorf("fsync temp backup for %s: %w", item.Path, syncErr)
				}
				if opts.Hooks.AfterSyncBackup != nil {
					opts.Hooks.AfterSyncBackup(item.Path)
				}

				if closeErr := tmpFile.Close(); closeErr != nil {
					return nil, fmt.Errorf("close temp backup for %s: %w", item.Path, closeErr)
				}

				actualSHA := hex.EncodeToString(hasher.Sum(nil))
				if !strings.EqualFold(actualSHA, item.PreRollbackSHA) {
					return nil, fmt.Errorf("%w: backup hash mismatch for %s (got %s, expected %s)",
						ErrStagingVerificationFailed, item.Path, actualSHA, item.PreRollbackSHA)
				}

				_ = os.Chmod(tmpName, 0600)
				if err := replaceFile(tmpName, backupTarget); err != nil {
					return nil, fmt.Errorf("publish backup file %s: %w", backupTarget, err)
				}
				writeCommitted = true

				if opts.Hooks.BeforeSyncParentDir != nil {
					opts.Hooks.BeforeSyncParentDir(filepath.Dir(backupTarget))
				}
				_ = syncParentDir(backupTarget)

				item.BackupRelPath = "backup/" + item.Path
				item.State = ItemBackedUp
				totalStagedBytes += copied
				totalStagedFiles++
			}
		}

		// -------------------------------------------------------------
		// SNAPSHOT PAYLOAD (Required for OpRestoreFile and OpRecreateFile)
		// -------------------------------------------------------------
		if item.Op == OpRestoreFile || item.Op == OpRecreateFile {
			stagingTarget := filepath.Join(stagingBaseDir, filepath.FromSlash(item.Path))
			liveTargetLocation := filepath.Join(cleanRoot, filepath.FromSlash(item.Path))

			// Verify source and destination are on the same filesystem/volume
			if err := checkSameFilesystem(liveTargetLocation, stagingTarget, opts.Hooks); err != nil {
				return nil, err
			}

			// Verify source blob exists in task blob store
			blobsDir, bErr := store.BlobsDir(plan.TaskID)
			if bErr != nil {
				return nil, bErr
			}
			sourceBlobPath := filepath.Join(blobsDir, item.TargetSnapshotSHA)
			if !verifyBlobIntegrity(sourceBlobPath, item.TargetSnapshotSHA) {
				return nil, fmt.Errorf("%w: snapshot blob %s is missing or corrupted",
					ErrBlobCorrupt, item.TargetSnapshotSHA)
			}

			var stagingReused bool
			if _, statErr := os.Stat(stagingTarget); statErr == nil {
				if verifyBlobIntegrity(stagingTarget, item.TargetSnapshotSHA) {
					stagingReused = true
					item.StagingRelPath = "staging/" + item.Path
					item.State = ItemStaged
				} else {
					_ = os.Remove(stagingTarget)
				}
			}

			if !stagingReused {
				if totalStagedBytes+item.TargetSize > opts.Limits.MaxStagingBytes {
					return nil, fmt.Errorf("%w: aggregate bytes %d exceeds limit %d",
						ErrStagingLimitsExceeded, totalStagedBytes+item.TargetSize, opts.Limits.MaxStagingBytes)
				}

				if err := os.MkdirAll(filepath.Dir(stagingTarget), 0700); err != nil {
					return nil, fmt.Errorf("create staging parent dir for %s: %w", item.Path, err)
				}

				if opts.Hooks.BeforeStageTarget != nil {
					opts.Hooks.BeforeStageTarget(item.Path)
				}

				tmpFile, err := os.CreateTemp(filepath.Dir(stagingTarget), ".tmp-stage-*")
				if err != nil {
					return nil, fmt.Errorf("create temp staging file for %s: %w", item.Path, err)
				}
				tmpName := tmpFile.Name()

				var stageCommitted bool
				defer func(p string) {
					if !stageCommitted {
						_ = os.Remove(p)
					}
				}(tmpName)

				blobFile, openErr := os.Open(sourceBlobPath)
				if openErr != nil {
					_ = tmpFile.Close()
					return nil, fmt.Errorf("open source blob %s: %w", sourceBlobPath, openErr)
				}

				hasher := sha256.New()
				multiWriter := io.MultiWriter(tmpFile, hasher)
				buf := make([]byte, 64*1024)
				copied, copyErr := io.CopyBuffer(multiWriter, blobFile, buf)
				_ = blobFile.Close()

				if copyErr != nil {
					_ = tmpFile.Close()
					return nil, fmt.Errorf("copy source blob for %s: %w", item.Path, copyErr)
				}

				if opts.Hooks.AfterStageTarget != nil {
					opts.Hooks.AfterStageTarget(item.Path)
				}

				targetMode := item.TargetMode
				if targetMode == 0 {
					targetMode = 0600
				}
				_ = os.Chmod(tmpName, targetMode)

				if syncErr := tmpFile.Sync(); syncErr != nil {
					_ = tmpFile.Close()
					return nil, fmt.Errorf("fsync temp staging for %s: %w", item.Path, syncErr)
				}
				if closeErr := tmpFile.Close(); closeErr != nil {
					return nil, fmt.Errorf("close temp staging for %s: %w", item.Path, closeErr)
				}

				actualSHA := hex.EncodeToString(hasher.Sum(nil))
				if !strings.EqualFold(actualSHA, item.TargetSnapshotSHA) {
					return nil, fmt.Errorf("%w: staged hash mismatch for %s (got %s, expected %s)",
						ErrStagingVerificationFailed, item.Path, actualSHA, item.TargetSnapshotSHA)
				}

				if err := replaceFile(tmpName, stagingTarget); err != nil {
					return nil, fmt.Errorf("publish staging file %s: %w", stagingTarget, err)
				}
				stageCommitted = true

				if opts.Hooks.BeforeSyncParentDir != nil {
					opts.Hooks.BeforeSyncParentDir(filepath.Dir(stagingTarget))
				}
				_ = syncParentDir(stagingTarget)

				item.StagingRelPath = "staging/" + item.Path
				item.State = ItemStaged
				totalStagedBytes += copied
				totalStagedFiles++
			}
		}

		// For OpQuarantineFile, backup IS the staging state
		if item.Op == OpQuarantineFile && item.State == ItemBackedUp {
			item.State = ItemStaged
			if item.QuarantineRelPath == "" {
				item.QuarantineRelPath = "quarantined/" + item.Path
			}
		}

		// Checkpoint journal update
		journal.UpdatedAt = time.Now()
		if err := store.SaveJournal(journal); err != nil {
			return nil, fmt.Errorf("checkpoint journal for %s: %w", item.Path, err)
		}
	}

	// 6. Staging Completion Point
	allStaged := true
	for _, item := range journal.Items {
		if item.State != ItemStaged && item.State != ItemSkippedNoop {
			allStaged = false
			break
		}
	}

	if allStaged {
		journal.State = JournalStateStaged
		journal.UpdatedAt = time.Now()
		if opts.Hooks.BeforeJournalSave != nil {
			opts.Hooks.BeforeJournalSave(journal)
		}
		if err := store.SaveJournal(journal); err != nil {
			return nil, fmt.Errorf("commit final staged journal: %w", err)
		}
		_ = syncParentDir(journalPath)
	}

	return journal, nil
}

// ReconcileRollbackStaging cleans up incomplete temporary files and validates existing
// staged and backup payloads following a process crash or restart.
func ReconcileRollbackStaging(
	ctx context.Context,
	taskID string,
	workspaceRoot string,
	store *Store,
	lock *TaskLock,
) (*RollbackJournal, error) {
	if lock == nil || lock.TaskID() != taskID {
		return nil, fmt.Errorf("%w: caller must hold task lock for staging reconciliation", ErrTaskLocked)
	}

	rollbackDir, err := store.RollbackDir(taskID)
	if err != nil {
		return nil, err
	}

	// Clean orphaned temporary files in rollback tree (.tmp-*)
	_ = filepath.Walk(rollbackDir, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil || info == nil {
			return nil
		}
		if !info.IsDir() && strings.HasPrefix(filepath.Base(path), ".tmp-") {
			_ = os.Remove(path)
		}
		return nil
	})

	journal, err := store.LoadJournal(taskID)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil // No journal: cleanly unstarted
		}
		return nil, fmt.Errorf("load journal during reconciliation: %w", err)
	}

	// Re-verify existing payload integrity on disk
	for i := range journal.Items {
		item := &journal.Items[i]
		if item.State == ItemSkippedNoop {
			continue
		}

		if item.BackupRelPath != "" {
			backupPath := filepath.Join(rollbackDir, filepath.FromSlash(item.BackupRelPath))
			if !verifyBlobIntegrity(backupPath, item.PreRollbackSHA) {
				// Corrupt backup detected: reset item to pending
				item.State = ItemPending
				item.BackupRelPath = ""
			}
		}

		if item.StagingRelPath != "" {
			stagingPath := filepath.Join(rollbackDir, filepath.FromSlash(item.StagingRelPath))
			if !verifyBlobIntegrity(stagingPath, item.TargetSnapshotSHA) {
				// Corrupt staging file detected: reset item to pending
				item.State = ItemPending
				item.StagingRelPath = ""
			}
		}

		if item.Op == OpQuarantineFile && item.QuarantineRelPath == "" {
			item.QuarantineRelPath = "quarantined/" + item.Path
		}
	}

	// Re-evaluate overall journal completion state
	allStaged := true
	for _, item := range journal.Items {
		if item.State != ItemStaged && item.State != ItemSkippedNoop {
			allStaged = false
			break
		}
	}

	if allStaged && len(journal.Items) > 0 {
		journal.State = JournalStateStaged
	} else {
		journal.State = JournalStatePending
	}

	journal.UpdatedAt = time.Now()
	if err := store.SaveJournal(journal); err != nil {
		return nil, fmt.Errorf("save reconciled journal: %w", err)
	}

	return journal, nil
}
