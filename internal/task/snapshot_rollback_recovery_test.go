package task_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"forcefield/internal/task"
)

// 1. Recovery from ApplyingWorkspace with all items unapplied.
func TestRecovery_ApplyingWorkspace_AllItemsUnapplied(t *testing.T) {
	taskID := "task-recov-all-unapplied"
	snapID := "snap-recov-all-unapplied"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	// 1. Restore item
	restoreFile := "restore.txt"
	restoreLive := "original live content"
	restoreLiveSHA := sha256String(restoreLive)
	restoreTarget := "target restored baseline"
	restoreTargetSHA := createTestBlob(t, store, taskID, []byte(restoreTarget))
	if err := os.WriteFile(filepath.Join(wsDir, restoreFile), []byte(restoreLive), 0644); err != nil {
		t.Fatal(err)
	}
	snap.Files[restoreFile] = task.FileSnapshotRecord{
		RelPath: restoreFile,
		State:   task.StatePreserved,
		SHA256:  restoreTargetSHA,
		Size:    int64(len(restoreTarget)),
		Mode:    0644,
	}

	// 2. Recreate item
	recreateFile := "recreate.txt"
	recreateTarget := "target recreated baseline"
	recreateTargetSHA := createTestBlob(t, store, taskID, []byte(recreateTarget))
	snap.Files[recreateFile] = task.FileSnapshotRecord{
		RelPath: recreateFile,
		State:   task.StatePreserved,
		SHA256:  recreateTargetSHA,
		Size:    int64(len(recreateTarget)),
		Mode:    0644,
	}

	actions := []task.RollbackAction{
		{
			Path:           restoreFile,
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
			Path:           recreateFile,
			Op:             task.OpRecreateFile,
			Classification: task.ActionClassificationSafe,
			TargetSHA256:   recreateTargetSHA,
			SnapshotSHA256: recreateTargetSHA,
			DiskExists:     false,
		},
	}

	stagedJournal := stageTestPlan(t, wsDir, store, snap, lock, taskID, snapID, actions)

	// Simulate crash: journal state was persisted as ApplyingWorkspace before any items applied
	stagedJournal.State = task.JournalStateApplyingWorkspace
	stagedJournal.UpdatedAt = time.Now()
	if err := store.SaveJournal(stagedJournal); err != nil {
		t.Fatal(err)
	}

	// Recovery run
	appliedJournal, err := task.ApplyWorkspaceRollback(context.Background(), taskID, wsDir, store, task.ApplyWorkspaceOptions{
		TaskLock: lock,
	})
	if err != nil {
		t.Fatalf("recovery failed: %v", err)
	}

	if appliedJournal.State != task.JournalStateWorkspaceApplied {
		t.Fatalf("expected JournalStateWorkspaceApplied, got %s", appliedJournal.State)
	}

	// Both files must be applied
	dataRestore, err := os.ReadFile(filepath.Join(wsDir, restoreFile))
	if err != nil || string(dataRestore) != restoreTarget {
		t.Fatalf("restore file mismatch: expected %q, got %q", restoreTarget, string(dataRestore))
	}
	dataRecreate, err := os.ReadFile(filepath.Join(wsDir, recreateFile))
	if err != nil || string(dataRecreate) != recreateTarget {
		t.Fatalf("recreate file mismatch: expected %q, got %q", recreateTarget, string(dataRecreate))
	}
}

