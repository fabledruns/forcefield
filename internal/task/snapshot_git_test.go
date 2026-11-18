package task_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"forcefield/internal/task"
)

func initGitRepo(t *testing.T, dir string) {
	t.Helper()
	cmd := exec.Command("git", "init", "-q")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init failed: %v (%s)", err, string(out))
	}
	// Configure user for commits
	_ = exec.Command("git", "-C", dir, "config", "user.name", "ForcefieldTest").Run()
	_ = exec.Command("git", "-C", dir, "config", "user.email", "test@forcefield.local").Run()
}

func gitCommit(t *testing.T, dir, filename, content, msg string) {
	t.Helper()
	filePath := filepath.Join(dir, filename)
	if err := os.WriteFile(filePath, []byte(content), 0o644); err != nil {
		t.Fatalf("write file %s: %v", filename, err)
	}
	cmdAdd := exec.Command("git", "-C", dir, "add", filename)
	if out, err := cmdAdd.CombinedOutput(); err != nil {
		t.Fatalf("git add %s failed: %v (%s)", filename, err, string(out))
	}
	cmdCommit := exec.Command("git", "-C", dir, "commit", "-q", "-m", msg)
	if out, err := cmdCommit.CombinedOutput(); err != nil {
		t.Fatalf("git commit failed: %v (%s)", err, string(out))
	}
}

func gitStage(t *testing.T, dir, filename, content string) {
	t.Helper()
	filePath := filepath.Join(dir, filename)
	if err := os.WriteFile(filePath, []byte(content), 0o644); err != nil {
		t.Fatalf("write file %s: %v", filename, err)
	}
	cmdAdd := exec.Command("git", "-C", dir, "add", filename)
	if out, err := cmdAdd.CombinedOutput(); err != nil {
		t.Fatalf("git add %s failed: %v (%s)", filename, err, string(out))
	}
}

func acquireTaskLockForTest(t *testing.T, store *task.Store, taskID string) *task.TaskLock {
	t.Helper()
	lock, err := store.TryAcquireLock(taskID)
	if err != nil {
		t.Fatalf("TryAcquireLock failed for %s: %v", taskID, err)
	}
	return lock
}

func TestGitIndex_Discovery_NormalDirectory(t *testing.T) {
	wsDir := t.TempDir()
	initGitRepo(t, wsDir)
	gitCommit(t, wsDir, "initial.txt", "initial content", "initial commit")

	loc, err := task.DiscoverGitRepo(wsDir)
	if err != nil {
		t.Fatalf("DiscoverGitRepo failed: %v", err)
	}
	if !loc.IsGitRepo {
		t.Fatal("expected IsGitRepo = true")
	}
	if loc.IsLinkedWorktree {
		t.Fatal("expected IsLinkedWorktree = false")
	}
	if !strings.HasSuffix(filepath.ToSlash(loc.GitDir), "/.git") {
		t.Errorf("unexpected GitDir: %s", loc.GitDir)
	}
	if !strings.HasSuffix(filepath.ToSlash(loc.IndexPath), "/.git/index") {
		t.Errorf("unexpected IndexPath: %s", loc.IndexPath)
	}
}

func TestGitIndex_Discovery_SupportedGitFile(t *testing.T) {
	wsDir := t.TempDir()
	customGitDir := filepath.Join(wsDir, ".internal_git_repo")
	_ = os.MkdirAll(customGitDir, 0o755)
	initGitRepo(t, customGitDir)
	gitCommit(t, customGitDir, "hello.txt", "hello world", "init custom")

	// Create .git file in wsDir pointing to .internal_git_repo (relative path within workspace)
	gitFilePath := filepath.Join(wsDir, ".git")
	if err := os.WriteFile(gitFilePath, []byte("gitdir: .internal_git_repo\n"), 0o644); err != nil {
		t.Fatalf("write .git file: %v", err)
	}

	loc, err := task.DiscoverGitRepo(wsDir)
	if err != nil {
		t.Fatalf("DiscoverGitRepo failed for supported .git file: %v", err)
	}
	if !loc.IsGitRepo {
		t.Fatal("expected IsGitRepo = true")
	}
	if loc.IsLinkedWorktree {
		t.Fatal("expected IsLinkedWorktree = false")
	}
	expectedGitDir, _ := filepath.EvalSymlinks(customGitDir)
	if loc.GitDir != expectedGitDir {
		t.Errorf("expected GitDir %s, got %s", expectedGitDir, loc.GitDir)
	}
}

