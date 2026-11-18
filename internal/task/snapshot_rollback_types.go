package task

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

// isValidQuarantineRelPath reports whether rel is a safe relative path within the quarantined/ subtree matching itemPath.
func isValidQuarantineRelPath(rel, itemPath string) bool {
	if rel == "" {
		return false
	}
	if strings.Contains(rel, "\\") || strings.HasPrefix(rel, "/") || strings.Contains(rel, ":") {
		return false
	}
	if !strings.HasPrefix(rel, "quarantined/") {
		return false
	}
	sub := strings.TrimPrefix(rel, "quarantined/")
	if !validSnapshotRelPath(sub) {
		return false
	}
	if sub != itemPath {
		return false
	}
	return true
}

// CurrentJournalSchemaVersion defines the active schema version for RollbackJournal records.
const CurrentJournalSchemaVersion = 2

// Sentinel errors returned during rollback planning, validation, and preflight inspection.
var (
	// ErrRollbackPreflightFailed indicates that rollback preflight inspection could not complete.
	ErrRollbackPreflightFailed = errors.New("rollback preflight failed")
	// ErrRollbackConflict indicates an external edit or incompatible workspace state was detected.
	ErrRollbackConflict = errors.New("rollback conflict detected")
	// ErrRollbackAmbiguous indicates missing or contradictory provenance requiring human intervention.
	ErrRollbackAmbiguous = errors.New("ambiguous rollback provenance")
	// ErrRollbackUnsupported indicates an unsupported file type or layout (e.g. symlink escape).
	ErrRollbackUnsupported = errors.New("unsupported rollback operation")
	// ErrRollbackCorruptProvenance indicates corrupt or malformed transaction records.
	ErrRollbackCorruptProvenance = errors.New("corrupt transaction provenance")
	// ErrRollbackCorruptJournal indicates that a rollback journal is malformed or unreadable.
	ErrRollbackCorruptJournal = errors.New("corrupt rollback journal")
	// ErrRollbackPlanValidation indicates that a rollback plan failed internal invariant validation.
	ErrRollbackPlanValidation = errors.New("rollback plan validation failed")
	// ErrRollbackJournalValidation indicates that a rollback journal failed internal invariant validation.
	ErrRollbackJournalValidation = errors.New("rollback journal validation failed")
	// ErrCrossDeviceStaging indicates that workspace and task store reside on different filesystems or mounts.
	ErrCrossDeviceStaging = errors.New("cannot perform atomic rollback across filesystem or mount boundaries")
	// ErrStagingVerificationFailed indicates that a staged file hash did not match expected bytes.
	ErrStagingVerificationFailed = errors.New("staged payload verification failed")
	// ErrStagingLimitsExceeded indicates that staging exceeded configured byte or file count limits.
	ErrStagingLimitsExceeded = errors.New("staging resource limit exceeded")
)

// ActionClassification classifies the safety status of a proposed rollback candidate action.
type ActionClassification string

const (
	// ActionClassificationSafe indicates the action candidate is safe to consider.
	ActionClassificationSafe ActionClassification = "safe"
	// ActionClassificationConflict indicates an external conflict was detected (e.g. external edits, hash mismatch).
	ActionClassificationConflict ActionClassification = "conflict"
	// ActionClassificationAmbiguous indicates ambiguous provenance or broken lock tenure requiring human intervention.
	ActionClassificationAmbiguous ActionClassification = "ambiguous"
	// ActionClassificationUnsupported indicates the entry cannot be safely rolled back (e.g. escaping symlink, special file).
	ActionClassificationUnsupported ActionClassification = "unsupported"
)

// RollbackOp identifies the category of operation proposed for a workspace path or Git index.
type RollbackOp string

const (
	// OpRestoreFile restores an existing file back to snapshot baseline content.
	OpRestoreFile RollbackOp = "restore_file"
	// OpRecreateFile recreates a missing file from snapshot blob storage.
	OpRecreateFile RollbackOp = "recreate_file"
	// OpQuarantineFile relocates an agent-created file absent from the snapshot into quarantine.
	OpQuarantineFile RollbackOp = "quarantine_file"
	// OpUntouchedFile leaves an uncataloged external file untouched in the workspace.
	OpUntouchedFile RollbackOp = "untouched_file"
	// OpRestoreIndex restores the live .git/index from the snapshot index backup blob.
	OpRestoreIndex RollbackOp = "restore_index"
	// OpNoop indicates a file already matches its snapshot baseline; no staging or restoration required.
	OpNoop RollbackOp = "noop"
)

