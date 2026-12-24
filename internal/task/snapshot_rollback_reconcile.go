package task

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// ReconcileRollbackItem inspects a single rollback journal item and the physical filesystem state,
// returning a deterministic classification of whether the item is proven applied, proven unapplied,
// in conflict, ambiguous, or structurally invalid.
//
// Invariants Enforced:
// 1. Strictly read-only: never modifies workspace files, blobs, journal records, or Git state.
// 2. Never trusts journal state alone: ItemApplied is physically revalidated against disk evidence.
// 3. Fails closed on ItemFailed or corrupt/tampered journal entries.
// 4. Enforces path safety and workspace boundaries using openPathBeneath.
// 5. Does not clear persisted errors.
func ReconcileRollbackItem(ctx context.Context, workspaceRoot, rollbackDir string, item *RollbackJournalItem) ItemReconciliationResult {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ItemReconciliationResult{
			Classification: ItemClassificationAmbiguous,
			Reason:         fmt.Sprintf("reconciliation context cancelled: %v", err),
		}
	}

	if item == nil {
		return ItemReconciliationResult{
			Classification: ItemClassificationInvalidJournal,
			Reason:         "nil rollback journal item",
		}
	}

	res := ItemReconciliationResult{
		Path: item.Path,
		Op:   item.Op,
	}

	// 1. Basic Journal Item Invariants
	if !validSnapshotRelPath(item.Path) {
		res.Classification = ItemClassificationInvalidJournal
		res.Reason = fmt.Sprintf("invalid item path %q", item.Path)
		return res
	}

	cleanRoot, err := filepath.Abs(filepath.Clean(workspaceRoot))
	if err != nil || strings.TrimSpace(workspaceRoot) == "" {
		res.Classification = ItemClassificationConflict
		res.Reason = fmt.Sprintf("invalid workspace root %q: %v", workspaceRoot, err)
		return res
	}

	cleanRollbackDir, err := filepath.Abs(filepath.Clean(rollbackDir))
	if err != nil || strings.TrimSpace(rollbackDir) == "" {
		res.Classification = ItemClassificationConflict
		res.Reason = fmt.Sprintf("invalid rollback dir %q: %v", rollbackDir, err)
		return res
	}

	// ItemFailed fails closed immediately
	if item.State == ItemFailed {
		res.Classification = ItemClassificationConflict
		res.Reason = fmt.Sprintf("item %s is marked failed in journal (failed closed): %s", item.Path, item.Error)
		return res
	}

	// 2. Validate Operation-Specific Journal Fields & Backing Evidence
	switch item.Op {
	case OpRestoreFile:
		if !isValidSHA256(item.PreRollbackSHA) {
			res.Classification = ItemClassificationInvalidJournal
			res.Reason = fmt.Sprintf("restore item %s has invalid pre-rollback SHA: %q", item.Path, item.PreRollbackSHA)
			return res
		}
		if !isValidSHA256(item.TargetSnapshotSHA) {
			res.Classification = ItemClassificationInvalidJournal
			res.Reason = fmt.Sprintf("restore item %s has invalid target SHA: %q", item.Path, item.TargetSnapshotSHA)
			return res
		}
		if item.BackupRelPath == "" || !validSnapshotRelPath(item.BackupRelPath) {
			res.Classification = ItemClassificationInvalidJournal
			res.Reason = fmt.Sprintf("restore item %s missing valid backup relative path", item.Path)
			return res
		}
		if item.StagingRelPath == "" || !validSnapshotRelPath(item.StagingRelPath) {
			res.Classification = ItemClassificationInvalidJournal
			res.Reason = fmt.Sprintf("restore item %s missing valid staging relative path", item.Path)
			return res
		}
		backupPath := filepath.Join(cleanRollbackDir, filepath.FromSlash(item.BackupRelPath))
		res.BackupValid = verifyBlobIntegrity(backupPath, item.PreRollbackSHA)
		stagingPath := filepath.Join(cleanRollbackDir, filepath.FromSlash(item.StagingRelPath))
		res.StagingValid = verifyBlobIntegrity(stagingPath, item.TargetSnapshotSHA)

	case OpRecreateFile:
		if !isValidSHA256(item.TargetSnapshotSHA) {
			res.Classification = ItemClassificationInvalidJournal
			res.Reason = fmt.Sprintf("recreate item %s has invalid target SHA: %q", item.Path, item.TargetSnapshotSHA)
			return res
		}
		if item.StagingRelPath == "" || !validSnapshotRelPath(item.StagingRelPath) {
			res.Classification = ItemClassificationInvalidJournal
			res.Reason = fmt.Sprintf("recreate item %s missing valid staging relative path", item.Path)
			return res
		}
		stagingPath := filepath.Join(cleanRollbackDir, filepath.FromSlash(item.StagingRelPath))
		res.StagingValid = verifyBlobIntegrity(stagingPath, item.TargetSnapshotSHA)

	case OpQuarantineFile:
		if !isValidSHA256(item.PreRollbackSHA) {
			res.Classification = ItemClassificationInvalidJournal
			res.Reason = fmt.Sprintf("quarantine item %s has invalid pre-rollback SHA: %q", item.Path, item.PreRollbackSHA)
			return res
		}
		if item.BackupRelPath == "" || !validSnapshotRelPath(item.BackupRelPath) {
			res.Classification = ItemClassificationInvalidJournal
			res.Reason = fmt.Sprintf("quarantine item %s missing valid backup relative path", item.Path)
			return res
		}
		if item.QuarantineRelPath == "" {
			res.Classification = ItemClassificationInvalidJournal
			res.Reason = fmt.Sprintf("quarantine item %s missing quarantine relative path", item.Path)
			return res
		}
		if !isValidQuarantineRelPath(item.QuarantineRelPath, item.Path) {
			res.Classification = ItemClassificationInvalidJournal
			res.Reason = fmt.Sprintf("quarantine item %s has invalid quarantine relative path %q", item.Path, item.QuarantineRelPath)
			return res
		}
		quarantineDest := filepath.Join(cleanRollbackDir, filepath.FromSlash(item.QuarantineRelPath))
		relToRollback, err := filepath.Rel(cleanRollbackDir, quarantineDest)
		if err != nil || strings.HasPrefix(relToRollback, "..") || relToRollback == "." {
			res.Classification = ItemClassificationInvalidJournal
			res.Reason = fmt.Sprintf("quarantine item %s destination %q escapes rollback directory", item.Path, quarantineDest)
			return res
		}
		backupPath := filepath.Join(cleanRollbackDir, filepath.FromSlash(item.BackupRelPath))
		res.BackupValid = verifyBlobIntegrity(backupPath, item.PreRollbackSHA)

	case OpNoop:
		if !isValidSHA256(item.TargetSnapshotSHA) {
			res.Classification = ItemClassificationInvalidJournal
			res.Reason = fmt.Sprintf("noop item %s has invalid target SHA: %q", item.Path, item.TargetSnapshotSHA)
			return res
		}

	default:
		res.Classification = ItemClassificationInvalidJournal
		res.Reason = fmt.Sprintf("unsupported operation %q for %s", item.Op, item.Path)
		return res
	}

	// 3. Physical State Inspection per Operation
	var rawClassification ItemReconcileClassification
	var reason string

	switch item.Op {
	case OpRestoreFile:
		rawClassification, reason = reconcileRestoreFile(cleanRoot, item, &res)
	case OpRecreateFile:
		rawClassification, reason = reconcileRecreateFile(cleanRoot, item, &res)
	case OpQuarantineFile:
		rawClassification, reason = reconcileQuarantineFile(cleanRoot, cleanRollbackDir, item, &res)
	case OpNoop:
		rawClassification, reason = reconcileNoop(cleanRoot, item, &res)
	}

	// 4. Synthesize with Item State and Persisted Error
	return finalizeReconciliation(rawClassification, reason, item, res)
}

