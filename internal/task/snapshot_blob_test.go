package task_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"forcefield/internal/task"
)

func createWalkedSnapshot(t *testing.T, store *task.Store, wsDir string) *task.WorkspaceSnapshot {
	t.Helper()
	walkRes, err := task.WalkWorkspace(context.Background(), wsDir, task.DefaultWalkOptions())
	if err != nil {
		t.Fatalf("WalkWorkspace failed: %v", err)
	}

	snap := task.NewSnapshot("task-blob-001", "snap-test-001", task.ScopeFullWorkspace)
	walkRes.ApplyToSnapshot(snap)
	return snap
}

func TestBlobCapture_ExactBytePreservation_BinaryAndCRLF(t *testing.T) {
	wsDir := t.TempDir()
	storeDir := t.TempDir()
	store := task.NewStore(storeDir)

	// 1. Binary file with all bytes 0x00 through 0xFF
	binaryData := make([]byte, 256)
	for i := 0; i < 256; i++ {
		binaryData[i] = byte(i)
	}
	binFile := filepath.Join(wsDir, "data.bin")
	if err := os.WriteFile(binFile, binaryData, 0o644); err != nil {
		t.Fatalf("write binary failed: %v", err)
	}
	binExpectedHash := sha256.Sum256(binaryData)
	binExpectedHex := hex.EncodeToString(binExpectedHash[:])

	// 2. CRLF file
	crlfData := []byte("line1\r\nline2\r\nline3\r\n")
	crlfFile := filepath.Join(wsDir, "windows.txt")
	if err := os.WriteFile(crlfFile, crlfData, 0o644); err != nil {
		t.Fatalf("write crlf failed: %v", err)
	}
	crlfExpectedHash := sha256.Sum256(crlfData)
	crlfExpectedHex := hex.EncodeToString(crlfExpectedHash[:])

	snap := createWalkedSnapshot(t, store, wsDir)
	opts := task.DefaultCaptureOptions()

	res, err := task.CaptureWorkspaceBlobs(context.Background(), store, snap, wsDir, opts)
	if err != nil {
		t.Fatalf("CaptureWorkspaceBlobs failed: %v", err)
	}

	if res.HasFailures {
		t.Fatalf("expected no capture failures, got failure: %s", res.FailureReason)
	}
	if !snap.RollbackEligible {
		t.Fatalf("expected complete snapshot to be rollback eligible, got: %s", snap.IneligibleReason)
	}

	blobsDir, err := store.BlobsDir(snap.TaskID)
	if err != nil {
		t.Fatalf("BlobsDir failed: %v", err)
	}

	// Verify binary blob
	binBlobPath := filepath.Join(blobsDir, binExpectedHex)
	binRead, err := os.ReadFile(binBlobPath)
	if err != nil {
		t.Fatalf("read binary blob failed: %v", err)
	}
	if !bytes.Equal(binRead, binaryData) {
		t.Errorf("binary blob bytes do not match original!")
	}
	if snap.Files["data.bin"].SHA256 != binExpectedHex {
		t.Errorf("expected SHA256 %s, got %s", binExpectedHex, snap.Files["data.bin"].SHA256)
	}

	// Verify CRLF blob
	crlfBlobPath := filepath.Join(blobsDir, crlfExpectedHex)
	crlfRead, err := os.ReadFile(crlfBlobPath)
	if err != nil {
		t.Fatalf("read crlf blob failed: %v", err)
	}
	if !bytes.Equal(crlfRead, crlfData) {
		t.Errorf("crlf blob bytes do not match original!")
	}
	if snap.Files["windows.txt"].SHA256 != crlfExpectedHex {
		t.Errorf("expected SHA256 %s, got %s", crlfExpectedHex, snap.Files["windows.txt"].SHA256)
	}
}

