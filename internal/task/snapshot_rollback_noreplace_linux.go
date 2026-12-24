//go:build linux

package task

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

var (
	linuxRenameat2Func = func(olddirfd int, oldpath string, newdirfd int, newpath string, flags uint) error {
		return unix.Renameat2(olddirfd, oldpath, newdirfd, newpath, flags)
	}
	linuxLinkFunc = func(oldpath string, newpath string) error {
		return unix.Link(oldpath, newpath)
	}
	linuxUnlinkFunc = func(path string) error {
		return unix.Unlink(path)
	}
)

// atomicMoveNoReplacePlatform implements atomic no-replace file relocation on Linux.
func atomicMoveNoReplacePlatform(src, dst string) error {
	var stSrc unix.Stat_t
	if err := unix.Lstat(src, &stSrc); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return fmt.Errorf("source file %s does not exist: %w", src, os.ErrNotExist)
		}
		return fmt.Errorf("lstat source %s: %w", src, err)
	}

	// 1. Primary Primitive: renameat2(..., RENAME_NOREPLACE)
	err := linuxRenameat2Func(unix.AT_FDCWD, src, unix.AT_FDCWD, dst, unix.RENAME_NOREPLACE)
	if err == nil {
		return nil
	}

	if errors.Is(err, unix.EEXIST) {
		return newDestinationExistsError(dst, err)
	}
	if errors.Is(err, unix.ENOENT) {
		return fmt.Errorf("renameat2 source or parent directory missing: %w", os.ErrNotExist)
	}

	// If renameat2 is unsupported on this kernel or filesystem, attempt safe hardlink fallback
	isUnsupported := errors.Is(err, unix.ENOSYS) ||
		errors.Is(err, unix.EINVAL) ||
		errors.Is(err, unix.ENOTSUP) ||
		errors.Is(err, unix.EOPNOTSUPP)

	if !isUnsupported {
		return fmt.Errorf("renameat2 %s -> %s: %w", src, dst, err)
	}

	// 2. Safe Hardlink + Unlink Fallback
	// Directories cannot be hardlinked in POSIX/Linux
	if stSrc.Mode&unix.S_IFDIR != 0 {
		return fmt.Errorf("%w: cannot use hardlink fallback on directory %s", ErrRollbackUnsupported, src)
	}

	linkErr := linuxLinkFunc(src, dst)
	if linkErr != nil {
		if errors.Is(linkErr, unix.EEXIST) {
			return newDestinationExistsError(dst, linkErr)
		}
		if errors.Is(linkErr, unix.EXDEV) {
			return fmt.Errorf("%w: cannot link across device boundary: %w", ErrCrossDeviceStaging, linkErr)
		}
		if errors.Is(linkErr, unix.EPERM) ||
			errors.Is(linkErr, unix.ENOTSUP) ||
			errors.Is(linkErr, unix.EOPNOTSUPP) {
			return fmt.Errorf("%w: filesystem does not support atomic no-replace or hardlinks (%v): %w",
				ErrRollbackUnsupported, linkErr, err)
		}
		return fmt.Errorf("hardlink fallback %s -> %s failed: %w", src, dst, linkErr)
	}

	// Hardlink created successfully. Now unlink original source.
	if unlinkErr := linuxUnlinkFunc(src); unlinkErr != nil {
		return fmt.Errorf("unlink source %s after link to %s: %w", src, dst, unlinkErr)
	}

	return nil
}

// sameFileIdentityPlatform compares both device and inode on Linux.
func sameFileIdentityPlatform(pathA, pathB string) (bool, error) {
	var stA, stB unix.Stat_t
	if err := unix.Lstat(pathA, &stA); err != nil {
		return false, err
	}
	if err := unix.Lstat(pathB, &stB); err != nil {
		return false, err
	}
	// Inode numbers are only unique within a given device; comparing both is mandatory.
	return (stA.Dev == stB.Dev) && (stA.Ino == stB.Ino), nil
}