func reconcileRestoreFile(cleanRoot string, item *RollbackJournalItem, res *ItemReconciliationResult) (ItemReconcileClassification, string) {
	liveSHA, _, liveMode, err := computePhysicalFileSHA(cleanRoot, item.Path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ItemClassificationConflict, fmt.Sprintf("restore target %s is missing from workspace", item.Path)
		}
		return ItemClassificationConflict, fmt.Sprintf("failed to read restore target %s: %v", item.Path, err)
	}

	res.OriginalExists = true
	res.OriginalSHA = liveSHA
	res.OriginalMode = liveMode

	targetMode := item.TargetMode
	if targetMode == 0 {
		targetMode = 0644
	}
	preMode := item.PreRollbackMode
	if preMode == 0 {
		preMode = 0644
	}

	targetModeMatches := (runtime.GOOS == "windows") || (targetMode.Perm() == 0) || (liveMode.Perm() == targetMode.Perm())
	preModeMatches := (runtime.GOOS == "windows") || (preMode.Perm() == 0) || (liveMode.Perm() == preMode.Perm())

	if strings.EqualFold(item.PreRollbackSHA, item.TargetSnapshotSHA) {
		if strings.EqualFold(liveSHA, item.TargetSnapshotSHA) {
			if !targetModeMatches {
				return ItemClassificationConflict, fmt.Sprintf("restore target %s matches target SHA-256 but mode differs (got %v, expected %v)", item.Path, liveMode.Perm(), targetMode.Perm())
			}
			if !res.BackupValid || !res.StagingValid {
				return ItemClassificationConflict, fmt.Sprintf("restore target %s matches target state but backup or staging payload is missing or corrupt", item.Path)
			}
			return ItemClassificationProvenApplied, fmt.Sprintf("restore target %s matches target SHA-256 and mode", item.Path)
		}
		return ItemClassificationConflict, fmt.Sprintf("restore target %s content has changed (got %s, expected %s)", item.Path, liveSHA, item.TargetSnapshotSHA)
	}

	// Check if matches target (applied)
	if strings.EqualFold(liveSHA, item.TargetSnapshotSHA) {
		if !targetModeMatches {
			return ItemClassificationConflict, fmt.Sprintf("restore target %s matches target SHA-256 but mode differs (got %v, expected %v)", item.Path, liveMode.Perm(), targetMode.Perm())
		}
		if !res.BackupValid {
			return ItemClassificationConflict, fmt.Sprintf("restore target %s matches target state but backup payload is missing or corrupt", item.Path)
		}
		if !res.StagingValid {
			return ItemClassificationConflict, fmt.Sprintf("restore target %s matches target state but staged payload is missing or corrupt", item.Path)
		}
		return ItemClassificationProvenApplied, fmt.Sprintf("restore target %s matches target SHA-256 and mode", item.Path)
	}

	// Check if matches pre-rollback (unapplied)
	if strings.EqualFold(liveSHA, item.PreRollbackSHA) {
		if !preModeMatches {
			return ItemClassificationConflict, fmt.Sprintf("restore target %s matches pre-rollback SHA-256 but mode differs (got %v, expected %v)", item.Path, liveMode.Perm(), preMode.Perm())
		}
		return ItemClassificationProvenUnapplied, fmt.Sprintf("restore target %s matches pre-rollback SHA-256 and mode", item.Path)
	}

	return ItemClassificationConflict, fmt.Sprintf("restore target %s content has changed (got %s, expected target %s or pre-rollback %s)", item.Path, liveSHA, item.TargetSnapshotSHA, item.PreRollbackSHA)
}