func TestGitIndex_Discovery_ExternalGitDir_Rejected(t *testing.T) {
	wsDir := t.TempDir()
	outsideDir := t.TempDir()
	initGitRepo(t, outsideDir)

	// Create .git file in wsDir pointing outside workspace
	gitFilePath := filepath.Join(wsDir, ".git")
	if err := os.WriteFile(gitFilePath, []byte("gitdir: "+outsideDir+"/.git\n"), 0o644); err != nil {
		t.Fatalf("write .git file: %v", err)
	}

	loc, err := task.DiscoverGitRepo(wsDir)
	if err == nil {
		t.Fatal("expected error for external gitdir, got nil")
	}
	if !errors.Is(err, task.ErrGitUnsupportedLayout) {
		t.Fatalf("expected ErrGitUnsupportedLayout, got: %v", err)
	}
	if loc == nil || !loc.IsLinkedWorktree {
		t.Errorf("expected IsLinkedWorktree = true in location report")
	}
	if loc == nil || loc.UnsupportedReason == "" {
		t.Errorf("expected UnsupportedReason to be recorded")
	}
}

func TestGitIndex_Discovery_ExternalCommonDir_Rejected(t *testing.T) {
	wsDir := t.TempDir()
	outsideDir := t.TempDir()

	internalGitDir := filepath.Join(wsDir, ".internal_git")
	_ = os.MkdirAll(internalGitDir, 0o755)

	// Create commondir file pointing to outsideDir
	commonDirPath := filepath.Join(internalGitDir, "commondir")
	if err := os.WriteFile(commonDirPath, []byte(outsideDir+"\n"), 0o644); err != nil {
		t.Fatalf("write commondir: %v", err)
	}

	// Create .git file pointing to internalGitDir
	gitFilePath := filepath.Join(wsDir, ".git")
	_ = os.WriteFile(gitFilePath, []byte("gitdir: .internal_git\n"), 0o644)

	loc, err := task.DiscoverGitRepo(wsDir)
	if err == nil {
		t.Fatal("expected error on external commondir, got nil")
	}
	if !errors.Is(err, task.ErrGitUnsupportedLayout) {
		t.Fatalf("expected ErrGitUnsupportedLayout, got: %v", err)
	}
	if loc == nil || !loc.IsLinkedWorktree {
		t.Errorf("expected IsLinkedWorktree = true")
	}
}

func TestGitIndex_ExactRawBytePreservation_AndBlobVerification(t *testing.T) {
	wsDir := t.TempDir()
	storeDir := t.TempDir()
	store := task.NewStore(storeDir)

	initGitRepo(t, wsDir)
	gitCommit(t, wsDir, "committed.txt", "v1", "commit 1")
	gitStage(t, wsDir, "staged.txt", "staged bytes \x00\x01\x02 \r\n test")

	indexPath := filepath.Join(wsDir, ".git", "index")
	rawBytesOnDisk, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatalf("read index on disk: %v", err)
	}
	expectedHash := sha256.Sum256(rawBytesOnDisk)
	expectedHex := hex.EncodeToString(expectedHash[:])

	snap := task.NewSnapshot("task-git-001", "snap-git-001", task.ScopeFullWorkspace)
	opts := task.DefaultCaptureOptions()

	res, err := task.CaptureWorkspaceBlobs(context.Background(), store, snap, wsDir, opts)
	if err != nil {
		t.Fatalf("CaptureWorkspaceBlobs failed: %v", err)
	}
	if res.HasFailures {
		t.Fatalf("expected no capture failures, got: %s", res.FailureReason)
	}

	if !snap.Git.IsGitRepo {
		t.Fatal("expected snap.Git.IsGitRepo = true")
	}
	if snap.Git.IndexSHA256 != expectedHex {
		t.Errorf("expected IndexSHA256 %s, got %s", expectedHex, snap.Git.IndexSHA256)
	}
	if snap.Git.IndexBackupRel != "blobs/"+expectedHex {
		t.Errorf("expected IndexBackupRel blobs/%s, got %s", expectedHex, snap.Git.IndexBackupRel)
	}
	if !snap.RollbackEligible {
		t.Fatalf("expected snapshot to be rollback eligible, got ineligible: %s", snap.IneligibleReason)
	}

	// Verify backup blob stored on disk matches exact bytes
	blobsDir, _ := store.BlobsDir(snap.TaskID)
	blobFile := filepath.Join(blobsDir, expectedHex)
	blobBytes, err := os.ReadFile(blobFile)
	if err != nil {
		t.Fatalf("read backup blob: %v", err)
	}
	if !bytes.Equal(blobBytes, rawBytesOnDisk) {
		t.Fatal("stored backup blob bytes do NOT match live index bytes exactly!")
	}
}

