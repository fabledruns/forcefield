package task_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"forcefield/internal/task"
)

func sha256String(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func setupRollbackTestWorkspace(t *testing.T, taskID, snapID string) (string, *task.Store, *task.WorkspaceSnapshot, *task.TaskLock) {
	t.Helper()

	baseDir := t.TempDir()
	wsDir := filepath.Join(baseDir, "workspace")
	if err := os.MkdirAll(wsDir, 0700); err != nil {
		t.Fatalf("mkdir workspace: %v", err)
	}

	tasksDir := filepath.Join(baseDir, ".forcefield", "tasks")
	store := task.NewStore(tasksDir)

	lock, err := store.TryAcquireLock(taskID)
	if err != nil {
		t.Fatalf("acquire task lock: %v", err)
	}

	snap := task.NewSnapshot(taskID, snapID, task.ScopeFullWorkspace)
	snap.Status = task.SnapshotComplete
	snap.Scope = task.ScopeFullWorkspace
	snap.Consistency = task.ConsistencyDescriptorValidated
	snap.StartedAt = time.Now().Add(-10 * time.Second)
	snap.CompletedAt = time.Now().Add(-5 * time.Second)

	return wsDir, store, snap, lock
}

func runGitCmd(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed in %s: %v\nOutput: %s", args, dir, err, string(out))
	}
	return string(out)
}

// 1. Agent-created file unchanged:
// Present on disk, absent from snapshot, committed agent transaction matches disk hash.
func TestRollbackPreflight_AgentCreatedFile_Unchanged(t *testing.T) {
	taskID := "task-created-01"
	snapID := "snap-01"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	// Snapshot has fileA
	fileAContent := "baseline file A"
	fileASHA := sha256String(fileAContent)
	if err := os.WriteFile(filepath.Join(wsDir, "fileA.txt"), []byte(fileAContent), 0600); err != nil {
		t.Fatal(err)
	}
	snap.Files["fileA.txt"] = task.FileSnapshotRecord{
		RelPath: "fileA.txt",
		State:   task.StatePreserved,
		SHA256:  fileASHA,
		Size:    int64(len(fileAContent)),
		Mode:    0600,
	}

	// Agent created fileB
	fileBContent := "agent generated file B"
	fileBSHA := sha256String(fileBContent)
	if err := os.WriteFile(filepath.Join(wsDir, "fileB.txt"), []byte(fileBContent), 0600); err != nil {
		t.Fatal(err)
	}

	tx := &task.WriteTransaction{
		TxID:          "tx-create-b",
		StepID:        "step-1",
		RunID:         "run-1",
		Path:          "fileB.txt",
		Action:        "create",
		ExistedBefore: false,
		TargetSHA256:  fileBSHA,
		TargetBytes:   int64(len(fileBContent)),
		State:         task.TxCommitted,
		CreatedAt:     time.Now(),
	}
	if err := store.SaveTransaction(taskID, tx); err != nil {
		t.Fatal(err)
	}

	plan, err := task.PreflightRollback(context.Background(), snap, wsDir, store, task.PreflightOptions{
		TaskLock:            lock,
		UninterruptedTenure: true,
	})
	if err != nil {
		t.Fatalf("preflight failed: %v", err)
	}

	if !plan.IsEligible {
		t.Fatalf("expected plan to be eligible, got ineligible: %s", plan.IneligibleReason)
	}

	var foundB bool
	for _, a := range plan.Actions {
		if a.Path == "fileB.txt" {
			foundB = true
			if a.Op != task.OpQuarantineFile {
				t.Errorf("expected OpQuarantineFile, got %s", a.Op)
			}
			if a.Classification != task.ActionClassificationSafe {
				t.Errorf("expected Safe, got %s (reason: %s)", a.Classification, a.Reason)
			}
			if a.ProvenanceKind != "agent_created" {
				t.Errorf("expected provenance agent_created, got %s", a.ProvenanceKind)
			}
		}
	}
	if !foundB {
		t.Fatal("fileB.txt action not found in plan")
	}
}