// RollbackAction represents a single proposed rollback operation evaluated during preflight.
type RollbackAction struct {
	Path           string               `json:"path"`
	Op             RollbackOp           `json:"op"`
	Classification ActionClassification `json:"classification"`
	Reason         string               `json:"reason,omitempty"`

	// Baselines and Hashes
	SnapshotSHA256 string `json:"snapshot_sha256,omitempty"`
	CurrentSHA256  string `json:"current_sha256,omitempty"`
	TargetSHA256   string `json:"target_sha256,omitempty"`
	BlobStorageRel string `json:"blob_storage_rel,omitempty"`

	// Filesystem Metadata
	DiskExists  bool        `json:"disk_exists"`
	CurrentSize int64       `json:"current_size,omitempty"`
	CurrentMode os.FileMode `json:"current_mode,omitempty"`

	// Provenance Linking
	TxID           string `json:"tx_id,omitempty"`
	ProvenanceKind string `json:"provenance_kind,omitempty"` // "agent_created", "agent_deleted", "agent_modified", "external", "snapshot_baseline"
}

// RollbackPlan contains the complete result of a read-only rollback preflight scan.
type RollbackPlan struct {
	TaskID           string           `json:"task_id"`
	SnapshotID       string           `json:"snapshot_id"`
	CreatedAt        time.Time        `json:"created_at"`
	WorkspaceRoot    string           `json:"workspace_root"`
	IsEligible       bool             `json:"is_eligible"`
	IneligibleReason string           `json:"ineligible_reason,omitempty"`

	TotalActions     int              `json:"total_actions"`
	SafeCount        int              `json:"safe_count"`
	ConflictCount    int              `json:"conflict_count"`
	AmbiguousCount   int              `json:"ambiguous_count"`
	UnsupportedCount int              `json:"unsupported_count"`

	Actions          []RollbackAction `json:"actions"`
	IndexAction      *RollbackAction  `json:"index_action,omitempty"`
}

// Validate checks internal invariant consistency for the RollbackPlan.
func (p *RollbackPlan) Validate() error {
	if p == nil {
		return fmt.Errorf("%w: nil plan", ErrRollbackPlanValidation)
	}
	if !validID(p.TaskID) {
		return fmt.Errorf("%w: invalid task ID %q", ErrInvalidTaskID, p.TaskID)
	}
	if !validSnapshotID(p.SnapshotID) {
		return fmt.Errorf("%w: invalid snapshot ID %q", ErrInvalidSnapshotID, p.SnapshotID)
	}
	if strings.TrimSpace(p.WorkspaceRoot) == "" {
		return fmt.Errorf("%w: empty workspace root", ErrInvalidWorkspaceRoot)
	}
	if p.CreatedAt.IsZero() {
		return fmt.Errorf("%w: zero created_at", ErrRollbackPlanValidation)
	}

	seenPaths := make(map[string]struct{}, len(p.Actions))
	for i, action := range p.Actions {
		if !validSnapshotRelPath(action.Path) {
			return fmt.Errorf("%w: action [%d] has invalid path %q", ErrRollbackPlanValidation, i, action.Path)
		}
		if _, seen := seenPaths[action.Path]; seen {
			return fmt.Errorf("%w: duplicate action path %q", ErrRollbackPlanValidation, action.Path)
		}
		seenPaths[action.Path] = struct{}{}

		switch action.Classification {
		case ActionClassificationSafe, ActionClassificationConflict, ActionClassificationAmbiguous, ActionClassificationUnsupported:
		default:
			return fmt.Errorf("%w: unknown classification %q for path %q", ErrRollbackPlanValidation, action.Classification, action.Path)
		}

		switch action.Op {
		case OpRestoreFile, OpRecreateFile, OpQuarantineFile, OpUntouchedFile, OpRestoreIndex, OpNoop:
		default:
			return fmt.Errorf("%w: unknown op %q for path %q", ErrRollbackPlanValidation, action.Op, action.Path)
		}

		if action.SnapshotSHA256 != "" && !isValidSHA256(action.SnapshotSHA256) {
			return fmt.Errorf("%w: invalid snapshot SHA-256 for path %q", ErrRollbackPlanValidation, action.Path)
		}
		if action.CurrentSHA256 != "" && !isValidSHA256(action.CurrentSHA256) {
			return fmt.Errorf("%w: invalid current SHA-256 for path %q", ErrRollbackPlanValidation, action.Path)
		}
		if action.TargetSHA256 != "" && !isValidSHA256(action.TargetSHA256) {
			return fmt.Errorf("%w: invalid target SHA-256 for path %q", ErrRollbackPlanValidation, action.Path)
		}
	}

	if p.IndexAction != nil {
		if p.IndexAction.Op != OpRestoreIndex {
			return fmt.Errorf("%w: index action has invalid op %q", ErrRollbackPlanValidation, p.IndexAction.Op)
		}
		switch p.IndexAction.Classification {
		case ActionClassificationSafe, ActionClassificationConflict, ActionClassificationAmbiguous, ActionClassificationUnsupported:
		default:
			return fmt.Errorf("%w: index action has unknown classification %q", ErrRollbackPlanValidation, p.IndexAction.Classification)
		}
	}

	return nil
}

