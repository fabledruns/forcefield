package task_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"forcefield/internal/task"
)

// helper to compute sha256 hex string of bytes
func sha256Bytes(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// helper to setup a standard git rollback scenario with 1 tracked file and a Git index backup
func setupGitRollbackScenario(
	t *testing.T,
	taskID, snapID string,
) (
	wsDir string,
	store *task.Store,
	snap *task.WorkspaceSnapshot,
	lock *task.TaskLock,
	trackedFile string,
	baselineContent string,
	baselineIndexSHA string,
	modifiedIndexSHA string,
	stagedJournal *task.RollbackJournal,
) {
	t.Helper()

	wsDir, store, snap, lock = setupRollbackTestWorkspace(t, taskID, snapID)

	// Initialize real Git repository
	initGitRepo(t, wsDir)

	trackedFile = "code.txt"
	baselineContent = "func main() { println(\"baseline v1\") }\n"
	gitCommit(t, wsDir, trackedFile, baselineContent, "commit baseline v1")

	// Read and record baseline .git/index
	indexPath := filepath.Join(wsDir, ".git", "index")
	baselineIndexData, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatalf("read baseline index: %v", err)
	}
	baselineIndexSHA = sha256Bytes(baselineIndexData)

	// Save baseline index blob to store
	_ = createTestBlob(t, store, taskID, baselineIndexData)

	snap.Git.IsGitRepo = true
	snap.Git.IndexSHA256 = baselineIndexSHA
	snap.Git.IndexBackupRel = "blobs/" + baselineIndexSHA

	// Target snapshot blob for trackedFile
	targetFileSHA := createTestBlob(t, store, taskID, []byte(baselineContent))
	snap.Files[trackedFile] = task.FileSnapshotRecord{
		RelPath: trackedFile,
		State:   task.StatePreserved,
		SHA256:  targetFileSHA,
		Size:    int64(len(baselineContent)),
		Mode:    0644,
	}

	// Agent modifies the file and stages it into git index
	agentContent := "func main() { println(\"agent modified v2\") }\n"
	gitStage(t, wsDir, trackedFile, agentContent)

	modifiedIndexData, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatalf("read modified index: %v", err)
	}
	modifiedIndexSHA = sha256Bytes(modifiedIndexData)
	if strings.EqualFold(baselineIndexSHA, modifiedIndexSHA) {
		t.Fatal("expected modified index SHA to differ from baseline")
	}

	liveFileSHA := sha256String(agentContent)

	actions := []task.RollbackAction{
		{
			Path:           trackedFile,
			Op:             task.OpRestoreFile,
			Classification: task.ActionClassificationSafe,
			CurrentSHA256:  liveFileSHA,
			TargetSHA256:   targetFileSHA,
			SnapshotSHA256: targetFileSHA,
			CurrentSize:    int64(len(agentContent)),
			CurrentMode:    0644,
			DiskExists:     true,
		},
	}

	plan := &task.RollbackPlan{
		TaskID:        taskID,
		SnapshotID:    snapID,
		CreatedAt:     time.Now(),
		WorkspaceRoot: wsDir,
		IsEligible:    true,
		TotalActions:  1,
		SafeCount:     1,
		Actions:       actions,
		IndexAction: &task.RollbackAction{
			Path:           ".git/index",
			Op:             task.OpRestoreIndex,
			Classification: task.ActionClassificationSafe,
			CurrentSHA256:  modifiedIndexSHA,
			TargetSHA256:   baselineIndexSHA,
			BlobStorageRel: "blobs/" + baselineIndexSHA,
		},
	}

	stagedJournal, err = task.StageRollback(context.Background(), plan, snap, wsDir, store, task.StagingOptions{
		TaskLock: lock,
		Limits:   task.DefaultStagingLimits(),
	})
	if err != nil {
		t.Fatalf("StageRollback failed: %v", err)
	}
	if stagedJournal.State != task.JournalStateStaged {
		t.Fatalf("expected JournalStateStaged, got %s", stagedJournal.State)
	}

	return wsDir, store, snap, lock, trackedFile, baselineContent, baselineIndexSHA, modifiedIndexSHA, stagedJournal
}