// 2. Recovery with a mixture of already-applied and unapplied items.
func TestRecovery_ApplyingWorkspace_MixtureOfAppliedAndUnapplied(t *testing.T) {
	taskID := "task-recov-mixed"
	snapID := "snap-recov-mixed"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	// Item 1: Restore (already applied before crash)
	file1 := "file1.txt"
	target1 := "target content 1"
	target1SHA := createTestBlob(t, store, taskID, []byte(target1))
	snap.Files[file1] = task.FileSnapshotRecord{
		RelPath: file1,
		State:   task.StatePreserved,
		SHA256:  target1SHA,
		Size:    int64(len(target1)),
		Mode:    0644,
	}

	// Item 2: Recreate (unapplied, absent from workspace)
	file2 := "file2.txt"
	target2 := "target content 2"
	target2SHA := createTestBlob(t, store, taskID, []byte(target2))
	snap.Files[file2] = task.FileSnapshotRecord{
		RelPath: file2,
		State:   task.StatePreserved,
		SHA256:  target2SHA,
		Size:    int64(len(target2)),
		Mode:    0644,
	}

	actions := []task.RollbackAction{
		{
			Path:           file1,
			Op:             task.OpRestoreFile,
			Classification: task.ActionClassificationSafe,
			CurrentSHA256:  sha256String("old live 1"),
			TargetSHA256:   target1SHA,
			SnapshotSHA256: target1SHA,
			CurrentSize:    10,
			CurrentMode:    0644,
			DiskExists:     true,
		},
		{
			Path:           file2,
			Op:             task.OpRecreateFile,
			Classification: task.ActionClassificationSafe,
			TargetSHA256:   target2SHA,
			SnapshotSHA256: target2SHA,
			DiskExists:     false,
		},
	}

	// Pre-create file1 in workspace with old content so staging backs it up
	if err := os.WriteFile(filepath.Join(wsDir, file1), []byte("old live 1"), 0644); err != nil {
		t.Fatal(err)
	}

	stagedJournal := stageTestPlan(t, wsDir, store, snap, lock, taskID, snapID, actions)

	// Simulate crash: file1 was applied to target1 and checkpointed in journal
	if err := os.WriteFile(filepath.Join(wsDir, file1), []byte(target1), 0644); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Add(-1 * time.Minute)
	stagedJournal.State = task.JournalStateApplyingWorkspace
	stagedJournal.Items[0].State = task.ItemApplied
	stagedJournal.Items[0].AppliedAt = &now
	if err := store.SaveJournal(stagedJournal); err != nil {
		t.Fatal(err)
	}

	// Run recovery
	appliedJournal, err := task.ApplyWorkspaceRollback(context.Background(), taskID, wsDir, store, task.ApplyWorkspaceOptions{
		TaskLock: lock,
	})
	if err != nil {
		t.Fatalf("recovery failed: %v", err)
	}

	if appliedJournal.State != task.JournalStateWorkspaceApplied {
		t.Fatalf("expected JournalStateWorkspaceApplied, got %s", appliedJournal.State)
	}

	// file1 must still be target1 and file2 must now be recreated at target2
	d1, _ := os.ReadFile(filepath.Join(wsDir, file1))
	if string(d1) != target1 {
		t.Fatalf("file1 content mismatch: expected %q, got %q", target1, string(d1))
	}
	d2, _ := os.ReadFile(filepath.Join(wsDir, file2))
	if string(d2) != target2 {
		t.Fatalf("file2 content mismatch: expected %q, got %q", target2, string(d2))
	}
}

// 3. Recovery when an operation completed on disk but its journal checkpoint was not persisted.
func TestRecovery_CompletedOperationWithoutJournalCheckpoint(t *testing.T) {
	taskID := "task-recov-no-checkpoint"
	snapID := "snap-recov-no-checkpoint"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	file1 := "completed_uncheckpointed.txt"
	liveContent := "old content"
	targetContent := "target content after atomic publication"
	targetSHA := createTestBlob(t, store, taskID, []byte(targetContent))

	if err := os.WriteFile(filepath.Join(wsDir, file1), []byte(liveContent), 0644); err != nil {
		t.Fatal(err)
	}
	snap.Files[file1] = task.FileSnapshotRecord{
		RelPath: file1,
		State:   task.StatePreserved,
		SHA256:  targetSHA,
		Size:    int64(len(targetContent)),
		Mode:    0644,
	}

	actions := []task.RollbackAction{
		{
			Path:           file1,
			Op:             task.OpRestoreFile,
			Classification: task.ActionClassificationSafe,
			CurrentSHA256:  sha256String(liveContent),
			TargetSHA256:   targetSHA,
			SnapshotSHA256: targetSHA,
			CurrentSize:    int64(len(liveContent)),
			CurrentMode:    0644,
			DiskExists:     true,
		},
	}

	stagedJournal := stageTestPlan(t, wsDir, store, snap, lock, taskID, snapID, actions)

	// Simulate crash: atomic replace succeeded on disk (live file has targetContent),
	// but journal on disk still has ItemStaged and ApplyingWorkspace state!
	if err := os.WriteFile(filepath.Join(wsDir, file1), []byte(targetContent), 0644); err != nil {
		t.Fatal(err)
	}
	stagedJournal.State = task.JournalStateApplyingWorkspace
	stagedJournal.Items[0].State = task.ItemStaged // Uncheckpointed!
	if err := store.SaveJournal(stagedJournal); err != nil {
		t.Fatal(err)
	}

	appliedJournal, err := task.ApplyWorkspaceRollback(context.Background(), taskID, wsDir, store, task.ApplyWorkspaceOptions{
		TaskLock: lock,
	})
	if err != nil {
		t.Fatalf("recovery failed: %v", err)
	}

	if appliedJournal.State != task.JournalStateWorkspaceApplied {
		t.Fatalf("expected JournalStateWorkspaceApplied, got %s", appliedJournal.State)
	}
	if appliedJournal.Items[0].State != task.ItemApplied {
		t.Fatalf("expected item to be reconciled to ItemApplied, got %s", appliedJournal.Items[0].State)
	}
	if appliedJournal.Items[0].AppliedAt == nil {
		t.Fatal("expected AppliedAt to be set upon reconciling completed operation")
	}

	// Live content must remain targetContent
	data, _ := os.ReadFile(filepath.Join(wsDir, file1))
	if string(data) != targetContent {
		t.Fatalf("content altered: expected %q, got %q", targetContent, string(data))
	}
}