func TestGitIndex_SplitIndex_Rejection(t *testing.T) {
	wsDir := t.TempDir()
	storeDir := t.TempDir()
	store := task.NewStore(storeDir)

	initGitRepo(t, wsDir)
	gitCommit(t, wsDir, "file.txt", "content", "initial commit")

	// Enable split index
	_ = exec.Command("git", "-C", wsDir, "config", "core.splitIndex", "true").Run()
	cmdSplit := exec.Command("git", "-C", wsDir, "update-index", "--split-index")
	_ = cmdSplit.Run()

	snap := task.NewSnapshot("task-split", "snap-split", task.ScopeFullWorkspace)
	res, err := task.CaptureWorkspaceBlobs(context.Background(), store, snap, wsDir, task.DefaultCaptureOptions())
	if err != nil {
		t.Fatalf("CaptureWorkspaceBlobs returned error: %v", err)
	}

	if !res.HasFailures {
		t.Error("expected HasFailures = true for split index, got false")
	}
	if !snap.Git.IsSplitIndex {
		t.Errorf("expected snap.Git.IsSplitIndex = true, got false")
	}
	if snap.RollbackEligible {
		t.Errorf("expected RollbackEligible = false on split index, got true")
	}
	if !strings.Contains(strings.ToLower(snap.IneligibleReason), "split index") {
		t.Errorf("expected IneligibleReason to mention split index, got: %s", snap.IneligibleReason)
	}
}

func TestGitIndex_UnmergedIndex_Rejection(t *testing.T) {
	wsDir := t.TempDir()
	storeDir := t.TempDir()
	store := task.NewStore(storeDir)

	initGitRepo(t, wsDir)
	gitCommit(t, wsDir, "conflict.txt", "base line\n", "base commit")

	bOut, _ := exec.Command("git", "-C", wsDir, "branch", "--show-current").Output()
	initialBranch := strings.TrimSpace(string(bOut))
	if initialBranch == "" {
		initialBranch = "master"
	}

	// Create branch-a
	_ = exec.Command("git", "-C", wsDir, "checkout", "-b", "branch-a").Run()
	gitCommit(t, wsDir, "conflict.txt", "branch-a line\n", "branch a change")

	// Switch back and create branch-b
	_ = exec.Command("git", "-C", wsDir, "checkout", initialBranch).Run()
	_ = exec.Command("git", "-C", wsDir, "checkout", "-b", "branch-b").Run()
	gitCommit(t, wsDir, "conflict.txt", "branch-b line\n", "branch b change")

	// Merge branch-a into branch-b causing deliberate conflict
	_ = exec.Command("git", "-C", wsDir, "merge", "branch-a").Run()

	snap := task.NewSnapshot("task-conflict", "snap-conflict", task.ScopeFullWorkspace)
	res, err := task.CaptureWorkspaceBlobs(context.Background(), store, snap, wsDir, task.DefaultCaptureOptions())
	if err != nil {
		t.Fatalf("CaptureWorkspaceBlobs returned error: %v", err)
	}

	if !res.HasFailures {
		t.Error("expected HasFailures = true for merge conflict, got false")
	}
	if !snap.Git.HasConflicts {
		t.Errorf("expected snap.Git.HasConflicts = true, got false")
	}
	if snap.RollbackEligible {
		t.Errorf("expected RollbackEligible = false on unmerged index, got true")
	}
	if !strings.Contains(strings.ToLower(snap.IneligibleReason), "conflict") && !strings.Contains(strings.ToLower(snap.IneligibleReason), "unmerged") {
		t.Errorf("expected IneligibleReason to mention conflicts/unmerged, got: %s", snap.IneligibleReason)
	}
}

func TestGitIndex_IntentToAdd_Rejection(t *testing.T) {
	wsDir := t.TempDir()
	storeDir := t.TempDir()
	store := task.NewStore(storeDir)

	initGitRepo(t, wsDir)
	gitCommit(t, wsDir, "base.txt", "base", "base commit")

	// Create new untracked file and run `git add -N`
	_ = os.WriteFile(filepath.Join(wsDir, "intent.txt"), []byte("intent content\n"), 0o644)
	cmdN := exec.Command("git", "-C", wsDir, "add", "-N", "intent.txt")
	if out, err := cmdN.CombinedOutput(); err != nil {
		t.Fatalf("git add -N failed: %v (%s)", err, string(out))
	}

	snap := task.NewSnapshot("task-intent", "snap-intent", task.ScopeFullWorkspace)
	res, err := task.CaptureWorkspaceBlobs(context.Background(), store, snap, wsDir, task.DefaultCaptureOptions())
	if err != nil {
		t.Fatalf("CaptureWorkspaceBlobs returned error: %v", err)
	}

	if !res.HasFailures {
		t.Error("expected HasFailures = true for intent-to-add, got false")
	}
	if !snap.Git.HasIntentToAdd {
		t.Errorf("expected snap.Git.HasIntentToAdd = true, got false")
	}
	if snap.RollbackEligible {
		t.Errorf("expected RollbackEligible = false on intent-to-add, got true")
	}
	if !strings.Contains(strings.ToLower(snap.IneligibleReason), "intent-to-add") {
		t.Errorf("expected IneligibleReason to mention intent-to-add, got: %s", snap.IneligibleReason)
	}
}

