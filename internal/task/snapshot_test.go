package task_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"forcefield/internal/task"
)

func makeTestSnapshot(taskID, snapshotID string) *task.WorkspaceSnapshot {
	snap := task.NewSnapshot(taskID, snapshotID, task.ScopeFullWorkspace)
	snap.StepID = "step-01"
	snap.Status = task.SnapshotComplete
	snap.Scope = task.ScopeFullWorkspace
	snap.Consistency = task.ConsistencyDescriptorValidated
	snap.StartedAt = time.Date(2026, 11, 16, 10, 0, 0, 0, time.UTC)
	snap.CompletedAt = time.Date(2026, 11, 16, 10, 0, 1, 0, time.UTC)
	snap.DurationMs = 1000

	snap.Git = task.GitSnapshotMetadata{
		IsGitRepo:        true,
		HeadCommit:       "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		Branch:           "main",
		IsDirty:          false,
		IndexSHA256:      "a1b2c3d4e5f60123456789abcdef0123456789abcdef0123456789abcdef0123",
		IndexBackupRel:   "git_index_bak",
		HasConflicts:     false,
		HasSubmodules:    false,
		HasIntentToAdd:   false,
		IsLinkedWorktree: false,
		IsSplitIndex:     false,
	}

	snap.Manifest = task.SnapshotManifest{
		Version:            task.CurrentSnapshotSchemaVersion,
		TotalFiles:         2,
		TotalBytes:         1024,
		PreservedBlobBytes: 512,
		Truncated:          false,
		Exclusions: []task.SnapshotExclusion{
			{Path: "node_modules", Rule: "policy_build_tree", ContainsAgentTarget: false},
		},
		UnpreservedSensitive: []string{},
		ManifestSHA256:       "f4c8996fb92427ae41e4649b934ca495991b7852b855e3b0c44298fc1c149afb",
	}

	snap.Files["src/main.go"] = task.FileSnapshotRecord{
		RelPath: "src/main.go",
		State:   task.StatePreserved,
		Flags: task.ClassificationFlags{
			IsTracked:   true,
			IsIgnored:   false,
			IsSensitive: false,
			IsUntracked: false,
		},
		SHA256:         "1111111111111111111111111111111111111111111111111111111111111111",
		Size:           512,
		Mode:           0o644,
		ModTime:        time.Date(2026, 11, 16, 9, 30, 0, 0, time.UTC),
		BlobStorageRel: "blobs/1111111111111111111111111111111111111111111111111111111111111111",
	}

	snap.Files[".env"] = task.FileSnapshotRecord{
		RelPath: ".env",
		State:   task.StatePreserved,
		Flags: task.ClassificationFlags{
			IsTracked:   false,
			IsIgnored:   true,
			IsSensitive: true,
			IsUntracked: false,
		},
		SHA256:         "2222222222222222222222222222222222222222222222222222222222222222",
		Size:           512,
		Mode:           0o600,
		ModTime:        time.Date(2026, 11, 16, 9, 45, 0, 0, time.UTC),
		BlobStorageRel: "blobs/2222222222222222222222222222222222222222222222222222222222222222",
	}

	eligible, reason := snap.EvaluateRollbackEligibility()
	snap.RollbackEligible = eligible
	snap.IneligibleReason = reason

	return snap
}

func TestSnapshot_SerializationRoundTrip(t *testing.T) {
	snap := makeTestSnapshot("task-roundtrip", "snap-roundtrip-01")

	data, err := json.Marshal(snap)
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}

	var loaded task.WorkspaceSnapshot
	if err := json.Unmarshal(data, &loaded); err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}

	if loaded.ID != snap.ID {
		t.Errorf("ID mismatch: got %q, want %q", loaded.ID, snap.ID)
	}
	if loaded.TaskID != snap.TaskID {
		t.Errorf("TaskID mismatch: got %q, want %q", loaded.TaskID, snap.TaskID)
	}
	if loaded.Status != task.SnapshotComplete {
		t.Errorf("Status mismatch: got %s, want %s", loaded.Status, task.SnapshotComplete)
	}
	if loaded.Scope != task.ScopeFullWorkspace {
		t.Errorf("Scope mismatch: got %s, want %s", loaded.Scope, task.ScopeFullWorkspace)
	}
	if !loaded.RollbackEligible {
		t.Errorf("expected RollbackEligible true, got false (%s)", loaded.IneligibleReason)
	}
	if len(loaded.Files) != 2 {
		t.Fatalf("expected 2 files, got %d", len(loaded.Files))
	}
	if loaded.Files[".env"].Flags.IsSensitive != true {
		t.Errorf("expected .env IsSensitive true")
	}
	if loaded.Files[".env"].Flags.IsIgnored != true {
		t.Errorf("expected .env IsIgnored true")
	}
	if loaded.Manifest.ManifestSHA256 != snap.Manifest.ManifestSHA256 {
		t.Errorf("manifest hash mismatch")
	}

	if err := loaded.Validate(); err != nil {
		t.Errorf("loaded snapshot validation failed: %v", err)
	}
}

