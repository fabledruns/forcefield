package task

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

// CurrentSnapshotSchemaVersion defines the active schema version for WorkspaceSnapshot records.
const CurrentSnapshotSchemaVersion = 1

var (
	// ErrInvalidSnapshotID indicates that a snapshot ID failed format or boundary validation.
	ErrInvalidSnapshotID = errors.New("invalid snapshot id")
	// ErrSnapshotNotFound indicates that the requested snapshot does not exist in the store.
	ErrSnapshotNotFound = errors.New("snapshot not found")
	// ErrCorruptSnapshot indicates that a snapshot record is unparseable or corrupted.
	ErrCorruptSnapshot = errors.New("corrupt snapshot file")
	// ErrUnsupportedSnapshotVersion indicates that a snapshot record uses a schema version newer than supported.
	ErrUnsupportedSnapshotVersion = errors.New("unsupported snapshot schema version")
	// ErrSnapshotValidation indicates that a snapshot failed invariant validation.
	ErrSnapshotValidation = errors.New("snapshot validation failed")
)

// SnapshotStatus classifies the completion and integrity status of a snapshot.
type SnapshotStatus string

const (
	// SnapshotComplete indicates the snapshot captured all files in scope successfully without omission.
	SnapshotComplete SnapshotStatus = "complete"
	// SnapshotPartial indicates the snapshot stopped early due to quotas or skipped unpreserved sensitive files.
	SnapshotPartial SnapshotStatus = "partial"
	// SnapshotFailed indicates snapshot creation failed or was aborted due to fatal errors.
	SnapshotFailed SnapshotStatus = "failed"
)

// ScopePolicy defines the directory traversal policy.
type ScopePolicy string

const (
	// ScopeFullWorkspace traverses all files and directories in the workspace (excluding .git and .forcefield).
	ScopeFullWorkspace ScopePolicy = "full_workspace"
	// ScopePolicyFiltered skips build and vendor trees (node_modules, target, dist, etc.) for fast routine turns.
	ScopePolicyFiltered ScopePolicy = "policy_filtered"
)

// ConsistencyLevel documents the concurrency guarantee achieved during the snapshot stream.
type ConsistencyLevel string

const (
	// ConsistencyDescriptorValidated indicates open-descriptor Fstat verification and nanosecond timestamp checks.
	ConsistencyDescriptorValidated ConsistencyLevel = "descriptor_validated"
	// ConsistencyExclusiveLocked indicates kernel-enforced mandatory or shared byte-range lock protection.
	ConsistencyExclusiveLocked ConsistencyLevel = "exclusive_locked"
	// ConsistencyUnstable indicates concurrent modifications occurred during reading.
	ConsistencyUnstable ConsistencyLevel = "unstable"
)

// FileState classifies the preservation state of an enumerated file.
type FileState string

const (
	// StatePreserved indicates working-tree bytes are preserved in .forcefield/tasks/<id>/blobs/<sha256>.
	StatePreserved FileState = "preserved"
	// StateClean indicates the file is clean and identical to Git HEAD and index (no blob stored).
	StateClean FileState = "clean"
	// StateExcluded indicates the file is located within a pruned directory (e.g. node_modules, dist).
	StateExcluded FileState = "excluded"
	// StateSpecial indicates the file is non-regular (FIFO, socket, device node) and was not opened.
	StateSpecial FileState = "special"
	// StateUnreadable indicates the file could not be opened due to permission or I/O failure.
	StateUnreadable FileState = "unreadable"
	// StateDisappeared indicates the file was enumerated in directory read but deleted before open.
	StateDisappeared FileState = "disappeared"
	// StateUnstable indicates concurrent modification was detected during stream reading.
	StateUnstable FileState = "unstable"
)

// ClassificationFlags captures orthogonal metadata without loss of information.
type ClassificationFlags struct {
	IsTracked   bool `json:"is_tracked"`
	IsIgnored   bool `json:"is_ignored"`
	IsSensitive bool `json:"is_sensitive"`
	IsUntracked bool `json:"is_untracked"`
}

