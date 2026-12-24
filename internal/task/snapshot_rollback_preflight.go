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
	"sort"
	"strings"
	"time"
)

// PreflightOptions configures the read-only rollback preflight scan.
type PreflightOptions struct {
	// TaskLock is the caller-held exclusive task lock. Required.
	TaskLock *TaskLock

	// UninterruptedTenure indicates whether the task lock has been held continuously
	// without process restart, crash, or release since the operations under review occurred.
	// Defaults to false (the safe default for crash recovery or task resumption).
	UninterruptedTenure bool

	// Scope overrides the workspace traversal scope. If empty, defaults to snap.Scope.
	Scope ScopePolicy

	// Limits overrides resource bounds for workspace enumeration.
	Limits WalkLimits
}

// computePhysicalFileSHA opens a file safely beneath workspaceRoot and computes its physical SHA-256.
func computePhysicalFileSHA(workspaceRoot, relPath string) (string, int64, os.FileMode, error) {
	f, err := openPathBeneath(workspaceRoot, relPath)
	if err != nil {
		return "", 0, 0, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return "", 0, 0, err
	}
	if !info.Mode().IsRegular() {
		return "", info.Size(), info.Mode(), fmt.Errorf("non-regular file (mode %v)", info.Mode())
	}

	hasher := sha256.New()
	buf := make([]byte, 64*1024)
	n, err := io.CopyBuffer(hasher, f, buf)
	if err != nil {
		return "", 0, 0, err
	}

	digest := hex.EncodeToString(hasher.Sum(nil))
	return digest, n, info.Mode(), nil
}