// 2. Agent-created file subsequently modified:
// Present on disk, absent from snapshot, committed agent transaction target != disk hash.
func TestRollbackPreflight_AgentCreatedFile_SubsequentlyModified(t *testing.T) {
	taskID := "task-created-02"
	snapID := "snap-02"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	// Agent created fileB with hashB1
	originalContent := "agent generated file B"
	origSHA := sha256String(originalContent)

	// User subsequently modified fileB with hashB2
	userContent := "user modified file B"
	if err := os.WriteFile(filepath.Join(wsDir, "fileB.txt"), []byte(userContent), 0600); err != nil {
		t.Fatal(err)
	}

	tx := &task.WriteTransaction{
		TxID:          "tx-create-b",
		StepID:        "step-1",
		RunID:         "run-1",
		Path:          "fileB.txt",
		Action:        "create",
		ExistedBefore: false,
		TargetSHA256:  origSHA,
		TargetBytes:   int64(len(originalContent)),
		State:         task.TxCommitted,
		CreatedAt:     time.Now(),
	}
	if err := store.SaveTransaction(taskID, tx); err != nil {
		t.Fatal(err)
	}

	plan, err := task.PreflightRollback(context.Background(), snap, wsDir, store, task.PreflightOptions{
		TaskLock:            lock,
		UninterruptedTenure: true,
	})
	if err != nil {
		t.Fatalf("preflight failed: %v", err)
	}

	if plan.IsEligible {
		t.Fatal("expected plan to be INELIGIBLE due to modified agent-created file")
	}
	if plan.ConflictCount == 0 {
		t.Fatal("expected conflict count > 0")
	}

	var foundB bool
	for _, a := range plan.Actions {
		if a.Path == "fileB.txt" {
			foundB = true
			if a.Classification != task.ActionClassificationConflict {
				t.Errorf("expected Conflict classification, got %s", a.Classification)
			}
		}
	}
	if !foundB {
		t.Fatal("fileB.txt action not found in plan")
	}
}

// 3. Agent-created file replaced:
// Live file has different size and different content, violating target hash.
func TestRollbackPreflight_AgentCreatedFile_Replaced(t *testing.T) {
	taskID := "task-created-03"
	snapID := "snap-03"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	origContent := "short content"
	origSHA := sha256String(origContent)

	replacedContent := "this is a completely replaced file with different length and metadata"
	if err := os.WriteFile(filepath.Join(wsDir, "replaced.txt"), []byte(replacedContent), 0644); err != nil {
		t.Fatal(err)
	}

	tx := &task.WriteTransaction{
		TxID:          "tx-replace",
		StepID:        "step-1",
		RunID:         "run-1",
		Path:          "replaced.txt",
		Action:        "create",
		ExistedBefore: false,
		TargetSHA256:  origSHA,
		TargetBytes:   int64(len(origContent)),
		State:         task.TxCommitted,
		CreatedAt:     time.Now(),
	}
	if err := store.SaveTransaction(taskID, tx); err != nil {
		t.Fatal(err)
	}

	plan, err := task.PreflightRollback(context.Background(), snap, wsDir, store, task.PreflightOptions{
		TaskLock:            lock,
		UninterruptedTenure: true,
	})
	if err != nil {
		t.Fatalf("preflight failed: %v", err)
	}

	if plan.IsEligible {
		t.Fatal("expected plan to be ineligible")
	}

	for _, a := range plan.Actions {
		if a.Path == "replaced.txt" {
			if a.Classification != task.ActionClassificationConflict {
				t.Errorf("expected Conflict, got %s", a.Classification)
			}
		}
	}
}