func TestBlobCapture_EmptyFile(t *testing.T) {
	wsDir := t.TempDir()
	storeDir := t.TempDir()
	store := task.NewStore(storeDir)

	emptyFile := filepath.Join(wsDir, "empty.txt")
	if err := os.WriteFile(emptyFile, []byte{}, 0o644); err != nil {
		t.Fatalf("write empty file failed: %v", err)
	}

	const emptyExpectedHex = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

	snap := createWalkedSnapshot(t, store, wsDir)
	res, err := task.CaptureWorkspaceBlobs(context.Background(), store, snap, wsDir, task.DefaultCaptureOptions())
	if err != nil {
		t.Fatalf("CaptureWorkspaceBlobs failed: %v", err)
	}
	if res.HasFailures {
		t.Fatalf("expected no failures on empty file: %s", res.FailureReason)
	}

	if snap.Files["empty.txt"].SHA256 != emptyExpectedHex {
		t.Errorf("expected empty sha256 %s, got %s", emptyExpectedHex, snap.Files["empty.txt"].SHA256)
	}

	blobsDir, _ := store.BlobsDir(snap.TaskID)
	blobPath := filepath.Join(blobsDir, emptyExpectedHex)
	data, err := os.ReadFile(blobPath)
	if err != nil {
		t.Fatalf("read empty blob failed: %v", err)
	}
	if len(data) != 0 {
		t.Errorf("expected 0 bytes in empty blob, got %d", len(data))
	}
}

func TestBlobCapture_LargeFileStreaming(t *testing.T) {
	wsDir := t.TempDir()
	storeDir := t.TempDir()
	store := task.NewStore(storeDir)

	// 512 KiB buffer test
	largeData := bytes.Repeat([]byte("ForcefieldLargeBlobChunk1234\n"), 16*1024)
	largeFile := filepath.Join(wsDir, "large.txt")
	if err := os.WriteFile(largeFile, largeData, 0o644); err != nil {
		t.Fatalf("write large file failed: %v", err)
	}
	expectedHash := sha256.Sum256(largeData)
	expectedHex := hex.EncodeToString(expectedHash[:])

	snap := createWalkedSnapshot(t, store, wsDir)
	res, err := task.CaptureWorkspaceBlobs(context.Background(), store, snap, wsDir, task.DefaultCaptureOptions())
	if err != nil {
		t.Fatalf("CaptureWorkspaceBlobs failed: %v", err)
	}
	if res.HasFailures {
		t.Fatalf("expected no failures on large file: %s", res.FailureReason)
	}

	if snap.Files["large.txt"].SHA256 != expectedHex {
		t.Errorf("expected %s, got %s", expectedHex, snap.Files["large.txt"].SHA256)
	}
	if snap.Files["large.txt"].Size != int64(len(largeData)) {
		t.Errorf("expected size %d, got %d", len(largeData), snap.Files["large.txt"].Size)
	}
}