func reconcileRecreateFile(cleanRoot string, item *RollbackJournalItem, res *ItemReconciliationResult) (ItemReconcileClassification, string) {
	liveSHA, _, liveMode, err := computePhysicalFileSHA(cleanRoot, item.Path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ItemClassificationProvenUnapplied, fmt.Sprintf("recreate target %s is absent from workspace", item.Path)
		}
		return ItemClassificationConflict, fmt.Sprintf("failed to inspect recreate target %s: %v", item.Path, err)
	}

	res.OriginalExists = true
	res.OriginalSHA = liveSHA
	res.OriginalMode = liveMode

	// Live file exists: check if matches target state
	if !strings.EqualFold(liveSHA, item.TargetSnapshotSHA) {
		return ItemClassificationConflict, fmt.Sprintf("recreate target %s exists with unexpected SHA-256 (got %s, expected %s)", item.Path, liveSHA, item.TargetSnapshotSHA)
	}

	targetMode := item.TargetMode
	if targetMode == 0 {
		targetMode = 0644
	}
	if runtime.GOOS != "windows" && targetMode.Perm() != 0 && liveMode.Perm() != targetMode.Perm() {
		return ItemClassificationConflict, fmt.Sprintf("recreate target %s exists with target SHA-256 but mode differs (got %v, expected %v)", item.Path, liveMode.Perm(), targetMode.Perm())
	}

	if !res.StagingValid {
		return ItemClassificationConflict, fmt.Sprintf("recreate target %s exists with target state but staged payload is missing or corrupt", item.Path)
	}

	return ItemClassificationProvenApplied, fmt.Sprintf("recreate target %s exists matching target SHA-256 and mode", item.Path)
}