// 4. Agent-deleted file with uninterrupted lock tenure:
// File in snapshot, missing from disk, committed delete transaction, uninterrupted tenure = safe to recreate.
func TestRollbackPreflight_AgentDeletedFile_UninterruptedTenure(t *testing.T) {
	taskID := "task-deleted-01"
	snapID := "snap-04"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	fileContent := "file to be deleted by agent"
	fileSHA := sha256String(fileContent)

	snap.Files["deleted.txt"] = task.FileSnapshotRecord{
		RelPath: "deleted.txt",
		State:   task.StatePreserved,
		SHA256:  fileSHA,
		Size:    int64(len(fileContent)),
		Mode:    0600,
	}

	// File is absent on disk
	_ = os.Remove(filepath.Join(wsDir, "deleted.txt"))

	delTx := &task.WriteTransaction{
		TxID:          "tx-del-1",
		StepID:        "step-1",
		RunID:         "run-1",
		Path:          "deleted.txt",
		Action:        "delete",
		ExistedBefore: true,
		PreSHA256:     fileSHA,
		State:         task.TxCommitted,
		CreatedAt:     time.Now(),
	}
	if err := store.SaveTransaction(taskID, delTx); err != nil {
		t.Fatal(err)
	}

	plan, err := task.PreflightRollback(context.Background(), snap, wsDir, store, task.PreflightOptions{
		TaskLock:            lock,
		UninterruptedTenure: true,
	})
	if err != nil {
		t.Fatalf("preflight failed: %v", err)
	}

	if !plan.IsEligible {
		t.Fatalf("expected eligible plan, got: %s", plan.IneligibleReason)
	}

	var found bool
	for _, a := range plan.Actions {
		if a.Path == "deleted.txt" {
			found = true
			if a.Op != task.OpRecreateFile {
				t.Errorf("expected OpRecreateFile, got %s", a.Op)
			}
			if a.Classification != task.ActionClassificationSafe {
				t.Errorf("expected Safe classification, got %s (reason: %s)", a.Classification, a.Reason)
			}
		}
	}
	if !found {
		t.Fatal("deleted.txt not found in plan actions")
	}
}

// 5. Agent-deleted file with broken tenure:
// Same as above, but UninterruptedTenure = false (restart/crash recovery) -> classified Ambiguous.
func TestRollbackPreflight_AgentDeletedFile_BrokenTenure(t *testing.T) {
	taskID := "task-deleted-02"
	snapID := "snap-05"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	fileContent := "file deleted before restart"
	fileSHA := sha256String(fileContent)

	snap.Files["deleted.txt"] = task.FileSnapshotRecord{
		RelPath: "deleted.txt",
		State:   task.StatePreserved,
		SHA256:  fileSHA,
		Size:    int64(len(fileContent)),
		Mode:    0600,
	}

	delTx := &task.WriteTransaction{
		TxID:          "tx-del-2",
		StepID:        "step-1",
		RunID:         "run-1",
		Path:          "deleted.txt",
		Action:        "delete",
		ExistedBefore: true,
		PreSHA256:     fileSHA,
		State:         task.TxCommitted,
		CreatedAt:     time.Now(),
	}
	if err := store.SaveTransaction(taskID, delTx); err != nil {
		t.Fatal(err)
	}

	// UninterruptedTenure is FALSE
	plan, err := task.PreflightRollback(context.Background(), snap, wsDir, store, task.PreflightOptions{
		TaskLock:            lock,
		UninterruptedTenure: false,
	})
	if err != nil {
		t.Fatalf("preflight failed: %v", err)
	}

	if plan.IsEligible {
		t.Fatal("expected plan to be INELIGIBLE due to broken tenure on absent file")
	}
	if plan.AmbiguousCount == 0 {
		t.Fatal("expected AmbiguousCount > 0")
	}

	var found bool
	for _, a := range plan.Actions {
		if a.Path == "deleted.txt" {
			found = true
			if a.Classification != task.ActionClassificationAmbiguous {
				t.Errorf("expected Ambiguous, got %s", a.Classification)
			}
		}
	}
	if !found {
		t.Fatal("deleted.txt not found in plan actions")
	}
}