// 4. Recovery with non-empty item.Error halts without automatic retry.
func TestRecovery_NonEmptyItemError_HaltsRetry(t *testing.T) {
	taskID := "task-recov-item-error"
	snapID := "snap-recov-item-error"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	file1 := "error_item.txt"
	liveContent := "pre-rollback content"
	targetContent := "target content"
	targetSHA := createTestBlob(t, store, taskID, []byte(targetContent))

	if err := os.WriteFile(filepath.Join(wsDir, file1), []byte(liveContent), 0644); err != nil {
		t.Fatal(err)
	}
	snap.Files[file1] = task.FileSnapshotRecord{
		RelPath: file1,
		State:   task.StatePreserved,
		SHA256:  targetSHA,
		Size:    int64(len(targetContent)),
		Mode:    0644,
	}

	actions := []task.RollbackAction{
		{
			Path:           file1,
			Op:             task.OpRestoreFile,
			Classification: task.ActionClassificationSafe,
			CurrentSHA256:  sha256String(liveContent),
			TargetSHA256:   targetSHA,
			SnapshotSHA256: targetSHA,
			CurrentSize:    int64(len(liveContent)),
			CurrentMode:    0644,
			DiskExists:     true,
		},
	}

	stagedJournal := stageTestPlan(t, wsDir, store, snap, lock, taskID, snapID, actions)

	// Persist an in-flight error on the unapplied item
	stagedJournal.State = task.JournalStateApplyingWorkspace
	stagedJournal.Items[0].Error = "simulated permission failure"
	if err := store.SaveJournal(stagedJournal); err != nil {
		t.Fatal(err)
	}

	// Recovery must halt and disallow retry
	_, err := task.ApplyWorkspaceRollback(context.Background(), taskID, wsDir, store, task.ApplyWorkspaceOptions{
		TaskLock: lock,
	})
	if err == nil || !errors.Is(err, task.ErrRollbackConflict) {
		t.Fatalf("expected ErrRollbackConflict on unapplied item with error, got: %v", err)
	}
	if !strings.Contains(err.Error(), "simulated permission failure") {
		t.Fatalf("expected persisted error message in conflict, got: %v", err)
	}

	// File on disk must remain untouched
	data, _ := os.ReadFile(filepath.Join(wsDir, file1))
	if string(data) != liveContent {
		t.Fatalf("live file was modified despite halt: expected %q, got %q", liveContent, string(data))
	}
}

// 5. Recovery with ItemFailed fails closed.
func TestRecovery_ItemFailed_FailsClosed(t *testing.T) {
	taskID := "task-recov-item-failed"
	snapID := "snap-recov-item-failed"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	file1 := "failed_item.txt"
	liveContent := "live content"
	targetContent := "target content"
	targetSHA := createTestBlob(t, store, taskID, []byte(targetContent))

	if err := os.WriteFile(filepath.Join(wsDir, file1), []byte(liveContent), 0644); err != nil {
		t.Fatal(err)
	}
	snap.Files[file1] = task.FileSnapshotRecord{
		RelPath: file1,
		State:   task.StatePreserved,
		SHA256:  targetSHA,
		Size:    int64(len(targetContent)),
		Mode:    0644,
	}

	actions := []task.RollbackAction{
		{
			Path:           file1,
			Op:             task.OpRestoreFile,
			Classification: task.ActionClassificationSafe,
			CurrentSHA256:  sha256String(liveContent),
			TargetSHA256:   targetSHA,
			SnapshotSHA256: targetSHA,
			CurrentSize:    int64(len(liveContent)),
			CurrentMode:    0644,
			DiskExists:     true,
		},
	}

	stagedJournal := stageTestPlan(t, wsDir, store, snap, lock, taskID, snapID, actions)

	// Persist ItemFailed
	stagedJournal.State = task.JournalStateApplyingWorkspace
	stagedJournal.Items[0].State = task.ItemFailed
	stagedJournal.Items[0].Error = "critical hardware failure"
	if err := store.SaveJournal(stagedJournal); err != nil {
		t.Fatal(err)
	}

	_, err := task.ApplyWorkspaceRollback(context.Background(), taskID, wsDir, store, task.ApplyWorkspaceOptions{
		TaskLock: lock,
	})
	if err == nil || !errors.Is(err, task.ErrRollbackConflict) {
		t.Fatalf("expected ErrRollbackConflict on ItemFailed, got: %v", err)
	}
	if !strings.Contains(err.Error(), "failed closed") {
		t.Fatalf("expected 'failed closed' in error, got: %v", err)
	}
}

