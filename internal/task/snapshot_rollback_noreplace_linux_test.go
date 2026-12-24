//go:build linux

package task

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// 1. Test real Linux kernel renameat2(RENAME_NOREPLACE) syscall.
func TestLinuxNoReplace_RealSyscall_Success(t *testing.T) {
	tempDir := t.TempDir()
	src := filepath.Join(tempDir, "src.txt")
	dst := filepath.Join(tempDir, "dst.txt")

	content := "linux payload bytes"
	if err := os.WriteFile(src, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}

	if err := AtomicMoveNoReplace(src, dst); err != nil {
		t.Fatalf("AtomicMoveNoReplace failed on Linux: %v", err)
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

// 2. Real renameat2 destination exists rejection.
func TestLinuxNoReplace_RealSyscall_DestinationExists(t *testing.T) {
	tempDir := t.TempDir()
	src := filepath.Join(tempDir, "src.txt")
	dst := filepath.Join(tempDir, "dst.txt")

	if err := os.WriteFile(src, []byte("src data"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, []byte("dst data"), 0600); err != nil {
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
	if string(dstData) != "dst data" {
		t.Fatalf("dst was modified: got %q, want 'dst data'", string(dstData))
	}
}

// 3. Fallback execution when renameat2 is unsupported: hardlink + unlink succeeds.
func TestLinuxNoReplace_FallbackToHardlink_Success(t *testing.T) {
	origRename := linuxRenameat2Func
	defer func() { linuxRenameat2Func = origRename }()

	// Simulate kernel returning ENOSYS for renameat2 (e.g. Linux < 3.15)
	linuxRenameat2Func = func(olddirfd int, oldpath string, newdirfd int, newpath string, flags uint) error {
		return unix.ENOSYS
	}

	tempDir := t.TempDir()
	src := filepath.Join(tempDir, "fallback_src.txt")
	dst := filepath.Join(tempDir, "fallback_dst.txt")

	content := "fallback payload"
	if err := os.WriteFile(src, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}

	if err := AtomicMoveNoReplace(src, dst); err != nil {
		t.Fatalf("hardlink fallback failed: %v", err)
	}

	data, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("read dst: %v", err)
	}
	if string(data) != content {
		t.Errorf("content mismatch: got %q, want %q", string(data), content)
	}
	if _, err := os.Stat(src); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("src should not exist after fallback move: %v", err)
	}
}

// 4. Hardlink fallback interruption: source and destination share both device and inode.
func TestLinuxNoReplace_HardlinkFallback_Interrupted_ShareDeviceAndInode(t *testing.T) {
	origRename := linuxRenameat2Func
	origUnlink := linuxUnlinkFunc
	defer func() {
		linuxRenameat2Func = origRename
		linuxUnlinkFunc = origUnlink
	}()

	// Simulate renameat2 unsupported
	linuxRenameat2Func = func(olddirfd int, oldpath string, newdirfd int, newpath string, flags uint) error {
		return unix.ENOSYS
	}
	// Simulate crash/interruption after link succeeds before unlink executes
	linuxUnlinkFunc = func(path string) error {
		return errors.New("simulated crash before unlink")
	}

	tempDir := t.TempDir()
	src := filepath.Join(tempDir, "interrupted_src.txt")
	dst := filepath.Join(tempDir, "interrupted_dst.txt")

	if err := os.WriteFile(src, []byte("shared content"), 0600); err != nil {
		t.Fatal(err)
	}

	err := AtomicMoveNoReplace(src, dst)
	if err == nil {
		t.Fatal("expected failure due to interrupted unlink, got nil")
	}

	// Invariant: Both files exist on disk and MUST share both device and inode
	same, identityErr := SameFileIdentity(src, dst)
	if identityErr != nil {
		t.Fatalf("SameFileIdentity failed: %v", identityErr)
	}
	if !same {
		t.Fatal("expected interrupted hardlink fallback to share both device and inode")
	}

	// Verify exact stat properties
	var stSrc, stDst unix.Stat_t
	if err := unix.Lstat(src, &stSrc); err != nil {
		t.Fatal(err)
	}
	if err := unix.Lstat(dst, &stDst); err != nil {
		t.Fatal(err)
	}
	if stSrc.Dev != stDst.Dev {
		t.Errorf("device mismatch: src %d, dst %d", stSrc.Dev, stDst.Dev)
	}
	if stSrc.Ino != stDst.Ino {
		t.Errorf("inode mismatch: src %d, dst %d", stSrc.Ino, stDst.Ino)
	}
}

// 5. Unsupported primitive/fallback: fails closed with ErrRollbackUnsupported.
func TestLinuxNoReplace_UnsupportedPrimitive_FailsClosed(t *testing.T) {
	origRename := linuxRenameat2Func
	origLink := linuxLinkFunc
	defer func() {
		linuxRenameat2Func = origRename
		linuxLinkFunc = origLink
	}()

	// Simulate renameat2 unsupported
	linuxRenameat2Func = func(olddirfd int, oldpath string, newdirfd int, newpath string, flags uint) error {
		return unix.ENOSYS
	}
	// Simulate filesystem not supporting hardlinks (e.g. EPERM or ENOTSUP)
	linuxLinkFunc = func(oldpath string, newpath string) error {
		return unix.EPERM
	}

	tempDir := t.TempDir()
	src := filepath.Join(tempDir, "src.txt")
	dst := filepath.Join(tempDir, "dst.txt")
	if err := os.WriteFile(src, []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}

	err := AtomicMoveNoReplace(src, dst)
	if err == nil {
		t.Fatal("expected failure when both primitives are unsupported, got nil")
	}
	if !errors.Is(err, ErrRollbackUnsupported) {
		t.Fatalf("expected ErrRollbackUnsupported, got: %v", err)
	}
}

// 6. Hardlink fallback on directory: fails closed with ErrRollbackUnsupported.
func TestLinuxNoReplace_DirectoryHardlink_FailsClosed(t *testing.T) {
	origRename := linuxRenameat2Func
	defer func() { linuxRenameat2Func = origRename }()

	// Force fallback to link
	linuxRenameat2Func = func(olddirfd int, oldpath string, newdirfd int, newpath string, flags uint) error {
		return unix.ENOSYS
	}

	tempDir := t.TempDir()
	srcDir := filepath.Join(tempDir, "src_dir")
	dstDir := filepath.Join(tempDir, "dst_dir")
	if err := os.Mkdir(srcDir, 0700); err != nil {
		t.Fatal(err)
	}

	err := AtomicMoveNoReplace(srcDir, dstDir)
	if err == nil {
		t.Fatal("expected failure for directory hardlink fallback, got nil")
	}
	if !errors.Is(err, ErrRollbackUnsupported) {
		t.Fatalf("expected ErrRollbackUnsupported, got: %v", err)
	}
}