// 1. Workspace incomplete: index must remain untouched.
func TestGitRecovery_WorkspaceIncomplete_IndexUntouched(t *testing.T) {
	taskID := "task-git-incomplete-01"
	snapID := "snap-git-incomplete-01"
	wsDir, store, snap, lock, _, _, _, modifiedIndexSHA, _ := setupGitRollbackScenario(t, taskID, snapID)
	defer lock.Release()

	// Add an unstageable/corrupt action or induce workspace precondition failure
	// Here, tamper with live file to cause precondition hash mismatch
	trackedPath := filepath.Join(wsDir, "code.txt")
	if err := os.WriteFile(trackedPath, []byte("tampered unexpected external content"), 0644); err != nil {
		t.Fatal(err)
	}

	// Apply rollback
	_, err := task.ApplyWorkspaceRollback(context.Background(), taskID, wsDir, store, task.ApplyWorkspaceOptions{
		TaskLock: lock,
	})
	if err == nil {
		t.Fatal("expected ApplyWorkspaceRollback to fail due to workspace precondition mismatch")
	}

	// Invariant: Live .git/index MUST NOT be touched
	indexPath := filepath.Join(wsDir, ".git", "index")
	liveIndexBytes, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	liveIndexSHA := sha256Bytes(liveIndexBytes)
	if !strings.EqualFold(liveIndexSHA, modifiedIndexSHA) {
		t.Fatalf("CRITICAL: .git/index was modified despite incomplete workspace rollback! (got %s, expected %s)",
			liveIndexSHA, modifiedIndexSHA)
	}

	// Invariant: .git/index.lock must not be left behind
	lockPath := filepath.Join(wsDir, ".git", "index.lock")
	if _, err := os.Stat(lockPath); err == nil {
		t.Fatal("CRITICAL: .git/index.lock was left behind after failure!")
	}
	_ = snap
}

// 2. Successful workspace plus successful index restoration.
func TestGitRecovery_SuccessfulWorkspaceAndIndex(t *testing.T) {
	taskID := "task-git-success-01"
	snapID := "snap-git-success-01"
	wsDir, store, _, lock, trackedFile, baselineContent, baselineIndexSHA, _, _ := setupGitRollbackScenario(t, taskID, snapID)
	defer lock.Release()

	appliedJournal, err := task.ApplyWorkspaceRollback(context.Background(), taskID, wsDir, store, task.ApplyWorkspaceOptions{
		TaskLock: lock,
	})
	if err != nil {
		t.Fatalf("ApplyWorkspaceRollback failed: %v", err)
	}

	if appliedJournal.State != task.JournalStateCompleted {
		t.Fatalf("expected JournalStateCompleted, got %s", appliedJournal.State)
	}
	if !appliedJournal.GitIndexRestored {
		t.Fatal("expected GitIndexRestored = true")
	}
	if appliedJournal.CompletedAt == nil {
		t.Fatal("expected CompletedAt to be set")
	}

	// Verify workspace file
	readData, err := os.ReadFile(filepath.Join(wsDir, trackedFile))
	if err != nil {
		t.Fatal(err)
	}
	if string(readData) != baselineContent {
		t.Fatalf("expected workspace file %q, got %q", baselineContent, string(readData))
	}

	// Verify live index
	indexPath := filepath.Join(wsDir, ".git", "index")
	liveIndexBytes, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	liveIndexSHA := sha256Bytes(liveIndexBytes)
	if !strings.EqualFold(liveIndexSHA, baselineIndexSHA) {
		t.Fatalf("live index SHA %s does not match baseline index SHA %s", liveIndexSHA, baselineIndexSHA)
	}
}