// JournalState defines the lifecycle state of a rollback execution journal.
type JournalState string

const (
	JournalStatePending           JournalState = "pending"
	JournalStateStaged            JournalState = "staged"
	JournalStateApplyingWorkspace JournalState = "applying_workspace"
	JournalStateWorkspaceApplied  JournalState = "workspace_applied"
	JournalStateRestoringIndex    JournalState = "restoring_index"
	JournalStateApplied           JournalState = "applied"
	JournalStateAborted           JournalState = "aborted"
	JournalStateCompleted         JournalState = "completed"
)

// JournalItemState defines the execution state of an individual journal entry.
type JournalItemState string

const (
	ItemPending     JournalItemState = "pending"
	ItemBackedUp    JournalItemState = "backed_up"
	ItemStaged      JournalItemState = "staged"
	ItemSkippedNoop JournalItemState = "skipped_noop"
	ItemApplied     JournalItemState = "applied"
	ItemFailed      JournalItemState = "failed"
)

// RollbackJournalItem records execution progress for a single path.
type RollbackJournalItem struct {
	Path              string           `json:"path"`
	Op                RollbackOp       `json:"op"`
	State             JournalItemState `json:"state"`
	PreRollbackSHA    string           `json:"pre_rollback_sha,omitempty"`
	TargetSnapshotSHA string           `json:"target_snapshot_sha,omitempty"`
	BackupRelPath     string           `json:"backup_rel_path,omitempty"`
	StagingRelPath    string           `json:"staging_rel_path,omitempty"`
	QuarantineRelPath string           `json:"quarantine_rel_path,omitempty"`
	PreRollbackSize   int64            `json:"pre_rollback_size,omitempty"`
	PreRollbackMode   os.FileMode      `json:"pre_rollback_mode,omitempty"`
	TargetSize        int64            `json:"target_size,omitempty"`
	TargetMode        os.FileMode      `json:"target_mode,omitempty"`
	AppliedAt         *time.Time       `json:"applied_at,omitempty"`
	Error             string           `json:"error,omitempty"`
}

// RollbackJournal tracks rollback execution progress across crashes and restarts.
type RollbackJournal struct {
	Version             int                   `json:"version"`
	TaskID              string                `json:"task_id"`
	SnapshotID          string                `json:"snapshot_id"`
	PlanCreatedAt       time.Time             `json:"plan_created_at"`
	StartedAt           time.Time             `json:"started_at"`
	UpdatedAt           time.Time             `json:"updated_at"`
	CompletedAt         *time.Time            `json:"completed_at,omitempty"`
	State               JournalState          `json:"state"`
	LockPID             int                   `json:"lock_pid,omitempty"`
	LockRunID           string                `json:"lock_run_id,omitempty"`
	LockAcquiredAt      time.Time             `json:"lock_acquired_at,omitempty"`
	GitIndexRestored    bool                  `json:"git_index_restored"`
	PreRollbackIndexSHA string                `json:"pre_rollback_index_sha,omitempty"`
	TargetIndexSHA      string                `json:"target_index_sha,omitempty"`
	Items               []RollbackJournalItem `json:"items"`
}