func TestGitIndex_SparseCheckout_Rejection(t *testing.T) {
	wsDir := t.TempDir()
	storeDir := t.TempDir()
	store := task.NewStore(storeDir)

	initGitRepo(t, wsDir)
	gitCommit(t, wsDir, "included.txt", "inc", "commit 1")

	// Set sparse checkout configuration and pattern
	sparseInfoDir := filepath.Join(wsDir, ".git", "info")
	_ = os.MkdirAll(sparseInfoDir, 0o755)
	_ = os.WriteFile(filepath.Join(sparseInfoDir, "sparse-checkout"), []byte("included.txt\n"), 0o644)
	_ = exec.Command("git", "-C", wsDir, "config", "core.sparseCheckout", "true").Run()

	snap := task.NewSnapshot("task-sparse", "snap-sparse", task.ScopeFullWorkspace)
	res, err := task.CaptureWorkspaceBlobs(context.Background(), store, snap, wsDir, task.DefaultCaptureOptions())
	if err != nil {
		t.Fatalf("CaptureWorkspaceBlobs returned error: %v", err)
	}

	if !res.HasFailures {
		t.Error("expected HasFailures = true for sparse checkout, got false")
	}
	if !snap.Git.HasSparseCheckout {
		t.Errorf("expected snap.Git.HasSparseCheckout = true, got false")
	}
	if snap.RollbackEligible {
		t.Errorf("expected RollbackEligible = false on sparse checkout, got true")
	}
	if !strings.Contains(strings.ToLower(snap.IneligibleReason), "sparse checkout") {
		t.Errorf("expected IneligibleReason to mention sparse checkout, got: %s", snap.IneligibleReason)
	}
}

func TestGitIndex_GuardedRestoration_Success(t *testing.T) {
	wsDir := t.TempDir()
	storeDir := t.TempDir()
	store := task.NewStore(storeDir)
	taskID := "task-restore-001"

	initGitRepo(t, wsDir)
	gitCommit(t, wsDir, "base.txt", "v1", "base commit")

	// State A: Stage fileA
	gitStage(t, wsDir, "stagedA.txt", "staged A contents")
	indexABytes, _ := os.ReadFile(filepath.Join(wsDir, ".git", "index"))
	indexASHA := sha256.Sum256(indexABytes)
	indexAHex := hex.EncodeToString(indexASHA[:])

	snap := task.NewSnapshot(taskID, "snap-001", task.ScopeFullWorkspace)
	res, err := task.CaptureWorkspaceBlobs(context.Background(), store, snap, wsDir, task.DefaultCaptureOptions())
	if err != nil || res.HasFailures {
		t.Fatalf("initial capture failed: %v (fail: %s)", err, res.FailureReason)
	}
	if !snap.RollbackEligible {
		t.Fatalf("expected rollback eligible: %s", snap.IneligibleReason)
	}

	// State B: Now mutate index by staging fileB
	gitStage(t, wsDir, "stagedB.txt", "staged B contents")
	indexBBytes, _ := os.ReadFile(filepath.Join(wsDir, ".git", "index"))
	indexBSHA := sha256.Sum256(indexBBytes)
	indexBHex := hex.EncodeToString(indexBSHA[:])

	if indexAHex == indexBHex {
		t.Fatal("index hashes must differ after staging fileB")
	}

	// Acquire exclusive task lock
	lock := acquireTaskLockForTest(t, store, taskID)
	defer lock.Release()

	// Guarded restoration of State A, with precondition matching current State B
	restoreOpts := task.RestoreIndexOptions{
		TaskLock:       lock,
		ExpectedSHA256: indexBHex,
	}

	restoreRes, err := task.RestoreGitIndex(context.Background(), store, snap, wsDir, restoreOpts)
	if err != nil {
		t.Fatalf("RestoreGitIndex failed: %v", err)
	}
	if restoreRes.IndexSHA256 != indexAHex {
		t.Errorf("expected restored hash %s, got %s", indexAHex, restoreRes.IndexSHA256)
	}

	// Verify live .git/index now exactly matches State A
	restoredLiveBytes, err := os.ReadFile(filepath.Join(wsDir, ".git", "index"))
	if err != nil {
		t.Fatalf("read restored live index: %v", err)
	}
	if !bytes.Equal(restoredLiveBytes, indexABytes) {
		t.Fatal("restored live index does not match original State A bytes!")
	}

	// Run git status to verify Git recognizes the restored index
	cmdStatus := exec.Command("git", "-C", wsDir, "status", "--porcelain")
	statusOut, err := cmdStatus.CombinedOutput()
	if err != nil {
		t.Fatalf("git status failed on restored index: %v (%s)", err, string(statusOut))
	}
	statusStr := string(statusOut)
	if !strings.Contains(statusStr, "A  stagedA.txt") {
		t.Errorf("expected 'A  stagedA.txt' in status, got: %s", statusStr)
	}
	if strings.Contains(statusStr, "A  stagedB.txt") {
		t.Errorf("stagedB.txt should NOT be staged in restored index, got: %s", statusStr)
	}
}