// FileSnapshotRecord holds the metadata and storage reference for one captured workspace entry.
type FileSnapshotRecord struct {
	RelPath        string              `json:"rel_path"`
	State          FileState           `json:"state"`
	Flags          ClassificationFlags `json:"flags"`
	SHA256         string              `json:"sha256,omitempty"`
	Size           int64               `json:"size"`
	Mode           os.FileMode         `json:"mode"`
	ModTime        time.Time           `json:"mod_time"`
	IsSymlink      bool                `json:"is_symlink,omitempty"`
	SymlinkTarget  string              `json:"symlink_target,omitempty"`
	BlobStorageRel string              `json:"blob_storage_rel,omitempty"`
	IndexSHA256    string              `json:"index_sha256,omitempty"`
	IndexBlobRel   string              `json:"index_blob_rel,omitempty"`
	Error          string              `json:"error,omitempty"`
}

// SnapshotExclusion records an excluded directory subtree.
type SnapshotExclusion struct {
	Path                string `json:"path"`
	Rule                string `json:"rule"`
	ContainsAgentTarget bool   `json:"contains_agent_target"`
}

// GitSnapshotMetadata records the Git baseline at the time of the snapshot without mutating Git state.
type GitSnapshotMetadata struct {
	IsGitRepo         bool   `json:"is_git_repo"`
	HeadCommit        string `json:"head_commit,omitempty"`
	Branch            string `json:"branch,omitempty"`
	IsDirty           bool   `json:"is_dirty"`
	IndexSHA256       string `json:"index_sha256,omitempty"`
	IndexBackupRel    string `json:"index_backup_rel,omitempty"`
	HasConflicts      bool   `json:"has_conflicts,omitempty"`
	HasSubmodules     bool   `json:"has_submodules,omitempty"`
	HasIntentToAdd    bool   `json:"has_intent_to_add,omitempty"`
	IsLinkedWorktree  bool   `json:"is_linked_worktree,omitempty"`
	IsSplitIndex      bool   `json:"is_split_index,omitempty"`
	HasSparseCheckout bool   `json:"has_sparse_checkout,omitempty"`
	UnsupportedReason string `json:"unsupported_reason,omitempty"`
}

// SnapshotManifest contains roll-up metrics and integrity information.
type SnapshotManifest struct {
	Version              int                 `json:"version"`
	TotalFiles           int                 `json:"total_files"`
	TotalBytes           int64               `json:"total_bytes"`
	PreservedBlobBytes   int64               `json:"preserved_blob_bytes"`
	Truncated            bool                `json:"truncated"`
	TruncatedReason      string              `json:"truncated_reason,omitempty"`
	Exclusions           []SnapshotExclusion `json:"exclusions,omitempty"`
	UnpreservedSensitive []string            `json:"unpreserved_sensitive,omitempty"`
	ManifestSHA256       string              `json:"manifest_sha256,omitempty"`
}

// WorkspaceSnapshot represents a point-in-time capture of the working tree.
type WorkspaceSnapshot struct {
	Version          int                           `json:"version"`
	ID               string                        `json:"id"`
	TaskID           string                        `json:"task_id"`
	StepID           string                        `json:"step_id,omitempty"`
	Status           SnapshotStatus                `json:"status"`
	Scope            ScopePolicy                   `json:"scope"`
	Consistency      ConsistencyLevel              `json:"consistency"`
	RollbackEligible bool                          `json:"rollback_eligible"`
	IneligibleReason string                        `json:"ineligible_reason,omitempty"`
	StartedAt        time.Time                     `json:"started_at"`
	CompletedAt      time.Time                     `json:"completed_at"`
	DurationMs       int64                         `json:"duration_ms"`
	Git              GitSnapshotMetadata           `json:"git"`
	Manifest         SnapshotManifest              `json:"manifest"`
	Files            map[string]FileSnapshotRecord `json:"files"`
}