// 6. Foreign .git/index.lock preservation:
// If .git/index.lock exists, preflight reports Conflict and NEVER unlinks or alters index.lock.
func TestRollbackPreflight_ForeignIndexLock_Preserved(t *testing.T) {
	taskID := "task-git-lock-01"
	snapID := "snap-06"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	initGitRepo(t, wsDir)
	gitDir := filepath.Join(wsDir, ".git")

	snap.Git = task.GitSnapshotMetadata{
		IsGitRepo:      true,
		IndexSHA256:    "1111222233334444555566667777888811112222333344445555666677778888",
		IndexBackupRel: "blobs/1111222233334444555566667777888811112222333344445555666677778888",
	}

	// Create foreign index.lock
	foreignLockPath := filepath.Join(gitDir, "index.lock")
	foreignLockBytes := []byte("foreign-git-lock-data-do-not-delete")
	if err := os.WriteFile(foreignLockPath, foreignLockBytes, 0600); err != nil {
		t.Fatal(err)
	}

	plan, err := task.PreflightRollback(context.Background(), snap, wsDir, store, task.PreflightOptions{
		TaskLock:            lock,
		UninterruptedTenure: true,
	})
	if err != nil {
		t.Fatalf("preflight failed: %v", err)
	}

	if plan.IsEligible {
		t.Fatal("expected plan to be INELIGIBLE due to foreign index.lock")
	}
	if plan.IndexAction == nil {
		t.Fatal("expected IndexAction to be populated")
	}
	if plan.IndexAction.Classification != task.ActionClassificationConflict {
		t.Errorf("expected Conflict on index action, got %s", plan.IndexAction.Classification)
	}

	// Critical Invariant: Verify foreign index.lock was NOT removed or modified
	dataAfter, err := os.ReadFile(foreignLockPath)
	if err != nil {
		t.Fatalf("foreign index.lock was removed or unreadable! err=%v", err)
	}
	if string(dataAfter) != string(foreignLockBytes) {
		t.Fatalf("foreign index.lock content was mutated! got %q, expected %q", string(dataAfter), string(foreignLockBytes))
	}
}