// 6. Recovery with ambiguous quarantine state halts without guessing.
func TestRecovery_AmbiguousQuarantine_Halts(t *testing.T) {
	taskID := "task-recov-q-ambiguous"
	snapID := "snap-recov-q-ambiguous"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	agentFile := "agent_to_quarantine.txt"
	agentContent := "agent generated bytes"
	agentSHA := sha256String(agentContent)

	if err := os.WriteFile(filepath.Join(wsDir, agentFile), []byte(agentContent), 0644); err != nil {
		t.Fatal(err)
	}

	actions := []task.RollbackAction{
		{
			Path:           agentFile,
			Op:             task.OpQuarantineFile,
			Classification: task.ActionClassificationSafe,
			CurrentSHA256:  agentSHA,
			CurrentSize:    int64(len(agentContent)),
			CurrentMode:    0644,
			DiskExists:     true,
		},
	}

	stagedJournal := stageTestPlan(t, wsDir, store, snap, lock, taskID, snapID, actions)

	// Simulate crash state where BOTH original workspace file and quarantine destination disappeared!
	_ = os.Remove(filepath.Join(wsDir, agentFile))
	rbDir, _ := store.RollbackDir(taskID)
	_ = os.Remove(filepath.Join(rbDir, "quarantined", agentFile))

	stagedJournal.State = task.JournalStateApplyingWorkspace
	if err := store.SaveJournal(stagedJournal); err != nil {
		t.Fatal(err)
	}

	_, err := task.ApplyWorkspaceRollback(context.Background(), taskID, wsDir, store, task.ApplyWorkspaceOptions{
		TaskLock: lock,
	})
	if err == nil || !errors.Is(err, task.ErrRollbackAmbiguous) {
		t.Fatalf("expected ErrRollbackAmbiguous for ambiguous quarantine state, got: %v", err)
	}
}

// 7. Recovery with conflicting file contents or modes halts immediately.
func TestRecovery_ConflictingContentsOrModes_Halts(t *testing.T) {
	taskID := "task-recov-conflict"
	snapID := "snap-recov-conflict"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	file1 := "conflict_file.txt"
	liveContent := "live content"
	targetContent := "target content"
	targetSHA := createTestBlob(t, store, taskID, []byte(targetContent))

	if err := os.WriteFile(filepath.Join(wsDir, file1), []byte(liveContent), 0644); err != nil {
		t.Fatal(err)
	}
	snap.Files[file1] = task.FileSnapshotRecord{
		RelPath: file1,
		State:   task.StatePreserved,
		SHA256:  targetSHA,
		Size:    int64(len(targetContent)),
		Mode:    0644,
	}

	actions := []task.RollbackAction{
		{
			Path:           file1,
			Op:             task.OpRestoreFile,
			Classification: task.ActionClassificationSafe,
			CurrentSHA256:  sha256String(liveContent),
			TargetSHA256:   targetSHA,
			SnapshotSHA256: targetSHA,
			CurrentSize:    int64(len(liveContent)),
			CurrentMode:    0644,
			DiskExists:     true,
		},
	}

	stagedJournal := stageTestPlan(t, wsDir, store, snap, lock, taskID, snapID, actions)

	// Simulate external modification to file1 that matches neither liveContent nor targetContent
	_ = os.WriteFile(filepath.Join(wsDir, file1), []byte("rogue external edit"), 0644)

	stagedJournal.State = task.JournalStateApplyingWorkspace
	if err := store.SaveJournal(stagedJournal); err != nil {
		t.Fatal(err)
	}

	_, err := task.ApplyWorkspaceRollback(context.Background(), taskID, wsDir, store, task.ApplyWorkspaceOptions{
		TaskLock: lock,
	})
	if err == nil || !errors.Is(err, task.ErrRollbackConflict) {
		t.Fatalf("expected ErrRollbackConflict on conflicting content, got: %v", err)
	}

	// External content must be preserved
	data, _ := os.ReadFile(filepath.Join(wsDir, file1))
	if string(data) != "rogue external edit" {
		t.Fatalf("conflicting file overwritten! expected 'rogue external edit', got %q", string(data))
	}
}

