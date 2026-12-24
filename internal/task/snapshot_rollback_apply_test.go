package task_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"forcefield/internal/task"
)

// Helper to stage a test plan and return the staged journal
func stageTestPlan(
	t *testing.T,
	wsDir string,
	store *task.Store,
	snap *task.WorkspaceSnapshot,
	lock *task.TaskLock,
	taskID, snapID string,
	actions []task.RollbackAction,
) *task.RollbackJournal {
	t.Helper()

	plan := &task.RollbackPlan{
		TaskID:        taskID,
		SnapshotID:    snapID,
		CreatedAt:     time.Now(),
		WorkspaceRoot: wsDir,
		IsEligible:    true,
		TotalActions:  len(actions),
		SafeCount:     len(actions),
		Actions:       actions,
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
	return journal
}

// 1. Restore success and unexpected-content rejection.
func TestApply_OpRestoreFile_Success(t *testing.T) {
	taskID := "task-apply-restore-01"
	snapID := "snap-apply-restore-01"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	relPath := "src/app.go"
	liveContent := "modified live content"
	liveSHA := sha256String(liveContent)
	fullPath := filepath.Join(wsDir, "src", "app.go")
	if err := os.MkdirAll(filepath.Dir(fullPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fullPath, []byte(liveContent), 0644); err != nil {
		t.Fatal(err)
	}

	targetContent := "baseline original content"
	targetSHA := createTestBlob(t, store, taskID, []byte(targetContent))

	snap.Files[relPath] = task.FileSnapshotRecord{
		RelPath: relPath,
		State:   task.StatePreserved,
		SHA256:  targetSHA,
		Size:    int64(len(targetContent)),
		Mode:    0644,
	}

	actions := []task.RollbackAction{
		{
			Path:           relPath,
			Op:             task.OpRestoreFile,
			Classification: task.ActionClassificationSafe,
			CurrentSHA256:  liveSHA,
			TargetSHA256:   targetSHA,
			SnapshotSHA256: targetSHA,
			CurrentSize:    int64(len(liveContent)),
			CurrentMode:    0644,
		},
	}

	stageTestPlan(t, wsDir, store, snap, lock, taskID, snapID, actions)

	// Apply workspace rollback
	appliedJournal, err := task.ApplyWorkspaceRollback(context.Background(), taskID, wsDir, store, task.ApplyWorkspaceOptions{
		TaskLock: lock,
	})
	if err != nil {
		t.Fatalf("ApplyWorkspaceRollback failed: %v", err)
	}

	if appliedJournal.State != task.JournalStateWorkspaceApplied {
		t.Fatalf("expected JournalStateWorkspaceApplied, got %s", appliedJournal.State)
	}

	// Verify file content was atomically restored to target content
	readBack, err := os.ReadFile(fullPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(readBack) != targetContent {
		t.Fatalf("expected %q, got %q", targetContent, string(readBack))
	}

	// Verify journal item
	if appliedJournal.Items[0].State != task.ItemApplied {
		t.Fatalf("expected ItemApplied, got %s", appliedJournal.Items[0].State)
	}
	if appliedJournal.Items[0].AppliedAt == nil {
		t.Fatal("expected non-nil AppliedAt")
	}

	// Verify backup in backup/ was preserved
	rbDir, _ := store.RollbackDir(taskID)
	backupPath := filepath.Join(rbDir, "backup", filepath.FromSlash(relPath))
	backupBytes, err := os.ReadFile(backupPath)
	if err != nil {
		t.Fatalf("read backup file: %v", err)
	}
	if string(backupBytes) != liveContent {
		t.Fatalf("backup bytes altered: expected %q, got %q", liveContent, string(backupBytes))
	}
}

func TestApply_OpRestoreFile_UnexpectedContentRejection(t *testing.T) {
	taskID := "task-apply-restore-reject"
	snapID := "snap-apply-restore-reject"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	relPath := "file.txt"
	initialContent := "staged initial content"
	liveSHA := sha256String(initialContent)
	fullPath := filepath.Join(wsDir, relPath)
	if err := os.WriteFile(fullPath, []byte(initialContent), 0644); err != nil {
		t.Fatal(err)
	}

	targetContent := "target baseline content"
	targetSHA := createTestBlob(t, store, taskID, []byte(targetContent))

	snap.Files[relPath] = task.FileSnapshotRecord{
		RelPath: relPath,
		State:   task.StatePreserved,
		SHA256:  targetSHA,
		Size:    int64(len(targetContent)),
		Mode:    0644,
	}

	actions := []task.RollbackAction{
		{
			Path:           relPath,
			Op:             task.OpRestoreFile,
			Classification: task.ActionClassificationSafe,
			CurrentSHA256:  liveSHA,
			TargetSHA256:   targetSHA,
			SnapshotSHA256: targetSHA,
			CurrentSize:    int64(len(initialContent)),
			CurrentMode:    0644,
		},
	}

	stageTestPlan(t, wsDir, store, snap, lock, taskID, snapID, actions)

	// External modification occurs between staging and application!
	userModifiedContent := "external modification by user editor"
	if err := os.WriteFile(fullPath, []byte(userModifiedContent), 0644); err != nil {
		t.Fatal(err)
	}

	// Apply must reject with ErrRollbackConflict
	_, err := task.ApplyWorkspaceRollback(context.Background(), taskID, wsDir, store, task.ApplyWorkspaceOptions{
		TaskLock: lock,
	})
	if !errors.Is(err, task.ErrRollbackConflict) {
		t.Fatalf("expected ErrRollbackConflict, got: %v", err)
	}

	// Crucial Safety Invariant: user-modified file MUST remain untouched!
	readBack, err := os.ReadFile(fullPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(readBack) != userModifiedContent {
		t.Fatalf("user content was overwritten! expected %q, got %q", userModifiedContent, string(readBack))
	}
}

// 2. Recreate success and destination-exists rejection.
func TestApply_OpRecreateFile_Success(t *testing.T) {
	taskID := "task-apply-recreate-01"
	snapID := "snap-apply-recreate-01"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	relPath := "deleted/file.go"
	fullPath := filepath.Join(wsDir, "deleted", "file.go")

	targetContent := "restored deleted content"
	targetSHA := createTestBlob(t, store, taskID, []byte(targetContent))

	snap.Files[relPath] = task.FileSnapshotRecord{
		RelPath: relPath,
		State:   task.StatePreserved,
		SHA256:  targetSHA,
		Size:    int64(len(targetContent)),
		Mode:    0644,
	}

	actions := []task.RollbackAction{
		{
			Path:           relPath,
			Op:             task.OpRecreateFile,
			Classification: task.ActionClassificationSafe,
			TargetSHA256:   targetSHA,
			SnapshotSHA256: targetSHA,
			DiskExists:     false,
		},
	}

	stageTestPlan(t, wsDir, store, snap, lock, taskID, snapID, actions)

	// File is absent before apply
	if _, err := os.Stat(fullPath); !os.IsNotExist(err) {
		t.Fatalf("expected file to not exist, got: %v", err)
	}

	appliedJournal, err := task.ApplyWorkspaceRollback(context.Background(), taskID, wsDir, store, task.ApplyWorkspaceOptions{
		TaskLock: lock,
	})
	if err != nil {
		t.Fatalf("ApplyWorkspaceRollback failed: %v", err)
	}

	if appliedJournal.State != task.JournalStateWorkspaceApplied {
		t.Fatalf("expected JournalStateWorkspaceApplied, got %s", appliedJournal.State)
	}

	// File must now exist with targetContent
	data, err := os.ReadFile(fullPath)
	if err != nil {
		t.Fatalf("recreated file read error: %v", err)
	}
	if string(data) != targetContent {
		t.Fatalf("expected %q, got %q", targetContent, string(data))
	}

	if appliedJournal.Items[0].State != task.ItemApplied {
		t.Fatalf("expected ItemApplied, got %s", appliedJournal.Items[0].State)
	}
}

func TestApply_OpRecreateFile_DestinationExistsRejection(t *testing.T) {
	taskID := "task-apply-recreate-reject"
	snapID := "snap-apply-recreate-reject"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	relPath := "newfile.txt"
	fullPath := filepath.Join(wsDir, relPath)

	targetContent := "expected recreate target content"
	targetSHA := createTestBlob(t, store, taskID, []byte(targetContent))

	snap.Files[relPath] = task.FileSnapshotRecord{
		RelPath: relPath,
		State:   task.StatePreserved,
		SHA256:  targetSHA,
		Size:    int64(len(targetContent)),
		Mode:    0644,
	}

	actions := []task.RollbackAction{
		{
			Path:           relPath,
			Op:             task.OpRecreateFile,
			Classification: task.ActionClassificationSafe,
			TargetSHA256:   targetSHA,
			SnapshotSHA256: targetSHA,
			DiskExists:     false,
		},
	}

	stageTestPlan(t, wsDir, store, snap, lock, taskID, snapID, actions)

	// An unexpected file is created at the destination before apply!
	unexpectedContent := "unexpected external file"
	if err := os.WriteFile(fullPath, []byte(unexpectedContent), 0644); err != nil {
		t.Fatal(err)
	}

	_, err := task.ApplyWorkspaceRollback(context.Background(), taskID, wsDir, store, task.ApplyWorkspaceOptions{
		TaskLock: lock,
	})
	if !errors.Is(err, task.ErrRollbackConflict) {
		t.Fatalf("expected ErrRollbackConflict, got: %v", err)
	}

	// Never overwrite unexpected destination
	data, err := os.ReadFile(fullPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != unexpectedContent {
		t.Fatalf("destination was overwritten! expected %q, got %q", unexpectedContent, string(data))
	}
}

func TestApply_OpRecreateFile_DestinationAppearedDuringApply_Rejection(t *testing.T) {
	taskID := "task-apply-recreate-race"
	snapID := "snap-apply-recreate-race"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	relPath := "racefile.txt"
	fullPath := filepath.Join(wsDir, relPath)

	targetContent := "recreate target content"
	targetSHA := createTestBlob(t, store, taskID, []byte(targetContent))

	snap.Files[relPath] = task.FileSnapshotRecord{
		RelPath: relPath,
		State:   task.StatePreserved,
		SHA256:  targetSHA,
		Size:    int64(len(targetContent)),
		Mode:    0644,
	}

	actions := []task.RollbackAction{
		{
			Path:           relPath,
			Op:             task.OpRecreateFile,
			Classification: task.ActionClassificationSafe,
			TargetSHA256:   targetSHA,
			SnapshotSHA256: targetSHA,
			DiskExists:     false,
		},
	}

	stageTestPlan(t, wsDir, store, snap, lock, taskID, snapID, actions)

	racedContent := "raced external file"
	// Inject creation between precondition check and AtomicMoveNoReplace
	hooks := task.ApplyWorkspaceHooks{
		BeforeItemApply: func(item *task.RollbackJournalItem, tmpPath, livePath string) {
			if err := os.WriteFile(livePath, []byte(racedContent), 0644); err != nil {
				t.Fatalf("write raced file: %v", err)
			}
		},
	}

	_, err := task.ApplyWorkspaceRollback(context.Background(), taskID, wsDir, store, task.ApplyWorkspaceOptions{
		TaskLock: lock,
		Hooks:    hooks,
	})
	if !errors.Is(err, task.ErrRollbackConflict) {
		t.Fatalf("expected ErrRollbackConflict, got: %v", err)
	}

	// Raced content must NOT be overwritten
	data, err := os.ReadFile(fullPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != racedContent {
		t.Fatalf("raced file was overwritten! expected %q, got %q", racedContent, string(data))
	}
}

// 3. Quarantine success.
func TestApply_OpQuarantineFile_Success(t *testing.T) {
	taskID := "task-apply-quarantine-01"
	snapID := "snap-apply-quarantine-01"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	relPath := "temp/output.log"
	agentContent := "agent generated output to quarantine"
	agentSHA := sha256String(agentContent)
	fullPath := filepath.Join(wsDir, "temp", "output.log")
	if err := os.MkdirAll(filepath.Dir(fullPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fullPath, []byte(agentContent), 0644); err != nil {
		t.Fatal(err)
	}

	actions := []task.RollbackAction{
		{
			Path:           relPath,
			Op:             task.OpQuarantineFile,
			Classification: task.ActionClassificationSafe,
			CurrentSHA256:  agentSHA,
			CurrentSize:    int64(len(agentContent)),
			CurrentMode:    0644,
			DiskExists:     true,
		},
	}

	stageTestPlan(t, wsDir, store, snap, lock, taskID, snapID, actions)

	appliedJournal, err := task.ApplyWorkspaceRollback(context.Background(), taskID, wsDir, store, task.ApplyWorkspaceOptions{
		TaskLock: lock,
	})
	if err != nil {
		t.Fatalf("ApplyWorkspaceRollback failed: %v", err)
	}

	if appliedJournal.State != task.JournalStateWorkspaceApplied {
		t.Fatalf("expected JournalStateWorkspaceApplied, got %s", appliedJournal.State)
	}

	// 1. Live workspace file must be absent
	if _, err := os.Stat(fullPath); !os.IsNotExist(err) {
		t.Fatalf("expected live path to be absent, got err: %v", err)
	}

	// 2. Quarantined file must exist in rollback/quarantined/
	rbDir, _ := store.RollbackDir(taskID)
	quarantinePath := filepath.Join(rbDir, "quarantined", filepath.FromSlash(relPath))
	quarantineData, err := os.ReadFile(quarantinePath)
	if err != nil {
		t.Fatalf("read quarantine file: %v", err)
	}
	if string(quarantineData) != agentContent {
		t.Fatalf("expected %q, got %q", agentContent, string(quarantineData))
	}

	// 3. Backup file must still exist in backup/
	backupPath := filepath.Join(rbDir, "backup", filepath.FromSlash(relPath))
	backupData, err := os.ReadFile(backupPath)
	if err != nil {
		t.Fatalf("read backup file: %v", err)
	}
	if string(backupData) != agentContent {
		t.Fatalf("backup data altered: expected %q, got %q", agentContent, string(backupData))
	}

	// 4. Journal item recorded QuarantineRelPath
	if appliedJournal.Items[0].QuarantineRelPath != "quarantined/"+relPath {
		t.Fatalf("expected quarantine_rel_path quarantined/%s, got %s", relPath, appliedJournal.Items[0].QuarantineRelPath)
	}
}

// 4. Noop verification with zero mutation.
func TestApply_OpNoop_ZeroDiskIO(t *testing.T) {
	taskID := "task-apply-noop-01"
	snapID := "snap-apply-noop-01"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	relPath := "unchanged.txt"
	content := "already identical content"
	sha := sha256String(content)
	fullPath := filepath.Join(wsDir, relPath)
	if err := os.WriteFile(fullPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	snap.Files[relPath] = task.FileSnapshotRecord{
		RelPath: relPath,
		State:   task.StatePreserved,
		SHA256:  sha,
		Size:    int64(len(content)),
		Mode:    0644,
	}

	actions := []task.RollbackAction{
		{
			Path:           relPath,
			Op:             task.OpNoop,
			Classification: task.ActionClassificationSafe,
			CurrentSHA256:  sha,
			TargetSHA256:   sha,
			SnapshotSHA256: sha,
			DiskExists:     true,
		},
	}

	stageTestPlan(t, wsDir, store, snap, lock, taskID, snapID, actions)

	statBefore, err := os.Stat(fullPath)
	if err != nil {
		t.Fatal(err)
	}

	appliedJournal, err := task.ApplyWorkspaceRollback(context.Background(), taskID, wsDir, store, task.ApplyWorkspaceOptions{
		TaskLock: lock,
	})
	if err != nil {
		t.Fatalf("ApplyWorkspaceRollback failed: %v", err)
	}

	if appliedJournal.State != task.JournalStateWorkspaceApplied {
		t.Fatalf("expected JournalStateWorkspaceApplied, got %s", appliedJournal.State)
	}

	statAfter, err := os.Stat(fullPath)
	if err != nil {
		t.Fatal(err)
	}

	// Modtime and size must be completely unchanged (zero I/O)
	if statBefore.ModTime() != statAfter.ModTime() {
		t.Fatalf("modtime changed: %v -> %v", statBefore.ModTime(), statAfter.ModTime())
	}
	if statBefore.Size() != statAfter.Size() {
		t.Fatalf("size changed: %v -> %v", statBefore.Size(), statAfter.Size())
	}
}

func TestApply_OpNoop_ConflictRejection(t *testing.T) {
	taskID := "task-apply-noop-conflict"
	snapID := "snap-apply-noop-conflict"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	relPath := "noop_conflict.txt"
	baselineContent := "baseline content"
	baselineSHA := sha256String(baselineContent)
	fullPath := filepath.Join(wsDir, relPath)
	if err := os.WriteFile(fullPath, []byte(baselineContent), 0644); err != nil {
		t.Fatal(err)
	}

	snap.Files[relPath] = task.FileSnapshotRecord{
		RelPath: relPath,
		State:   task.StatePreserved,
		SHA256:  baselineSHA,
		Size:    int64(len(baselineContent)),
		Mode:    0644,
	}

	actions := []task.RollbackAction{
		{
			Path:           relPath,
			Op:             task.OpNoop,
			Classification: task.ActionClassificationSafe,
			CurrentSHA256:  baselineSHA,
			TargetSHA256:   baselineSHA,
			SnapshotSHA256: baselineSHA,
			DiskExists:     true,
		},
	}

	stageTestPlan(t, wsDir, store, snap, lock, taskID, snapID, actions)

	// User externally alters the noop file before apply!
	alteredContent := "altered content by external process"
	if err := os.WriteFile(fullPath, []byte(alteredContent), 0644); err != nil {
		t.Fatal(err)
	}

	_, err := task.ApplyWorkspaceRollback(context.Background(), taskID, wsDir, store, task.ApplyWorkspaceOptions{
		TaskLock: lock,
	})
	if !errors.Is(err, task.ErrRollbackConflict) {
		t.Fatalf("expected ErrRollbackConflict for modified noop file, got: %v", err)
	}

	// File remains untouched at alteredContent
	data, err := os.ReadFile(fullPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != alteredContent {
		t.Fatalf("altered file was modified! expected %q, got %q", alteredContent, string(data))
	}
}

// 5. Invalid or corrupt staged blobs.
func TestApply_InvalidOrCorruptStagedBlobs_RejectsBeforeMutation(t *testing.T) {
	taskID := "task-apply-corrupt-blob"
	snapID := "snap-apply-corrupt-blob"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	relPath := "file.txt"
	liveContent := "current live content"
	liveSHA := sha256String(liveContent)
	fullPath := filepath.Join(wsDir, relPath)
	if err := os.WriteFile(fullPath, []byte(liveContent), 0644); err != nil {
		t.Fatal(err)
	}

	targetContent := "target content"
	targetSHA := createTestBlob(t, store, taskID, []byte(targetContent))

	snap.Files[relPath] = task.FileSnapshotRecord{
		RelPath: relPath,
		State:   task.StatePreserved,
		SHA256:  targetSHA,
		Size:    int64(len(targetContent)),
		Mode:    0644,
	}

	actions := []task.RollbackAction{
		{
			Path:           relPath,
			Op:             task.OpRestoreFile,
			Classification: task.ActionClassificationSafe,
			CurrentSHA256:  liveSHA,
			TargetSHA256:   targetSHA,
			SnapshotSHA256: targetSHA,
			CurrentSize:    int64(len(liveContent)),
			CurrentMode:    0644,
		},
	}

	stageTestPlan(t, wsDir, store, snap, lock, taskID, snapID, actions)

	// Deliberately corrupt the staged payload file on disk!
	rbDir, _ := store.RollbackDir(taskID)
	stagingFile := filepath.Join(rbDir, "staging", relPath)
	if err := os.WriteFile(stagingFile, []byte("corrupted staged payload"), 0644); err != nil {
		t.Fatal(err)
	}

	// Apply must reject before mutating live file
	_, err := task.ApplyWorkspaceRollback(context.Background(), taskID, wsDir, store, task.ApplyWorkspaceOptions{
		TaskLock: lock,
	})
	if !errors.Is(err, task.ErrStagingVerificationFailed) {
		t.Fatalf("expected ErrStagingVerificationFailed, got: %v", err)
	}

	// Live file must remain completely untouched!
	data, err := os.ReadFile(fullPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != liveContent {
		t.Fatalf("live file was mutated despite corrupt staged payload! expected %q, got %q", liveContent, string(data))
	}
}

// 6. Mode verification.
func TestApply_ModeVerification(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix permission mode tests not applicable on Windows")
	}

	taskID := "task-apply-mode-01"
	snapID := "snap-apply-mode-01"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	relPath := "script.sh"
	liveContent := "#!/bin/sh\necho old\n"
	liveSHA := sha256String(liveContent)
	fullPath := filepath.Join(wsDir, relPath)
	if err := os.WriteFile(fullPath, []byte(liveContent), 0644); err != nil {
		t.Fatal(err)
	}

	targetContent := "#!/bin/sh\necho executable\n"
	targetSHA := createTestBlob(t, store, taskID, []byte(targetContent))

	expectedMode := os.FileMode(0755)
	snap.Files[relPath] = task.FileSnapshotRecord{
		RelPath: relPath,
		State:   task.StatePreserved,
		SHA256:  targetSHA,
		Size:    int64(len(targetContent)),
		Mode:    expectedMode,
	}

	actions := []task.RollbackAction{
		{
			Path:           relPath,
			Op:             task.OpRestoreFile,
			Classification: task.ActionClassificationSafe,
			CurrentSHA256:  liveSHA,
			TargetSHA256:   targetSHA,
			SnapshotSHA256: targetSHA,
			CurrentSize:    int64(len(liveContent)),
			CurrentMode:    0644,
		},
	}

	stageTestPlan(t, wsDir, store, snap, lock, taskID, snapID, actions)

	_, err := task.ApplyWorkspaceRollback(context.Background(), taskID, wsDir, store, task.ApplyWorkspaceOptions{
		TaskLock: lock,
	})
	if err != nil {
		t.Fatalf("ApplyWorkspaceRollback failed: %v", err)
	}

	info, err := os.Stat(fullPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != expectedMode.Perm() {
		t.Fatalf("expected mode %v, got %v", expectedMode.Perm(), info.Mode().Perm())
	}
}

// 7. Filesystem identity rejection before mutation.
func TestApply_FilesystemIdentityRejection_BeforeMutation(t *testing.T) {
	taskID := "task-apply-fs-reject"
	snapID := "snap-apply-fs-reject"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	relPath := "file.txt"
	liveContent := "live content"
	liveSHA := sha256String(liveContent)
	fullPath := filepath.Join(wsDir, relPath)
	if err := os.WriteFile(fullPath, []byte(liveContent), 0644); err != nil {
		t.Fatal(err)
	}

	targetContent := "target content"
	targetSHA := createTestBlob(t, store, taskID, []byte(targetContent))

	snap.Files[relPath] = task.FileSnapshotRecord{
		RelPath: relPath,
		State:   task.StatePreserved,
		SHA256:  targetSHA,
		Size:    int64(len(targetContent)),
		Mode:    0644,
	}

	actions := []task.RollbackAction{
		{
			Path:           relPath,
			Op:             task.OpRestoreFile,
			Classification: task.ActionClassificationSafe,
			CurrentSHA256:  liveSHA,
			TargetSHA256:   targetSHA,
			SnapshotSHA256: targetSHA,
			CurrentSize:    int64(len(liveContent)),
			CurrentMode:    0644,
		},
	}

	stageTestPlan(t, wsDir, store, snap, lock, taskID, snapID, actions)

	// Inject filesystem identity failure
	hooks := task.ApplyWorkspaceHooks{
		VerifySameFilesystem: func(pathA, pathB string) error {
			return fmt.Errorf("%w: simulated cross-mount boundary", task.ErrCrossDeviceStaging)
		},
	}

	_, err := task.ApplyWorkspaceRollback(context.Background(), taskID, wsDir, store, task.ApplyWorkspaceOptions{
		TaskLock: lock,
		Hooks:    hooks,
	})
	if !errors.Is(err, task.ErrCrossDeviceStaging) {
		t.Fatalf("expected ErrCrossDeviceStaging, got: %v", err)
	}

	// Live file must remain completely untouched
	data, err := os.ReadFile(fullPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != liveContent {
		t.Fatalf("live file was mutated! expected %q, got %q", liveContent, string(data))
	}
}

// 8. Journal persistence after each applied item.
func TestApply_JournalPersistence_AfterEachItem(t *testing.T) {
	taskID := "task-apply-stepwise"
	snapID := "snap-apply-stepwise"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	// 2 files
	file1 := "file1.txt"
	file2 := "file2.txt"

	live1 := "live 1"
	live2 := "live 2"
	_ = os.WriteFile(filepath.Join(wsDir, file1), []byte(live1), 0644)
	_ = os.WriteFile(filepath.Join(wsDir, file2), []byte(live2), 0644)

	target1 := "target 1"
	target2 := "target 2"
	targetSHA1 := createTestBlob(t, store, taskID, []byte(target1))
	targetSHA2 := createTestBlob(t, store, taskID, []byte(target2))

	snap.Files[file1] = task.FileSnapshotRecord{RelPath: file1, State: task.StatePreserved, SHA256: targetSHA1, Size: int64(len(target1)), Mode: 0644}
	snap.Files[file2] = task.FileSnapshotRecord{RelPath: file2, State: task.StatePreserved, SHA256: targetSHA2, Size: int64(len(target2)), Mode: 0644}

	actions := []task.RollbackAction{
		{Path: file1, Op: task.OpRestoreFile, Classification: task.ActionClassificationSafe, CurrentSHA256: sha256String(live1), TargetSHA256: targetSHA1, SnapshotSHA256: targetSHA1, CurrentSize: int64(len(live1)), CurrentMode: 0644},
		{Path: file2, Op: task.OpRestoreFile, Classification: task.ActionClassificationSafe, CurrentSHA256: sha256String(live2), TargetSHA256: targetSHA2, SnapshotSHA256: targetSHA2, CurrentSize: int64(len(live2)), CurrentMode: 0644},
	}

	stageTestPlan(t, wsDir, store, snap, lock, taskID, snapID, actions)

	checkpointCount := 0
	hooks := task.ApplyWorkspaceHooks{
		AfterJournalCheckpoint: func(item *task.RollbackJournalItem) {
			checkpointCount++
			// Load journal from disk and verify the item is committed as ItemApplied
			diskJournal, loadErr := store.LoadJournal(taskID)
			if loadErr != nil {
				t.Fatalf("load journal during checkpoint: %v", loadErr)
			}
			for _, diskItem := range diskJournal.Items {
				if diskItem.Path == item.Path {
					if diskItem.State != task.ItemApplied {
						t.Fatalf("disk journal item %s not applied (got %s)", item.Path, diskItem.State)
					}
					if diskItem.AppliedAt == nil {
						t.Fatalf("disk journal item %s has nil AppliedAt", item.Path)
					}
				}
			}
		},
	}

	_, err := task.ApplyWorkspaceRollback(context.Background(), taskID, wsDir, store, task.ApplyWorkspaceOptions{
		TaskLock: lock,
		Hooks:    hooks,
	})
	if err != nil {
		t.Fatalf("ApplyWorkspaceRollback failed: %v", err)
	}

	if checkpointCount != 2 {
		t.Fatalf("expected 2 checkpoints, got %d", checkpointCount)
	}
}

// 9. Lock contention and lock preservation.
func TestApply_LockContention_And_LockPreservation(t *testing.T) {
	taskID := "task-apply-lock"
	snapID := "snap-apply-lock"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	relPath := "file.txt"
	content := "content"
	_ = os.WriteFile(filepath.Join(wsDir, relPath), []byte(content), 0644)
	targetSHA := createTestBlob(t, store, taskID, []byte(content))
	snap.Files[relPath] = task.FileSnapshotRecord{RelPath: relPath, State: task.StatePreserved, SHA256: targetSHA, Size: int64(len(content)), Mode: 0644}

	actions := []task.RollbackAction{
		{Path: relPath, Op: task.OpRestoreFile, Classification: task.ActionClassificationSafe, CurrentSHA256: sha256String(content), TargetSHA256: targetSHA, SnapshotSHA256: targetSHA, CurrentSize: int64(len(content)), CurrentMode: 0644},
	}
	stageTestPlan(t, wsDir, store, snap, lock, taskID, snapID, actions)

	// 1. Nil lock
	_, err := task.ApplyWorkspaceRollback(context.Background(), taskID, wsDir, store, task.ApplyWorkspaceOptions{
		TaskLock: nil,
	})
	if !errors.Is(err, task.ErrTaskLocked) {
		t.Fatalf("expected ErrTaskLocked for nil lock, got: %v", err)
	}

	// 2. Lock for different task ID
	otherLock, otherErr := store.TryAcquireLock("task-other-id")
	if otherErr != nil {
		t.Fatal(otherErr)
	}
	defer otherLock.Release()

	_, err = task.ApplyWorkspaceRollback(context.Background(), taskID, wsDir, store, task.ApplyWorkspaceOptions{
		TaskLock: otherLock,
	})
	if !errors.Is(err, task.ErrTaskLocked) {
		t.Fatalf("expected ErrTaskLocked for foreign task lock, got: %v", err)
	}

	// 3. Released lock
	releasedLock, err := store.TryAcquireLock("task-released")
	if err != nil {
		t.Fatal(err)
	}
	_ = releasedLock.Release()

	_, err = task.ApplyWorkspaceRollback(context.Background(), "task-released", wsDir, store, task.ApplyWorkspaceOptions{
		TaskLock: releasedLock,
	})
	if !errors.Is(err, task.ErrTaskLocked) {
		t.Fatalf("expected ErrTaskLocked for released lock, got: %v", err)
	}
}

// 10. Partial application stopping without destructive unwind.
func TestApply_PartialApplication_StoppingWithoutDestructiveUnwind(t *testing.T) {
	taskID := "task-apply-partial"
	snapID := "snap-apply-partial"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	// 3 files in alphabetical order: a.txt, b.txt, c.txt
	fileA := "a.txt"
	fileB := "b.txt"
	fileC := "c.txt"

	liveA := "live a"
	liveB := "live b"
	liveC := "live c"
	_ = os.WriteFile(filepath.Join(wsDir, fileA), []byte(liveA), 0644)
	_ = os.WriteFile(filepath.Join(wsDir, fileB), []byte(liveB), 0644)
	_ = os.WriteFile(filepath.Join(wsDir, fileC), []byte(liveC), 0644)

	targetA := "target a restored"
	targetB := "target b restored"
	targetC := "target c restored"
	targetSHAA := createTestBlob(t, store, taskID, []byte(targetA))
	targetSHAB := createTestBlob(t, store, taskID, []byte(targetB))
	targetSHAC := createTestBlob(t, store, taskID, []byte(targetC))

	snap.Files[fileA] = task.FileSnapshotRecord{RelPath: fileA, State: task.StatePreserved, SHA256: targetSHAA, Size: int64(len(targetA)), Mode: 0644}
	snap.Files[fileB] = task.FileSnapshotRecord{RelPath: fileB, State: task.StatePreserved, SHA256: targetSHAB, Size: int64(len(targetB)), Mode: 0644}
	snap.Files[fileC] = task.FileSnapshotRecord{RelPath: fileC, State: task.StatePreserved, SHA256: targetSHAC, Size: int64(len(targetC)), Mode: 0644}

	actions := []task.RollbackAction{
		{Path: fileA, Op: task.OpRestoreFile, Classification: task.ActionClassificationSafe, CurrentSHA256: sha256String(liveA), TargetSHA256: targetSHAA, SnapshotSHA256: targetSHAA, CurrentSize: int64(len(liveA)), CurrentMode: 0644},
		{Path: fileB, Op: task.OpRestoreFile, Classification: task.ActionClassificationSafe, CurrentSHA256: sha256String(liveB), TargetSHA256: targetSHAB, SnapshotSHA256: targetSHAB, CurrentSize: int64(len(liveB)), CurrentMode: 0644},
		{Path: fileC, Op: task.OpRestoreFile, Classification: task.ActionClassificationSafe, CurrentSHA256: sha256String(liveC), TargetSHA256: targetSHAC, SnapshotSHA256: targetSHAC, CurrentSize: int64(len(liveC)), CurrentMode: 0644},
	}

	stageTestPlan(t, wsDir, store, snap, lock, taskID, snapID, actions)

	// Modify b.txt externally before apply so that applying b.txt triggers a conflict
	modifiedB := "modified b by user"
	_ = os.WriteFile(filepath.Join(wsDir, fileB), []byte(modifiedB), 0644)

	// Apply must stop and fail when it reaches b.txt
	_, err := task.ApplyWorkspaceRollback(context.Background(), taskID, wsDir, store, task.ApplyWorkspaceOptions{
		TaskLock: lock,
	})
	if !errors.Is(err, task.ErrRollbackConflict) {
		t.Fatalf("expected ErrRollbackConflict on b.txt, got: %v", err)
	}

	// VERIFY NON-DESTRUCTIVE PARTIAL STATE:
	// 1. fileA was applied and MUST REMAIN at targetA (no destructive unwind!)
	dataA, err := os.ReadFile(filepath.Join(wsDir, fileA))
	if err != nil {
		t.Fatal(err)
	}
	if string(dataA) != targetA {
		t.Fatalf("fileA was destructively unwound! expected %q, got %q", targetA, string(dataA))
	}

	// 2. fileB was conflicting and MUST REMAIN at modifiedB (user edits preserved)
	dataB, err := os.ReadFile(filepath.Join(wsDir, fileB))
	if err != nil {
		t.Fatal(err)
	}
	if string(dataB) != modifiedB {
		t.Fatalf("fileB was overwritten! expected %q, got %q", modifiedB, string(dataB))
	}

	// 3. fileC was never reached and MUST REMAIN at liveC
	dataC, err := os.ReadFile(filepath.Join(wsDir, fileC))
	if err != nil {
		t.Fatal(err)
	}
	if string(dataC) != liveC {
		t.Fatalf("fileC was mutated! expected %q, got %q", liveC, string(dataC))
	}

	// 4. Journal on disk reflects partial application state:
	diskJournal, err := store.LoadJournal(taskID)
	if err != nil {
		t.Fatal(err)
	}
	if diskJournal.State != task.JournalStateApplyingWorkspace {
		t.Fatalf("expected JournalStateApplyingWorkspace, got %s", diskJournal.State)
	}

	for _, item := range diskJournal.Items {
		switch item.Path {
		case fileA:
			if item.State != task.ItemApplied {
				t.Fatalf("expected fileA ItemApplied, got %s", item.State)
			}
			if item.AppliedAt == nil {
				t.Fatal("expected non-nil AppliedAt for fileA")
			}
		case fileB:
			if item.State == task.ItemApplied {
				t.Fatal("fileB should not be ItemApplied")
			}
			if item.Error == "" {
				t.Fatal("expected non-empty Error for fileB")
			}
		case fileC:
			if item.State == task.ItemApplied {
				t.Fatal("fileC should not be ItemApplied")
			}
		}
	}
}

// 11. Chmod failure in OpRestoreFile aborts before publishing and cleans up temp file.
func TestApply_OpRestoreFile_ChmodFailure_AbortsWithoutPublishing(t *testing.T) {
	taskID := "task-apply-restore-chmod-fail"
	snapID := "snap-apply-restore-chmod-fail"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	relPath := "restore_chmod.txt"
	liveContent := "original live content before chmod failure"
	liveSHA := sha256String(liveContent)
	fullPath := filepath.Join(wsDir, relPath)
	if err := os.WriteFile(fullPath, []byte(liveContent), 0644); err != nil {
		t.Fatal(err)
	}

	targetContent := "target content"
	targetSHA := createTestBlob(t, store, taskID, []byte(targetContent))

	snap.Files[relPath] = task.FileSnapshotRecord{
		RelPath: relPath,
		State:   task.StatePreserved,
		SHA256:  targetSHA,
		Size:    int64(len(targetContent)),
		Mode:    0644,
	}

	actions := []task.RollbackAction{
		{
			Path:           relPath,
			Op:             task.OpRestoreFile,
			Classification: task.ActionClassificationSafe,
			CurrentSHA256:  liveSHA,
			TargetSHA256:   targetSHA,
			SnapshotSHA256: targetSHA,
			CurrentSize:    int64(len(liveContent)),
			CurrentMode:    0644,
		},
	}

	stageTestPlan(t, wsDir, store, snap, lock, taskID, snapID, actions)

	simulatedErr := errors.New("simulated chmod permission failure")
	beforeItemApplyCalled := false
	hooks := task.ApplyWorkspaceHooks{
		Chmod: func(name string, mode os.FileMode) error {
			return simulatedErr
		},
		BeforeItemApply: func(item *task.RollbackJournalItem, tmpPath, livePath string) {
			beforeItemApplyCalled = true
		},
	}

	_, err := task.ApplyWorkspaceRollback(context.Background(), taskID, wsDir, store, task.ApplyWorkspaceOptions{
		TaskLock: lock,
		Hooks:    hooks,
	})
	if err == nil || !strings.Contains(err.Error(), "simulated chmod permission failure") {
		t.Fatalf("expected simulated chmod error, got: %v", err)
	}

	// 1. Publication hook must NOT have been called
	if beforeItemApplyCalled {
		t.Fatal("BeforeItemApply was called despite chmod failure!")
	}

	// 2. Live destination file MUST remain unchanged
	data, err := os.ReadFile(fullPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != liveContent {
		t.Fatalf("live file was modified! expected %q, got %q", liveContent, string(data))
	}

	// 3. Temporary file must be cleaned up
	entries, err := os.ReadDir(wsDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".tmp-apply-") {
			t.Fatalf("orphaned temporary file found: %s", entry.Name())
		}
	}

	// 4. Backup preserved
	rbDir, _ := store.RollbackDir(taskID)
	backupPath := filepath.Join(rbDir, "backup", filepath.FromSlash(relPath))
	backupBytes, err := os.ReadFile(backupPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(backupBytes) != liveContent {
		t.Fatalf("backup bytes altered: expected %q, got %q", liveContent, string(backupBytes))
	}

	// 5. Journal on disk records error and item is not applied
	diskJournal, err := store.LoadJournal(taskID)
	if err != nil {
		t.Fatal(err)
	}
	if diskJournal.Items[0].State == task.ItemApplied {
		t.Fatal("item should not be ItemApplied")
	}
	if diskJournal.Items[0].Error == "" {
		t.Fatal("expected item.Error to be recorded on disk")
	}
}

// 12. Chmod failure in OpRecreateFile aborts before publishing and preserves absence.
func TestApply_OpRecreateFile_ChmodFailure_AbortsWithoutPublishing(t *testing.T) {
	taskID := "task-apply-recreate-chmod-fail"
	snapID := "snap-apply-recreate-chmod-fail"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	relPath := "recreate_chmod.txt"
	fullPath := filepath.Join(wsDir, relPath)

	targetContent := "target content to recreate"
	targetSHA := createTestBlob(t, store, taskID, []byte(targetContent))

	snap.Files[relPath] = task.FileSnapshotRecord{
		RelPath: relPath,
		State:   task.StatePreserved,
		SHA256:  targetSHA,
		Size:    int64(len(targetContent)),
		Mode:    0644,
	}

	actions := []task.RollbackAction{
		{
			Path:           relPath,
			Op:             task.OpRecreateFile,
			Classification: task.ActionClassificationSafe,
			TargetSHA256:   targetSHA,
			SnapshotSHA256: targetSHA,
			DiskExists:     false,
		},
	}

	stageTestPlan(t, wsDir, store, snap, lock, taskID, snapID, actions)

	simulatedErr := errors.New("simulated chmod recreate failure")
	beforeItemApplyCalled := false
	hooks := task.ApplyWorkspaceHooks{
		Chmod: func(name string, mode os.FileMode) error {
			return simulatedErr
		},
		BeforeItemApply: func(item *task.RollbackJournalItem, tmpPath, livePath string) {
			beforeItemApplyCalled = true
		},
	}

	_, err := task.ApplyWorkspaceRollback(context.Background(), taskID, wsDir, store, task.ApplyWorkspaceOptions{
		TaskLock: lock,
		Hooks:    hooks,
	})
	if err == nil || !strings.Contains(err.Error(), "simulated chmod recreate failure") {
		t.Fatalf("expected simulated chmod error, got: %v", err)
	}

	// 1. Publication hook must NOT have been called
	if beforeItemApplyCalled {
		t.Fatal("BeforeItemApply was called despite chmod failure!")
	}

	// 2. Destination file MUST remain absent
	if _, err := os.Stat(fullPath); !os.IsNotExist(err) {
		t.Fatalf("recreate destination exists despite chmod failure! err: %v", err)
	}

	// 3. Temporary file must be cleaned up
	entries, err := os.ReadDir(wsDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".tmp-recreate-") {
			t.Fatalf("orphaned temporary file found: %s", entry.Name())
		}
	}

	// 4. Journal on disk records error and item is not applied
	diskJournal, err := store.LoadJournal(taskID)
	if err != nil {
		t.Fatal(err)
	}
	if diskJournal.Items[0].State == task.ItemApplied {
		t.Fatal("item should not be ItemApplied")
	}
	if diskJournal.Items[0].Error == "" {
		t.Fatal("expected item.Error to be recorded on disk")
	}
}

// 13. OpQuarantineFile rejects missing, invalid, or escaping QuarantineRelPath before mutation.
func TestApply_OpQuarantineFile_MissingOrInvalidPath_RejectsBeforeMutation(t *testing.T) {
	testCases := []struct {
		name        string
		tamperPath  string
		expectedErr string
	}{
		{
			name:        "empty_path",
			tamperPath:  "",
			expectedErr: "missing quarantine relative path",
		},
		{
			name:        "escaping_traversal",
			tamperPath:  "quarantined/../outside.txt",
			expectedErr: "invalid quarantine path",
		},
		{
			name:        "wrong_prefix",
			tamperPath:  "staging/agent_created.txt",
			expectedErr: "invalid quarantine path",
		},
		{
			name:        "path_mismatch",
			tamperPath:  "quarantined/other_file.txt",
			expectedErr: "invalid quarantine path",
		},
		{
			name:        "backslash_separator",
			tamperPath:  "quarantined\\agent_created.txt",
			expectedErr: "invalid quarantine path",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			taskID := fmt.Sprintf("task-apply-q-invalid-%s", tc.name)
			snapID := fmt.Sprintf("snap-apply-q-invalid-%s", tc.name)
			wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
			defer lock.Release()

			relPath := "agent_created.txt"
			liveContent := "agent generated live file content"
			liveSHA := sha256String(liveContent)
			fullPath := filepath.Join(wsDir, relPath)
			if err := os.WriteFile(fullPath, []byte(liveContent), 0644); err != nil {
				t.Fatal(err)
			}

			actions := []task.RollbackAction{
				{
					Path:           relPath,
					Op:             task.OpQuarantineFile,
					Classification: task.ActionClassificationSafe,
					CurrentSHA256:  liveSHA,
					CurrentSize:    int64(len(liveContent)),
					CurrentMode:    0644,
					DiskExists:     true,
				},
			}

			stageTestPlan(t, wsDir, store, snap, lock, taskID, snapID, actions)

			// Tamper directly with the persisted journal.json on disk to simulate corrupt / invalid path
			rbDir, err := store.RollbackDir(taskID)
			if err != nil {
				t.Fatal(err)
			}
			journalPath := filepath.Join(rbDir, "journal.json")
			data, err := os.ReadFile(journalPath)
			if err != nil {
				t.Fatal(err)
			}
			var j task.RollbackJournal
			if err := json.Unmarshal(data, &j); err != nil {
				t.Fatal(err)
			}
			j.Items[0].QuarantineRelPath = tc.tamperPath
			tamperedData, err := json.MarshalIndent(j, "", "  ")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(journalPath, tamperedData, 0600); err != nil {
				t.Fatal(err)
			}

			// Apply must reject before mutating any workspace files
			_, err = task.ApplyWorkspaceRollback(context.Background(), taskID, wsDir, store, task.ApplyWorkspaceOptions{
				TaskLock: lock,
			})
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.expectedErr)
			}
			if !strings.Contains(err.Error(), tc.expectedErr) {
				t.Fatalf("expected error containing %q, got: %v", tc.expectedErr, err)
			}

			// 1. Live workspace file must still exist and be completely untouched
			liveBytes, err := os.ReadFile(fullPath)
			if err != nil {
				t.Fatalf("live file disappeared: %v", err)
			}
			if string(liveBytes) != liveContent {
				t.Fatalf("live file was mutated! expected %q, got %q", liveContent, string(liveBytes))
			}

			// 2. Backup blob must remain intact
			backupPath := filepath.Join(rbDir, "backup", relPath)
			backupBytes, err := os.ReadFile(backupPath)
			if err != nil {
				t.Fatalf("backup file missing: %v", err)
			}
			if string(backupBytes) != liveContent {
				t.Fatalf("backup bytes altered: expected %q, got %q", liveContent, string(backupBytes))
			}

			// 3. Quarantine holding destination must NOT exist
			quarantinePath := filepath.Join(rbDir, "quarantined", relPath)
			if _, err := os.Stat(quarantinePath); !os.IsNotExist(err) {
				t.Fatalf("quarantine destination exists despite rejection: %s", quarantinePath)
			}
		})
	}
}

// 14. OpQuarantineFile relocates to the exact persisted QuarantineRelPath.
func TestApply_OpQuarantineFile_MatchesPersistedPath(t *testing.T) {
	taskID := "task-apply-q-exact-path"
	snapID := "snap-apply-q-exact-path"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	relPath := "deeply/nested/dir/created_file.txt"
	fullPath := filepath.Join(wsDir, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(fullPath), 0700); err != nil {
		t.Fatal(err)
	}

	liveContent := "nested file content to quarantine"
	liveSHA := sha256String(liveContent)
	if err := os.WriteFile(fullPath, []byte(liveContent), 0644); err != nil {
		t.Fatal(err)
	}

	actions := []task.RollbackAction{
		{
			Path:           relPath,
			Op:             task.OpQuarantineFile,
			Classification: task.ActionClassificationSafe,
			CurrentSHA256:  liveSHA,
			CurrentSize:    int64(len(liveContent)),
			CurrentMode:    0644,
			DiskExists:     true,
		},
	}

	stagedJournal := stageTestPlan(t, wsDir, store, snap, lock, taskID, snapID, actions)

	expectedRelPath := "quarantined/" + relPath
	if stagedJournal.Items[0].QuarantineRelPath != expectedRelPath {
		t.Fatalf("staged journal QuarantineRelPath: expected %q, got %q", expectedRelPath, stagedJournal.Items[0].QuarantineRelPath)
	}

	appliedJournal, err := task.ApplyWorkspaceRollback(context.Background(), taskID, wsDir, store, task.ApplyWorkspaceOptions{
		TaskLock: lock,
	})
	if err != nil {
		t.Fatalf("ApplyWorkspaceRollback failed: %v", err)
	}

	if appliedJournal.State != task.JournalStateWorkspaceApplied {
		t.Fatalf("expected journal state %s, got %s", task.JournalStateWorkspaceApplied, appliedJournal.State)
	}
	if appliedJournal.Items[0].QuarantineRelPath != expectedRelPath {
		t.Fatalf("applied journal QuarantineRelPath: expected %q, got %q", expectedRelPath, appliedJournal.Items[0].QuarantineRelPath)
	}

	// 1. Live workspace file must be absent
	if _, err := os.Stat(fullPath); !os.IsNotExist(err) {
		t.Fatalf("live file still exists: %s", fullPath)
	}

	// 2. Quarantine destination on disk must match exactly
	rbDir, _ := store.RollbackDir(taskID)
	quarantineDest := filepath.Join(rbDir, filepath.FromSlash(expectedRelPath))
	data, err := os.ReadFile(quarantineDest)
	if err != nil {
		t.Fatalf("failed reading quarantine destination: %v", err)
	}
	if string(data) != liveContent {
		t.Fatalf("quarantine destination content mismatch: expected %q, got %q", liveContent, string(data))
	}

	// 3. Backup must still be preserved
	backupPath := filepath.Join(rbDir, "backup", filepath.FromSlash(relPath))
	backupData, err := os.ReadFile(backupPath)
	if err != nil {
		t.Fatalf("backup missing: %v", err)
	}
	if string(backupData) != liveContent {
		t.Fatalf("backup content altered: expected %q, got %q", liveContent, string(backupData))
	}

	// 4. Reloaded journal on disk confirms durability
	diskJournal, err := store.LoadJournal(taskID)
	if err != nil {
		t.Fatalf("LoadJournal failed: %v", err)
	}
	if diskJournal.Items[0].QuarantineRelPath != expectedRelPath {
		t.Fatalf("disk journal QuarantineRelPath: expected %q, got %q", expectedRelPath, diskJournal.Items[0].QuarantineRelPath)
	}
}

// 15. Non-quarantine operations are unaffected by QuarantineRelPath invariants.
func TestApply_NonQuarantineOperations_Unaffected(t *testing.T) {
	taskID := "task-apply-mixed-ops"
	snapID := "snap-apply-mixed-ops"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	// 1. Restore file
	restorePath := "restore.txt"
	restoreLive := "restore live modified"
	restoreLiveSHA := sha256String(restoreLive)
	restoreTarget := "restore target baseline"
	restoreTargetSHA := createTestBlob(t, store, taskID, []byte(restoreTarget))
	if err := os.WriteFile(filepath.Join(wsDir, restorePath), []byte(restoreLive), 0644); err != nil {
		t.Fatal(err)
	}
	snap.Files[restorePath] = task.FileSnapshotRecord{
		RelPath: restorePath,
		State:   task.StatePreserved,
		SHA256:  restoreTargetSHA,
		Size:    int64(len(restoreTarget)),
		Mode:    0644,
	}

	// 2. Recreate file
	recreatePath := "recreate.txt"
	recreateTarget := "recreate target content"
	recreateTargetSHA := createTestBlob(t, store, taskID, []byte(recreateTarget))
	snap.Files[recreatePath] = task.FileSnapshotRecord{
		RelPath: recreatePath,
		State:   task.StatePreserved,
		SHA256:  recreateTargetSHA,
		Size:    int64(len(recreateTarget)),
		Mode:    0644,
	}

	// 3. Quarantine file
	quarantinePath := "quarantine.txt"
	quarantineContent := "agent created file content"
	quarantineSHA := sha256String(quarantineContent)
	if err := os.WriteFile(filepath.Join(wsDir, quarantinePath), []byte(quarantineContent), 0644); err != nil {
		t.Fatal(err)
	}

	// 4. Noop file
	noopPath := "noop.txt"
	noopContent := "already at baseline"
	noopSHA := sha256String(noopContent)
	if err := os.WriteFile(filepath.Join(wsDir, noopPath), []byte(noopContent), 0644); err != nil {
		t.Fatal(err)
	}
	snap.Files[noopPath] = task.FileSnapshotRecord{
		RelPath: noopPath,
		State:   task.StatePreserved,
		SHA256:  noopSHA,
		Size:    int64(len(noopContent)),
		Mode:    0644,
	}

	actions := []task.RollbackAction{
		{
			Path:           restorePath,
			Op:             task.OpRestoreFile,
			Classification: task.ActionClassificationSafe,
			CurrentSHA256:  restoreLiveSHA,
			TargetSHA256:   restoreTargetSHA,
			SnapshotSHA256: restoreTargetSHA,
			CurrentSize:    int64(len(restoreLive)),
			CurrentMode:    0644,
			DiskExists:     true,
		},
		{
			Path:           recreatePath,
			Op:             task.OpRecreateFile,
			Classification: task.ActionClassificationSafe,
			TargetSHA256:   recreateTargetSHA,
			SnapshotSHA256: recreateTargetSHA,
			DiskExists:     false,
		},
		{
			Path:           quarantinePath,
			Op:             task.OpQuarantineFile,
			Classification: task.ActionClassificationSafe,
			CurrentSHA256:  quarantineSHA,
			CurrentSize:    int64(len(quarantineContent)),
			CurrentMode:    0644,
			DiskExists:     true,
		},
		{
			Path:           noopPath,
			Op:             task.OpNoop,
			Classification: task.ActionClassificationSafe,
			CurrentSHA256:  noopSHA,
			TargetSHA256:   noopSHA,
			SnapshotSHA256: noopSHA,
			CurrentSize:    int64(len(noopContent)),
			CurrentMode:    0644,
			DiskExists:     true,
		},
	}

	stagedJournal := stageTestPlan(t, wsDir, store, snap, lock, taskID, snapID, actions)

	// In staged journal: non-quarantine items must NOT have QuarantineRelPath
	for _, item := range stagedJournal.Items {
		if item.Op == task.OpQuarantineFile {
			if item.QuarantineRelPath != "quarantined/"+quarantinePath {
				t.Fatalf("expected quarantine rel path for %s, got %q", item.Path, item.QuarantineRelPath)
			}
		} else {
			if item.QuarantineRelPath != "" {
				t.Fatalf("non-quarantine item %s has unexpected QuarantineRelPath: %q", item.Path, item.QuarantineRelPath)
			}
		}
	}

	appliedJournal, err := task.ApplyWorkspaceRollback(context.Background(), taskID, wsDir, store, task.ApplyWorkspaceOptions{
		TaskLock: lock,
	})
	if err != nil {
		t.Fatalf("ApplyWorkspaceRollback failed: %v", err)
	}

	if appliedJournal.State != task.JournalStateWorkspaceApplied {
		t.Fatalf("expected JournalStateWorkspaceApplied, got %s", appliedJournal.State)
	}

	// Verify all items reached ItemApplied
	for _, item := range appliedJournal.Items {
		if item.State != task.ItemApplied {
			t.Errorf("expected item %s to be ItemApplied, got %s", item.Path, item.State)
		}
	}

	// Verify workspace files
	// 1. restore.txt matches baseline
	data, err := os.ReadFile(filepath.Join(wsDir, restorePath))
	if err != nil || string(data) != restoreTarget {
		t.Errorf("restore file content mismatch: err=%v, content=%q", err, string(data))
	}

	// 2. recreate.txt exists with target
	data, err = os.ReadFile(filepath.Join(wsDir, recreatePath))
	if err != nil || string(data) != recreateTarget {
		t.Errorf("recreate file content mismatch: err=%v, content=%q", err, string(data))
	}

	// 3. quarantine.txt absent from workspace
	if _, err := os.Stat(filepath.Join(wsDir, quarantinePath)); !os.IsNotExist(err) {
		t.Errorf("quarantine file still present in workspace")
	}

	// 4. noop.txt untouched
	data, err = os.ReadFile(filepath.Join(wsDir, noopPath))
	if err != nil || string(data) != noopContent {
		t.Errorf("noop file content mismatch: err=%v, content=%q", err, string(data))
	}
}