func TestGitIndex_PreconditionFailure_ChangedLiveIndex(t *testing.T) {
	wsDir := t.TempDir()
	storeDir := t.TempDir()
	store := task.NewStore(storeDir)
	taskID := "task-precond"

	initGitRepo(t, wsDir)
	gitCommit(t, wsDir, "base.txt", "v1", "base commit")
	gitStage(t, wsDir, "staged.txt", "staged")

	snap := task.NewSnapshot(taskID, "snap-precond", task.ScopeFullWorkspace)
	_, _ = task.CaptureWorkspaceBlobs(context.Background(), store, snap, wsDir, task.DefaultCaptureOptions())

	// Current live index is modified
	gitStage(t, wsDir, "surprise.txt", "surprise change")
	currentLiveBytes, _ := os.ReadFile(filepath.Join(wsDir, ".git", "index"))

	lock := acquireTaskLockForTest(t, store, taskID)
	defer lock.Release()

	// Attempt restore with expected SHA that doesn't match current live index
	fakeExpectedSHA := strings.Repeat("0", 64)
	restoreOpts := task.RestoreIndexOptions{
		TaskLock:       lock,
		ExpectedSHA256: fakeExpectedSHA,
	}

	_, err := task.RestoreGitIndex(context.Background(), store, snap, wsDir, restoreOpts)
	if err == nil {
		t.Fatal("expected ErrIndexPreconditionFailed, got nil")
	}
	if !errors.Is(err, task.ErrIndexPreconditionFailed) {
		t.Fatalf("expected ErrIndexPreconditionFailed, got: %v", err)
	}

	// Live index must remain completely untouched
	afterBytes, _ := os.ReadFile(filepath.Join(wsDir, ".git", "index"))
	if !bytes.Equal(afterBytes, currentLiveBytes) {
		t.Fatal("live index was mutated despite precondition failure!")
	}
}

func TestGitIndex_CorruptedBackupBlob_Rejection(t *testing.T) {
	wsDir := t.TempDir()
	storeDir := t.TempDir()
	store := task.NewStore(storeDir)
	taskID := "task-corrupt-blob"

	initGitRepo(t, wsDir)
	gitCommit(t, wsDir, "f.txt", "data", "c1")

	snap := task.NewSnapshot(taskID, "snap-corrupt", task.ScopeFullWorkspace)
	_, _ = task.CaptureWorkspaceBlobs(context.Background(), store, snap, wsDir, task.DefaultCaptureOptions())

	// Deliberately corrupt backup blob in storage
	blobsDir, _ := store.BlobsDir(taskID)
	blobFile := filepath.Join(blobsDir, snap.Git.IndexSHA256)
	if err := os.WriteFile(blobFile, []byte("garbage corrupt content"), 0o600); err != nil {
		t.Fatalf("corrupt blob write: %v", err)
	}

	lock := acquireTaskLockForTest(t, store, taskID)
	defer lock.Release()

	liveBytes, _ := os.ReadFile(filepath.Join(wsDir, ".git", "index"))
	liveHash := sha256.Sum256(liveBytes)
	liveHex := hex.EncodeToString(liveHash[:])

	_, err := task.RestoreGitIndex(context.Background(), store, snap, wsDir, task.RestoreIndexOptions{
		TaskLock:       lock,
		ExpectedSHA256: liveHex,
	})
	if err == nil {
		t.Fatal("expected error on corrupt backup blob, got nil")
	}
	if !errors.Is(err, task.ErrBlobCorrupt) {
		t.Fatalf("expected ErrBlobCorrupt, got: %v", err)
	}
}