// 3. No-index rollback completion.
func TestGitRecovery_NoIndexRollbackCompletion(t *testing.T) {
	taskID := "task-git-noindex-01"
	snapID := "snap-git-noindex-01"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	// Initialize git repo to ensure .git exists, but rollback plan does NOT have an index action
	initGitRepo(t, wsDir)
	gitCommit(t, wsDir, "sample.txt", "v1 baseline", "c1")
	gitStage(t, wsDir, "sample.txt", "v2 modified")

	indexPath := filepath.Join(wsDir, ".git", "index")
	indexBeforeBytes, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	indexBeforeSHA := sha256Bytes(indexBeforeBytes)

	// Staged file for rollback
	targetSHA := createTestBlob(t, store, taskID, []byte("v1 baseline"))
	snap.Files["sample.txt"] = task.FileSnapshotRecord{
		RelPath: "sample.txt",
		State:   task.StatePreserved,
		SHA256:  targetSHA,
		Size:    int64(len("v1 baseline")),
		Mode:    0644,
	}

	actions := []task.RollbackAction{
		{
			Path:           "sample.txt",
			Op:             task.OpRestoreFile,
			Classification: task.ActionClassificationSafe,
			CurrentSHA256:  sha256String("v2 modified"),
			TargetSHA256:   targetSHA,
			SnapshotSHA256: targetSHA,
			CurrentSize:    int64(len("v2 modified")),
			CurrentMode:    0644,
			DiskExists:     true,
		},
	}

	// Plan without IndexAction
	plan := &task.RollbackPlan{
		TaskID:        taskID,
		SnapshotID:    snapID,
		CreatedAt:     time.Now(),
		WorkspaceRoot: wsDir,
		IsEligible:    true,
		TotalActions:  1,
		SafeCount:     1,
		Actions:       actions,
	}

	journal, err := task.StageRollback(context.Background(), plan, snap, wsDir, store, task.StagingOptions{
		TaskLock: lock,
		Limits:   task.DefaultStagingLimits(),
	})
	if err != nil {
		t.Fatalf("StageRollback failed: %v", err)
	}

	appliedJournal, err := task.ApplyWorkspaceRollback(context.Background(), taskID, wsDir, store, task.ApplyWorkspaceOptions{
		TaskLock: lock,
	})
	if err != nil {
		t.Fatalf("ApplyWorkspaceRollback failed: %v", err)
	}

	// Invariant: valid completed or workspace_applied state preserved
	if appliedJournal.State != task.JournalStateWorkspaceApplied && appliedJournal.State != task.JournalStateCompleted {
		t.Fatalf("expected valid completed state, got %s", appliedJournal.State)
	}
	if appliedJournal.GitIndexRestored {
		t.Fatal("expected GitIndexRestored = false for no-index plan")
	}

	// Invariant: Live .git/index was untouched
	indexAfterBytes, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	indexAfterSHA := sha256Bytes(indexAfterBytes)
	if !strings.EqualFold(indexAfterSHA, indexBeforeSHA) {
		t.Fatalf("expected index to be untouched (before: %s, after: %s)", indexBeforeSHA, indexAfterSHA)
	}
	_ = journal
}

