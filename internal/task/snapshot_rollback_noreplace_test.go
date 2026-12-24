package task_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"forcefield/internal/task"
)

// 1. Destination absent: atomic move succeeds and source is removed.
func TestNoReplace_DestinationAbsent_Success(t *testing.T) {
	tempDir := t.TempDir()
	src := filepath.Join(tempDir, "source.txt")
	dst := filepath.Join(tempDir, "dest.txt")

	content := "atomic payload bytes"
	if err := os.WriteFile(src, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}

	if err := task.AtomicMoveNoReplace(src, dst); err != nil {
		t.Fatalf("AtomicMoveNoReplace failed: %v", err)
	}

	// Verify destination now has the content
	data, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("read destination: %v", err)
	}
	if string(data) != content {
		t.Errorf("destination content mismatch: got %q, want %q", string(data), content)
	}

	// Verify source was moved (no longer exists)
	if _, err := os.Stat(src); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected source to not exist, got: %v", err)
	}
}

// 2. Destination already exists: operation fails and destination remains 100% unchanged.
func TestNoReplace_DestinationAlreadyExists_DestinationUnchanged(t *testing.T) {
	tempDir := t.TempDir()
	src := filepath.Join(tempDir, "source.txt")
	dst := filepath.Join(tempDir, "dest.txt")

	srcContent := "source content that should not clobber"
	dstContent := "original existing destination content"

	if err := os.WriteFile(src, []byte(srcContent), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, []byte(dstContent), 0600); err != nil {
		t.Fatal(err)
	}

	err := task.AtomicMoveNoReplace(src, dst)
	if err == nil {
		t.Fatal("expected failure when destination exists, got nil error")
	}

	if !errors.Is(err, task.ErrDestinationExists) {
		t.Fatalf("expected ErrDestinationExists, got: %v", err)
	}
	if !errors.Is(err, os.ErrExist) {
		t.Fatalf("expected error to satisfy os.ErrExist, got: %v", err)
	}

	// Invariant: Destination MUST be completely untouched
	dstData, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("read destination after failed move: %v", err)
	}
	if string(dstData) != dstContent {
		t.Fatalf("destination was modified or clobbered! got %q, want %q", string(dstData), dstContent)
	}

	// Invariant: Source MUST be preserved
	srcData, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read source after failed move: %v", err)
	}
	if string(srcData) != srcContent {
		t.Fatalf("source was corrupted or modified! got %q, want %q", string(srcData), srcContent)
	}
}

// 3. Source missing: returns error satisfying os.ErrNotExist.
func TestNoReplace_SourceMissing_ReturnsErrNotExist(t *testing.T) {
	tempDir := t.TempDir()
	src := filepath.Join(tempDir, "non_existent_source.txt")
	dst := filepath.Join(tempDir, "dest.txt")

	err := task.AtomicMoveNoReplace(src, dst)
	if err == nil {
		t.Fatal("expected error for missing source, got nil")
	}

	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected os.ErrNotExist, got: %v", err)
	}

	if _, err := os.Stat(dst); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("destination should not exist, got: %v", err)
	}
}

// 4. Same file identity verification: compares device and inode (or volume and index on Windows).
func TestNoReplace_SameFileIdentity_RealFiles(t *testing.T) {
	tempDir := t.TempDir()
	file1 := filepath.Join(tempDir, "file1.txt")
	file2 := filepath.Join(tempDir, "file2.txt")

	if err := os.WriteFile(file1, []byte("content 1"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file2, []byte("content 2"), 0600); err != nil {
		t.Fatal(err)
	}

	// Same file compared with itself
	same, err := task.SameFileIdentity(file1, file1)
	if err != nil {
		t.Fatalf("SameFileIdentity(file1, file1): %v", err)
	}
	if !same {
		t.Error("expected file to match itself")
	}

	// Different files
	diff, err := task.SameFileIdentity(file1, file2)
	if err != nil {
		t.Fatalf("SameFileIdentity(file1, file2): %v", err)
	}
	if diff {
		t.Error("expected file1 and file2 to be distinct physical files")
	}
}