func TestGitIndex_ExistingLockFile_Contention(t *testing.T) {
	wsDir := t.TempDir()
	storeDir := t.TempDir()
	store := task.NewStore(storeDir)
	taskID := "task-contend"

	initGitRepo(t, wsDir)
	gitCommit(t, wsDir, "f.txt", "data", "c1")

	snap := task.NewSnapshot(taskID, "snap-contend", task.ScopeFullWorkspace)
	_, _ = task.CaptureWorkspaceBlobs(context.Background(), store, snap, wsDir, task.DefaultCaptureOptions())

	// Simulate foreign Git operation holding index.lock
	lockPath := filepath.Join(wsDir, ".git", "index.lock")
	foreignLockData := []byte("foreign-lock-pid-9999")
	if err := os.WriteFile(lockPath, foreignLockData, 0o600); err != nil {
		t.Fatalf("create foreign index.lock: %v", err)
	}

	lock := acquireTaskLockForTest(t, store, taskID)
	defer lock.Release()

	liveBytes, _ := os.ReadFile(filepath.Join(wsDir, ".git", "index"))
	liveHash := sha256.Sum256(liveBytes)
	liveHex := hex.EncodeToString(liveHash[:])

	_, err := task.RestoreGitIndex(context.Background(), store, snap, wsDir, task.RestoreIndexOptions{
		TaskLock:       lock,
		ExpectedSHA256: liveHex,
	})
	if err == nil {
		t.Fatal("expected ErrIndexLocked, got nil")
	}
	if !errors.Is(err, task.ErrIndexLocked) {
		t.Fatalf("expected ErrIndexLocked, got: %v", err)
	}

	// Invariant: The foreign lock MUST NOT be deleted or overwritten
	if _, err := os.Stat(lockPath); err != nil {
		t.Fatal("CRITICAL: pre-existing index.lock was improperly removed by restoration failure!")
	}
	data, _ := os.ReadFile(lockPath)
	if !bytes.Equal(data, foreignLockData) {
		t.Fatal("foreign index.lock content was mutated!")
	}
	_ = os.Remove(lockPath)
}

func TestGitIndex_InterruptedRestoration_Cleanup(t *testing.T) {
	wsDir := t.TempDir()
	storeDir := t.TempDir()
	store := task.NewStore(storeDir)
	taskID := "task-interrupt"

	initGitRepo(t, wsDir)
	gitCommit(t, wsDir, "f.txt", "original", "c1")
	liveIndexBefore, _ := os.ReadFile(filepath.Join(wsDir, ".git", "index"))
	liveHash := sha256.Sum256(liveIndexBefore)
	liveHex := hex.EncodeToString(liveHash[:])

	snap := task.NewSnapshot(taskID, "snap-interrupt", task.ScopeFullWorkspace)
	_, _ = task.CaptureWorkspaceBlobs(context.Background(), store, snap, wsDir, task.DefaultCaptureOptions())

	lock := acquireTaskLockForTest(t, store, taskID)
	defer lock.Release()

	lockPath := filepath.Join(wsDir, ".git", "index.lock")

	// Hook simulates a crash or interruption right before atomic replacement
	simulatedCrashErr := errors.New("simulated crash before atomic replace")
	restoreOpts := task.RestoreIndexOptions{
		TaskLock:       lock,
		ExpectedSHA256: liveHex,
		Hooks: task.RestoreIndexHooks{
			BeforeReplacement: func(indexPath, lockPath string) {
				// At this point, bytes are written and lockFile is closed, but replacement hasn't happened.
				// We inject an error to abort the function before replaceFile.
				panic(simulatedCrashErr)
			},
		},
	}

	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("expected panic from simulated crash hook")
		}

		// Verify that deferred cleanup in RestoreGitIndex removed the operation-owned lock file
		if _, err := os.Stat(lockPath); err == nil {
			t.Errorf("expected operation-owned index.lock to be cleaned up after crash, but it still exists!")
			_ = os.Remove(lockPath)
		}

		// Verify live index was never touched
		liveIndexAfter, _ := os.ReadFile(filepath.Join(wsDir, ".git", "index"))
		if !bytes.Equal(liveIndexBefore, liveIndexAfter) {
			t.Fatal("live index was corrupted during interrupted restoration!")
		}
	}()

	_, _ = task.RestoreGitIndex(context.Background(), store, snap, wsDir, restoreOpts)
}

