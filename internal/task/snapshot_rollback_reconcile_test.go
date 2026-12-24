package task_test

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"forcefield/internal/task"
)

func writeRollbackFile(t *testing.T, baseDir, relPath, content string, mode os.FileMode) string {
	t.Helper()
	fullPath := filepath.Join(baseDir, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(fullPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fullPath, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(fullPath, mode)
	return sha256String(content)
}

// 1. OpRestoreFile: proven-applied and proven-unapplied cases.
func TestReconcile_OpRestoreFile_ProvenApplied_And_ProvenUnapplied(t *testing.T) {
	taskID := "task-recon-restore-01"
	snapID := "snap-recon-restore-01"
	wsDir, store, _, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()
	rbDir, _ := store.RollbackDir(taskID)

	relPath := "restore.txt"
	preContent := "pre-rollback original content"
	preSHA := writeRollbackFile(t, rbDir, "backup/restore.txt", preContent, 0644)

	targetContent := "target snapshot restored content"
	targetSHA := writeRollbackFile(t, rbDir, "staging/restore.txt", targetContent, 0644)

	item := &task.RollbackJournalItem{
		Path:              relPath,
		Op:                task.OpRestoreFile,
		State:             task.ItemStaged,
		PreRollbackSHA:    preSHA,
		TargetSnapshotSHA: targetSHA,
		BackupRelPath:     "backup/restore.txt",
		StagingRelPath:    "staging/restore.txt",
		PreRollbackMode:   0644,
		TargetMode:        0644,
	}

	// Subtest 1: Live file matches PreRollbackSHA -> ProvenUnapplied
	writeRollbackFile(t, wsDir, relPath, preContent, 0644)
	resUnapplied := task.ReconcileRollbackItem(context.Background(), wsDir, rbDir, item)
	if resUnapplied.Classification != task.ItemClassificationProvenUnapplied {
		t.Fatalf("expected ProvenUnapplied, got %s (reason: %s)", resUnapplied.Classification, resUnapplied.Reason)
	}
	if !resUnapplied.OriginalExists || resUnapplied.OriginalSHA != preSHA {
		t.Fatalf("unexpected original file details: %+v", resUnapplied)
	}
	if !resUnapplied.BackupValid || !resUnapplied.StagingValid {
		t.Fatalf("expected backup and staging valid: %+v", resUnapplied)
	}

	// Subtest 2: Live file matches TargetSnapshotSHA -> ProvenApplied
	writeRollbackFile(t, wsDir, relPath, targetContent, 0644)
	resApplied := task.ReconcileRollbackItem(context.Background(), wsDir, rbDir, item)
	if resApplied.Classification != task.ItemClassificationProvenApplied {
		t.Fatalf("expected ProvenApplied, got %s (reason: %s)", resApplied.Classification, resApplied.Reason)
	}
	if !resApplied.OriginalExists || resApplied.OriginalSHA != targetSHA {
		t.Fatalf("unexpected original file details: %+v", resApplied)
	}
}

// 2. OpRecreateFile: proven-applied and proven-unapplied cases.
func TestReconcile_OpRecreateFile_ProvenApplied_And_ProvenUnapplied(t *testing.T) {
	taskID := "task-recon-recreate-01"
	snapID := "snap-recon-recreate-01"
	wsDir, store, _, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()
	rbDir, _ := store.RollbackDir(taskID)

	relPath := "recreate.txt"
	targetContent := "target snapshot recreated content"
	targetSHA := writeRollbackFile(t, rbDir, "staging/recreate.txt", targetContent, 0644)

	item := &task.RollbackJournalItem{
		Path:              relPath,
		Op:                task.OpRecreateFile,
		State:             task.ItemStaged,
		TargetSnapshotSHA: targetSHA,
		StagingRelPath:    "staging/recreate.txt",
		TargetMode:        0644,
	}

	// Subtest 1: Live file absent -> ProvenUnapplied
	_ = os.Remove(filepath.Join(wsDir, relPath))
	resUnapplied := task.ReconcileRollbackItem(context.Background(), wsDir, rbDir, item)
	if resUnapplied.Classification != task.ItemClassificationProvenUnapplied {
		t.Fatalf("expected ProvenUnapplied, got %s (reason: %s)", resUnapplied.Classification, resUnapplied.Reason)
	}
	if resUnapplied.OriginalExists {
		t.Fatalf("expected OriginalExists=false, got true")
	}

	// Subtest 2: Live file present matching TargetSnapshotSHA -> ProvenApplied
	writeRollbackFile(t, wsDir, relPath, targetContent, 0644)
	resApplied := task.ReconcileRollbackItem(context.Background(), wsDir, rbDir, item)
	if resApplied.Classification != task.ItemClassificationProvenApplied {
		t.Fatalf("expected ProvenApplied, got %s (reason: %s)", resApplied.Classification, resApplied.Reason)
	}
	if !resApplied.OriginalExists || resApplied.OriginalSHA != targetSHA {
		t.Fatalf("unexpected original details: %+v", resApplied)
	}
}

// 3. OpQuarantineFile: four basic source/destination combinations.
func TestReconcile_OpQuarantineFile_FourCombinations(t *testing.T) {
	taskID := "task-recon-quarantine-01"
	snapID := "snap-recon-quarantine-01"
	wsDir, store, _, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()
	rbDir, _ := store.RollbackDir(taskID)

	relPath := "agent_created.txt"
	agentContent := "agent generated file"
	agentSHA := writeRollbackFile(t, rbDir, "backup/agent_created.txt", agentContent, 0644)

	item := &task.RollbackJournalItem{
		Path:              relPath,
		Op:                task.OpQuarantineFile,
		State:             task.ItemStaged,
		PreRollbackSHA:    agentSHA,
		BackupRelPath:     "backup/agent_created.txt",
		QuarantineRelPath: "quarantined/agent_created.txt",
		PreRollbackMode:   0644,
	}

	wsFile := filepath.Join(wsDir, relPath)
	qFile := filepath.Join(rbDir, "quarantined", relPath)

	// Combination 1: Source present (matching SHA), destination absent -> ProvenUnapplied
	writeRollbackFile(t, wsDir, relPath, agentContent, 0644)
	_ = os.Remove(qFile)
	res1 := task.ReconcileRollbackItem(context.Background(), wsDir, rbDir, item)
	if res1.Classification != task.ItemClassificationProvenUnapplied {
		t.Fatalf("Comb 1: expected ProvenUnapplied, got %s (reason: %s)", res1.Classification, res1.Reason)
	}

	// Combination 2: Source absent, destination present (matching SHA) -> ProvenApplied
	_ = os.Remove(wsFile)
	writeRollbackFile(t, rbDir, "quarantined/agent_created.txt", agentContent, 0644)
	res2 := task.ReconcileRollbackItem(context.Background(), wsDir, rbDir, item)
	if res2.Classification != task.ItemClassificationProvenApplied {
		t.Fatalf("Comb 2: expected ProvenApplied, got %s (reason: %s)", res2.Classification, res2.Reason)
	}

	// Combination 3: Both present -> Conflict
	writeRollbackFile(t, wsDir, relPath, agentContent, 0644)
	writeRollbackFile(t, rbDir, "quarantined/agent_created.txt", agentContent, 0644)
	res3 := task.ReconcileRollbackItem(context.Background(), wsDir, rbDir, item)
	if res3.Classification != task.ItemClassificationConflict {
		t.Fatalf("Comb 3: expected Conflict, got %s (reason: %s)", res3.Classification, res3.Reason)
	}

	// Combination 4: Both absent -> Ambiguous
	_ = os.Remove(wsFile)
	_ = os.Remove(qFile)
	res4 := task.ReconcileRollbackItem(context.Background(), wsDir, rbDir, item)
	if res4.Classification != task.ItemClassificationAmbiguous {
		t.Fatalf("Comb 4: expected Ambiguous, got %s (reason: %s)", res4.Classification, res4.Reason)
	}
}

// 4. OpNoop: applied matching state and conflict on mismatch/missing.
func TestReconcile_OpNoop_Applied_And_Conflict(t *testing.T) {
	taskID := "task-recon-noop-01"
	snapID := "snap-recon-noop-01"
	wsDir, store, _, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()
	rbDir, _ := store.RollbackDir(taskID)

	relPath := "unchanged.txt"
	content := "baseline unchanged content"
	sha := sha256String(content)

	item := &task.RollbackJournalItem{
		Path:              relPath,
		Op:                task.OpNoop,
		State:             task.ItemSkippedNoop,
		TargetSnapshotSHA: sha,
		TargetMode:        0644,
	}

	// Subtest 1: Live file matches TargetSnapshotSHA -> ProvenApplied
	writeRollbackFile(t, wsDir, relPath, content, 0644)
	resApplied := task.ReconcileRollbackItem(context.Background(), wsDir, rbDir, item)
	if resApplied.Classification != task.ItemClassificationProvenApplied {
		t.Fatalf("expected ProvenApplied, got %s (reason: %s)", resApplied.Classification, resApplied.Reason)
	}

	// Subtest 2: Live file missing -> Conflict
	_ = os.Remove(filepath.Join(wsDir, relPath))
	resMissing := task.ReconcileRollbackItem(context.Background(), wsDir, rbDir, item)
	if resMissing.Classification != task.ItemClassificationConflict {
		t.Fatalf("expected Conflict on missing noop, got %s", resMissing.Classification)
	}

	// Subtest 3: Live file modified -> Conflict
	writeRollbackFile(t, wsDir, relPath, "externally modified content", 0644)
	resModified := task.ReconcileRollbackItem(context.Background(), wsDir, rbDir, item)
	if resModified.Classification != task.ItemClassificationConflict {
		t.Fatalf("expected Conflict on modified noop, got %s", resModified.Classification)
	}
}

// 5. Missing files and unexpected hashes across operations.
func TestReconcile_MissingFiles_And_UnexpectedHashes(t *testing.T) {
	taskID := "task-recon-unexpected-01"
	snapID := "snap-recon-unexpected-01"
	wsDir, store, _, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()
	rbDir, _ := store.RollbackDir(taskID)

	// A. OpRestoreFile: missing live file -> Conflict
	itemRestore := &task.RollbackJournalItem{
		Path:              "restore_missing.txt",
		Op:                task.OpRestoreFile,
		State:             task.ItemStaged,
		PreRollbackSHA:    writeRollbackFile(t, rbDir, "backup/restore_missing.txt", "pre", 0644),
		TargetSnapshotSHA: writeRollbackFile(t, rbDir, "staging/restore_missing.txt", "target", 0644),
		BackupRelPath:     "backup/restore_missing.txt",
		StagingRelPath:    "staging/restore_missing.txt",
		PreRollbackMode:   0644,
		TargetMode:        0644,
	}
	resRestoreMissing := task.ReconcileRollbackItem(context.Background(), wsDir, rbDir, itemRestore)
	if resRestoreMissing.Classification != task.ItemClassificationConflict {
		t.Fatalf("expected Conflict for missing restore file, got %s", resRestoreMissing.Classification)
	}

	// B. OpRestoreFile: unexpected live hash -> Conflict
	writeRollbackFile(t, wsDir, "restore_missing.txt", "corrupted / unexpected content", 0644)
	resRestoreUnexpected := task.ReconcileRollbackItem(context.Background(), wsDir, rbDir, itemRestore)
	if resRestoreUnexpected.Classification != task.ItemClassificationConflict {
		t.Fatalf("expected Conflict for unexpected restore content, got %s", resRestoreUnexpected.Classification)
	}

	// C. OpRecreateFile: unexpected live hash -> Conflict
	itemRecreate := &task.RollbackJournalItem{
		Path:              "recreate_unexpected.txt",
		Op:                task.OpRecreateFile,
		State:             task.ItemStaged,
		TargetSnapshotSHA: writeRollbackFile(t, rbDir, "staging/recreate_unexpected.txt", "target", 0644),
		StagingRelPath:    "staging/recreate_unexpected.txt",
		TargetMode:        0644,
	}
	writeRollbackFile(t, wsDir, "recreate_unexpected.txt", "unexpected existing content", 0644)
	resRecreateUnexpected := task.ReconcileRollbackItem(context.Background(), wsDir, rbDir, itemRecreate)
	if resRecreateUnexpected.Classification != task.ItemClassificationConflict {
		t.Fatalf("expected Conflict for unexpected recreate content, got %s", resRecreateUnexpected.Classification)
	}

	// D. OpQuarantineFile: unexpected content at original path -> Conflict
	itemQuarantine := &task.RollbackJournalItem{
		Path:              "quarantine_unexpected.txt",
		Op:                task.OpQuarantineFile,
		State:             task.ItemStaged,
		PreRollbackSHA:    writeRollbackFile(t, rbDir, "backup/quarantine_unexpected.txt", "expected agent bytes", 0644),
		BackupRelPath:     "backup/quarantine_unexpected.txt",
		QuarantineRelPath: "quarantined/quarantine_unexpected.txt",
		PreRollbackMode:   0644,
	}
	writeRollbackFile(t, wsDir, "quarantine_unexpected.txt", "unexpected drift", 0644)
	resQuarantineUnexpected := task.ReconcileRollbackItem(context.Background(), wsDir, rbDir, itemQuarantine)
	if resQuarantineUnexpected.Classification != task.ItemClassificationConflict {
		t.Fatalf("expected Conflict for unexpected quarantine source, got %s", resQuarantineUnexpected.Classification)
	}

	// E. OpQuarantineFile: unexpected content at quarantine destination -> Conflict
	_ = os.Remove(filepath.Join(wsDir, "quarantine_unexpected.txt"))
	writeRollbackFile(t, rbDir, "quarantined/quarantine_unexpected.txt", "corrupt quarantine content", 0644)
	resQuarantineDestUnexpected := task.ReconcileRollbackItem(context.Background(), wsDir, rbDir, itemQuarantine)
	if resQuarantineDestUnexpected.Classification != task.ItemClassificationConflict {
		t.Fatalf("expected Conflict for unexpected quarantine destination, got %s", resQuarantineDestUnexpected.Classification)
	}
}

// 6. Mode mismatches produce Conflict on POSIX platforms.
func TestReconcile_ModeMismatches(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix file permission bits not applicable on Windows")
	}

	taskID := "task-recon-modes-01"
	snapID := "snap-recon-modes-01"
	wsDir, store, _, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()
	rbDir, _ := store.RollbackDir(taskID)

	// OpRestoreFile: live file has target content, but mode 0644 instead of expected 0755
	targetContent := "#!/bin/sh\necho hi\n"
	targetSHA := writeRollbackFile(t, rbDir, "staging/script.sh", targetContent, 0755)
	preContent := "#!/bin/sh\necho old\n"
	preSHA := writeRollbackFile(t, rbDir, "backup/script.sh", preContent, 0644)

	itemRestore := &task.RollbackJournalItem{
		Path:              "script.sh",
		Op:                task.OpRestoreFile,
		State:             task.ItemStaged,
		PreRollbackSHA:    preSHA,
		TargetSnapshotSHA: targetSHA,
		BackupRelPath:     "backup/script.sh",
		StagingRelPath:    "staging/script.sh",
		PreRollbackMode:   0644,
		TargetMode:        0755,
	}

	// Content matches target, but mode is 0644 (mismatch with 0755)
	writeRollbackFile(t, wsDir, "script.sh", targetContent, 0644)
	resModeMismatch := task.ReconcileRollbackItem(context.Background(), wsDir, rbDir, itemRestore)
	if resModeMismatch.Classification != task.ItemClassificationConflict {
		t.Fatalf("expected Conflict on restore mode mismatch, got %s (reason: %s)", resModeMismatch.Classification, resModeMismatch.Reason)
	}

	// Pre-rollback mode mismatch: content matches pre-rollback, but mode is 0777 instead of 0644
	writeRollbackFile(t, wsDir, "script.sh", preContent, 0777)
	resPreModeMismatch := task.ReconcileRollbackItem(context.Background(), wsDir, rbDir, itemRestore)
	if resPreModeMismatch.Classification != task.ItemClassificationConflict {
		t.Fatalf("expected Conflict on pre-rollback mode mismatch, got %s (reason: %s)", resPreModeMismatch.Classification, resPreModeMismatch.Reason)
	}

	// OpRecreateFile: content matches target, but mode is 0644 instead of 0755
	itemRecreate := &task.RollbackJournalItem{
		Path:              "recreate_script.sh",
		Op:                task.OpRecreateFile,
		State:             task.ItemStaged,
		TargetSnapshotSHA: targetSHA,
		StagingRelPath:    "staging/script.sh",
		TargetMode:        0755,
	}
	writeRollbackFile(t, wsDir, "recreate_script.sh", targetContent, 0644)
	resRecreateMode := task.ReconcileRollbackItem(context.Background(), wsDir, rbDir, itemRecreate)
	if resRecreateMode.Classification != task.ItemClassificationConflict {
		t.Fatalf("expected Conflict on recreate mode mismatch, got %s", resRecreateMode.Classification)
	}
}

// 7. OpQuarantineFile: invalid or missing persisted quarantine relative paths.
func TestReconcile_OpQuarantineFile_InvalidOrMissingPaths(t *testing.T) {
	taskID := "task-recon-q-invalid-01"
	snapID := "snap-recon-q-invalid-01"
	wsDir, store, _, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()
	rbDir, _ := store.RollbackDir(taskID)

	content := "agent content"
	sha := writeRollbackFile(t, rbDir, "backup/file.txt", content, 0644)
	writeRollbackFile(t, wsDir, "file.txt", content, 0644)

	invalidPaths := []struct {
		name string
		path string
	}{
		{"empty", ""},
		{"escaping_traversal", "quarantined/../outside.txt"},
		{"wrong_prefix", "staging/file.txt"},
		{"mismatched_subpath", "quarantined/other_name.txt"},
		{"backslash", "quarantined\\file.txt"},
	}

	for _, tc := range invalidPaths {
		t.Run(tc.name, func(t *testing.T) {
			item := &task.RollbackJournalItem{
				Path:              "file.txt",
				Op:                task.OpQuarantineFile,
				State:             task.ItemStaged,
				PreRollbackSHA:    sha,
				BackupRelPath:     "backup/file.txt",
				QuarantineRelPath: tc.path,
				PreRollbackMode:   0644,
			}

			res := task.ReconcileRollbackItem(context.Background(), wsDir, rbDir, item)
			if res.Classification != task.ItemClassificationInvalidJournal {
				t.Fatalf("expected InvalidJournal for path %q, got %s (reason: %s)", tc.path, res.Classification, res.Reason)
			}
		})
	}
}

// 8. ItemApplied with valid and invalid physical state.
func TestReconcile_ItemApplied_Valid_And_Invalid_PhysicalState(t *testing.T) {
	taskID := "task-recon-applied-01"
	snapID := "snap-recon-applied-01"
	wsDir, store, _, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()
	rbDir, _ := store.RollbackDir(taskID)

	relPath := "applied_check.txt"
	targetContent := "target baseline content"
	targetSHA := writeRollbackFile(t, rbDir, "staging/applied_check.txt", targetContent, 0644)
	preContent := "pre-rollback agent content"
	preSHA := writeRollbackFile(t, rbDir, "backup/applied_check.txt", preContent, 0644)

	item := &task.RollbackJournalItem{
		Path:              relPath,
		Op:                task.OpRestoreFile,
		State:             task.ItemApplied, // Journal claims applied
		PreRollbackSHA:    preSHA,
		TargetSnapshotSHA: targetSHA,
		BackupRelPath:     "backup/applied_check.txt",
		StagingRelPath:    "staging/applied_check.txt",
		PreRollbackMode:   0644,
		TargetMode:        0644,
	}

	// Case 1: Physical state confirms target content -> ProvenApplied
	writeRollbackFile(t, wsDir, relPath, targetContent, 0644)
	resValid := task.ReconcileRollbackItem(context.Background(), wsDir, rbDir, item)
	if resValid.Classification != task.ItemClassificationProvenApplied {
		t.Fatalf("expected ProvenApplied, got %s (reason: %s)", resValid.Classification, resValid.Reason)
	}

	// Case 2: Physical state still has pre-rollback content (journal was lying/outdated) -> Conflict
	writeRollbackFile(t, wsDir, relPath, preContent, 0644)
	resInvalid := task.ReconcileRollbackItem(context.Background(), wsDir, rbDir, item)
	if resInvalid.Classification != task.ItemClassificationConflict {
		t.Fatalf("expected Conflict for invalid physical state claiming ItemApplied, got %s (reason: %s)", resInvalid.Classification, resInvalid.Reason)
	}

	// Case 3: Physical file missing entirely -> Conflict
	_ = os.Remove(filepath.Join(wsDir, relPath))
	resMissing := task.ReconcileRollbackItem(context.Background(), wsDir, rbDir, item)
	if resMissing.Classification != task.ItemClassificationConflict {
		t.Fatalf("expected Conflict for missing file claiming ItemApplied, got %s", resMissing.Classification)
	}
}

// 9. Non-empty item.Error with applied, unapplied, and ambiguous physical state.
func TestReconcile_ItemError_Applied_Unapplied_Ambiguous(t *testing.T) {
	taskID := "task-recon-error-01"
	snapID := "snap-recon-error-01"
	wsDir, store, _, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()
	rbDir, _ := store.RollbackDir(taskID)

	relPath := "error_check.txt"
	targetContent := "target baseline content"
	targetSHA := writeRollbackFile(t, rbDir, "staging/error_check.txt", targetContent, 0644)
	preContent := "pre-rollback agent content"
	preSHA := writeRollbackFile(t, rbDir, "backup/error_check.txt", preContent, 0644)

	// A. Applied physical state + item.Error:
	// "Physical evidence proving the operation applied may be reconciled as applied."
	itemAppliedWithError := &task.RollbackJournalItem{
		Path:              relPath,
		Op:                task.OpRestoreFile,
		State:             task.ItemStaged,
		PreRollbackSHA:    preSHA,
		TargetSnapshotSHA: targetSHA,
		BackupRelPath:     "backup/error_check.txt",
		StagingRelPath:    "staging/error_check.txt",
		PreRollbackMode:   0644,
		TargetMode:        0644,
		Error:             "transient network or checkpoint timeout after move",
	}
	writeRollbackFile(t, wsDir, relPath, targetContent, 0644)
	resApplied := task.ReconcileRollbackItem(context.Background(), wsDir, rbDir, itemAppliedWithError)
	if resApplied.Classification != task.ItemClassificationProvenApplied {
		t.Fatalf("expected ProvenApplied, got %s (reason: %s)", resApplied.Classification, resApplied.Reason)
	}
	// Error was preserved and noted in reason
	if !strings.Contains(resApplied.Reason, itemAppliedWithError.Error) {
		t.Fatalf("expected error preserved in reason, got %s", resApplied.Reason)
	}

	// B. Unapplied physical state + item.Error:
	// "Proven unapplied must halt. Do not automatically retry." -> Conflict
	itemUnappliedWithError := &task.RollbackJournalItem{
		Path:              relPath,
		Op:                task.OpRestoreFile,
		State:             task.ItemStaged,
		PreRollbackSHA:    preSHA,
		TargetSnapshotSHA: targetSHA,
		BackupRelPath:     "backup/error_check.txt",
		StagingRelPath:    "staging/error_check.txt",
		PreRollbackMode:   0644,
		TargetMode:        0644,
		Error:             "prior chmod failure",
	}
	writeRollbackFile(t, wsDir, relPath, preContent, 0644)
	resUnapplied := task.ReconcileRollbackItem(context.Background(), wsDir, rbDir, itemUnappliedWithError)
	if resUnapplied.Classification != task.ItemClassificationConflict {
		t.Fatalf("expected Conflict for unapplied item with error (halt retry), got %s (reason: %s)", resUnapplied.Classification, resUnapplied.Reason)
	}

	// C. Ambiguous physical state + item.Error:
	// "Ambiguous or conflicting state must halt." -> Ambiguous
	qRelPath := "q_error.txt"
	qContent := "quarantine content"
	qSHA := writeRollbackFile(t, rbDir, "backup/q_error.txt", qContent, 0644)

	itemAmbiguousWithError := &task.RollbackJournalItem{
		Path:              qRelPath,
		Op:                task.OpQuarantineFile,
		State:             task.ItemStaged,
		PreRollbackSHA:    qSHA,
		BackupRelPath:     "backup/q_error.txt",
		QuarantineRelPath: "quarantined/q_error.txt",
		PreRollbackMode:   0644,
		Error:             "crash during quarantine move",
	}
	// Both paths absent -> ambiguous physical state
	_ = os.Remove(filepath.Join(wsDir, qRelPath))
	_ = os.Remove(filepath.Join(rbDir, "quarantined", qRelPath))

	resAmbiguous := task.ReconcileRollbackItem(context.Background(), wsDir, rbDir, itemAmbiguousWithError)
	if resAmbiguous.Classification != task.ItemClassificationAmbiguous {
		t.Fatalf("expected Ambiguous for both absent quarantine with error, got %s", resAmbiguous.Classification)
	}
}

// 10. ItemFailed fails closed immediately.
func TestReconcile_ItemFailed_FailsClosed(t *testing.T) {
	taskID := "task-recon-failed-01"
	snapID := "snap-recon-failed-01"
	wsDir, store, _, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()
	rbDir, _ := store.RollbackDir(taskID)

	itemFailed := &task.RollbackJournalItem{
		Path:              "failed_item.txt",
		Op:                task.OpRestoreFile,
		State:             task.ItemFailed,
		PreRollbackSHA:    writeRollbackFile(t, rbDir, "backup/failed_item.txt", "pre", 0644),
		TargetSnapshotSHA: writeRollbackFile(t, rbDir, "staging/failed_item.txt", "target", 0644),
		BackupRelPath:     "backup/failed_item.txt",
		StagingRelPath:    "staging/failed_item.txt",
		Error:             "unrecoverable I/O error during apply",
	}

	// Even if physical state happens to match target, ItemFailed must fail closed!
	writeRollbackFile(t, wsDir, "failed_item.txt", "target", 0644)
	res := task.ReconcileRollbackItem(context.Background(), wsDir, rbDir, itemFailed)
	if res.Classification != task.ItemClassificationConflict {
		t.Fatalf("expected ItemFailed to fail closed with Conflict, got %s (reason: %s)", res.Classification, res.Reason)
	}
	if !strings.Contains(res.Reason, "failed closed") {
		t.Fatalf("expected 'failed closed' in reason, got %s", res.Reason)
	}
}

// 11. InvalidJournal: nil items, invalid paths, unknown ops, corrupt evidence.
func TestReconcile_InvalidJournal(t *testing.T) {
	wsDir := t.TempDir()
	rbDir := t.TempDir()

	// Nil item
	resNil := task.ReconcileRollbackItem(context.Background(), wsDir, rbDir, nil)
	if resNil.Classification != task.ItemClassificationInvalidJournal {
		t.Fatalf("expected InvalidJournal for nil item, got %s", resNil.Classification)
	}

	// Invalid path traversal
	itemInvalidPath := &task.RollbackJournalItem{
		Path: "../escaping.txt",
		Op:   task.OpRestoreFile,
	}
	resPath := task.ReconcileRollbackItem(context.Background(), wsDir, rbDir, itemInvalidPath)
	if resPath.Classification != task.ItemClassificationInvalidJournal {
		t.Fatalf("expected InvalidJournal for path traversal, got %s", resPath.Classification)
	}

	// Unknown operation
	itemUnknownOp := &task.RollbackJournalItem{
		Path: "valid.txt",
		Op:   "unknown_op",
	}
	resOp := task.ReconcileRollbackItem(context.Background(), wsDir, rbDir, itemUnknownOp)
	if resOp.Classification != task.ItemClassificationInvalidJournal {
		t.Fatalf("expected InvalidJournal for unknown op, got %s", resOp.Classification)
	}
}

// 12. Strictly read-only behavior: verify workspace files, blobs, and journal remain unchanged.
func TestReconcile_StrictlyReadOnly_NoMutations(t *testing.T) {
	taskID := "task-recon-readonly-01"
	snapID := "snap-recon-readonly-01"
	wsDir, store, _, lock := setupRollbackTestWorkspace(t, taskID, snapID)
	defer lock.Release()
	rbDir, _ := store.RollbackDir(taskID)

	rel1 := "file1.txt"
	c1 := "live file 1 content"
	s1 := writeRollbackFile(t, wsDir, rel1, c1, 0644)
	writeRollbackFile(t, rbDir, "backup/file1.txt", c1, 0644)
	writeRollbackFile(t, rbDir, "staging/file1.txt", "target 1", 0644)

	rel2 := "file2.txt"
	c2 := "live file 2 content"
	s2 := writeRollbackFile(t, wsDir, rel2, c2, 0644)
	writeRollbackFile(t, rbDir, "backup/file2.txt", c2, 0644)

	item1 := &task.RollbackJournalItem{
		Path:              rel1,
		Op:                task.OpRestoreFile,
		State:             task.ItemStaged,
		PreRollbackSHA:    s1,
		TargetSnapshotSHA: sha256String("target 1"),
		BackupRelPath:     "backup/file1.txt",
		StagingRelPath:    "staging/file1.txt",
		PreRollbackMode:   0644,
		TargetMode:        0644,
	}
	item2 := &task.RollbackJournalItem{
		Path:              rel2,
		Op:                task.OpQuarantineFile,
		State:             task.ItemStaged,
		PreRollbackSHA:    s2,
		BackupRelPath:     "backup/file2.txt",
		QuarantineRelPath: "quarantined/file2.txt",
		PreRollbackMode:   0644,
	}

	// Capture filesystem state before reconciliation
	f1Before, err := os.ReadFile(filepath.Join(wsDir, rel1))
	if err != nil {
		t.Fatal(err)
	}
	f2Before, err := os.ReadFile(filepath.Join(wsDir, rel2))
	if err != nil {
		t.Fatal(err)
	}
	backup1Before, err := os.ReadFile(filepath.Join(rbDir, "backup", rel1))
	if err != nil {
		t.Fatal(err)
	}

	// Execute reconciliation
	_ = task.ReconcileRollbackItem(context.Background(), wsDir, rbDir, item1)
	_ = task.ReconcileRollbackItem(context.Background(), wsDir, rbDir, item2)

	// Verify all bytes are 100% identical after reconciliation
	f1After, err := os.ReadFile(filepath.Join(wsDir, rel1))
	if err != nil || string(f1After) != string(f1Before) {
		t.Fatalf("workspace file 1 was mutated during reconciliation!")
	}
	f2After, err := os.ReadFile(filepath.Join(wsDir, rel2))
	if err != nil || string(f2After) != string(f2Before) {
		t.Fatalf("workspace file 2 was mutated during reconciliation!")
	}
	backup1After, err := os.ReadFile(filepath.Join(rbDir, "backup", rel1))
	if err != nil || string(backup1After) != string(backup1Before) {
		t.Fatalf("rollback backup blob was mutated during reconciliation!")
	}
}
