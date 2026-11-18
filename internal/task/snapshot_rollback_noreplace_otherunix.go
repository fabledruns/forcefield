//go:build freebsd || openbsd || netbsd || dragonfly || solaris || illumos

package task

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// atomicMoveNoReplacePlatform implements hardlink+unlink no-replace file relocation for other Unix systems.
func atomicMoveNoReplacePlatform(src, dst string) error {
	var stSrc unix.Stat_t
	if err := unix.Lstat(src, &stSrc); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return fmt.Errorf("source file %s does not exist: %w", src, os.ErrNotExist)
		}
		return fmt.Errorf("lstat source %s: %w", src, err)
	}

	if stSrc.Mode&unix.S_IFDIR != 0 {
		return fmt.Errorf("%w: cannot use hardlink fallback on directory %s", ErrRollbackUnsupported, src)
	}

	// Link strictly fails with EEXIST if dst already exists
	if err := unix.Link(src, dst); err != nil {
		if errors.Is(err, unix.EEXIST) {
			return newDestinationExistsError(dst, err)
		}
		if errors.Is(err, unix.EXDEV) {
			return fmt.Errorf("%w: cannot link across device boundary: %w", ErrCrossDeviceStaging, err)
		}
		if errors.Is(err, unix.EPERM) || errors.Is(err, unix.ENOTSUP) {
			return fmt.Errorf("%w: atomic no-replace not supported on filesystem: %w", ErrRollbackUnsupported, err)
		}
		return fmt.Errorf("hardlink %s -> %s: %w", src, dst, err)
	}

	if err := unix.Unlink(src); err != nil {
		return fmt.Errorf("unlink source %s after link: %w", src, err)
	}

	return nil
}

// sameFileIdentityPlatform compares device and inode on other Unix systems.
func sameFileIdentityPlatform(pathA, pathB string) (bool, error) {
	var stA, stB unix.Stat_t
	if err := unix.Lstat(pathA, &stA); err != nil {
		return false, err
	}
	if err := unix.Lstat(pathB, &stB); err != nil {
		return false, err
	}
	return (stA.Dev == stB.Dev) && (stA.Ino == stB.Ino), nil
}