func TestGitIndex_WindowsReplacement_NoPriorDeletion(t *testing.T) {
	wsDir := t.TempDir()
	storeDir := t.TempDir()
	store := task.NewStore(storeDir)
	taskID := "task-atomic-replace"

	initGitRepo(t, wsDir)
	gitCommit(t, wsDir, "file.txt", "v1", "c1")
	gitStage(t, wsDir, "staged.txt", "staged")

	snap := task.NewSnapshot(taskID, "snap-replace", task.ScopeFullWorkspace)
	_, _ = task.CaptureWorkspaceBlobs(context.Background(), store, snap, wsDir, task.DefaultCaptureOptions())

	// Mutate live index
	gitStage(t, wsDir, "mutate.txt", "mutate")
	mutateIdx, _ := os.ReadFile(filepath.Join(wsDir, ".git", "index"))
	mSum := sha256.Sum256(mutateIdx)
	mutateHex := hex.EncodeToString(mSum[:])

	lock := acquireTaskLockForTest(t, store, taskID)
	defer lock.Release()

	// Ensure destination .git/index exists right before replace
	indexPath := filepath.Join(wsDir, ".git", "index")
	if _, err := os.Stat(indexPath); err != nil {
		t.Fatalf("index does not exist before restore: %v", err)
	}

	restoreRes, err := task.RestoreGitIndex(context.Background(), store, snap, wsDir, task.RestoreIndexOptions{
		TaskLock:       lock,
		ExpectedSHA256: mutateHex,
	})
	if err != nil {
		t.Fatalf("RestoreGitIndex failed: %v", err)
	}
	if restoreRes.BytesRestored == 0 {
		t.Errorf("expected > 0 bytes restored")
	}

	// Verify live index now exists and is valid
	info, err := os.Stat(indexPath)
	if err != nil || !info.Mode().IsRegular() {
		t.Fatalf("index is missing or non-regular after restore: %v", err)
	}
}

func TestGitIndex_MalformedHeader_Rejected(t *testing.T) {
	wsDir := t.TempDir()
	storeDir := t.TempDir()
	store := task.NewStore(storeDir)

	gitDir := filepath.Join(wsDir, ".git")
	_ = os.MkdirAll(gitDir, 0o755)

	// Create malformed index file (invalid signature "BAD!")
	badIndex := make([]byte, 100)
	copy(badIndex[0:4], "BAD!")
	_ = os.WriteFile(filepath.Join(gitDir, "index"), badIndex, 0o644)

	snap := task.NewSnapshot("task-bad", "snap-bad", task.ScopeFullWorkspace)
	res, err := task.CaptureWorkspaceBlobs(context.Background(), store, snap, wsDir, task.DefaultCaptureOptions())
	if err != nil {
		t.Fatalf("CaptureWorkspaceBlobs returned error: %v", err)
	}

	if !res.HasFailures {
		t.Error("expected HasFailures = true for corrupt index, got false")
	}
	if snap.RollbackEligible {
		t.Error("expected RollbackEligible = false on corrupt index, got true")
	}
	if snap.Git.UnsupportedReason == "" {
		t.Error("expected UnsupportedReason to be recorded on corrupt index")
	}
}

func TestGitIndex_MissingIndexBackup_RollbackIneligible(t *testing.T) {
	snap := task.NewSnapshot("task-noindex", "snap-noindex", task.ScopeFullWorkspace)
	snap.Git.IsGitRepo = true
	snap.Git.IndexSHA256 = ""
	snap.Git.IndexBackupRel = ""

	eligible, reason := snap.EvaluateRollbackEligibility()
	if eligible {
		t.Error("expected RollbackEligible = false when index backup is missing, got true")
	}
	if !strings.Contains(strings.ToLower(reason), "missing") && !strings.Contains(strings.ToLower(reason), "incomplete") {
		t.Errorf("expected reason to mention missing/incomplete index backup, got: %s", reason)
	}
}

