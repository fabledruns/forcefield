package task_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"forcefield/internal/task"
)

func createTestBlob(t *testing.T, store *task.Store, taskID string, content []byte) string {
	t.Helper()
	blobsDir, err := store.BlobsDir(taskID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(blobsDir, 0700); err != nil {
		t.Fatal(err)
	}
	h := sha256String(string(content))
	blobPath := filepath.Join(blobsDir, h)
	if err := os.WriteFile(blobPath, content, 0600); err != nil {
		t.Fatal(err)
	}
	return h
}

// 1. OpRestoreFile: requires both live backup and snapshot target payload.
func TestStaging_OpRestoreFile_DualStaging(t *testing.T) {
	taskID := "task-stage-restore-01"
	snapID := "snap-restore-01"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	// Live file currently in workspace
	liveContent := "current modified live content"
	liveSHA := sha256String(liveContent)
	if err := os.WriteFile(filepath.Join(wsDir, "src", "app.go"), []byte(liveContent), 0600); err != nil {
		if err := os.MkdirAll(filepath.Join(wsDir, "src"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wsDir, "src", "app.go"), []byte(liveContent), 0600); err != nil {
			t.Fatal(err)
		}
	}

	// Target snapshot blob
	targetContent := "original baseline content"
	targetSHA := createTestBlob(t, store, taskID, []byte(targetContent))

	snap.Files["src/app.go"] = task.FileSnapshotRecord{
		RelPath: "src/app.go",
		State:   task.StatePreserved,
		SHA256:  targetSHA,
		Size:    int64(len(targetContent)),
		Mode:    0600,
	}

	plan := &task.RollbackPlan{
		TaskID:        taskID,
		SnapshotID:    snapID,
		CreatedAt:     time.Now(),
		WorkspaceRoot: wsDir,
		IsEligible:    true,
		TotalActions:  1,
		SafeCount:     1,
		Actions: []task.RollbackAction{
			{
				Path:           "src/app.go",
				Op:             task.OpRestoreFile,
				Classification: task.ActionClassificationSafe,
				CurrentSHA256:  liveSHA,
				TargetSHA256:   targetSHA,
				SnapshotSHA256: targetSHA,
				CurrentSize:    int64(len(liveContent)),
				CurrentMode:    0600,
			},
		},
	}

	journal, err := task.StageRollback(context.Background(), plan, snap, wsDir, store, task.StagingOptions{
		TaskLock: lock,
		Limits:   task.DefaultStagingLimits(),
	})
	if err != nil {
		t.Fatalf("StageRollback failed: %v", err)
	}

	if journal.State != task.JournalStateStaged {
		t.Fatalf("expected journal state %s, got %s", task.JournalStateStaged, journal.State)
	}
	if len(journal.Items) != 1 {
		t.Fatalf("expected 1 journal item, got %d", len(journal.Items))
	}

	item := journal.Items[0]
	if item.State != task.ItemStaged {
		t.Errorf("expected item state %s, got %s", task.ItemStaged, item.State)
	}
	if item.BackupRelPath != "backup/src/app.go" {
		t.Errorf("expected backup rel path backup/src/app.go, got %s", item.BackupRelPath)
	}
	if item.StagingRelPath != "staging/src/app.go" {
		t.Errorf("expected staging rel path staging/src/app.go, got %s", item.StagingRelPath)
	}

	// Verify backup file content on disk
	rbDir, _ := store.RollbackDir(taskID)
	backupData, err := os.ReadFile(filepath.Join(rbDir, "backup", "src", "app.go"))
	if err != nil {
		t.Fatalf("read backup file: %v", err)
	}
	if string(backupData) != liveContent {
		t.Errorf("backup content mismatch: got %q, expected %q", string(backupData), liveContent)
	}

	// Verify staged file content on disk
	stagedData, err := os.ReadFile(filepath.Join(rbDir, "staging", "src", "app.go"))
	if err != nil {
		t.Fatalf("read staged file: %v", err)
	}
	if string(stagedData) != targetContent {
		t.Errorf("staged content mismatch: got %q, expected %q", string(stagedData), targetContent)
	}
}

// 2. OpRecreateFile: creates snapshot payload, but live backup is FORBIDDEN.
func TestStaging_OpRecreateFile_NoBackupCreated(t *testing.T) {
	taskID := "task-stage-recreate-01"
	snapID := "snap-recreate-01"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	targetContent := "missing file to recreate"
	targetSHA := createTestBlob(t, store, taskID, []byte(targetContent))

	snap.Files["missing.txt"] = task.FileSnapshotRecord{
		RelPath: "missing.txt",
		State:   task.StatePreserved,
		SHA256:  targetSHA,
		Size:    int64(len(targetContent)),
		Mode:    0600,
	}

	plan := &task.RollbackPlan{
		TaskID:        taskID,
		SnapshotID:    snapID,
		CreatedAt:     time.Now(),
		WorkspaceRoot: wsDir,
		IsEligible:    true,
		TotalActions:  1,
		SafeCount:     1,
		Actions: []task.RollbackAction{
			{
				Path:           "missing.txt",
				Op:             task.OpRecreateFile,
				Classification: task.ActionClassificationSafe,
				TargetSHA256:   targetSHA,
				SnapshotSHA256: targetSHA,
			},
		},
	}

	journal, err := task.StageRollback(context.Background(), plan, snap, wsDir, store, task.StagingOptions{
		TaskLock: lock,
		Limits:   task.DefaultStagingLimits(),
	})
	if err != nil {
		t.Fatalf("StageRollback failed: %v", err)
	}

	if journal.State != task.JournalStateStaged {
		t.Fatalf("expected journal state %s, got %s", task.JournalStateStaged, journal.State)
	}
	item := journal.Items[0]
	if item.State != task.ItemStaged {
		t.Errorf("expected item state %s, got %s", task.ItemStaged, item.State)
	}
	if item.BackupRelPath != "" {
		t.Errorf("expected empty BackupRelPath for OpRecreateFile, got %q", item.BackupRelPath)
	}
	if item.StagingRelPath != "staging/missing.txt" {
		t.Errorf("expected StagingRelPath staging/missing.txt, got %s", item.StagingRelPath)
	}

	// Invariant: Verify NO backup file exists on disk
	rbDir, _ := store.RollbackDir(taskID)
	backupPath := filepath.Join(rbDir, "backup", "missing.txt")
	if _, err := os.Stat(backupPath); err == nil {
		t.Fatalf("backup file %s was created for OpRecreateFile, but is strictly FORBIDDEN", backupPath)
	}
}

// 3. OpQuarantineFile: requires live backup, snapshot payload is FORBIDDEN.
func TestStaging_OpQuarantineFile_NoForwardBlobRequired(t *testing.T) {
	taskID := "task-stage-quarantine-01"
	snapID := "snap-quarantine-01"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	// Live file created by agent
	agentContent := "agent generated scratch file"
	agentSHA := sha256String(agentContent)
	if err := os.WriteFile(filepath.Join(wsDir, "agent_out.log"), []byte(agentContent), 0600); err != nil {
		t.Fatal(err)
	}

	// No blob in store for agent_out.log! Snapshot does not have it.
	plan := &task.RollbackPlan{
		TaskID:        taskID,
		SnapshotID:    snapID,
		CreatedAt:     time.Now(),
		WorkspaceRoot: wsDir,
		IsEligible:    true,
		TotalActions:  1,
		SafeCount:     1,
		Actions: []task.RollbackAction{
			{
				Path:           "agent_out.log",
				Op:             task.OpQuarantineFile,
				Classification: task.ActionClassificationSafe,
				CurrentSHA256:  agentSHA,
				TargetSHA256:   agentSHA,
				CurrentSize:    int64(len(agentContent)),
				CurrentMode:    0600,
			},
		},
	}

	journal, err := task.StageRollback(context.Background(), plan, snap, wsDir, store, task.StagingOptions{
		TaskLock: lock,
		Limits:   task.DefaultStagingLimits(),
	})
	if err != nil {
		t.Fatalf("StageRollback failed: %v", err)
	}

	if journal.State != task.JournalStateStaged {
		t.Fatalf("expected journal state %s, got %s", task.JournalStateStaged, journal.State)
	}
	item := journal.Items[0]
	if item.State != task.ItemStaged {
		t.Errorf("expected item state %s, got %s", task.ItemStaged, item.State)
	}
	if item.BackupRelPath != "backup/agent_out.log" {
		t.Errorf("expected BackupRelPath backup/agent_out.log, got %s", item.BackupRelPath)
	}
	if item.StagingRelPath != "" {
		t.Errorf("expected empty StagingRelPath for OpQuarantineFile, got %q", item.StagingRelPath)
	}

	// Invariant: Verify NO forward staging file exists on disk
	rbDir, _ := store.RollbackDir(taskID)
	stagingPath := filepath.Join(rbDir, "staging", "agent_out.log")
	if _, err := os.Stat(stagingPath); err == nil {
		t.Fatalf("staging file %s was created for OpQuarantineFile, but is strictly FORBIDDEN", stagingPath)
	}
}

// 4. OpNoop: performs zero staging disk I/O.
func TestStaging_OpNoop_ZeroDiskIO(t *testing.T) {
	taskID := "task-stage-noop-01"
	snapID := "snap-noop-01"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	content := "clean file"
	cSHA := sha256String(content)
	if err := os.WriteFile(filepath.Join(wsDir, "clean.txt"), []byte(content), 0600); err != nil {
		t.Fatal(err)
	}

	snap.Files["clean.txt"] = task.FileSnapshotRecord{
		RelPath: "clean.txt",
		State:   task.StatePreserved,
		SHA256:  cSHA,
		Size:    int64(len(content)),
		Mode:    0600,
	}

	plan := &task.RollbackPlan{
		TaskID:        taskID,
		SnapshotID:    snapID,
		CreatedAt:     time.Now(),
		WorkspaceRoot: wsDir,
		IsEligible:    true,
		TotalActions:  1,
		SafeCount:     1,
		Actions: []task.RollbackAction{
			{
				Path:           "clean.txt",
				Op:             task.OpNoop,
				Classification: task.ActionClassificationSafe,
				CurrentSHA256:  cSHA,
				TargetSHA256:   cSHA,
				SnapshotSHA256: cSHA,
			},
		},
	}

	var writeHooksCalled int
	hooks := task.StagingHooks{
		BeforeBackupWrite: func(relPath, srcPath, dstPath string) { writeHooksCalled++ },
		BeforeStageTarget: func(relPath string) { writeHooksCalled++ },
	}

	journal, err := task.StageRollback(context.Background(), plan, snap, wsDir, store, task.StagingOptions{
		TaskLock: lock,
		Limits:   task.DefaultStagingLimits(),
		Hooks:    hooks,
	})
	if err != nil {
		t.Fatalf("StageRollback failed: %v", err)
	}

	if writeHooksCalled > 0 {
		t.Fatalf("write hooks called %d times for OpNoop, expected 0", writeHooksCalled)
	}
	if journal.Items[0].State != task.ItemSkippedNoop {
		t.Errorf("expected ItemSkippedNoop, got %s", journal.Items[0].State)
	}
}

// 5. Valid existing payload reuse: verified hash avoids re-writing.
func TestStaging_ValidExistingPayloadReuse(t *testing.T) {
	taskID := "task-stage-reuse-01"
	snapID := "snap-reuse-01"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	liveContent := "live content"
	liveSHA := sha256String(liveContent)
	if err := os.WriteFile(filepath.Join(wsDir, "reuse.txt"), []byte(liveContent), 0600); err != nil {
		t.Fatal(err)
	}

	targetContent := "target content"
	targetSHA := createTestBlob(t, store, taskID, []byte(targetContent))

	snap.Files["reuse.txt"] = task.FileSnapshotRecord{
		RelPath: "reuse.txt",
		State:   task.StatePreserved,
		SHA256:  targetSHA,
		Size:    int64(len(targetContent)),
		Mode:    0600,
	}

	// Pre-create verified backup and staging files on disk
	rbDir, _ := store.RollbackDir(taskID)
	backupPath := filepath.Join(rbDir, "backup", "reuse.txt")
	stagingPath := filepath.Join(rbDir, "staging", "reuse.txt")
	_ = os.MkdirAll(filepath.Dir(backupPath), 0700)
	_ = os.MkdirAll(filepath.Dir(stagingPath), 0700)
	_ = os.WriteFile(backupPath, []byte(liveContent), 0600)
	_ = os.WriteFile(stagingPath, []byte(targetContent), 0600)

	plan := &task.RollbackPlan{
		TaskID:        taskID,
		SnapshotID:    snapID,
		CreatedAt:     time.Now(),
		WorkspaceRoot: wsDir,
		IsEligible:    true,
		TotalActions:  1,
		SafeCount:     1,
		Actions: []task.RollbackAction{
			{
				Path:           "reuse.txt",
				Op:             task.OpRestoreFile,
				Classification: task.ActionClassificationSafe,
				CurrentSHA256:  liveSHA,
				TargetSHA256:   targetSHA,
				SnapshotSHA256: targetSHA,
			},
		},
	}

	var writeCount int
	hooks := task.StagingHooks{
		BeforeBackupWrite: func(relPath, srcPath, dstPath string) { writeCount++ },
		BeforeStageTarget: func(relPath string) { writeCount++ },
	}

	journal, err := task.StageRollback(context.Background(), plan, snap, wsDir, store, task.StagingOptions{
		TaskLock: lock,
		Limits:   task.DefaultStagingLimits(),
		Hooks:    hooks,
	})
	if err != nil {
		t.Fatalf("StageRollback failed: %v", err)
	}

	if writeCount != 0 {
		t.Fatalf("expected 0 writes due to verified payload reuse, got %d", writeCount)
	}
	if journal.Items[0].State != task.ItemStaged {
		t.Errorf("expected ItemStaged, got %s", journal.Items[0].State)
	}
}

// 6. Corrupt existing payload handling: detects mismatch and safely regenerates.
func TestStaging_CorruptExistingPayloadHandling(t *testing.T) {
	taskID := "task-stage-corrupt-01"
	snapID := "snap-corrupt-01"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	liveContent := "live content"
	liveSHA := sha256String(liveContent)
	if err := os.WriteFile(filepath.Join(wsDir, "regen.txt"), []byte(liveContent), 0600); err != nil {
		t.Fatal(err)
	}

	targetContent := "target content"
	targetSHA := createTestBlob(t, store, taskID, []byte(targetContent))

	snap.Files["regen.txt"] = task.FileSnapshotRecord{
		RelPath: "regen.txt",
		State:   task.StatePreserved,
		SHA256:  targetSHA,
		Size:    int64(len(targetContent)),
		Mode:    0600,
	}

	// Pre-create corrupted backup file on disk
	rbDir, _ := store.RollbackDir(taskID)
	backupPath := filepath.Join(rbDir, "backup", "regen.txt")
	_ = os.MkdirAll(filepath.Dir(backupPath), 0700)
	_ = os.WriteFile(backupPath, []byte("corrupted invalid bytes"), 0600)

	plan := &task.RollbackPlan{
		TaskID:        taskID,
		SnapshotID:    snapID,
		CreatedAt:     time.Now(),
		WorkspaceRoot: wsDir,
		IsEligible:    true,
		TotalActions:  1,
		SafeCount:     1,
		Actions: []task.RollbackAction{
			{
				Path:           "regen.txt",
				Op:             task.OpRestoreFile,
				Classification: task.ActionClassificationSafe,
				CurrentSHA256:  liveSHA,
				TargetSHA256:   targetSHA,
				SnapshotSHA256: targetSHA,
			},
		},
	}

	journal, err := task.StageRollback(context.Background(), plan, snap, wsDir, store, task.StagingOptions{
		TaskLock: lock,
		Limits:   task.DefaultStagingLimits(),
	})
	if err != nil {
		t.Fatalf("StageRollback failed: %v", err)
	}

	if journal.State != task.JournalStateStaged {
		t.Fatalf("expected JournalStateStaged, got %s", journal.State)
	}

	// Verify regenerated backup matches live content
	data, _ := os.ReadFile(backupPath)
	if string(data) != liveContent {
		t.Fatalf("regenerated backup mismatch: got %q, expected %q", string(data), liveContent)
	}
}

// 7. Interrupted backup write and reconciliation cleanup.
func TestStaging_InterruptedBackupWrite_Reconciliation(t *testing.T) {
	taskID := "task-stage-interrupt-01"
	snapID := "snap-interrupt-01"
	wsDir, store, _, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	liveContent := "uninterrupted live file"
	if err := os.WriteFile(filepath.Join(wsDir, "interrupt.txt"), []byte(liveContent), 0600); err != nil {
		t.Fatal(err)
	}

	// Pre-create an abandoned temporary file in the rollback tree
	rbDir, _ := store.RollbackDir(taskID)
	_ = os.MkdirAll(filepath.Join(rbDir, "backup"), 0700)
	tmpFile := filepath.Join(rbDir, "backup", ".tmp-backup-leftover")
	_ = os.WriteFile(tmpFile, []byte("abandoned temp bytes"), 0600)

	reconciled, err := task.ReconcileRollbackStaging(context.Background(), taskID, wsDir, store, lock)
	if err != nil {
		t.Fatalf("reconcile failed: %v", err)
	}
	_ = reconciled

	// Verify orphaned temp file was unlinked by reconciliation
	if _, err := os.Stat(tmpFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected .tmp-* file to be removed by reconciliation, but it still exists: %v", err)
	}
}

// 8. Resource limit enforcement: MaxStagingBytes exceeded aborts staging.
func TestStaging_ResourceLimitsEnforcement(t *testing.T) {
	taskID := "task-stage-limits-01"
	snapID := "snap-limits-01"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	largeContent := strings.Repeat("A", 1000)
	largeSHA := sha256String(largeContent)
	if err := os.WriteFile(filepath.Join(wsDir, "large.txt"), []byte(largeContent), 0600); err != nil {
		t.Fatal(err)
	}

	plan := &task.RollbackPlan{
		TaskID:        taskID,
		SnapshotID:    snapID,
		CreatedAt:     time.Now(),
		WorkspaceRoot: wsDir,
		IsEligible:    true,
		TotalActions:  1,
		SafeCount:     1,
		Actions: []task.RollbackAction{
			{
				Path:           "large.txt",
				Op:             task.OpRestoreFile,
				Classification: task.ActionClassificationSafe,
				CurrentSHA256:  largeSHA,
				TargetSHA256:   largeSHA,
				CurrentSize:    int64(len(largeContent)),
			},
		},
	}

	// Limit to only 50 bytes
	limits := task.StagingLimits{
		MaxStagingBytes: 50,
		MaxStagingFiles: 10,
	}

	_, err := task.StageRollback(context.Background(), plan, snap, wsDir, store, task.StagingOptions{
		TaskLock: lock,
		Limits:   limits,
	})
	if err == nil {
		t.Fatal("expected ErrStagingLimitsExceeded, got nil error")
	}
	if !errors.Is(err, task.ErrStagingLimitsExceeded) {
		t.Fatalf("expected ErrStagingLimitsExceeded, got %v", err)
	}
}

// 9. Workspace remains byte-for-byte unchanged throughout staging.
func TestStaging_WorkspaceRemainsUnchanged(t *testing.T) {
	taskID := "task-stage-readonly-01"
	snapID := "snap-readonly-01"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	file1 := "keep.txt"
	content1 := "original data 1"
	if err := os.WriteFile(filepath.Join(wsDir, file1), []byte(content1), 0600); err != nil {
		t.Fatal(err)
	}
	h1 := createTestBlob(t, store, taskID, []byte(content1))

	file2 := "target.txt"
	content2 := "target blob data"
	h2 := createTestBlob(t, store, taskID, []byte(content2))

	snap.Files[file1] = task.FileSnapshotRecord{
		RelPath: file1,
		State:   task.StatePreserved,
		SHA256:  h1,
		Size:    int64(len(content1)),
		Mode:    0600,
	}

	plan := &task.RollbackPlan{
		TaskID:        taskID,
		SnapshotID:    snapID,
		CreatedAt:     time.Now(),
		WorkspaceRoot: wsDir,
		IsEligible:    true,
		TotalActions:  2,
		SafeCount:     2,
		Actions: []task.RollbackAction{
			{
				Path:           file1,
				Op:             task.OpRestoreFile,
				Classification: task.ActionClassificationSafe,
				CurrentSHA256:  h1,
				TargetSHA256:   h1,
				CurrentSize:    int64(len(content1)),
			},
			{
				Path:           file2,
				Op:             task.OpRecreateFile,
				Classification: task.ActionClassificationSafe,
				TargetSHA256:   h2,
			},
		},
	}

	// Capture workspace state before staging
	entriesBefore, _ := os.ReadDir(wsDir)
	dataBefore, _ := os.ReadFile(filepath.Join(wsDir, file1))

	journal, err := task.StageRollback(context.Background(), plan, snap, wsDir, store, task.StagingOptions{
		TaskLock: lock,
		Limits:   task.DefaultStagingLimits(),
	})
	if err != nil {
		t.Fatalf("StageRollback failed: %v", err)
	}
	_ = journal

	// Verify workspace state after staging: strictly unchanged!
	entriesAfter, _ := os.ReadDir(wsDir)
	dataAfter, _ := os.ReadFile(filepath.Join(wsDir, file1))

	if len(entriesBefore) != len(entriesAfter) {
		t.Fatalf("workspace entries count changed: before %d, after %d", len(entriesBefore), len(entriesAfter))
	}
	if string(dataBefore) != string(dataAfter) {
		t.Fatalf("workspace file content mutated during staging!")
	}
	if _, err := os.Stat(filepath.Join(wsDir, file2)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("file2 was recreated in workspace during staging! Staging must NOT mutate live workspace")
	}
}

// 10. Parent directory sync hook executed during staging.
func TestStaging_ParentDirSyncExecuted(t *testing.T) {
	taskID := "task-stage-sync-01"
	snapID := "snap-sync-01"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	content := "test content"
	targetSHA := createTestBlob(t, store, taskID, []byte(content))
	snap.Files["dir/file.txt"] = task.FileSnapshotRecord{
		RelPath: "dir/file.txt",
		State:   task.StatePreserved,
		SHA256:  targetSHA,
		Size:    int64(len(content)),
		Mode:    0600,
	}

	plan := &task.RollbackPlan{
		TaskID:        taskID,
		SnapshotID:    snapID,
		CreatedAt:     time.Now(),
		WorkspaceRoot: wsDir,
		IsEligible:    true,
		TotalActions:  1,
		SafeCount:     1,
		Actions: []task.RollbackAction{
			{
				Path:           "dir/file.txt",
				Op:             task.OpRecreateFile,
				Classification: task.ActionClassificationSafe,
				TargetSHA256:   targetSHA,
			},
		},
	}

	var syncCalls []string
	hooks := task.StagingHooks{
		BeforeSyncParentDir: func(dirPath string) {
			syncCalls = append(syncCalls, dirPath)
		},
	}

	_, err := task.StageRollback(context.Background(), plan, snap, wsDir, store, task.StagingOptions{
		TaskLock: lock,
		Limits:   task.DefaultStagingLimits(),
		Hooks:    hooks,
	})
	if err != nil {
		t.Fatalf("StageRollback failed: %v", err)
	}

	if len(syncCalls) == 0 {
		t.Fatal("expected BeforeSyncParentDir to be invoked at least once")
	}
}

// 11. Ineligible plan rejection: StageRollback strictly refuses unverified/ineligible plans.
func TestStaging_IneligiblePlan_Rejection(t *testing.T) {
	taskID := "task-stage-inelig-01"
	snapID := "snap-inelig-01"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	plan := &task.RollbackPlan{
		TaskID:           taskID,
		SnapshotID:       snapID,
		CreatedAt:        time.Now(),
		WorkspaceRoot:    wsDir,
		IsEligible:       false,
		IneligibleReason: "broken lock tenure makes absent-file provenance ambiguous",
		TotalActions:     1,
		AmbiguousCount:   1,
		Actions: []task.RollbackAction{
			{
				Path:           "missing.txt",
				Op:             task.OpRecreateFile,
				Classification: task.ActionClassificationAmbiguous,
				Reason:         "broken lock tenure",
			},
		},
	}

	_, err := task.StageRollback(context.Background(), plan, snap, wsDir, store, task.StagingOptions{
		TaskLock: lock,
		Limits:   task.DefaultStagingLimits(),
	})
	if err == nil {
		t.Fatal("expected StageRollback to reject ineligible plan, got nil error")
	}
	if !errors.Is(err, task.ErrRollbackPreflightFailed) {
		t.Fatalf("expected ErrRollbackPreflightFailed, got %v", err)
	}
}

// 12. Cross-device staging rejection: workspace root and rollback directory on different devices.
func TestStaging_CrossDeviceRejection_NoWorkspaceMutation(t *testing.T) {
	taskID := "task-stage-xdev-01"
	snapID := "snap-stage-xdev-01"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	// Initial workspace state
	file1 := "important.txt"
	content1 := "critical initial content"
	if err := os.WriteFile(filepath.Join(wsDir, file1), []byte(content1), 0600); err != nil {
		t.Fatal(err)
	}
	h1 := createTestBlob(t, store, taskID, []byte(content1))

	snap.Files[file1] = task.FileSnapshotRecord{
		RelPath: file1,
		State:   task.StatePreserved,
		SHA256:  h1,
		Size:    int64(len(content1)),
		Mode:    0600,
	}

	plan := &task.RollbackPlan{
		TaskID:        taskID,
		SnapshotID:    snapID,
		CreatedAt:     time.Now(),
		WorkspaceRoot: wsDir,
		IsEligible:    true,
		TotalActions:  1,
		SafeCount:     1,
		Actions: []task.RollbackAction{
			{
				Path:           file1,
				Op:             task.OpRestoreFile,
				Classification: task.ActionClassificationSafe,
				CurrentSHA256:  h1,
				TargetSHA256:   h1,
				CurrentSize:    int64(len(content1)),
			},
		},
	}

	// Capture workspace state before execution
	entriesBefore, _ := os.ReadDir(wsDir)
	dataBefore, _ := os.ReadFile(filepath.Join(wsDir, file1))

	// Rejection hook simulating cross-device or cross-mount boundary
	hooks := task.StagingHooks{
		VerifySameFilesystem: func(pathA, pathB string) error {
			return fmt.Errorf("%w: simulated cross-device boundary between %s and %s", task.ErrCrossDeviceStaging, pathA, pathB)
		},
	}

	_, err := task.StageRollback(context.Background(), plan, snap, wsDir, store, task.StagingOptions{
		TaskLock: lock,
		Limits:   task.DefaultStagingLimits(),
		Hooks:    hooks,
	})
	if err == nil {
		t.Fatal("expected ErrCrossDeviceStaging, got nil error")
	}
	if !errors.Is(err, task.ErrCrossDeviceStaging) {
		t.Fatalf("expected ErrCrossDeviceStaging, got %v", err)
	}

	// Invariant: Workspace is 100% byte-for-byte unchanged
	entriesAfter, _ := os.ReadDir(wsDir)
	dataAfter, _ := os.ReadFile(filepath.Join(wsDir, file1))

	if len(entriesBefore) != len(entriesAfter) {
		t.Fatalf("workspace entries count changed: before %d, after %d", len(entriesBefore), len(entriesAfter))
	}
	if string(dataBefore) != string(dataAfter) {
		t.Fatalf("workspace content was mutated despite cross-device staging rejection!")
	}
}

// 13. Cross-device staging rejection during live backup: aborts with zero workspace mutation.
func TestStaging_CrossDeviceBackup_NoWorkspaceMutation(t *testing.T) {
	taskID := "task-stage-xdev-02"
	snapID := "snap-stage-xdev-02"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	file1 := "backup_target.txt"
	content1 := "unmutated content"
	if err := os.WriteFile(filepath.Join(wsDir, file1), []byte(content1), 0600); err != nil {
		t.Fatal(err)
	}
	h1 := createTestBlob(t, store, taskID, []byte(content1))

	snap.Files[file1] = task.FileSnapshotRecord{
		RelPath: file1,
		State:   task.StatePreserved,
		SHA256:  h1,
		Size:    int64(len(content1)),
		Mode:    0600,
	}

	plan := &task.RollbackPlan{
		TaskID:        taskID,
		SnapshotID:    snapID,
		CreatedAt:     time.Now(),
		WorkspaceRoot: wsDir,
		IsEligible:    true,
		TotalActions:  1,
		SafeCount:     1,
		Actions: []task.RollbackAction{
			{
				Path:           file1,
				Op:             task.OpRestoreFile,
				Classification: task.ActionClassificationSafe,
				CurrentSHA256:  h1,
				TargetSHA256:   h1,
				CurrentSize:    int64(len(content1)),
			},
		},
	}

	dataBefore, _ := os.ReadFile(filepath.Join(wsDir, file1))

	// Allow initial directory check, but reject when backup file check happens
	var calls int
	hooks := task.StagingHooks{
		VerifySameFilesystem: func(pathA, pathB string) error {
			calls++
			if calls > 1 {
				return fmt.Errorf("%w: backup file is on separate mount point", task.ErrCrossDeviceStaging)
			}
			return nil
		},
	}

	_, err := task.StageRollback(context.Background(), plan, snap, wsDir, store, task.StagingOptions{
		TaskLock: lock,
		Limits:   task.DefaultStagingLimits(),
		Hooks:    hooks,
	})
	if err == nil {
		t.Fatal("expected ErrCrossDeviceStaging, got nil error")
	}
	if !errors.Is(err, task.ErrCrossDeviceStaging) {
		t.Fatalf("expected ErrCrossDeviceStaging, got %v", err)
	}

	dataAfter, _ := os.ReadFile(filepath.Join(wsDir, file1))
	if string(dataBefore) != string(dataAfter) {
		t.Fatalf("workspace file mutated despite cross-device backup rejection!")
	}
}

// 14. OpQuarantineFile persists QuarantineRelPath to journal.json before application.
func TestStaging_OpQuarantineFile_PersistsQuarantineRelPath(t *testing.T) {
	taskID := "task-stage-quarantine-relpath"
	snapID := "snap-stage-quarantine-relpath"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	agentFile := "nested/dir/agent_created.txt"
	agentContent := "agent generated file content"
	agentSHA := sha256String(agentContent)

	fullPath := filepath.Join(wsDir, filepath.FromSlash(agentFile))
	if err := os.MkdirAll(filepath.Dir(fullPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fullPath, []byte(agentContent), 0644); err != nil {
		t.Fatal(err)
	}

	plan := &task.RollbackPlan{
		TaskID:        taskID,
		SnapshotID:    snapID,
		CreatedAt:     time.Now(),
		WorkspaceRoot: wsDir,
		IsEligible:    true,
		TotalActions:  1,
		SafeCount:     1,
		Actions: []task.RollbackAction{
			{
				Path:           agentFile,
				Op:             task.OpQuarantineFile,
				Classification: task.ActionClassificationSafe,
				CurrentSHA256:  agentSHA,
				CurrentSize:    int64(len(agentContent)),
				CurrentMode:    0644,
				DiskExists:     true,
			},
		},
	}

	var beforeSaveCalled bool
	hooks := task.StagingHooks{
		BeforeJournalSave: func(j *task.RollbackJournal) {
			beforeSaveCalled = true
			if len(j.Items) != 1 {
				t.Fatalf("expected 1 item, got %d", len(j.Items))
			}
			expectedPath := "quarantined/" + agentFile
			if j.Items[0].QuarantineRelPath != expectedPath {
				t.Fatalf("initial journal item QuarantineRelPath: expected %q, got %q", expectedPath, j.Items[0].QuarantineRelPath)
			}
		},
	}

	journal, err := task.StageRollback(context.Background(), plan, snap, wsDir, store, task.StagingOptions{
		TaskLock: lock,
		Limits:   task.DefaultStagingLimits(),
		Hooks:    hooks,
	})
	if err != nil {
		t.Fatalf("StageRollback failed: %v", err)
	}

	if !beforeSaveCalled {
		t.Fatal("BeforeJournalSave hook was not called")
	}

	expectedRelPath := "quarantined/" + agentFile
	if journal.Items[0].QuarantineRelPath != expectedRelPath {
		t.Fatalf("staged journal in-memory QuarantineRelPath mismatch: expected %q, got %q", expectedRelPath, journal.Items[0].QuarantineRelPath)
	}

	// Verify persistence: load journal directly from disk
	diskJournal, err := store.LoadJournal(taskID)
	if err != nil {
		t.Fatalf("LoadJournal failed: %v", err)
	}
	if diskJournal.State != task.JournalStateStaged {
		t.Fatalf("expected journal state %s, got %s", task.JournalStateStaged, diskJournal.State)
	}
	if len(diskJournal.Items) != 1 {
		t.Fatalf("expected 1 item on disk, got %d", len(diskJournal.Items))
	}
	if diskJournal.Items[0].QuarantineRelPath != expectedRelPath {
		t.Fatalf("persisted journal QuarantineRelPath: expected %q, got %q", expectedRelPath, diskJournal.Items[0].QuarantineRelPath)
	}

	// Verify reconciliation preserves the field
	reconJournal, err := task.ReconcileRollbackStaging(context.Background(), taskID, wsDir, store, lock)
	if err != nil {
		t.Fatalf("ReconcileRollbackStaging failed: %v", err)
	}
	if reconJournal.Items[0].QuarantineRelPath != expectedRelPath {
		t.Fatalf("reconciled journal QuarantineRelPath: expected %q, got %q", expectedRelPath, reconJournal.Items[0].QuarantineRelPath)
	}
}