// 8. Repeated recovery invocation after successful partial progress.
func TestRecovery_RepeatedInvocations_AfterPartialProgress(t *testing.T) {
	taskID := "task-recov-repeated"
	snapID := "snap-recov-repeated"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	fileA := "a.txt"
	targetA := "target A"
	targetASHA := createTestBlob(t, store, taskID, []byte(targetA))
	_ = os.WriteFile(filepath.Join(wsDir, fileA), []byte("live A"), 0644)
	snap.Files[fileA] = task.FileSnapshotRecord{RelPath: fileA, State: task.StatePreserved, SHA256: targetASHA, Size: int64(len(targetA)), Mode: 0644}

	fileB := "b.txt"
	targetB := "target B"
	targetBSHA := createTestBlob(t, store, taskID, []byte(targetB))
	_ = os.WriteFile(filepath.Join(wsDir, fileB), []byte("live B"), 0644)
	snap.Files[fileB] = task.FileSnapshotRecord{RelPath: fileB, State: task.StatePreserved, SHA256: targetBSHA, Size: int64(len(targetB)), Mode: 0644}

	fileC := "c.txt"
	targetC := "target C"
	targetCSHA := createTestBlob(t, store, taskID, []byte(targetC))
	_ = os.WriteFile(filepath.Join(wsDir, fileC), []byte("live C"), 0644)
	snap.Files[fileC] = task.FileSnapshotRecord{RelPath: fileC, State: task.StatePreserved, SHA256: targetCSHA, Size: int64(len(targetC)), Mode: 0644}

	actions := []task.RollbackAction{
		{Path: fileA, Op: task.OpRestoreFile, Classification: task.ActionClassificationSafe, CurrentSHA256: sha256String("live A"), TargetSHA256: targetASHA, SnapshotSHA256: targetASHA, CurrentSize: 6, CurrentMode: 0644, DiskExists: true},
		{Path: fileB, Op: task.OpRestoreFile, Classification: task.ActionClassificationSafe, CurrentSHA256: sha256String("live B"), TargetSHA256: targetBSHA, SnapshotSHA256: targetBSHA, CurrentSize: 6, CurrentMode: 0644, DiskExists: true},
		{Path: fileC, Op: task.OpRestoreFile, Classification: task.ActionClassificationSafe, CurrentSHA256: sha256String("live C"), TargetSHA256: targetCSHA, SnapshotSHA256: targetCSHA, CurrentSize: 6, CurrentMode: 0644, DiskExists: true},
	}

	stageTestPlan(t, wsDir, store, snap, lock, taskID, snapID, actions)

	// Iteration 1: Apply with fault injection after fileA checkpoint
	haltErr := errors.New("simulated crash after fileA")
	hooks1 := task.ApplyWorkspaceHooks{
		AfterJournalCheckpoint: func(item *task.RollbackJournalItem) {
			if item.Path == fileA {
				panic(haltErr)
			}
		},
	}

	func() {
		defer func() { _ = recover() }()
		_, _ = task.ApplyWorkspaceRollback(context.Background(), taskID, wsDir, store, task.ApplyWorkspaceOptions{
			TaskLock: lock,
			Hooks:    hooks1,
		})
	}()

	// Confirm fileA was applied and checkpointed, fileB & fileC unapplied
	journal1, err := store.LoadJournal(taskID)
	if err != nil {
		t.Fatal(err)
	}
	if journal1.State != task.JournalStateApplyingWorkspace {
		t.Fatalf("expected ApplyingWorkspace, got %s", journal1.State)
	}
	if journal1.Items[0].State != task.ItemApplied {
		t.Fatalf("expected fileA applied, got %s", journal1.Items[0].State)
	}
	if journal1.Items[1].State == task.ItemApplied {
		t.Fatal("fileB should not be applied yet")
	}

	// Iteration 2: Resume recovery with fault injection after fileB checkpoint
	hooks2 := task.ApplyWorkspaceHooks{
		AfterJournalCheckpoint: func(item *task.RollbackJournalItem) {
			if item.Path == fileB {
				panic(haltErr)
			}
		},
	}

	func() {
		defer func() { _ = recover() }()
		_, _ = task.ApplyWorkspaceRollback(context.Background(), taskID, wsDir, store, task.ApplyWorkspaceOptions{
			TaskLock: lock,
			Hooks:    hooks2,
		})
	}()

	journal2, _ := store.LoadJournal(taskID)
	if journal2.Items[1].State != task.ItemApplied {
		t.Fatalf("expected fileB applied after iteration 2, got %s", journal2.Items[1].State)
	}

	// Iteration 3: Complete recovery to completion
	appliedJournal, err := task.ApplyWorkspaceRollback(context.Background(), taskID, wsDir, store, task.ApplyWorkspaceOptions{
		TaskLock: lock,
	})
	if err != nil {
		t.Fatalf("iteration 3 failed: %v", err)
	}
	if appliedJournal.State != task.JournalStateWorkspaceApplied {
		t.Fatalf("expected JournalStateWorkspaceApplied, got %s", appliedJournal.State)
	}

	for _, p := range []string{fileA, fileB, fileC} {
		content, _ := os.ReadFile(filepath.Join(wsDir, p))
		if !strings.HasPrefix(string(content), "target") {
			t.Fatalf("file %s not at target content: %q", p, string(content))
		}
	}
}