// NewSnapshot constructs a baseline WorkspaceSnapshot with current schema defaults.
func NewSnapshot(taskID, snapshotID string, scope ScopePolicy) *WorkspaceSnapshot {
	now := time.Now()
	return &WorkspaceSnapshot{
		Version:          CurrentSnapshotSchemaVersion,
		ID:               snapshotID,
		TaskID:           taskID,
		Status:           SnapshotComplete,
		Scope:            scope,
		Consistency:      ConsistencyDescriptorValidated,
		RollbackEligible: false,
		StartedAt:        now,
		CompletedAt:      now,
		Git:              GitSnapshotMetadata{},
		Manifest: SnapshotManifest{
			Version:              CurrentSnapshotSchemaVersion,
			Exclusions:           []SnapshotExclusion{},
			UnpreservedSensitive: []string{},
		},
		Files: make(map[string]FileSnapshotRecord),
	}
}

func isValidSHA256(h string) bool {
	if len(h) != 64 {
		return false
	}
	for i := 0; i < len(h); i++ {
		c := h[i]
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F') {
			continue
		}
		return false
	}
	return true
}

func validSnapshotID(id string) bool {
	if len(id) == 0 || len(id) > 128 {
		return false
	}
	if id == "." || id == ".." {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			continue
		}
		return false
	}
	return true
}

func validSnapshotRelPath(p string) bool {
	if p == "" || p == "." || p == ".." {
		return false
	}
	if strings.Contains(p, "\\") {
		return false
	}
	if strings.HasPrefix(p, "/") || strings.HasPrefix(p, "../") || strings.Contains(p, "/../") || strings.HasSuffix(p, "/..") {
		return false
	}
	if strings.Contains(p, ":") {
		return false
	}
	return true
}

// EvaluateRollbackEligibility verifies whether the snapshot qualifies as a safe recovery baseline.
func (s *WorkspaceSnapshot) EvaluateRollbackEligibility() (bool, string) {
	if s.Status != SnapshotComplete {
		return false, fmt.Sprintf("status is %s, required %s", s.Status, SnapshotComplete)
	}
	if s.Scope != ScopeFullWorkspace {
		return false, fmt.Sprintf("scope is %s; automated rollback requires %s", s.Scope, ScopeFullWorkspace)
	}
	if s.Manifest.Truncated {
		return false, fmt.Sprintf("snapshot is truncated: %s", s.Manifest.TruncatedReason)
	}
	if len(s.Manifest.UnpreservedSensitive) > 0 {
		return false, fmt.Sprintf("snapshot contains %d unpreserved sensitive files", len(s.Manifest.UnpreservedSensitive))
	}
	if s.Git.IsGitRepo {
		if s.Git.IndexSHA256 == "" || s.Git.IndexBackupRel == "" {
			return false, "Git repository index backup is missing or incomplete"
		}
		if s.Git.HasSparseCheckout {
			return false, "Git repository uses unsupported sparse checkout"
		}
		if s.Git.HasConflicts {
			return false, "Git index contains unmerged merge conflicts"
		}
		if s.Git.HasSubmodules {
			return false, "Git index contains submodule gitlinks"
		}
		if s.Git.HasIntentToAdd {
			return false, "Git index contains intent-to-add entries"
		}
		if s.Git.IsLinkedWorktree {
			return false, "repository is a linked worktree with external gitdir"
		}
		if s.Git.IsSplitIndex {
			return false, "Git repository uses split index"
		}
		if s.Git.UnsupportedReason != "" {
			return false, fmt.Sprintf("unsupported Git repository layout: %s", s.Git.UnsupportedReason)
		}
	}
	if s.Consistency == ConsistencyUnstable {
		return false, "snapshot consistency is unstable"
	}
	return true, ""
}