func TestBlobCapture_ExistingBlobReuseAndCorruptionRepair(t *testing.T) {
	wsDir := t.TempDir()
	storeDir := t.TempDir()
	store := task.NewStore(storeDir)

	content := []byte("shared content across runs")
	_ = os.WriteFile(filepath.Join(wsDir, "file1.txt"), content, 0o644)

	expectedHash := sha256.Sum256(content)
	expectedHex := hex.EncodeToString(expectedHash[:])

	// First capture: writes blob
	snap1 := createWalkedSnapshot(t, store, wsDir)
	res1, err := task.CaptureWorkspaceBlobs(context.Background(), store, snap1, wsDir, task.DefaultCaptureOptions())
	if err != nil {
		t.Fatalf("snap1 capture failed: %v", err)
	}
	if res1.BlobsWritten != 1 || res1.BlobsReused != 0 {
		t.Errorf("expected 1 written, 0 reused; got written=%d, reused=%d", res1.BlobsWritten, res1.BlobsReused)
	}

	// Second capture: reuses existing verified blob
	snap2 := createWalkedSnapshot(t, store, wsDir)
	snap2.ID = "snap-test-002"
	res2, err := task.CaptureWorkspaceBlobs(context.Background(), store, snap2, wsDir, task.DefaultCaptureOptions())
	if err != nil {
		t.Fatalf("snap2 capture failed: %v", err)
	}
	if res2.BlobsWritten != 0 || res2.BlobsReused != 1 {
		t.Errorf("expected 0 written, 1 reused; got written=%d, reused=%d", res2.BlobsWritten, res2.BlobsReused)
	}

	// Now deliberately corrupt the blob on disk
	blobsDir, _ := store.BlobsDir(snap1.TaskID)
	blobPath := filepath.Join(blobsDir, expectedHex)
	if err := os.WriteFile(blobPath, []byte("corrupted data garbage"), 0o600); err != nil {
		t.Fatalf("corrupt blob write failed: %v", err)
	}

	// Third capture: detects corrupt existing blob and repairs it atomically!
	snap3 := createWalkedSnapshot(t, store, wsDir)
	snap3.ID = "snap-test-003"
	res3, err := task.CaptureWorkspaceBlobs(context.Background(), store, snap3, wsDir, task.DefaultCaptureOptions())
	if err != nil {
		t.Fatalf("snap3 capture failed: %v", err)
	}
	if res3.CorruptBlobsRepaired != 1 {
		t.Errorf("expected CorruptBlobsRepaired=1, got %d", res3.CorruptBlobsRepaired)
	}

	// Verify repaired content matches original
	repairedData, err := os.ReadFile(blobPath)
	if err != nil {
		t.Fatalf("read repaired blob failed: %v", err)
	}
	if !bytes.Equal(repairedData, content) {
		t.Errorf("repaired blob does not match expected original content!")
	}
}

func TestBlobCapture_FileReplacementDuringCapture(t *testing.T) {
	wsDir := t.TempDir()
	storeDir := t.TempDir()
	store := task.NewStore(storeDir)

	_ = os.WriteFile(filepath.Join(wsDir, "victim.txt"), []byte("original size"), 0o644)

	snap := createWalkedSnapshot(t, store, wsDir)
	opts := task.DefaultCaptureOptions()

	// Simulate concurrent modification during reading
	opts.Hooks.DuringRead = func(relPath, fullPath string) {
		if relPath == "victim.txt" {
			f, err := os.OpenFile(fullPath, os.O_WRONLY|os.O_APPEND, 0o644)
			if err == nil {
				_, _ = f.Write([]byte(" concurrent appended bytes"))
				_ = f.Close()
			}
		}
	}

	res, err := task.CaptureWorkspaceBlobs(context.Background(), store, snap, wsDir, opts)
	if err != nil {
		t.Fatalf("CaptureWorkspaceBlobs failed: %v", err)
	}
	if !res.HasFailures {
		t.Error("expected capture failure on mid-read modification, got none")
	}

	rec := snap.Files["victim.txt"]
	if rec.State != task.StateUnstable {
		t.Errorf("expected StateUnstable, got %s (err: %s)", rec.State, rec.Error)
	}
	if snap.RollbackEligible {
		t.Error("expected RollbackEligible = false on unstable file, got true")
	}
}