func reconcileQuarantineFile(cleanRoot, rollbackDir string, item *RollbackJournalItem, res *ItemReconciliationResult) (ItemReconcileClassification, string) {
	// Mandatory backup blob verification: quarantine must preserve backup evidence
	if !res.BackupValid {
		return ItemClassificationConflict, fmt.Sprintf("quarantine item %s backup blob missing or corrupt in rollback store", item.Path)
	}

	// 1. Inspect original workspace path
	origSHA, _, origMode, origErr := computePhysicalFileSHA(cleanRoot, item.Path)
	origExists := false
	if origErr == nil {
		origExists = true
		res.OriginalExists = true
		res.OriginalSHA = origSHA
		res.OriginalMode = origMode
	} else if !errors.Is(origErr, os.ErrNotExist) {
		return ItemClassificationConflict, fmt.Sprintf("failed to inspect original workspace path for quarantine %s: %v", item.Path, origErr)
	}

	// 2. Inspect quarantine destination
	destSHA, _, destMode, destErr := computePhysicalFileSHA(rollbackDir, item.QuarantineRelPath)
	destExists := false
	if destErr == nil {
		destExists = true
		res.QuarantineExists = true
		res.QuarantineSHA = destSHA
		res.QuarantineMode = destMode
	} else if !errors.Is(destErr, os.ErrNotExist) {
		return ItemClassificationConflict, fmt.Sprintf("failed to inspect quarantine destination %s: %v", item.QuarantineRelPath, destErr)
	}

	// 3. Evaluate 4 combinations:
	// Both present -> Conflict
	if origExists && destExists {
		return ItemClassificationConflict, fmt.Sprintf("quarantine item %s is present at both original workspace path and quarantine destination", item.Path)
	}

	// Both absent -> Ambiguous
	if !origExists && !destExists {
		return ItemClassificationAmbiguous, fmt.Sprintf("quarantine item %s is absent from both original workspace path and quarantine destination", item.Path)
	}

	// Original present, destination absent
	if origExists && !destExists {
		if !strings.EqualFold(origSHA, item.PreRollbackSHA) {
			return ItemClassificationConflict, fmt.Sprintf("quarantine target %s in workspace has unexpected SHA-256 (got %s, expected %s)", item.Path, origSHA, item.PreRollbackSHA)
		}
		return ItemClassificationProvenUnapplied, fmt.Sprintf("quarantine item %s matches pre-rollback SHA-256 in workspace and destination is absent", item.Path)
	}

	// Original absent, destination present
	if !origExists && destExists {
		if !strings.EqualFold(destSHA, item.PreRollbackSHA) {
			return ItemClassificationConflict, fmt.Sprintf("quarantined file %s has unexpected SHA-256 (got %s, expected %s)", item.QuarantineRelPath, destSHA, item.PreRollbackSHA)
		}
		return ItemClassificationProvenApplied, fmt.Sprintf("quarantine item %s absent from workspace and present in quarantine matching SHA-256", item.Path)
	}

	return ItemClassificationAmbiguous, fmt.Sprintf("quarantine item %s in undetermined state", item.Path)
}

func reconcileNoop(cleanRoot string, item *RollbackJournalItem, res *ItemReconciliationResult) (ItemReconcileClassification, string) {
	liveSHA, _, liveMode, err := computePhysicalFileSHA(cleanRoot, item.Path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ItemClassificationConflict, fmt.Sprintf("noop target %s does not exist in workspace", item.Path)
		}
		return ItemClassificationConflict, fmt.Sprintf("failed to inspect noop target %s: %v", item.Path, err)
	}

	res.OriginalExists = true
	res.OriginalSHA = liveSHA
	res.OriginalMode = liveMode

	if !strings.EqualFold(liveSHA, item.TargetSnapshotSHA) {
		return ItemClassificationConflict, fmt.Sprintf("noop target %s differs from snapshot baseline SHA-256 (got %s, expected %s)", item.Path, liveSHA, item.TargetSnapshotSHA)
	}

	targetMode := item.TargetMode
	if targetMode == 0 {
		targetMode = 0644
	}
	if runtime.GOOS != "windows" && targetMode.Perm() != 0 && liveMode.Perm() != targetMode.Perm() {
		return ItemClassificationConflict, fmt.Sprintf("noop target %s differs from snapshot baseline mode (got %v, expected %v)", item.Path, liveMode.Perm(), targetMode.Perm())
	}

	return ItemClassificationProvenApplied, fmt.Sprintf("noop target %s verified matching snapshot baseline SHA-256 and mode", item.Path)
}

func finalizeReconciliation(
	c ItemReconcileClassification,
	reason string,
	item *RollbackJournalItem,
	res ItemReconciliationResult,
) ItemReconciliationResult {
	res.Classification = c
	res.Reason = reason

	// If item recorded an error:
	// - Physical evidence proving the operation applied may be reconciled as applied.
	// - Proven unapplied must halt. Do not automatically retry.
	// - Ambiguous or conflicting state must halt.
	if item.Error != "" {
		if c == ItemClassificationProvenApplied {
			res.Reason = fmt.Sprintf("operation physically proven applied despite recorded error %q: %s", item.Error, reason)
			return res
		}
		if c == ItemClassificationProvenUnapplied {
			res.Classification = ItemClassificationConflict
			res.Reason = fmt.Sprintf("item has recorded error and is unapplied; automatic retry disallowed: %s", item.Error)
			return res
		}
		// Ambiguous or Conflict remain halted
		return res
	}

	// Journal state verification:
	// ItemApplied must be physically revalidated. Never trust the journal state alone.
	if item.State == ItemApplied {
		if c == ItemClassificationProvenApplied {
			// Confirmed
			return res
		}
		// Physical evidence shows unapplied, conflict, or ambiguous when journal claimed applied!
		res.Classification = ItemClassificationConflict
		res.Reason = fmt.Sprintf("journal claims applied but physical state is %s: %s", c, reason)
		return res
	}

	return res
}