// PreflightRollback performs a strictly read-only inspection of the workspace, Git index,
// and transaction provenance to construct a validated RollbackPlan.
//
// Invariants Enforced:
// 1. Caller MUST hold exclusive TaskLock for snap.TaskID.
// 2. Preflight NEVER modifies, deletes, renames, or truncates any file.
// 3. Foreign .git/index.lock files are preserved and reported as conflicts.
// 4. Missing files without deletion provenance and uninterrupted tenure are classified as Ambiguous/Conflict.
// 5. Agent-created files that drifted from TargetSHA256 are classified as Conflict (never overwritten or quarantined).
// 6. Multiple invocations with unchanged filesystem state return consistent, deterministic results.
func PreflightRollback(
	ctx context.Context,
	snap *WorkspaceSnapshot,
	workspaceRoot string,
	store *Store,
	opts PreflightOptions,
) (*RollbackPlan, error) {
	started := time.Now()

	// 1. Validate Caller-Owned Task Lock
	if opts.TaskLock == nil {
		return nil, fmt.Errorf("%w: caller must hold exclusive task lock for rollback preflight", ErrTaskLocked)
	}
	if opts.TaskLock.TaskID() != snap.TaskID {
		return nil, fmt.Errorf("%w: task lock belongs to %s, expected %s", ErrTaskLocked, opts.TaskLock.TaskID(), snap.TaskID)
	}

	// 2. Validate Snapshot State & Baseline Invariants
	if snap == nil {
		return nil, fmt.Errorf("%w: nil snapshot", ErrSnapshotValidation)
	}
	if err := snap.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrSnapshotValidation, err)
	}
	if store == nil {
		return nil, errors.New("cannot run preflight with nil store")
	}

	cleanRoot := filepath.Clean(workspaceRoot)
	if info, err := os.Stat(cleanRoot); err != nil || !info.IsDir() {
		return nil, fmt.Errorf("%w: %s", ErrInvalidWorkspaceRoot, cleanRoot)
	}

	plan := &RollbackPlan{
		TaskID:        snap.TaskID,
		SnapshotID:    snap.ID,
		CreatedAt:     started,
		WorkspaceRoot: cleanRoot,
		Actions:       make([]RollbackAction, 0),
	}

	// 3. Baseline Snapshot Eligibility Check
	snapEligible, snapIneligReason := snap.EvaluateRollbackEligibility()
	if !snapEligible {
		plan.IsEligible = false
		plan.IneligibleReason = snapIneligReason
	} else {
		plan.IsEligible = true
	}

	// 4. Load & Validate Transaction Provenance
	prov, err := LoadTransactionProvenance(store, snap.TaskID)
	if err != nil {
		return nil, fmt.Errorf("load transaction provenance: %w", err)
	}
	if len(prov.MalformedErrors) > 0 {
		plan.IsEligible = false
		if plan.IneligibleReason == "" {
			plan.IneligibleReason = fmt.Sprintf("transaction provenance contains %d malformed/corrupt records", len(prov.MalformedErrors))
		}
	}

	// 5. Hardened Workspace Traversal (Read-Only)
	scope := opts.Scope
	if scope == "" {
		scope = snap.Scope
	}
	walkOpts := WalkOptions{
		Scope:  scope,
		Limits: opts.Limits,
	}
	walker := NewWorkspaceWalker(walkOpts)
	walkRes, walkErr := walker.Walk(ctx, cleanRoot)
	if walkErr != nil {
		return nil, fmt.Errorf("workspace preflight walk failed: %w", walkErr)
	}
	if walkRes.HasUnsafeEntries {
		plan.IsEligible = false
		if plan.IneligibleReason == "" {
			plan.IneligibleReason = fmt.Sprintf("workspace traversal detected unsafe entries: %s", walkRes.UnsafeReason)
		}
	}

	visitedPaths := make(map[string]bool)

	// 6. Inspect Snapshot Baseline Files (Existing vs Missing)
	for relPath, snapRec := range snap.Files {
		visitedPaths[relPath] = true

		action := RollbackAction{
			Path:           relPath,
			SnapshotSHA256: snapRec.SHA256,
			TargetSHA256:   snapRec.SHA256,
			BlobStorageRel: snapRec.BlobStorageRel,
		}

		// Check for contradictory provenance
		if conflictReason, hasConflict := prov.Contradictions[relPath]; hasConflict {
			action.Op = OpRestoreFile
			action.Classification = ActionClassificationAmbiguous
			action.Reason = fmt.Sprintf("contradictory transaction provenance: %s", conflictReason)
			plan.Actions = append(plan.Actions, action)
			continue
		}

		liveRec, existsOnDisk := walkRes.Files[relPath]

		if existsOnDisk {
			action.DiskExists = true
			action.CurrentSize = liveRec.Size
			action.CurrentMode = liveRec.Mode

			if liveRec.IsSymlink || liveRec.Mode&os.ModeSymlink != 0 {
				action.Op = OpRestoreFile
				action.Classification = ActionClassificationUnsupported
				action.Reason = "symlinks are not supported for content restoration"
				plan.Actions = append(plan.Actions, action)
				continue
			}
			if !liveRec.Mode.IsRegular() {
				action.Op = OpRestoreFile
				action.Classification = ActionClassificationUnsupported
				action.Reason = fmt.Sprintf("non-regular file on disk (mode %v)", liveRec.Mode)
				plan.Actions = append(plan.Actions, action)
				continue
			}

			// Compute physical SHA of disk file safely
			currentSHA, n, _, shaErr := computePhysicalFileSHA(cleanRoot, relPath)
			if shaErr != nil {
				action.Op = OpRestoreFile
				action.Classification = ActionClassificationConflict
				action.Reason = fmt.Sprintf("cannot read live file for SHA computation: %v", shaErr)
				plan.Actions = append(plan.Actions, action)
				continue
			}
			action.CurrentSHA256 = currentSHA
			action.CurrentSize = n

			// Compare live hash to snapshot baseline
			if strings.EqualFold(currentSHA, snapRec.SHA256) {
				// Already identical to snapshot baseline: zero I/O noop
				action.Op = OpNoop
				action.Classification = ActionClassificationSafe
				action.Reason = "file already matches snapshot baseline"
				action.ProvenanceKind = "snapshot_baseline"
			} else {
				// File modified since snapshot. Check transaction provenance.
				modList := prov.ModifiedPaths[relPath]
				if len(modList) > 0 {
					latestTx := modList[len(modList)-1]
					action.TxID = latestTx.TxID

					if strings.EqualFold(currentSHA, latestTx.TargetSHA256) {
						// Matches recorded agent target SHA: safe to restore
						action.Op = OpRestoreFile
						action.Classification = ActionClassificationSafe
						action.Reason = "agent-modified file matches recorded target; safe to restore"
						action.ProvenanceKind = "agent_modified"
					} else {
						// Modified after agent write
						action.Op = OpRestoreFile
						action.Classification = ActionClassificationConflict
						action.Reason = fmt.Sprintf("agent-modified file was subsequently modified externally (current %s != target %s); refusal to overwrite",
							currentSHA, latestTx.TargetSHA256)
						action.ProvenanceKind = "agent_modified"
					}
				} else {
					// No committed agent transaction for this path: external change
					action.Op = OpRestoreFile
					action.Classification = ActionClassificationConflict
					action.Reason = "file modified externally without agent transaction; refusal to overwrite user changes"
					action.ProvenanceKind = "external"
				}
			}
		} else {
			// File is missing from disk
			action.DiskExists = false
			action.Op = OpRecreateFile

			delTx, isDel := prov.DeletedPaths[relPath]
			if isDel && strings.EqualFold(delTx.PreSHA256, snapRec.SHA256) {
				action.TxID = delTx.TxID
				action.ProvenanceKind = "agent_deleted"

				if opts.UninterruptedTenure {
					// Unbroken tenure: agent deletion proven
					action.Classification = ActionClassificationSafe
					action.Reason = "agent deletion confirmed with unbroken lock tenure; safe to recreate from blob"
				} else {
					// Broken tenure: absent-file state is ambiguous
					action.Classification = ActionClassificationAmbiguous
					action.Reason = "broken lock tenure makes absent-file provenance ambiguous; refusal to automatically resurrect"
				}
			} else {
				// Deletion occurred externally without an agent transaction
				action.ProvenanceKind = "external"
				action.Classification = ActionClassificationConflict
				action.Reason = "file missing from workspace without agent deletion provenance; user deletion preserved"
			}
		}

		plan.Actions = append(plan.Actions, action)
	}

	// 7. Inspect Uncataloged Live Files (Present on disk, absent from Snapshot)
	for relPath, liveRec := range walkRes.Files {
		if visitedPaths[relPath] {
			continue
		}

		action := RollbackAction{
			Path:        relPath,
			DiskExists:  true,
			CurrentSize: liveRec.Size,
			CurrentMode: liveRec.Mode,
		}

		if liveRec.IsSymlink || liveRec.Mode&os.ModeSymlink != 0 {
			action.Op = OpUntouchedFile
			action.Classification = ActionClassificationSafe
			action.Reason = "uncataloged symlink; preserved untouched in workspace"
			action.ProvenanceKind = "external"
			plan.Actions = append(plan.Actions, action)
			continue
		}
		if !liveRec.Mode.IsRegular() {
			action.Op = OpUntouchedFile
			action.Classification = ActionClassificationSafe
			action.Reason = "uncataloged non-regular file; preserved untouched in workspace"
			action.ProvenanceKind = "external"
			plan.Actions = append(plan.Actions, action)
			continue
		}

		// Compute physical SHA of live file
		currentSHA, n, _, shaErr := computePhysicalFileSHA(cleanRoot, relPath)
		if shaErr != nil {
			action.Op = OpUntouchedFile
			action.Classification = ActionClassificationConflict
			action.Reason = fmt.Sprintf("cannot read uncataloged live file: %v", shaErr)
			plan.Actions = append(plan.Actions, action)
			continue
		}
		action.CurrentSHA256 = currentSHA
		action.CurrentSize = n

		// Check for contradictory provenance
		if conflictReason, hasConflict := prov.Contradictions[relPath]; hasConflict {
			action.Op = OpQuarantineFile
			action.Classification = ActionClassificationAmbiguous
			action.Reason = fmt.Sprintf("contradictory transaction provenance: %s", conflictReason)
			plan.Actions = append(plan.Actions, action)
			continue
		}

		// Check if file was created by an agent transaction
		createTx, isCreate := prov.CreatedPaths[relPath]
		if isCreate && !createTx.ExistedBefore {
			action.TxID = createTx.TxID
			action.ProvenanceKind = "agent_created"
			action.TargetSHA256 = createTx.TargetSHA256

			if strings.EqualFold(currentSHA, createTx.TargetSHA256) {
				// Current disk hash matches agent's recorded target hash
				action.Op = OpQuarantineFile
				action.Classification = ActionClassificationSafe
				action.Reason = "agent-created file matches recorded target; safe to consider for quarantine"
			} else {
				// File was modified or replaced after agent creation
				action.Op = OpQuarantineFile
				action.Classification = ActionClassificationConflict
				action.Reason = fmt.Sprintf("agent-created file was subsequently modified externally (current %s != target %s); refusal to quarantine or delete",
					currentSHA, createTx.TargetSHA256)
			}
		} else {
			// No agent creation record: uncataloged user / external file
			action.Op = OpUntouchedFile
			action.Classification = ActionClassificationSafe
			action.Reason = "uncataloged external file; preserved untouched in workspace"
			action.ProvenanceKind = "external"
		}

		plan.Actions = append(plan.Actions, action)
	}

	// 8. Inspect Git Index State
	if snap.Git.IsGitRepo {
		loc, gitErr := DiscoverGitRepo(cleanRoot)
		if gitErr != nil || !loc.IsGitRepo {
			plan.IndexAction = &RollbackAction{
				Path:           ".git/index",
				Op:             OpRestoreIndex,
				Classification: ActionClassificationUnsupported,
				Reason:         "workspace is no longer a git repository",
			}
		} else {
			lockPath := filepath.Join(loc.GitDir, "index.lock")
			if _, statErr := os.Stat(lockPath); statErr == nil {
				// Foreign index lock exists! Strict rule: preserve lock and report conflict.
				plan.IndexAction = &RollbackAction{
					Path:           ".git/index",
					Op:             OpRestoreIndex,
					Classification: ActionClassificationConflict,
					Reason:         ".git/index.lock exists; active Git lock must be preserved",
				}
			} else {
				// Check backup blob in store
				blobsDir, bErr := store.BlobsDir(snap.TaskID)
				var blobValid bool
				if bErr == nil {
					blobPath := filepath.Join(blobsDir, snap.Git.IndexSHA256)
					blobValid = verifyBlobIntegrity(blobPath, snap.Git.IndexSHA256)
				}

				if !blobValid {
					plan.IndexAction = &RollbackAction{
						Path:           ".git/index",
						Op:             OpRestoreIndex,
						Classification: ActionClassificationConflict,
						Reason:         "git index backup blob is missing or corrupt in store",
					}
				} else {
					liveData, rErr := os.ReadFile(loc.IndexPath)
					if rErr != nil {
						plan.IndexAction = &RollbackAction{
							Path:           ".git/index",
							Op:             OpRestoreIndex,
							Classification: ActionClassificationConflict,
							Reason:         fmt.Sprintf("cannot read live git index: %v", rErr),
						}
					} else {
						h := sha256.Sum256(liveData)
						liveSHA := hex.EncodeToString(h[:])

						if strings.EqualFold(liveSHA, snap.Git.IndexSHA256) {
							plan.IndexAction = &RollbackAction{
								Path:           ".git/index",
								Op:             OpRestoreIndex,
								Classification: ActionClassificationSafe,
								Reason:         "live index already matches snapshot index",
								CurrentSHA256:  liveSHA,
								TargetSHA256:   snap.Git.IndexSHA256,
								BlobStorageRel: snap.Git.IndexBackupRel,
							}
						} else {
							plan.IndexAction = &RollbackAction{
								Path:           ".git/index",
								Op:             OpRestoreIndex,
								Classification: ActionClassificationSafe,
								Reason:         "live index can be restored from verified backup blob",
								CurrentSHA256:  liveSHA,
								TargetSHA256:   snap.Git.IndexSHA256,
								BlobStorageRel: snap.Git.IndexBackupRel,
							}
						}
					}
				}
			}
		}
	}

	// 9. Deterministic Sorting & Roll-up Metrics
	sort.Slice(plan.Actions, func(i, j int) bool {
		return plan.Actions[i].Path < plan.Actions[j].Path
	})

	plan.TotalActions = len(plan.Actions)
	for _, action := range plan.Actions {
		switch action.Classification {
		case ActionClassificationSafe:
			plan.SafeCount++
		case ActionClassificationConflict:
			plan.ConflictCount++
		case ActionClassificationAmbiguous:
			plan.AmbiguousCount++
		case ActionClassificationUnsupported:
			plan.UnsupportedCount++
		}
	}

	if plan.IndexAction != nil {
		plan.TotalActions++
		switch plan.IndexAction.Classification {
		case ActionClassificationSafe:
			plan.SafeCount++
		case ActionClassificationConflict:
			plan.ConflictCount++
		case ActionClassificationAmbiguous:
			plan.AmbiguousCount++
		case ActionClassificationUnsupported:
			plan.UnsupportedCount++
		}
	}

	// Ineligibility evaluation
	if plan.ConflictCount > 0 || plan.AmbiguousCount > 0 || plan.UnsupportedCount > 0 {
		plan.IsEligible = false
		if plan.IneligibleReason == "" {
			if plan.ConflictCount > 0 {
				plan.IneligibleReason = fmt.Sprintf("preflight detected %d conflict(s)", plan.ConflictCount)
			} else if plan.AmbiguousCount > 0 {
				plan.IneligibleReason = fmt.Sprintf("preflight detected %d ambiguous item(s)", plan.AmbiguousCount)
			} else {
				plan.IneligibleReason = fmt.Sprintf("preflight detected %d unsupported item(s)", plan.UnsupportedCount)
			}
		}
	}

	if err := plan.Validate(); err != nil {
		return nil, fmt.Errorf("constructed rollback plan failed validation: %w", err)
	}

	return plan, nil
}