func TestSnapshot_DeepCloneIndependence(t *testing.T) {
	orig := makeTestSnapshot("task-clone", "snap-clone-01")
	clone := orig.Clone()

	if clone == nil {
		t.Fatal("clone is nil")
	}

	// Mutate original maps and slices
	orig.Manifest.Exclusions = append(orig.Manifest.Exclusions, task.SnapshotExclusion{
		Path: "dist",
		Rule: "test",
	})
	orig.Manifest.UnpreservedSensitive = append(orig.Manifest.UnpreservedSensitive, ".env.secret")
	orig.Files["new.go"] = task.FileSnapshotRecord{
		RelPath: "new.go",
		State:   task.StateClean,
	}

	// Assert clone was NOT modified
	if len(clone.Manifest.Exclusions) != 1 {
		t.Errorf("clone exclusions modified: got %d, want 1", len(clone.Manifest.Exclusions))
	}
	if len(clone.Manifest.UnpreservedSensitive) != 0 {
		t.Errorf("clone unpreserved sensitive modified: got %d, want 0", len(clone.Manifest.UnpreservedSensitive))
	}
	if len(clone.Files) != 2 {
		t.Errorf("clone files modified: got %d, want 2", len(clone.Files))
	}
}

func TestSnapshot_ValidAndInvalidSchemaVersions(t *testing.T) {
	snap := makeTestSnapshot("task-ver", "snap-ver-01")
	if err := snap.Validate(); err != nil {
		t.Fatalf("valid snapshot failed: %v", err)
	}

	// Invalid version 0
	snap.Version = 0
	if err := snap.Validate(); !errors.Is(err, task.ErrSnapshotValidation) {
		t.Errorf("expected ErrSnapshotValidation for version 0, got %v", err)
	}

	// Unsupported future version 2
	snap.Version = 2
	if err := snap.Validate(); !errors.Is(err, task.ErrUnsupportedSnapshotVersion) {
		t.Errorf("expected ErrUnsupportedSnapshotVersion for version 2, got %v", err)
	}
}

func TestSnapshot_InvalidIDsAndPathTraversal(t *testing.T) {
	invalidSnapIDs := []string{
		"",
		"../escape",
		"foo/bar",
		`foo\bar`,
		"snap:colon",
		".",
		"..",
		"bad\x00char",
	}

	for _, id := range invalidSnapIDs {
		t.Run("snap_id_"+id, func(t *testing.T) {
			snap := makeTestSnapshot("task-1", id)
			if err := snap.Validate(); !errors.Is(err, task.ErrInvalidSnapshotID) {
				t.Errorf("expected ErrInvalidSnapshotID for snapshot ID %q, got: %v", id, err)
			}
		})
	}

	invalidFilePaths := []string{
		"",
		".",
		"..",
		"../outside.txt",
		"/abs/path.go",
		`win\backslash.go`,
		"foo/../bar.go",
		"foo/..",
		"C:drive.go",
		"file.txt:stream",
	}

	for _, path := range invalidFilePaths {
		t.Run("file_path_"+path, func(t *testing.T) {
			snap := makeTestSnapshot("task-1", "snap-valid")
			snap.Files = map[string]task.FileSnapshotRecord{
				path: {
					RelPath: path,
					State:   task.StatePreserved,
				},
			}
			if err := snap.Validate(); !errors.Is(err, task.ErrSnapshotValidation) {
				t.Errorf("expected ErrSnapshotValidation for path %q, got: %v", path, err)
			}
		})
	}
}