func TestBlobCapture_IntermediateDirectorySymlinkEscape(t *testing.T) {
	wsDir := t.TempDir()
	outsideDir := t.TempDir()
	storeDir := t.TempDir()
	store := task.NewStore(storeDir)

	// Create secret file outside workspace
	_ = os.WriteFile(filepath.Join(outsideDir, "secret.txt"), []byte("classified-secrets"), 0o644)

	// Normal nested directory and file inside workspace
	subDir := filepath.Join(wsDir, "sub")
	_ = os.MkdirAll(subDir, 0o755)
	_ = os.WriteFile(filepath.Join(subDir, "secret.txt"), []byte("normal content"), 0o644)

	snap := createWalkedSnapshot(t, store, wsDir)

	opts := task.DefaultCaptureOptions()
	// Simulate TOCTOU attack: replace intermediate directory "sub" with junction/symlink to outsideDir
	opts.Hooks.BeforeOpen = func(relPath, fullPath string) {
		if relPath == "sub/secret.txt" {
			_ = os.RemoveAll(subDir)
			if runtime.GOOS == "windows" {
				_ = exec.Command("cmd.exe", "/c", "mklink", "/J", subDir, outsideDir).Run()
			} else {
				_ = os.Symlink(outsideDir, subDir)
			}
		}
	}

	res, err := task.CaptureWorkspaceBlobs(context.Background(), store, snap, wsDir, opts)
	if err != nil {
		t.Fatalf("CaptureWorkspaceBlobs failed: %v", err)
	}

	if !res.HasFailures {
		t.Error("expected failure on intermediate symlink escape, got none")
	}

	rec := snap.Files["sub/secret.txt"]
	if rec.State != task.StateUnstable && rec.State != task.StateDisappeared && rec.State != task.StateUnreadable {
		t.Errorf("expected StateUnstable, StateDisappeared, or StateUnreadable, got %s (err: %s)", rec.State, rec.Error)
	}

	// Verify secret was NEVER captured into blobs
	blobsDir, _ := store.BlobsDir(snap.TaskID)
	entries, _ := os.ReadDir(blobsDir)
	for _, e := range entries {
		data, _ := os.ReadFile(filepath.Join(blobsDir, e.Name()))
		if bytes.Contains(data, []byte("classified-secrets")) {
			t.Fatal("CRITICAL: intermediate symlink was followed and classified-secrets was captured into blob!")
		}
	}
}

func TestBlobCapture_SpecialFileRejection(t *testing.T) {
	wsDir := t.TempDir()
	storeDir := t.TempDir()
	store := task.NewStore(storeDir)

	_ = os.WriteFile(filepath.Join(wsDir, "normal.txt"), []byte("data"), 0o644)

	snap := createWalkedSnapshot(t, store, wsDir)

	// Inject a special file record into manifest
	snap.Files["dev_node"] = task.FileSnapshotRecord{
		RelPath: "dev_node",
		State:   task.StateSpecial,
		Mode:    os.ModeDevice | 0o666,
		Error:   "special device node",
	}

	res, err := task.CaptureWorkspaceBlobs(context.Background(), store, snap, wsDir, task.DefaultCaptureOptions())
	if err != nil {
		t.Fatalf("CaptureWorkspaceBlobs failed: %v", err)
	}

	if !res.HasFailures {
		t.Error("expected HasFailures = true due to special file in snapshot, got false")
	}
	if snap.RollbackEligible {
		t.Error("expected RollbackEligible = false when special file exists, got true")
	}
}

func TestBlobCapture_ResourceLimits(t *testing.T) {
	wsDir := t.TempDir()
	storeDir := t.TempDir()
	store := task.NewStore(storeDir)

	_ = os.WriteFile(filepath.Join(wsDir, "oversized.txt"), []byte("this file is too big for limit"), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "file2.txt"), []byte("file2"), 0o644)

	snap := createWalkedSnapshot(t, store, wsDir)

	// 1. MaxFileSizeBytes limit
	opts := task.DefaultCaptureOptions()
	opts.Limits.MaxFileSizeBytes = 10 // limit to 10 bytes

	res, err := task.CaptureWorkspaceBlobs(context.Background(), store, snap, wsDir, opts)
	if err != nil {
		t.Fatalf("CaptureWorkspaceBlobs failed: %v", err)
	}

	if !res.HasFailures {
		t.Error("expected HasFailures = true on oversized file, got false")
	}
	if snap.RollbackEligible {
		t.Error("expected RollbackEligible = false, got true")
	}
	if snap.Files["oversized.txt"].Error == "" {
		t.Errorf("expected error on oversized file record, got empty")
	}

	// 2. MaxTotalBytes limit
	wsDir2 := t.TempDir()
	_ = os.WriteFile(filepath.Join(wsDir2, "f1.txt"), []byte("12345"), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir2, "f2.txt"), []byte("67890"), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir2, "f3.txt"), []byte("abcde"), 0o644)

	snap2 := createWalkedSnapshot(t, store, wsDir2)
	optsTotal := task.DefaultCaptureOptions()
	optsTotal.Limits.MaxTotalBytes = 8 // total quota 8 bytes

	res2, err := task.CaptureWorkspaceBlobs(context.Background(), store, snap2, wsDir2, optsTotal)
	if err != nil {
		t.Fatalf("CaptureWorkspaceBlobs failed: %v", err)
	}
	if !res2.HasFailures {
		t.Error("expected HasFailures = true when total bytes limit exceeded, got false")
	}
	if !snap2.Manifest.Truncated {
		t.Error("expected Truncated = true on total bytes limit, got false")
	}
}