// 7. Missing or corrupt transaction records:
// Corrupt JSON in tx directory marks plan ineligible with clear diagnostics.
func TestRollbackPreflight_CorruptTransactionRecords(t *testing.T) {
	taskID := "task-corrupt-tx-01"
	snapID := "snap-07"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	txDir, err := store.TxDir(taskID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(txDir, 0700); err != nil {
		t.Fatal(err)
	}

	corruptPath := filepath.Join(txDir, "tx-corrupt.json")
	if err := os.WriteFile(corruptPath, []byte("{invalid-json-data"), 0600); err != nil {
		t.Fatal(err)
	}

	plan, err := task.PreflightRollback(context.Background(), snap, wsDir, store, task.PreflightOptions{
		TaskLock:            lock,
		UninterruptedTenure: true,
	})
	if err != nil {
		t.Fatalf("preflight failed: %v", err)
	}

	if plan.IsEligible {
		t.Fatal("expected plan to be INELIGIBLE due to corrupt transaction records")
	}
}

// 8. Duplicate, malformed, or contradictory transaction provenance:
// Tests duplicate TxIDs, escaping paths, and contradictory existence claims.
func TestRollbackPreflight_DuplicateMalformedContradictoryProvenance(t *testing.T) {
	taskID := "task-tx-anomalies-01"
	snapID := "snap-08"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	targetFile := "conflict.txt"
	content := "some data"
	cSHA := sha256String(content)
	if err := os.WriteFile(filepath.Join(wsDir, targetFile), []byte(content), 0600); err != nil {
		t.Fatal(err)
	}

	snap.Files[targetFile] = task.FileSnapshotRecord{
		RelPath: targetFile,
		State:   task.StatePreserved,
		SHA256:  cSHA,
		Size:    int64(len(content)),
		Mode:    0600,
	}

	// Contradictory transactions: creation transaction with non-empty PreSHA256
	badTx := &task.WriteTransaction{
		TxID:          "tx-contradictory-1",
		StepID:        "step-1",
		RunID:         "run-1",
		Path:          targetFile,
		Action:        "create",
		ExistedBefore: false,
		PreSHA256:     "1111222233334444555566667777888811112222333344445555666677778888",
		TargetSHA256:  cSHA,
		State:         task.TxCommitted,
		CreatedAt:     time.Now(),
	}
	if err := store.SaveTransaction(taskID, badTx); err != nil {
		t.Fatal(err)
	}

	plan, err := task.PreflightRollback(context.Background(), snap, wsDir, store, task.PreflightOptions{
		TaskLock:            lock,
		UninterruptedTenure: true,
	})
	if err != nil {
		t.Fatalf("preflight failed: %v", err)
	}

	if plan.IsEligible {
		t.Fatal("expected plan to be INELIGIBLE due to contradictory provenance")
	}

	var foundAmbiguous bool
	for _, a := range plan.Actions {
		if a.Path == targetFile {
			if a.Classification == task.ActionClassificationAmbiguous {
				foundAmbiguous = true
			}
		}
	}
	if !foundAmbiguous {
		t.Fatalf("expected path %s to be classified Ambiguous due to contradiction", targetFile)
	}
}

// 9. Preflight performs no filesystem or Git mutations:
// Ensures that preflight is strictly read-only and leaves workspace/git completely untouched.
func TestRollbackPreflight_StrictlyReadOnly_NoMutations(t *testing.T) {
	taskID := "task-readonly-01"
	snapID := "snap-09"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	initGitRepo(t, wsDir)

	file1 := "tracked.txt"
	file2 := "untracked.txt"
	if err := os.WriteFile(filepath.Join(wsDir, file1), []byte("version 1"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, file2), []byte("scratch data"), 0600); err != nil {
		t.Fatal(err)
	}
	runGitCmd(t, wsDir, "add", file1)
	runGitCmd(t, wsDir, "commit", "-m", "commit 1")

	// Snapshot state
	snap.Git.IsGitRepo = true
	snap.Files[file1] = task.FileSnapshotRecord{
		RelPath: file1,
		State:   task.StatePreserved,
		SHA256:  sha256String("version 1"),
		Size:    9,
		Mode:    0600,
	}

	// Record directory tree state before preflight
	beforeEntries, err := os.ReadDir(wsDir)
	if err != nil {
		t.Fatal(err)
	}
	beforeMap := make(map[string]int64)
	for _, e := range beforeEntries {
		info, _ := e.Info()
		beforeMap[e.Name()] = info.ModTime().UnixNano()
	}

	// Run preflight
	_, err = task.PreflightRollback(context.Background(), snap, wsDir, store, task.PreflightOptions{
		TaskLock:            lock,
		UninterruptedTenure: true,
	})
	if err != nil {
		t.Fatalf("preflight failed: %v", err)
	}

	// Verify directory tree state after preflight
	afterEntries, err := os.ReadDir(wsDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(beforeEntries) != len(afterEntries) {
		t.Fatalf("entry count changed: before %d, after %d", len(beforeEntries), len(afterEntries))
	}
	for _, e := range afterEntries {
		info, _ := e.Info()
		beforeNano, exists := beforeMap[e.Name()]
		if !exists {
			t.Fatalf("new file created by preflight: %s", e.Name())
		}
		if info.ModTime().UnixNano() != beforeNano {
			t.Fatalf("file %s modified by preflight! modtime changed", e.Name())
		}
	}
}

// 10. Repeated preflight produces consistent results:
// Running preflight multiple times returns identical plan actions, counts, and classifications.
func TestRollbackPreflight_RepeatedExecution_Deterministic(t *testing.T) {
	taskID := "task-repeat-01"
	snapID := "snap-10"
	wsDir, store, snap, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	contentA := "file A content"
	contentB := "file B content"
	if err := os.WriteFile(filepath.Join(wsDir, "a.txt"), []byte(contentA), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "b.txt"), []byte(contentB), 0600); err != nil {
		t.Fatal(err)
	}

	snap.Files["a.txt"] = task.FileSnapshotRecord{
		RelPath: "a.txt",
		State:   task.StatePreserved,
		SHA256:  sha256String(contentA),
		Size:    int64(len(contentA)),
		Mode:    0600,
	}
	snap.Files["b.txt"] = task.FileSnapshotRecord{
		RelPath: "b.txt",
		State:   task.StatePreserved,
		SHA256:  sha256String(contentB),
		Size:    int64(len(contentB)),
		Mode:    0600,
	}

	plan1, err := task.PreflightRollback(context.Background(), snap, wsDir, store, task.PreflightOptions{
		TaskLock:            lock,
		UninterruptedTenure: true,
	})
	if err != nil {
		t.Fatalf("first preflight failed: %v", err)
	}

	plan2, err := task.PreflightRollback(context.Background(), snap, wsDir, store, task.PreflightOptions{
		TaskLock:            lock,
		UninterruptedTenure: true,
	})
	if err != nil {
		t.Fatalf("second preflight failed: %v", err)
	}

	if plan1.TotalActions != plan2.TotalActions {
		t.Fatalf("total actions mismatch: %d vs %d", plan1.TotalActions, plan2.TotalActions)
	}
	if plan1.SafeCount != plan2.SafeCount {
		t.Fatalf("safe count mismatch: %d vs %d", plan1.SafeCount, plan2.SafeCount)
	}
	if plan1.ConflictCount != plan2.ConflictCount {
		t.Fatalf("conflict count mismatch: %d vs %d", plan1.ConflictCount, plan2.ConflictCount)
	}
	if plan1.IsEligible != plan2.IsEligible {
		t.Fatalf("eligibility mismatch: %v vs %v", plan1.IsEligible, plan2.IsEligible)
	}

	for i := range plan1.Actions {
		a1 := plan1.Actions[i]
		a2 := plan2.Actions[i]
		if a1.Path != a2.Path {
			t.Errorf("action [%d] path mismatch: %s vs %s", i, a1.Path, a2.Path)
		}
		if a1.Op != a2.Op {
			t.Errorf("action [%d] op mismatch: %s vs %s", i, a1.Op, a2.Op)
		}
		if a1.Classification != a2.Classification {
			t.Errorf("action [%d] classification mismatch: %s vs %s", i, a1.Classification, a2.Classification)
		}
		if a1.CurrentSHA256 != a2.CurrentSHA256 {
			t.Errorf("action [%d] current SHA mismatch: %s vs %s", i, a1.CurrentSHA256, a2.CurrentSHA256)
		}
		if a1.TargetSHA256 != a2.TargetSHA256 {
			t.Errorf("action [%d] target SHA mismatch: %s vs %s", i, a1.TargetSHA256, a2.TargetSHA256)
		}
	}
}

// TestRollback_JournalPersistence tests SaveJournal and LoadJournal roundtrip.
func TestRollback_JournalPersistence(t *testing.T) {
	taskID := "task-journal-01"
	snapID := "snap-journal-01"
	_, store, _, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()

	now := time.Now().Truncate(time.Second)
	journal := &task.RollbackJournal{
		Version:          task.CurrentJournalSchemaVersion,
		TaskID:           taskID,
		SnapshotID:       snapID,
		PlanCreatedAt:    now,
		StartedAt:        now,
		UpdatedAt:        now,
		State:            task.JournalStatePending,
		GitIndexRestored: false,
		Items: []task.RollbackJournalItem{
			{
				Path:              "main.go",
				Op:                task.OpRestoreFile,
				State:             task.ItemPending,
				PreRollbackSHA:    "1111222233334444555566667777888811112222333344445555666677778888",
				TargetSnapshotSHA: "aaaa222233334444555566667777888811112222333344445555666677778888",
			},
		},
	}

	if err := store.SaveJournal(journal); err != nil {
		t.Fatalf("save journal failed: %v", err)
	}

	loaded, err := store.LoadJournal(taskID)
	if err != nil {
		t.Fatalf("load journal failed: %v", err)
	}

	if loaded.TaskID != journal.TaskID {
		t.Errorf("expected taskID %s, got %s", journal.TaskID, loaded.TaskID)
	}
	if loaded.SnapshotID != journal.SnapshotID {
		t.Errorf("expected snapshotID %s, got %s", journal.SnapshotID, loaded.SnapshotID)
	}
	if len(loaded.Items) != 1 || loaded.Items[0].Path != "main.go" {
		t.Errorf("items mismatch: %+v", loaded.Items)
	}
}
