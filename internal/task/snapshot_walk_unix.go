//go:build !windows

package task

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"syscall"
)

// inspectReparsePoint checks whether info represents a symlink on Unix systems.
func inspectReparsePoint(path string, info os.FileInfo) (isReparse bool, isDir bool, isLink bool, target string, err error) {
	if info == nil {
		return false, false, false, "", nil
	}

	isDir = info.IsDir()
	if info.Mode()&os.ModeSymlink != 0 {
		rawTarget, readErr := os.Readlink(path)
		if readErr != nil {
			return true, isDir, false, "", fmt.Errorf("readlink %s failed: %w", path, readErr)
		}
		return true, isDir, true, rawTarget, nil
	}

	return false, isDir, false, "", nil
}

// openFileForInspection opens path safely without following symlinks (O_NOFOLLOW)
// and without blocking on FIFOs or device nodes (O_NONBLOCK).
func openFileForInspection(path string) (*os.File, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), path), nil
}

// isSymlinkOpenError reports whether open error was caused by O_NOFOLLOW encountering a symlink.
func isSymlinkOpenError(err error) bool {
	return errors.Is(err, syscall.ELOOP)
}

// QueryWindowsReparseTag returns error on non-Windows platforms.
func QueryWindowsReparseTag(path string) (uint32, error) {
	return 0, errors.New("reparse tags are only supported on Windows")
}

// detectFilesystemCaseSensitivity reports whether the filesystem at rootAbs is case-sensitive on Unix hosts.
func detectFilesystemCaseSensitivity(rootAbs string) bool {
	// First check OS-specific API on macOS (APFS / HFS+)
	if runtime.GOOS == "darwin" {
		if sens, ok := queryDarwinCaseSensitive(rootAbs); ok {
			return sens
		}
	}

	// Try read-only probe on root directory or its entries
	if sens, ok := probeCaseSensitivity(rootAbs); ok {
		return sens
	}

	// Documented conservative fallback:
	// macOS default is case-insensitive (APFS/HFS+ default)
	// Linux / FreeBSD / other POSIX default is case-sensitive (ext4/btrfs/xfs default)
	if runtime.GOOS == "darwin" {
		return false
	}
	return true
}