// Validate checks the structural and semantic integrity of a RollbackJournal.
func (j *RollbackJournal) Validate() error {
	if j == nil {
		return fmt.Errorf("%w: nil journal", ErrRollbackJournalValidation)
	}
	if j.Version <= 0 || j.Version > CurrentJournalSchemaVersion {
		return fmt.Errorf("%w: unsupported journal schema version %d", ErrRollbackJournalValidation, j.Version)
	}
	if !validID(j.TaskID) {
		return fmt.Errorf("%w: invalid task ID %q", ErrInvalidTaskID, j.TaskID)
	}
	if !validSnapshotID(j.SnapshotID) {
		return fmt.Errorf("%w: invalid snapshot ID %q", ErrInvalidSnapshotID, j.SnapshotID)
	}
	switch j.State {
	case JournalStatePending, JournalStateStaged, JournalStateApplyingWorkspace, JournalStateWorkspaceApplied, JournalStateRestoringIndex, JournalStateApplied, JournalStateAborted, JournalStateCompleted:
	default:
		return fmt.Errorf("%w: unknown journal state %q", ErrRollbackJournalValidation, j.State)
	}
	if j.StartedAt.IsZero() {
		return fmt.Errorf("%w: zero started_at", ErrRollbackJournalValidation)
	}

	seenPaths := make(map[string]struct{}, len(j.Items))
	for i, item := range j.Items {
		if !validSnapshotRelPath(item.Path) {
			return fmt.Errorf("%w: item [%d] has invalid path %q", ErrRollbackJournalValidation, i, item.Path)
		}
		if _, seen := seenPaths[item.Path]; seen {
			return fmt.Errorf("%w: duplicate item path %q", ErrRollbackJournalValidation, item.Path)
		}
		seenPaths[item.Path] = struct{}{}

		switch item.State {
		case ItemPending, ItemBackedUp, ItemStaged, ItemSkippedNoop, ItemApplied, ItemFailed:
		default:
			return fmt.Errorf("%w: item %q has unknown state %q", ErrRollbackJournalValidation, item.Path, item.State)
		}

		if item.PreRollbackSHA != "" && !isValidSHA256(item.PreRollbackSHA) {
			return fmt.Errorf("%w: invalid PreRollbackSHA for item %q", ErrRollbackJournalValidation, item.Path)
		}
		if item.TargetSnapshotSHA != "" && !isValidSHA256(item.TargetSnapshotSHA) {
			return fmt.Errorf("%w: invalid TargetSnapshotSHA for item %q", ErrRollbackJournalValidation, item.Path)
		}

		if item.QuarantineRelPath != "" {
			if item.Op != OpQuarantineFile {
				return fmt.Errorf("%w: item %q has quarantine path but op is %q", ErrRollbackJournalValidation, item.Path, item.Op)
			}
			if !isValidQuarantineRelPath(item.QuarantineRelPath, item.Path) {
				return fmt.Errorf("%w: item %q has invalid quarantine path %q", ErrRollbackJournalValidation, item.Path, item.QuarantineRelPath)
			}
		}

		if item.Op == OpQuarantineFile && (item.State == ItemStaged || item.State == ItemApplied) &&
			(j.State == JournalStateStaged || j.State == JournalStateApplyingWorkspace || j.State == JournalStateWorkspaceApplied || j.State == JournalStateRestoringIndex || j.State == JournalStateCompleted) {
			if item.QuarantineRelPath == "" {
				return fmt.Errorf("%w: quarantine item %q missing quarantine relative path", ErrRollbackJournalValidation, item.Path)
			}
		}
	}

	if j.PreRollbackIndexSHA != "" && !isValidSHA256(j.PreRollbackIndexSHA) {
		return fmt.Errorf("%w: invalid PreRollbackIndexSHA", ErrRollbackJournalValidation)
	}
	if j.TargetIndexSHA != "" && !isValidSHA256(j.TargetIndexSHA) {
		return fmt.Errorf("%w: invalid TargetIndexSHA", ErrRollbackJournalValidation)
	}

	return nil
}

// ItemReconcileClassification defines the classification of a journal item during recovery reconciliation.
type ItemReconcileClassification string

const (
	ItemClassificationProvenUnapplied ItemReconcileClassification = "proven_unapplied"
	ItemClassificationProvenApplied   ItemReconcileClassification = "proven_applied"
	ItemClassificationAmbiguous       ItemReconcileClassification = "ambiguous"
	ItemClassificationConflict        ItemReconcileClassification = "conflict"
	ItemClassificationInvalidJournal  ItemReconcileClassification = "invalid_journal"

	// Convenient aliases for ItemReconcileClassification constants.
	ItemReconcileProvenUnapplied = ItemClassificationProvenUnapplied
	ItemReconcileProvenApplied   = ItemClassificationProvenApplied
	ItemReconcileAmbiguous       = ItemClassificationAmbiguous
	ItemReconcileConflict        = ItemClassificationConflict
	ItemReconcileInvalidJournal  = ItemClassificationInvalidJournal
)

// ItemReconciliationResult captures the deterministic evaluation of a single journal item's state.
type ItemReconciliationResult struct {
	Classification ItemReconcileClassification `json:"classification"`
	Reason         string                      `json:"reason"`
	Path           string                      `json:"path"`
	Op             RollbackOp                  `json:"op"`

	// Physical observation details
	OriginalExists   bool        `json:"original_exists"`
	OriginalSHA      string      `json:"original_sha,omitempty"`
	OriginalMode     os.FileMode `json:"original_mode,omitempty"`
	QuarantineExists bool        `json:"quarantine_exists,omitempty"`
	QuarantineSHA    string      `json:"quarantine_sha,omitempty"`
	QuarantineMode   os.FileMode `json:"quarantine_mode,omitempty"`

	// Backing evidence integrity
	BackupValid  bool `json:"backup_valid"`
	StagingValid bool `json:"staging_valid"`
}

// String returns a human-readable representation of the reconciliation result.
func (r ItemReconciliationResult) String() string {
	return fmt.Sprintf("%s [%s]: %s (%s)", r.Path, r.Op, r.Classification, r.Reason)
}