func TestGitIndex_MandatoryPreconditions(t *testing.T) {
	wsDir := t.TempDir()
	storeDir := t.TempDir()
	store := task.NewStore(storeDir)
	taskID := "task-mand-precond"

	initGitRepo(t, wsDir)
	gitCommit(t, wsDir, "file1.txt", "v1", "c1")
	gitStage(t, wsDir, "staged.txt", "initial staged content")

	// Snapshot captured at State A
	snap := task.NewSnapshot(taskID, "snap-precond-test", task.ScopeFullWorkspace)
	res, err := task.CaptureWorkspaceBlobs(context.Background(), store, snap, wsDir, task.DefaultCaptureOptions())
	if err != nil || res.HasFailures {
		t.Fatalf("snapshot capture failed: %v", err)
	}

	// Mutate to State B
	gitStage(t, wsDir, "staged2.txt", "second staged content")

	liveBytesB, err := os.ReadFile(filepath.Join(wsDir, ".git", "index"))
	if err != nil {
		t.Fatalf("read live index: %v", err)
	}
	liveHashB := sha256.Sum256(liveBytesB)
	liveHexB := hex.EncodeToString(liveHashB[:])

	lock := acquireTaskLockForTest(t, store, taskID)
	defer lock.Release()

	// 1. Empty expected digest MUST fail closed
	_, errEmpty := task.RestoreGitIndex(context.Background(), store, snap, wsDir, task.RestoreIndexOptions{
		TaskLock:       lock,
		ExpectedSHA256: "",
	})
	if errEmpty == nil {
		t.Fatal("expected error on empty ExpectedSHA256, got nil")
	}
	if !errors.Is(errEmpty, task.ErrIndexPreconditionFailed) {
		t.Errorf("expected ErrIndexPreconditionFailed, got: %v", errEmpty)
	}
	// Verify live index was not modified
	afterEmpty, _ := os.ReadFile(filepath.Join(wsDir, ".git", "index"))
	if !bytes.Equal(afterEmpty, liveBytesB) {
		t.Fatal("live index was modified after empty ExpectedSHA256 rejection!")
	}

	// 2. Malformed expected digest (non-64 hex chars) MUST fail closed
	malformedCases := []string{
		"not-a-sha256",
		"12345",
		strings.Repeat("g", 64),
		strings.Repeat("A", 63),
		strings.Repeat("A", 65),
	}
	for _, mal := range malformedCases {
		_, errMal := task.RestoreGitIndex(context.Background(), store, snap, wsDir, task.RestoreIndexOptions{
			TaskLock:       lock,
			ExpectedSHA256: mal,
		})
		if errMal == nil {
			t.Fatalf("expected error on malformed ExpectedSHA256 %q, got nil", mal)
		}
		if !errors.Is(errMal, task.ErrIndexPreconditionFailed) {
			t.Errorf("expected ErrIndexPreconditionFailed for %q, got: %v", mal, errMal)
		}
		afterMal, _ := os.ReadFile(filepath.Join(wsDir, ".git", "index"))
		if !bytes.Equal(afterMal, liveBytesB) {
			t.Fatalf("live index was modified after malformed ExpectedSHA256 %q rejection!", mal)
		}
	}

	// 3. Valid format but mismatched expected digest MUST fail closed
	mismatchedSHA := strings.Repeat("a", 64)
	if mismatchedSHA == liveHexB {
		mismatchedSHA = strings.Repeat("b", 64)
	}
	_, errMismatch := task.RestoreGitIndex(context.Background(), store, snap, wsDir, task.RestoreIndexOptions{
		TaskLock:       lock,
		ExpectedSHA256: mismatchedSHA,
	})
	if errMismatch == nil {
		t.Fatal("expected error on mismatched ExpectedSHA256, got nil")
	}
	if !errors.Is(errMismatch, task.ErrIndexPreconditionFailed) {
		t.Errorf("expected ErrIndexPreconditionFailed on mismatch, got: %v", errMismatch)
	}
	afterMismatch, _ := os.ReadFile(filepath.Join(wsDir, ".git", "index"))
	if !bytes.Equal(afterMismatch, liveBytesB) {
		t.Fatal("live index was modified after mismatched ExpectedSHA256 rejection!")
	}

	// 4. Valid matching expected digest MUST succeed
	restoreRes, errMatch := task.RestoreGitIndex(context.Background(), store, snap, wsDir, task.RestoreIndexOptions{
		TaskLock:       lock,
		ExpectedSHA256: liveHexB,
	})
	if errMatch != nil {
		t.Fatalf("expected success on valid matching ExpectedSHA256, got: %v", errMatch)
	}
	if restoreRes.BytesRestored == 0 {
		t.Errorf("expected > 0 bytes restored")
	}

	// Verify live index now matches State A (the snapshot's index)
	afterMatch, _ := os.ReadFile(filepath.Join(wsDir, ".git", "index"))
	afterSum := sha256.Sum256(afterMatch)
	afterHex := hex.EncodeToString(afterSum[:])
	if afterHex != snap.Git.IndexSHA256 {
		t.Errorf("live index SHA %s does not match snapshot index %s", afterHex, snap.Git.IndexSHA256)
	}
}