// Validate checks internal invariant consistency for the snapshot.
func (s *WorkspaceSnapshot) Validate() error {
	if s == nil {
		return fmt.Errorf("%w: nil snapshot", ErrSnapshotValidation)
	}
	if s.Version <= 0 {
		return fmt.Errorf("%w: invalid schema version %d", ErrSnapshotValidation, s.Version)
	}
	if s.Version > CurrentSnapshotSchemaVersion {
		return fmt.Errorf("%w: schema version %d (supported up to %d)",
			ErrUnsupportedSnapshotVersion, s.Version, CurrentSnapshotSchemaVersion)
	}
	if !validSnapshotID(s.ID) {
		return fmt.Errorf("%w: invalid snapshot ID %q", ErrInvalidSnapshotID, s.ID)
	}
	if !validID(s.TaskID) {
		return fmt.Errorf("%w: invalid task ID %q", ErrInvalidTaskID, s.TaskID)
	}
	switch s.Status {
	case SnapshotComplete, SnapshotPartial, SnapshotFailed:
	default:
		return fmt.Errorf("%w: unknown status %q", ErrSnapshotValidation, s.Status)
	}
	switch s.Scope {
	case ScopeFullWorkspace, ScopePolicyFiltered:
	default:
		return fmt.Errorf("%w: unknown scope %q", ErrSnapshotValidation, s.Scope)
	}
	switch s.Consistency {
	case ConsistencyDescriptorValidated, ConsistencyExclusiveLocked, ConsistencyUnstable:
	default:
		return fmt.Errorf("%w: unknown consistency level %q", ErrSnapshotValidation, s.Consistency)
	}
	if s.StartedAt.IsZero() {
		return fmt.Errorf("%w: started_at cannot be zero", ErrSnapshotValidation)
	}
	if s.CompletedAt.IsZero() && s.Status == SnapshotComplete {
		return fmt.Errorf("%w: completed_at cannot be zero for complete snapshot", ErrSnapshotValidation)
	}
	if s.Manifest.ManifestSHA256 != "" && !isValidSHA256(s.Manifest.ManifestSHA256) {
		return fmt.Errorf("%w: invalid manifest SHA256 %q", ErrSnapshotValidation, s.Manifest.ManifestSHA256)
	}
	if s.Git.IndexSHA256 != "" && !isValidSHA256(s.Git.IndexSHA256) {
		return fmt.Errorf("%w: invalid git index SHA256 %q", ErrSnapshotValidation, s.Git.IndexSHA256)
	}
	for path, record := range s.Files {
		if !validSnapshotRelPath(path) {
			return fmt.Errorf("%w: invalid file relative path %q", ErrSnapshotValidation, path)
		}
		if record.RelPath != path {
			return fmt.Errorf("%w: record RelPath %q does not match key %q", ErrSnapshotValidation, record.RelPath, path)
		}
		switch record.State {
		case StatePreserved, StateClean, StateExcluded, StateSpecial, StateUnreadable, StateDisappeared, StateUnstable:
		default:
			return fmt.Errorf("%w: unknown file state %q for path %q", ErrSnapshotValidation, record.State, path)
		}
		if record.SHA256 != "" && !isValidSHA256(record.SHA256) {
			return fmt.Errorf("%w: invalid SHA256 %q for path %q", ErrSnapshotValidation, record.SHA256, path)
		}
		if record.IndexSHA256 != "" && !isValidSHA256(record.IndexSHA256) {
			return fmt.Errorf("%w: invalid IndexSHA256 %q for path %q", ErrSnapshotValidation, record.IndexSHA256, path)
		}
	}
	return nil
}

// Clone returns an independent, deep copy of the WorkspaceSnapshot.
func (s *WorkspaceSnapshot) Clone() *WorkspaceSnapshot {
	if s == nil {
		return nil
	}
	clone := *s

	if s.Manifest.Exclusions != nil {
		clone.Manifest.Exclusions = make([]SnapshotExclusion, len(s.Manifest.Exclusions))
		copy(clone.Manifest.Exclusions, s.Manifest.Exclusions)
	}
	if s.Manifest.UnpreservedSensitive != nil {
		clone.Manifest.UnpreservedSensitive = make([]string, len(s.Manifest.UnpreservedSensitive))
		copy(clone.Manifest.UnpreservedSensitive, s.Manifest.UnpreservedSensitive)
	}
	if s.Files != nil {
		clone.Files = make(map[string]FileSnapshotRecord, len(s.Files))
		for k, v := range s.Files {
			clone.Files[k] = v
		}
	}
	return &clone
}