// 9. Crash injection around journal persistence and filesystem publication.
func TestRecovery_CrashInjection_AroundJournalPersistenceAndPublication(t *testing.T) {
	taskID := "task-recov-crash-injection"
	snapID := "snap-recov-crash-injection"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	file1 := "crash_target.txt"
	targetContent := "target content committed to disk before crash"
	targetSHA := createTestBlob(t, store, taskID, []byte(targetContent))
	_ = os.WriteFile(filepath.Join(wsDir, file1), []byte("old content"), 0644)
	snap.Files[file1] = task.FileSnapshotRecord{RelPath: file1, State: task.StatePreserved, SHA256: targetSHA, Size: int64(len(targetContent)), Mode: 0644}

	actions := []task.RollbackAction{
		{Path: file1, Op: task.OpRestoreFile, Classification: task.ActionClassificationSafe, CurrentSHA256: sha256String("old content"), TargetSHA256: targetSHA, SnapshotSHA256: targetSHA, CurrentSize: 11, CurrentMode: 0644, DiskExists: true},
	}

	stageTestPlan(t, wsDir, store, snap, lock, taskID, snapID, actions)

	// Inject crash in BeforeJournalCheckpoint: atomic publication (replaceFile) succeeded on disk,
	// but process terminates before saving checkpoint!
	crashErr := errors.New("simulated crash after atomic publication before checkpoint")
	hooks := task.ApplyWorkspaceHooks{
		BeforeJournalCheckpoint: func(item *task.RollbackJournalItem) {
			panic(crashErr)
		},
	}

	func() {
		defer func() { _ = recover() }()
		_, _ = task.ApplyWorkspaceRollback(context.Background(), taskID, wsDir, store, task.ApplyWorkspaceOptions{
			TaskLock: lock,
			Hooks:    hooks,
		})
	}()

	// Confirm filesystem was mutated but journal was NOT checkpointed as applied
	diskData, _ := os.ReadFile(filepath.Join(wsDir, file1))
	if string(diskData) != targetContent {
		t.Fatalf("expected atomic publication on disk, got %q", string(diskData))
	}
	midJournal, _ := store.LoadJournal(taskID)
	if midJournal.Items[0].State == task.ItemApplied {
		t.Fatal("journal should not be ItemApplied yet")
	}

	// Recovery run: must detect publication on disk, reconcile as ProvenApplied, checkpoint, and succeed!
	completedJournal, err := task.ApplyWorkspaceRollback(context.Background(), taskID, wsDir, store, task.ApplyWorkspaceOptions{
		TaskLock: lock,
	})
	if err != nil {
		t.Fatalf("recovery after publication crash failed: %v", err)
	}
	if completedJournal.State != task.JournalStateWorkspaceApplied {
		t.Fatalf("expected JournalStateWorkspaceApplied, got %s", completedJournal.State)
	}
	if completedJournal.Items[0].State != task.ItemApplied {
		t.Fatalf("expected ItemApplied, got %s", completedJournal.Items[0].State)
	}
}

