//go:build darwin

package task

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

var (
	darwinRenameatxFunc = func(fromfd int, from string, tofd int, to string, flags uint32) error {
		return unix.RenameatxNp(fromfd, from, tofd, to, flags)
	}
	darwinLinkFunc = func(oldpath string, newpath string) error {
		return unix.Link(oldpath, newpath)
	}
	darwinUnlinkFunc = func(path string) error {
		return unix.Unlink(path)
	}
)

// atomicMoveNoReplacePlatform implements atomic no-replace file relocation on macOS (Darwin).
func atomicMoveNoReplacePlatform(src, dst string) error {
	var stSrc unix.Stat_t
	if err := unix.Lstat(src, &stSrc); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return fmt.Errorf("source file %s does not exist: %w", src, os.ErrNotExist)
		}
		return fmt.Errorf("lstat source %s: %w", src, err)
	}

	// 1. Primary Primitive: renameatx_np(..., RENAME_EXCL)
	err := darwinRenameatxFunc(unix.AT_FDCWD, src, unix.AT_FDCWD, dst, unix.RENAME_EXCL)
	if err == nil {
		return nil
	}

	if errors.Is(err, unix.EEXIST) {
		return newDestinationExistsError(dst, err)
	}
	if errors.Is(err, unix.ENOENT) {
		return fmt.Errorf("renameatx_np source or parent directory missing: %w", os.ErrNotExist)
	}

	// If renameatx_np is unsupported on this filesystem/kernel, attempt safe hardlink fallback
	isUnsupported := errors.Is(err, unix.ENOSYS) ||
		errors.Is(err, unix.EINVAL) ||
		errors.Is(err, unix.ENOTSUP) ||
		errors.Is(err, unix.EOPNOTSUPP)

	if !isUnsupported {
		return fmt.Errorf("renameatx_np %s -> %s: %w", src, dst, err)
	}

	// 2. Safe Hardlink + Unlink Fallback
	if stSrc.Mode&unix.S_IFDIR != 0 {
		return fmt.Errorf("%w: cannot use hardlink fallback on directory %s", ErrRollbackUnsupported, src)
	}

	linkErr := darwinLinkFunc(src, dst)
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

	// Unlink original source after hardlink succeeds
	if unlinkErr := darwinUnlinkFunc(src); unlinkErr != nil {
		return fmt.Errorf("unlink source %s after link to %s: %w", src, dst, unlinkErr)
	}

	return nil
}

// sameFileIdentityPlatform compares both device and inode on macOS (Darwin).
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