func TestBlobCapture_SensitiveFiles_NoContentLeakage(t *testing.T) {
	wsDir := t.TempDir()
	storeDir := t.TempDir()
	store := task.NewStore(storeDir)

	secretText := "SECRET_TOKEN=xyz987654321_topsecret_do_not_leak"
	_ = os.WriteFile(filepath.Join(wsDir, ".env"), []byte(secretText), 0o600)

	snap := createWalkedSnapshot(t, store, wsDir)
	res, err := task.CaptureWorkspaceBlobs(context.Background(), store, snap, wsDir, task.DefaultCaptureOptions())
	if err != nil {
		t.Fatalf("CaptureWorkspaceBlobs failed: %v", err)
	}

	if res.HasFailures {
		t.Fatalf("unexpected failure: %s", res.FailureReason)
	}

	rec := snap.Files[".env"]
	if !rec.Flags.IsSensitive {
		t.Errorf("expected .env to be flagged IsSensitive, got %+v", rec)
	}
	if rec.SHA256 == "" || rec.BlobStorageRel == "" {
		t.Errorf("expected captured blob for .env, got sha=%s rel=%s", rec.SHA256, rec.BlobStorageRel)
	}

	// Verify permissions on the blob file
	blobsDir, _ := store.BlobsDir(snap.TaskID)
	blobFile := filepath.Join(blobsDir, rec.SHA256)
	info, err := os.Stat(blobFile)
	if err != nil {
		t.Fatalf("stat blob file failed: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		t.Errorf("expected restrictive blob permissions 0600 on Unix, got %v", info.Mode().Perm())
	}

	// Invariant: secret content must NOT appear in snapshot IneligibleReason or error fields
	if strings.Contains(snap.IneligibleReason, "xyz987") || strings.Contains(rec.Error, "xyz987") {
		t.Fatal("CRITICAL: sensitive file content leaked into snapshot metadata!")
	}
}

func TestBlobCapture_IncompleteCapture_RollbackIneligible(t *testing.T) {
	wsDir := t.TempDir()
	storeDir := t.TempDir()
	store := task.NewStore(storeDir)

	_ = os.WriteFile(filepath.Join(wsDir, "good.txt"), []byte("good"), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "vanish.txt"), []byte("here"), 0o644)

	snap := createWalkedSnapshot(t, store, wsDir)

	opts := task.DefaultCaptureOptions()
	opts.Hooks.BeforeOpen = func(relPath, fullPath string) {
		if relPath == "vanish.txt" {
			_ = os.Remove(fullPath)
		}
	}

	res, err := task.CaptureWorkspaceBlobs(context.Background(), store, snap, wsDir, opts)
	if err != nil {
		t.Fatalf("CaptureWorkspaceBlobs failed: %v", err)
	}

	if !res.HasFailures {
		t.Error("expected HasFailures = true, got false")
	}
	if snap.Status != task.SnapshotPartial {
		t.Errorf("expected SnapshotPartial, got %s", snap.Status)
	}
	if snap.RollbackEligible {
		t.Errorf("expected RollbackEligible = false on incomplete capture, got true")
	}
	if snap.IneligibleReason == "" {
		t.Errorf("expected IneligibleReason explaining failure, got empty")
	}
}