func TestSnapshot_InvalidHashesAndEnumValues(t *testing.T) {
	t.Run("invalid_manifest_sha", func(t *testing.T) {
		snap := makeTestSnapshot("task-hash", "snap-hash")
		snap.Manifest.ManifestSHA256 = "not-a-valid-sha256"
		if err := snap.Validate(); !errors.Is(err, task.ErrSnapshotValidation) {
			t.Errorf("expected ErrSnapshotValidation for bad manifest hash, got: %v", err)
		}
	})

	t.Run("invalid_file_sha", func(t *testing.T) {
		snap := makeTestSnapshot("task-hash", "snap-hash")
		snap.Files["src/main.go"] = task.FileSnapshotRecord{
			RelPath: "src/main.go",
			State:   task.StatePreserved,
			SHA256:  "short-hash",
		}
		if err := snap.Validate(); !errors.Is(err, task.ErrSnapshotValidation) {
			t.Errorf("expected ErrSnapshotValidation for bad file hash, got: %v", err)
		}
	})

	t.Run("invalid_status", func(t *testing.T) {
		snap := makeTestSnapshot("task-enum", "snap-enum")
		snap.Status = task.SnapshotStatus("bogus")
		if err := snap.Validate(); !errors.Is(err, task.ErrSnapshotValidation) {
			t.Errorf("expected ErrSnapshotValidation for bad status, got: %v", err)
		}
	})

	t.Run("invalid_scope", func(t *testing.T) {
		snap := makeTestSnapshot("task-enum", "snap-enum")
		snap.Scope = task.ScopePolicy("bogus")
		if err := snap.Validate(); !errors.Is(err, task.ErrSnapshotValidation) {
			t.Errorf("expected ErrSnapshotValidation for bad scope, got: %v", err)
		}
	})

	t.Run("invalid_consistency", func(t *testing.T) {
		snap := makeTestSnapshot("task-enum", "snap-enum")
		snap.Consistency = task.ConsistencyLevel("bogus")
		if err := snap.Validate(); !errors.Is(err, task.ErrSnapshotValidation) {
			t.Errorf("expected ErrSnapshotValidation for bad consistency, got: %v", err)
		}
	})
}