// 10. Ensuring no workspace temporary files are removed or modified.
func TestRecovery_WorkspaceTemporaryFiles_NeverRemovedOrModified(t *testing.T) {
	taskID := "task-recov-tempfiles"
	snapID := "snap-recov-tempfiles"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	// Pre-create arbitrary temporary files in workspace
	tmp1 := ".tmp-apply-unrelated"
	tmp1Content := "unrelated temp file content 1"
	_ = os.WriteFile(filepath.Join(wsDir, tmp1), []byte(tmp1Content), 0644)

	tmp2 := ".tmp-recreate-unrelated"
	tmp2Content := "unrelated temp file content 2"
	_ = os.WriteFile(filepath.Join(wsDir, tmp2), []byte(tmp2Content), 0644)

	file1 := "restore_with_temps.txt"
	targetContent := "target content"
	targetSHA := createTestBlob(t, store, taskID, []byte(targetContent))
	_ = os.WriteFile(filepath.Join(wsDir, file1), []byte("old content"), 0644)
	snap.Files[file1] = task.FileSnapshotRecord{RelPath: file1, State: task.StatePreserved, SHA256: targetSHA, Size: int64(len(targetContent)), Mode: 0644}

	actions := []task.RollbackAction{
		{Path: file1, Op: task.OpRestoreFile, Classification: task.ActionClassificationSafe, CurrentSHA256: sha256String("old content"), TargetSHA256: targetSHA, SnapshotSHA256: targetSHA, CurrentSize: 11, CurrentMode: 0644, DiskExists: true},
	}

	stagedJournal := stageTestPlan(t, wsDir, store, snap, lock, taskID, snapID, actions)
	stagedJournal.State = task.JournalStateApplyingWorkspace
	_ = store.SaveJournal(stagedJournal)

	_, err := task.ApplyWorkspaceRollback(context.Background(), taskID, wsDir, store, task.ApplyWorkspaceOptions{
		TaskLock: lock,
	})
	if err != nil {
		t.Fatalf("recovery failed: %v", err)
	}

	// VERIFY: temporary files MUST NOT have been swept, removed, or modified!
	d1, err := os.ReadFile(filepath.Join(wsDir, tmp1))
	if err != nil || string(d1) != tmp1Content {
		t.Fatalf("temp file 1 was removed or mutated! err: %v, content: %q", err, string(d1))
	}
	d2, err := os.ReadFile(filepath.Join(wsDir, tmp2))
	if err != nil || string(d2) != tmp2Content {
		t.Fatalf("temp file 2 was removed or mutated! err: %v, content: %q", err, string(d2))
	}
}

// 11. Ensuring conflicts never cause already-applied files to be unwound.
func TestRecovery_ConflictsNeverUnwindAlreadyAppliedFiles(t *testing.T) {
	taskID := "task-recov-no-unwind"
	snapID := "snap-recov-no-unwind"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	fileA := "applied_a.txt"
	targetA := "target A applied permanently"
	targetASHA := createTestBlob(t, store, taskID, []byte(targetA))
	_ = os.WriteFile(filepath.Join(wsDir, fileA), []byte("old A"), 0644)
	snap.Files[fileA] = task.FileSnapshotRecord{RelPath: fileA, State: task.StatePreserved, SHA256: targetASHA, Size: int64(len(targetA)), Mode: 0644}

	fileB := "conflict_b.txt"
	targetB := "target B"
	targetBSHA := createTestBlob(t, store, taskID, []byte(targetB))
	_ = os.WriteFile(filepath.Join(wsDir, fileB), []byte("old B"), 0644)
	snap.Files[fileB] = task.FileSnapshotRecord{RelPath: fileB, State: task.StatePreserved, SHA256: targetBSHA, Size: int64(len(targetB)), Mode: 0644}

	actions := []task.RollbackAction{
		{Path: fileA, Op: task.OpRestoreFile, Classification: task.ActionClassificationSafe, CurrentSHA256: sha256String("old A"), TargetSHA256: targetASHA, SnapshotSHA256: targetASHA, CurrentSize: 5, CurrentMode: 0644, DiskExists: true},
		{Path: fileB, Op: task.OpRestoreFile, Classification: task.ActionClassificationSafe, CurrentSHA256: sha256String("old B"), TargetSHA256: targetBSHA, SnapshotSHA256: targetBSHA, CurrentSize: 5, CurrentMode: 0644, DiskExists: true},
	}

	stagedJournal := stageTestPlan(t, wsDir, store, snap, lock, taskID, snapID, actions)

	// Simulate crash state: fileA was applied on disk to targetA and checkpointed
	_ = os.WriteFile(filepath.Join(wsDir, fileA), []byte(targetA), 0644)
	now := time.Now()
	stagedJournal.State = task.JournalStateApplyingWorkspace
	stagedJournal.Items[0].State = task.ItemApplied
	stagedJournal.Items[0].AppliedAt = &now

	// Introduce external conflict into fileB
	_ = os.WriteFile(filepath.Join(wsDir, fileB), []byte("rogue modification on b"), 0644)

	_ = store.SaveJournal(stagedJournal)

	// Recovery must halt with conflict on fileB
	_, err := task.ApplyWorkspaceRollback(context.Background(), taskID, wsDir, store, task.ApplyWorkspaceOptions{
		TaskLock: lock,
	})
	if err == nil || !errors.Is(err, task.ErrRollbackConflict) {
		t.Fatalf("expected ErrRollbackConflict on fileB, got: %v", err)
	}

	// CRITICAL INVARIANT: fileA MUST REMAIN at targetA! Absolutely NO destructive unwinding!
	dataA, err := os.ReadFile(filepath.Join(wsDir, fileA))
	if err != nil || string(dataA) != targetA {
		t.Fatalf("CRITICAL REGRESSION: fileA was destructively unwound after conflict on fileB! content: %q", string(dataA))
	}
}

