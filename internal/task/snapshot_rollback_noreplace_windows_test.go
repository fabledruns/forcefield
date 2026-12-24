//go:build windows

package task

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

// 1. Test real Windows MoveFileEx(..., 0) API without MOVEFILE_REPLACE_EXISTING.
func TestWindowsNoReplace_RealAPI_Success(t *testing.T) {
	tempDir := t.TempDir()
	src := filepath.Join(tempDir, "win_src.txt")
	dst := filepath.Join(tempDir, "win_dst.txt")

	content := "windows no-replace content"
	if err := os.WriteFile(src, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}

	if err := AtomicMoveNoReplace(src, dst); err != nil {
		t.Fatalf("AtomicMoveNoReplace on Windows failed: %v", err)
	}

	data, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("read dst: %v", err)
	}
	if string(data) != content {
		t.Errorf("content mismatch: got %q, want %q", string(data), content)
	}
	if _, err := os.Stat(src); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("src should not exist after move, got: %v", err)
	}
}

// 2. Real destination exists rejection on Windows.
func TestWindowsNoReplace_DestinationExists_Preserved(t *testing.T) {
	tempDir := t.TempDir()
	src := filepath.Join(tempDir, "win_src.txt")
	dst := filepath.Join(tempDir, "win_dst.txt")

	if err := os.WriteFile(src, []byte("source data"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, []byte("existing destination"), 0600); err != nil {
		t.Fatal(err)
	}

	err := AtomicMoveNoReplace(src, dst)
	if err == nil {
		t.Fatal("expected failure when destination exists, got nil")
	}
	if !errors.Is(err, ErrDestinationExists) {
		t.Fatalf("expected ErrDestinationExists, got: %v", err)
	}
	if !errors.Is(err, os.ErrExist) {
		t.Fatalf("expected os.ErrExist, got: %v", err)
	}

	dstData, _ := os.ReadFile(dst)
	if string(dstData) != "existing destination" {
		t.Fatalf("destination was modified: got %q, want 'existing destination'", string(dstData))
	}
	srcData, _ := os.ReadFile(src)
	if string(srcData) != "source data" {
		t.Fatalf("source was modified: got %q, want 'source data'", string(srcData))
	}
}

// 3. Transient sharing violation retry loop.
func TestWindowsNoReplace_SharingViolationRetry(t *testing.T) {
	origMove := windowsMoveFileExFunc
	defer func() { windowsMoveFileExFunc = origMove }()

	tempDir := t.TempDir()
	src := filepath.Join(tempDir, "sharing_src.txt")
	dst := filepath.Join(tempDir, "sharing_dst.txt")
	if err := os.WriteFile(src, []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}

	var attempts int
	windowsMoveFileExFunc = func(from *uint16, to *uint16, flags uint32) error {
		attempts++
		if attempts < 3 {
			// Simulate transient lock from indexer / AV
			return windows.ERROR_SHARING_VIOLATION
		}
		return origMove(from, to, flags)
	}

	err := AtomicMoveNoReplace(src, dst)
	if err != nil {
		t.Fatalf("expected retry to succeed after sharing violation: %v", err)
	}
	if attempts != 3 {
		t.Fatalf("expected 3 attempts, got %d", attempts)
	}

	data, err := os.ReadFile(dst)
	if err != nil || string(data) != "data" {
		t.Fatalf("unexpected content after retry: %q", string(data))
	}
}

// 4. Same file identity verification on Windows (VolumeSerialNumber and FileIndex).
func TestWindowsNoReplace_SameFileIdentity(t *testing.T) {
	tempDir := t.TempDir()
	f1 := filepath.Join(tempDir, "win_id1.txt")
	f2 := filepath.Join(tempDir, "win_id2.txt")

	if err := os.WriteFile(f1, []byte("identity test 1"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f2, []byte("identity test 2"), 0600); err != nil {
		t.Fatal(err)
	}

	same, err := SameFileIdentity(f1, f1)
	if err != nil {
		t.Fatalf("SameFileIdentity(f1, f1): %v", err)
	}
	if !same {
		t.Error("expected f1 to match itself")
	}

	diff, err := SameFileIdentity(f1, f2)
	if err != nil {
		t.Fatalf("SameFileIdentity(f1, f2): %v", err)
	}
	if diff {
		t.Error("expected f1 and f2 to have distinct file identities")
	}
}