func TestSnapshot_AtomicSaveAndLoad(t *testing.T) {
	tempDir := t.TempDir()
	store := task.NewStore(tempDir)
	taskID := "task-atomic"
	snapID := "snap-001"

	snap := makeTestSnapshot(taskID, snapID)

	// Save snapshot
	if err := store.SaveSnapshot(snap); err != nil {
		t.Fatalf("SaveSnapshot failed: %v", err)
	}

	snapPath, err := store.SnapshotPath(taskID, snapID)
	if err != nil {
		t.Fatalf("SnapshotPath failed: %v", err)
	}

	// Verify file exists on disk
	if _, err := os.Stat(snapPath); err != nil {
		t.Fatalf("stat saved snapshot failed: %v", err)
	}

	// Load snapshot
	loaded, err := store.LoadSnapshot(taskID, snapID)
	if err != nil {
		t.Fatalf("LoadSnapshot failed: %v", err)
	}

	if loaded.ID != snapID || loaded.TaskID != taskID {
		t.Fatalf("loaded ID mismatch: %s / %s", loaded.ID, loaded.TaskID)
	}
	if len(loaded.Files) != 2 {
		t.Fatalf("loaded files count mismatch: got %d, want 2", len(loaded.Files))
	}

	// Overwrite snapshot atomically with updated field
	loaded.Manifest.TotalBytes = 2048
	if err := store.SaveSnapshot(loaded); err != nil {
		t.Fatalf("SaveSnapshot overwrite failed: %v", err)
	}

	reloaded, err := store.LoadSnapshot(taskID, snapID)
	if err != nil {
		t.Fatalf("LoadSnapshot after overwrite failed: %v", err)
	}
	if reloaded.Manifest.TotalBytes != 2048 {
		t.Errorf("expected updated TotalBytes 2048, got %d", reloaded.Manifest.TotalBytes)
	}

	// List snapshots
	list, err := store.ListSnapshots(taskID)
	if err != nil {
		t.Fatalf("ListSnapshots failed: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("expected 1 snapshot in list, got %d", len(list))
	}

	// Delete snapshot
	if err := store.DeleteSnapshot(taskID, snapID); err != nil {
		t.Fatalf("DeleteSnapshot failed: %v", err)
	}

	_, err = store.LoadSnapshot(taskID, snapID)
	if !errors.Is(err, task.ErrSnapshotNotFound) {
		t.Fatalf("expected ErrSnapshotNotFound after delete, got %v", err)
	}
}

func TestSnapshot_CorruptMetadataHandling(t *testing.T) {
	tempDir := t.TempDir()
	store := task.NewStore(tempDir)
	taskID := "task-corrupt"
	snapID := "snap-bad"

	snapPath, err := store.SnapshotPath(taskID, snapID)
	if err != nil {
		t.Fatalf("SnapshotPath failed: %v", err)
	}

	// Ensure directory exists
	dir := filepath.Dir(snapPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir failed: %v", err)
	}

	// Write corrupted JSON directly
	corruptContent := []byte("{ this is invalid JSON !!!")
	if err := os.WriteFile(snapPath, corruptContent, 0o600); err != nil {
		t.Fatalf("write corrupt file failed: %v", err)
	}

	// Load must fail with ErrCorruptSnapshot
	_, err = store.LoadSnapshot(taskID, snapID)
	if !errors.Is(err, task.ErrCorruptSnapshot) {
		t.Fatalf("expected ErrCorruptSnapshot, got: %v", err)
	}

	// Verify file is left completely untouched on disk
	data, _ := os.ReadFile(snapPath)
	if string(data) != string(corruptContent) {
		t.Errorf("corrupt file was modified on load attempt")
	}

	// SaveSnapshot must refuse to overwrite the corrupt file
	snap := makeTestSnapshot(taskID, snapID)
	err = store.SaveSnapshot(snap)
	if !errors.Is(err, task.ErrCorruptSnapshot) {
		t.Fatalf("expected ErrCorruptSnapshot when saving over corrupt file, got: %v", err)
	}

	// File on disk must still retain the corrupt content
	dataAfter, _ := os.ReadFile(snapPath)
	if string(dataAfter) != string(corruptContent) {
		t.Errorf("corrupt file was overwritten by SaveSnapshot")
	}
}

func TestSnapshot_UnsupportedFutureVersion(t *testing.T) {
	tempDir := t.TempDir()
	store := task.NewStore(tempDir)
	taskID := "task-future"
	snapID := "snap-v99"

	snap := makeTestSnapshot(taskID, snapID)
	snap.Version = 99 // Future version

	data, err := json.Marshal(snap)
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}

	snapPath, err := store.SnapshotPath(taskID, snapID)
	if err != nil {
		t.Fatalf("SnapshotPath failed: %v", err)
	}
	_ = os.MkdirAll(filepath.Dir(snapPath), 0o700)
	if err := os.WriteFile(snapPath, data, 0o600); err != nil {
		t.Fatalf("write future file failed: %v", err)
	}

	// Load must fail closed
	_, err = store.LoadSnapshot(taskID, snapID)
	if !errors.Is(err, task.ErrUnsupportedSnapshotVersion) {
		t.Fatalf("expected ErrUnsupportedSnapshotVersion, got: %v", err)
	}

	// SaveSnapshot must refuse to overwrite future version
	validSnap := makeTestSnapshot(taskID, snapID)
	err = store.SaveSnapshot(validSnap)
	if !errors.Is(err, task.ErrUnsupportedSnapshotVersion) {
		t.Fatalf("expected ErrUnsupportedSnapshotVersion on save, got: %v", err)
	}
}

func TestSnapshot_ConcurrentAccessWithTaskLock(t *testing.T) {
	tempDir := t.TempDir()
	store := task.NewStore(tempDir)
	taskID := "task-lock-snap"
	snapID := "snap-locked"

	// 1. Process A acquires task lock
	lockA, err := store.TryAcquireLock(taskID)
	if err != nil {
		t.Fatalf("process A failed to acquire lock: %v", err)
	}
	defer lockA.Release()

	// 2. Process B attempts to acquire task lock on same task
	_, err = store.TryAcquireLock(taskID)
	if err == nil {
		t.Fatal("expected process B acquisition to fail, but succeeded")
	}
	if !errors.Is(err, task.ErrTaskLocked) {
		t.Fatalf("expected ErrTaskLocked, got: %v", err)
	}

	// 3. Process A saves snapshot under task lock
	snap := makeTestSnapshot(taskID, snapID)
	if err := store.SaveSnapshot(snap); err != nil {
		t.Fatalf("SaveSnapshot failed under lock: %v", err)
	}

	loaded, err := store.LoadSnapshot(taskID, snapID)
	if err != nil {
		t.Fatalf("LoadSnapshot failed under lock: %v", err)
	}
	if loaded.ID != snapID {
		t.Errorf("snapshot ID mismatch: %s", loaded.ID)
	}
}