// 12. Idempotent completion check with physical validation for WorkspaceApplied and Completed states.
func TestRecovery_WorkspaceApplied_IdempotentPhysicalValidation(t *testing.T) {
	taskID := "task-recov-idempotent"
	snapID := "snap-recov-idempotent"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	file1 := "idempotent.txt"
	targetContent := "completed target content"
	targetSHA := createTestBlob(t, store, taskID, []byte(targetContent))
	_ = os.WriteFile(filepath.Join(wsDir, file1), []byte(targetContent), 0644)
	snap.Files[file1] = task.FileSnapshotRecord{RelPath: file1, State: task.StatePreserved, SHA256: targetSHA, Size: int64(len(targetContent)), Mode: 0644}

	// Create backup and staging blobs
	rbDir, _ := store.RollbackDir(taskID)
	writeRollbackFile(t, rbDir, "backup/idempotent.txt", "old", 0644)
	writeRollbackFile(t, rbDir, "staging/idempotent.txt", targetContent, 0644)

	now := time.Now()
	journal := &task.RollbackJournal{
		Version:       task.CurrentJournalSchemaVersion,
		TaskID:        taskID,
		SnapshotID:    snapID,
		PlanCreatedAt: now.Add(-5 * time.Minute),
		StartedAt:     now.Add(-4 * time.Minute),
		UpdatedAt:     now.Add(-3 * time.Minute),
		CompletedAt:   &now,
		State:         task.JournalStateWorkspaceApplied,
		Items: []task.RollbackJournalItem{
			{
				Path:              file1,
				Op:                task.OpRestoreFile,
				State:             task.ItemApplied,
				PreRollbackSHA:    sha256String("old"),
				TargetSnapshotSHA: targetSHA,
				BackupRelPath:     "backup/idempotent.txt",
				StagingRelPath:    "staging/idempotent.txt",
				TargetMode:        0644,
				AppliedAt:         &now,
			},
		},
	}
	if err := store.SaveJournal(journal); err != nil {
		t.Fatal(err)
	}

	// 1. Invocation with physical match returns cleanly and idempotently
	j1, err := task.ApplyWorkspaceRollback(context.Background(), taskID, wsDir, store, task.ApplyWorkspaceOptions{
		TaskLock: lock,
	})
	if err != nil {
		t.Fatalf("expected idempotent success, got: %v", err)
	}
	if j1.State != task.JournalStateWorkspaceApplied {
		t.Fatalf("expected JournalStateWorkspaceApplied, got %s", j1.State)
	}

	// 2. Tampering with physical file causes idempotent check to reject with conflict
	_ = os.WriteFile(filepath.Join(wsDir, file1), []byte("tampered content after completion"), 0644)
	_, err = task.ApplyWorkspaceRollback(context.Background(), taskID, wsDir, store, task.ApplyWorkspaceOptions{
		TaskLock: lock,
	})
	if err == nil || !errors.Is(err, task.ErrRollbackConflict) {
		t.Fatalf("expected ErrRollbackConflict on tampered physical file in WorkspaceApplied state, got: %v", err)
	}
}
