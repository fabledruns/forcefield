//go:build !windows

package task

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// openPathBeneathPlatform opens relPath safely beneath workspaceRoot on POSIX platforms.
// It starts at the canonical workspaceRoot file descriptor and descends component-by-component
// using unix.Openat with unix.O_NOFOLLOW at every intermediate directory level.
// This guarantees that no intermediate directory can be replaced with a symlink to escape
// the workspace root.
func openPathBeneathPlatform(workspaceRoot, relPath string) (*os.File, error) {
	if strings.TrimSpace(workspaceRoot) == "" {
		return nil, fmt.Errorf("%w: empty workspace root", ErrInvalidWorkspaceRoot)
	}
	if !validSnapshotRelPath(relPath) {
		return nil, fmt.Errorf("invalid relative path %q", relPath)
	}

	rootAbs, err := filepath.Abs(filepath.Clean(workspaceRoot))
	if err != nil {
		return nil, fmt.Errorf("canonicalize workspace root: %w", err)
	}
	rootResolved, err := filepath.EvalSymlinks(rootAbs)
	if err != nil {
		rootResolved = rootAbs
	}

	parts := strings.Split(relPath, "/")
	if len(parts) == 0 {
		return nil, fmt.Errorf("empty path components for %q", relPath)
	}

	// 1. Open the canonical workspace root directory descriptor
	rootFd, err := unix.Open(rootResolved, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open workspace root %s: %w", rootResolved, err)
	}
	currentFd := rootFd

	// 2. Component-by-component walk with O_NOFOLLOW
	for i := 0; i < len(parts)-1; i++ {
		comp := parts[i]
		childFd, err := unix.Openat(currentFd, comp, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		_ = unix.Close(currentFd)

		if err != nil {
			if errors.Is(err, unix.ELOOP) {
				return nil, fmt.Errorf("%w: intermediate directory %q is a symlink: %v", ErrSymlinkEscape, comp, err)
			}
			return nil, fmt.Errorf("open intermediate component %s: %w", comp, err)
		}
		currentFd = childFd
	}

	// 3. Open final component with O_NOFOLLOW and O_NONBLOCK (prevents FIFO hangs)
	finalComp := parts[len(parts)-1]
	fileFd, err := unix.Openat(currentFd, finalComp, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	_ = unix.Close(currentFd)

	if err != nil {
		if errors.Is(err, unix.ELOOP) {
			return nil, fmt.Errorf("%w: final component %q is a symlink: %v", ErrSymlinkEscape, finalComp, err)
		}
		return nil, err
	}

	return os.NewFile(uintptr(fileFd), filepath.Join(rootResolved, relPath)), nil
}