func TestSnapshot_RollbackEligibilityEvaluation(t *testing.T) {
	cases := []struct {
		name      string
		mutate    func(s *task.WorkspaceSnapshot)
		wantElig  bool
		wantInSub string
	}{
		{
			name:     "valid_complete_full_workspace",
			mutate:   func(s *task.WorkspaceSnapshot) {},
			wantElig: true,
		},
		{
			name: "policy_filtered_scope",
			mutate: func(s *task.WorkspaceSnapshot) {
				s.Scope = task.ScopePolicyFiltered
			},
			wantElig:  false,
			wantInSub: "policy_filtered",
		},
		{
			name: "partial_status",
			mutate: func(s *task.WorkspaceSnapshot) {
				s.Status = task.SnapshotPartial
			},
			wantElig:  false,
			wantInSub: "partial",
		},
		{
			name: "truncated_manifest",
			mutate: func(s *task.WorkspaceSnapshot) {
				s.Manifest.Truncated = true
				s.Manifest.TruncatedReason = "max file count reached"
			},
			wantElig:  false,
			wantInSub: "truncated",
		},
		{
			name: "unpreserved_sensitive_files",
			mutate: func(s *task.WorkspaceSnapshot) {
				s.Manifest.UnpreservedSensitive = []string{".env"}
			},
			wantElig:  false,
			wantInSub: "unpreserved sensitive",
		},
		{
			name: "git_conflicts",
			mutate: func(s *task.WorkspaceSnapshot) {
				s.Git.HasConflicts = true
			},
			wantElig:  false,
			wantInSub: "conflicts",
		},
		{
			name: "git_submodules",
			mutate: func(s *task.WorkspaceSnapshot) {
				s.Git.HasSubmodules = true
			},
			wantElig:  false,
			wantInSub: "submodule",
		},
		{
			name: "git_intent_to_add",
			mutate: func(s *task.WorkspaceSnapshot) {
				s.Git.HasIntentToAdd = true
			},
			wantElig:  false,
			wantInSub: "intent-to-add",
		},
		{
			name: "linked_worktree",
			mutate: func(s *task.WorkspaceSnapshot) {
				s.Git.IsLinkedWorktree = true
			},
			wantElig:  false,
			wantInSub: "linked worktree",
		},
		{
			name: "split_index",
			mutate: func(s *task.WorkspaceSnapshot) {
				s.Git.IsSplitIndex = true
			},
			wantElig:  false,
			wantInSub: "split index",
		},
		{
			name: "sparse_checkout",
			mutate: func(s *task.WorkspaceSnapshot) {
				s.Git.HasSparseCheckout = true
			},
			wantElig:  false,
			wantInSub: "sparse checkout",
		},
		{
			name: "missing_git_index_backup",
			mutate: func(s *task.WorkspaceSnapshot) {
				s.Git.IndexSHA256 = ""
			},
			wantElig:  false,
			wantInSub: "missing or incomplete",
		},
		{
			name: "unsupported_layout",
			mutate: func(s *task.WorkspaceSnapshot) {
				s.Git.UnsupportedReason = "external commondir"
			},
			wantElig:  false,
			wantInSub: "unsupported git repository layout",
		},
		{
			name: "unstable_consistency",
			mutate: func(s *task.WorkspaceSnapshot) {
				s.Consistency = task.ConsistencyUnstable
			},
			wantElig:  false,
			wantInSub: "unstable",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			snap := makeTestSnapshot("task-elig", "snap-elig")
			tc.mutate(snap)
			elig, reason := snap.EvaluateRollbackEligibility()
			if elig != tc.wantElig {
				t.Errorf("eligibility mismatch: got %v, want %v (reason: %s)", elig, tc.wantElig, reason)
			}
			if !tc.wantElig && !strings.Contains(strings.ToLower(reason), strings.ToLower(tc.wantInSub)) {
				t.Errorf("expected reason to contain %q, got: %q", tc.wantInSub, reason)
			}
		})
	}
}