// 4. Foreign .git/index.lock preservation.
func TestGitRecovery_ForeignIndexLockPreservation(t *testing.T) {
	taskID := "task-git-foreignlock-01"
	snapID := "snap-git-foreignlock-01"
	wsDir, store, _, lock, trackedFile, baselineContent, _, _, _ := setupGitRollbackScenario(t, taskID, snapID)
	defer lock.Release()

	// Simulate foreign git operation holding .git/index.lock
	lockPath := filepath.Join(wsDir, ".git", "index.lock")
	foreignLockData := []byte("pid=99999\nprocess=git commit")
	if err := os.WriteFile(lockPath, foreignLockData, 0600); err != nil {
		t.Fatal(err)
	}

	_, err := task.ApplyWorkspaceRollback(context.Background(), taskID, wsDir, store, task.ApplyWorkspaceOptions{
		TaskLock: lock,
	})
	if err == nil {
		t.Fatal("expected error due to foreign index.lock, got nil")
	}
	if !errors.Is(err, task.ErrIndexLocked) {
		t.Fatalf("expected ErrIndexLocked, got %v", err)
	}

	// Invariant: foreign index.lock MUST be preserved and uncorrupted
	if _, statErr := os.Stat(lockPath); statErr != nil {
		t.Fatal("CRITICAL: foreign .git/index.lock was deleted!")
	}
	actualLockData, err := os.ReadFile(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(actualLockData) != string(foreignLockData) {
		t.Fatal("CRITICAL: foreign .git/index.lock content was mutated!")
	}

	// Invariant: Workspace file restoration was already completed and NOT unwound
	readData, err := os.ReadFile(filepath.Join(wsDir, trackedFile))
	if err != nil {
		t.Fatal(err)
	}
	if string(readData) != baselineContent {
		t.Fatalf("workspace changes were improperly unwound! Expected %q, got %q", baselineContent, string(readData))
	}
}

// 5. Live index SHA mismatch.
func TestGitRecovery_LiveIndexSHAMismatch(t *testing.T) {
	taskID := "task-git-shamismatch-01"
	snapID := "snap-git-shamismatch-01"
	wsDir, store, _, lock, trackedFile, baselineContent, _, _, _ := setupGitRollbackScenario(t, taskID, snapID)
	defer lock.Release()

	// External process modifies index to something unexpected
	gitStage(t, wsDir, "another.txt", "unexpected external stage")

	_, err := task.ApplyWorkspaceRollback(context.Background(), taskID, wsDir, store, task.ApplyWorkspaceOptions{
		TaskLock: lock,
	})
	if err == nil {
		t.Fatal("expected error due to live index mismatch, got nil")
	}
	if !errors.Is(err, task.ErrRollbackConflict) {
		t.Fatalf("expected ErrRollbackConflict, got %v", err)
	}

	// Invariant: Workspace file restoration remains intact
	readData, err := os.ReadFile(filepath.Join(wsDir, trackedFile))
	if err != nil {
		t.Fatal(err)
	}
	if string(readData) != baselineContent {
		t.Fatalf("workspace changes were unwound after index conflict! Expected %q, got %q", baselineContent, string(readData))
	}
}

// 6. Corrupt or missing backup.
func TestGitRecovery_CorruptOrMissingBackup(t *testing.T) {
	taskID := "task-git-corruptbackup-01"
	snapID := "snap-git-corruptbackup-01"
	wsDir, store, _, lock, _, _, baselineIndexSHA, _, _ := setupGitRollbackScenario(t, taskID, snapID)
	defer lock.Release()

	// Corrupt backup blob in store
	blobsDir, err := store.BlobsDir(taskID)
	if err != nil {
		t.Fatal(err)
	}
	blobPath := filepath.Join(blobsDir, baselineIndexSHA)
	if err := os.WriteFile(blobPath, []byte("corrupt-bytes-garbage"), 0600); err != nil {
		t.Fatal(err)
	}

	_, err = task.ApplyWorkspaceRollback(context.Background(), taskID, wsDir, store, task.ApplyWorkspaceOptions{
		TaskLock: lock,
	})
	if err == nil {
		t.Fatal("expected error on corrupt index backup blob, got nil")
	}
	if !errors.Is(err, task.ErrBlobCorrupt) {
		t.Fatalf("expected ErrBlobCorrupt, got %v", err)
	}
}

// 7. Crash before index replacement.
func TestGitRecovery_CrashBeforeIndexReplacement(t *testing.T) {
	taskID := "task-git-crashbefore-01"
	snapID := "snap-git-crashbefore-01"
	wsDir, store, _, lock, _, _, baselineIndexSHA, modifiedIndexSHA, _ := setupGitRollbackScenario(t, taskID, snapID)
	defer lock.Release()

	// Simulate crash right before atomic index replacement
	crashErr := errors.New("simulated crash before index replaceFile")
	var crashSimulated bool
	func() {
		defer func() {
			if r := recover(); r != nil {
				crashSimulated = true
			}
		}()
		_, _ = task.ApplyWorkspaceRollback(context.Background(), taskID, wsDir, store, task.ApplyWorkspaceOptions{
			TaskLock: lock,
			Hooks: task.ApplyWorkspaceHooks{
				IndexRestoreHooks: task.RestoreIndexHooks{
					BeforeReplacement: func(indexPath, lockPath string) {
						panic(crashErr)
					},
				},
			},
		})
	}()
	if !crashSimulated {
		t.Fatal("expected simulated crash before index replace")
	}

	// Verify journal state on disk: entered restoring_index
	journal, err := store.LoadJournal(taskID)
	if err != nil {
		t.Fatal(err)
	}
	if journal.State != task.JournalStateRestoringIndex {
		t.Fatalf("expected journal state RestoringIndex, got %s", journal.State)
	}

	// Verify live index is still modified
	indexPath := filepath.Join(wsDir, ".git", "index")
	currentBytes, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.EqualFold(sha256Bytes(currentBytes), modifiedIndexSHA) {
		t.Fatal("live index was replaced despite pre-replacement crash")
	}

	// Second invocation: recovery run
	recoveredJournal, err := task.ApplyWorkspaceRollback(context.Background(), taskID, wsDir, store, task.ApplyWorkspaceOptions{
		TaskLock: lock,
	})
	if err != nil {
		t.Fatalf("recovery ApplyWorkspaceRollback failed: %v", err)
	}

	if recoveredJournal.State != task.JournalStateCompleted {
		t.Fatalf("expected JournalStateCompleted, got %s", recoveredJournal.State)
	}
	if !recoveredJournal.GitIndexRestored {
		t.Fatal("expected GitIndexRestored = true")
	}

	// Live index is now successfully restored
	restoredBytes, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.EqualFold(sha256Bytes(restoredBytes), baselineIndexSHA) {
		t.Fatalf("expected restored index %s, got %s", baselineIndexSHA, sha256Bytes(restoredBytes))
	}
}

// 8. Crash after index replacement but before journal completion.
func TestGitRecovery_CrashAfterIndexReplacementBeforeCompletion(t *testing.T) {
	taskID := "task-git-crashafter-01"
	snapID := "snap-git-crashafter-01"
	wsDir, store, _, lock, _, _, baselineIndexSHA, _, _ := setupGitRollbackScenario(t, taskID, snapID)
	defer lock.Release()

	var crashSimulated bool
	func() {
		defer func() {
			if r := recover(); r != nil {
				crashSimulated = true
			}
		}()
		_, _ = task.ApplyWorkspaceRollback(context.Background(), taskID, wsDir, store, task.ApplyWorkspaceOptions{
			TaskLock: lock,
			Hooks: task.ApplyWorkspaceHooks{
				AfterIndexRestore: func(j *task.RollbackJournal) {
					panic("simulated crash immediately after index replacement committed on disk")
				},
			},
		})
	}()

	if !crashSimulated {
		t.Fatal("expected simulated crash after index restore")
	}

	// Live index is ALREADY replaced on disk!
	indexPath := filepath.Join(wsDir, ".git", "index")
	currentBytes, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.EqualFold(sha256Bytes(currentBytes), baselineIndexSHA) {
		t.Fatalf("expected live index to already match baseline, got %s", sha256Bytes(currentBytes))
	}

	// Journal on disk is still RestoringIndex
	jDisk, err := store.LoadJournal(taskID)
	if err != nil {
		t.Fatal(err)
	}
	if jDisk.State != task.JournalStateRestoringIndex {
		t.Fatalf("expected journal state RestoringIndex on disk, got %s", jDisk.State)
	}

	// Second invocation: recovery run must detect index already matches target without blindly replacing
	recoveredJournal, err := task.ApplyWorkspaceRollback(context.Background(), taskID, wsDir, store, task.ApplyWorkspaceOptions{
		TaskLock: lock,
	})
	if err != nil {
		t.Fatalf("recovery failed: %v", err)
	}

	if recoveredJournal.State != task.JournalStateCompleted {
		t.Fatalf("expected JournalStateCompleted, got %s", recoveredJournal.State)
	}
	if !recoveredJournal.GitIndexRestored {
		t.Fatal("expected GitIndexRestored = true")
	}
}

// 9. Repeated invocation after successful index restoration.
func TestGitRecovery_RepeatedInvocationIdempotent(t *testing.T) {
	taskID := "task-git-repeat-01"
	snapID := "snap-git-repeat-01"
	wsDir, store, _, lock, _, _, baselineIndexSHA, _, _ := setupGitRollbackScenario(t, taskID, snapID)
	defer lock.Release()

	// First run: complete
	j1, err := task.ApplyWorkspaceRollback(context.Background(), taskID, wsDir, store, task.ApplyWorkspaceOptions{
		TaskLock: lock,
	})
	if err != nil {
		t.Fatalf("first apply failed: %v", err)
	}
	if j1.State != task.JournalStateCompleted {
		t.Fatalf("expected completed, got %s", j1.State)
	}

	// Second run: idempotent check
	j2, err := task.ApplyWorkspaceRollback(context.Background(), taskID, wsDir, store, task.ApplyWorkspaceOptions{
		TaskLock: lock,
	})
	if err != nil {
		t.Fatalf("second apply failed: %v", err)
	}
	if j2.State != task.JournalStateCompleted {
		t.Fatalf("expected completed, got %s", j2.State)
	}

	// Index remains verified
	indexPath := filepath.Join(wsDir, ".git", "index")
	currentBytes, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.EqualFold(sha256Bytes(currentBytes), baselineIndexSHA) {
		t.Fatalf("expected live index %s, got %s", baselineIndexSHA, sha256Bytes(currentBytes))
	}
}

// 10. Unexpected live index contents.
func TestGitRecovery_UnexpectedLiveIndexContents(t *testing.T) {
	taskID := "task-git-unexpected-01"
	snapID := "snap-git-unexpected-01"
	wsDir, store, _, lock, trackedFile, baselineContent, _, _, _ := setupGitRollbackScenario(t, taskID, snapID)
	defer lock.Release()

	// Interrupt right before index replacement so workspace items are applied and journal is RestoringIndex
	var crashed bool
	func() {
		defer func() {
			if r := recover(); r != nil {
				crashed = true
			}
		}()
		_, _ = task.ApplyWorkspaceRollback(context.Background(), taskID, wsDir, store, task.ApplyWorkspaceOptions{
			TaskLock: lock,
			Hooks: task.ApplyWorkspaceHooks{
				IndexRestoreHooks: task.RestoreIndexHooks{
					BeforeReplacement: func(indexPath, lockPath string) {
						panic("crash before replace")
					},
				},
			},
		})
	}()
	if !crashed {
		t.Fatal("expected crash before replacement")
	}

	// Verify journal state on disk is RestoringIndex
	jDisk, err := store.LoadJournal(taskID)
	if err != nil {
		t.Fatal(err)
	}
	if jDisk.State != task.JournalStateRestoringIndex {
		t.Fatalf("expected journal state RestoringIndex, got %s", jDisk.State)
	}

	// Modify index to arbitrary foreign content
	indexPath := filepath.Join(wsDir, ".git", "index")
	if err := os.WriteFile(indexPath, []byte("totally unexpected corrupt live index content"), 0600); err != nil {
		t.Fatal(err)
	}

	_, err = task.ApplyWorkspaceRollback(context.Background(), taskID, wsDir, store, task.ApplyWorkspaceOptions{
		TaskLock: lock,
	})
	if err == nil {
		t.Fatal("expected conflict on unexpected live index content, got nil")
	}
	if !errors.Is(err, task.ErrRollbackConflict) {
		t.Fatalf("expected ErrRollbackConflict, got %v", err)
	}

	// Workspace item must remain intact at restored baseline
	readData, err := os.ReadFile(filepath.Join(wsDir, trackedFile))
	if err != nil {
		t.Fatal(err)
	}
	if string(readData) != baselineContent {
		t.Fatalf("workspace item was unwound! Expected %q, got %q", baselineContent, string(readData))
	}
}

// 11. Journal persistence failures.
func TestGitRecovery_JournalPersistenceFailures(t *testing.T) {
	taskID := "task-git-persistfail-01"
	snapID := "snap-git-persistfail-01"
	wsDir, store, _, lock, _, _, baselineIndexSHA, _, _ := setupGitRollbackScenario(t, taskID, snapID)
	defer lock.Release()

	// Temporarily make BeforeIndexCompleteSave fail by corrupting or locking journal file path
	journalPath, err := store.JournalPath(taskID)
	if err != nil {
		t.Fatal(err)
	}

	var firstRunDone bool
	func() {
		defer func() {
			_ = recover()
		}()
		_, _ = task.ApplyWorkspaceRollback(context.Background(), taskID, wsDir, store, task.ApplyWorkspaceOptions{
			TaskLock: lock,
			Hooks: task.ApplyWorkspaceHooks{
				BeforeIndexCompleteSave: func(j *task.RollbackJournal) {
					// Simulate crash right before journal write
					panic("simulated journal save failure")
				},
			},
		})
		firstRunDone = true
	}()
	if firstRunDone {
		t.Fatal("expected panic before complete save")
	}

	// Journal file on disk was not saved as completed
	jDisk, err := store.LoadJournal(taskID)
	if err != nil {
		t.Fatal(err)
	}
	if jDisk.State == task.JournalStateCompleted {
		t.Fatal("expected journal not to be completed yet")
	}

	// Second run without hook
	recoveredJournal, err := task.ApplyWorkspaceRollback(context.Background(), taskID, wsDir, store, task.ApplyWorkspaceOptions{
		TaskLock: lock,
	})
	if err != nil {
		t.Fatalf("recovery failed: %v", err)
	}
	if recoveredJournal.State != task.JournalStateCompleted {
		t.Fatalf("expected completed, got %s", recoveredJournal.State)
	}

	// Live index is baseline
	indexPath := filepath.Join(wsDir, ".git", "index")
	currentBytes, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.EqualFold(sha256Bytes(currentBytes), baselineIndexSHA) {
		t.Fatalf("expected live index %s, got %s", baselineIndexSHA, sha256Bytes(currentBytes))
	}
	_ = journalPath
}

// 12. Ensure completed workspace changes are never unwound after an index conflict.
func TestGitRecovery_CompletedWorkspaceChangesNeverUnwoundOnIndexConflict(t *testing.T) {
	taskID := "task-git-nounwind-01"
	snapID := "snap-git-nounwind-01"
	wsDir, store, _, lock, trackedFile, baselineContent, _, _, _ := setupGitRollbackScenario(t, taskID, snapID)
	defer lock.Release()

	// Create a foreign lock right after workspace files are applied, but before index restoration
	lockPath := filepath.Join(wsDir, ".git", "index.lock")

	_, err := task.ApplyWorkspaceRollback(context.Background(), taskID, wsDir, store, task.ApplyWorkspaceOptions{
		TaskLock: lock,
		Hooks: task.ApplyWorkspaceHooks{
			BeforeIndexRestore: func(j *task.RollbackJournal) {
				// Foreign lock suddenly created right before index restore
				_ = os.WriteFile(lockPath, []byte("foreign lock created mid-flight"), 0600)
			},
		},
	})
	if err == nil {
		t.Fatal("expected error due to foreign lock, got nil")
	}
	if !errors.Is(err, task.ErrIndexLocked) {
		t.Fatalf("expected ErrIndexLocked, got %v", err)
	}

	// Invariant: The workspace file "code.txt" was restored to baselineContent and MUST NOT BE UNWOUND
	readData, err := os.ReadFile(filepath.Join(wsDir, trackedFile))
	if err != nil {
		t.Fatal(err)
	}
	if string(readData) != baselineContent {
		t.Fatalf("CRITICAL: workspace changes were unwound after index conflict! (expected %q, got %q)",
			baselineContent, string(readData))
	}

	_ = os.Remove(lockPath)
}
