//go:build !windows

package task

import (
	"fmt"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

// verifySameFilesystem checks whether pathA and pathB reside on the same filesystem and mount point.
func verifySameFilesystem(pathA, pathB string) error {
	existingA := resolveExistingAncestor(pathA)
	existingB := resolveExistingAncestor(pathB)

	devA, mntA, errA := queryUnixDeviceAndMountID(existingA)
	if errA != nil {
		return fmt.Errorf("%w: cannot query filesystem identity for %s: %v", ErrCrossDeviceStaging, existingA, errA)
	}

	devB, mntB, errB := queryUnixDeviceAndMountID(existingB)
	if errB != nil {
		return fmt.Errorf("%w: cannot query filesystem identity for %s: %v", ErrCrossDeviceStaging, existingB, errB)
	}

	if devA != devB {
		return fmt.Errorf("%w: %s (dev %d) and %s (dev %d) are on different filesystems",
			ErrCrossDeviceStaging, pathA, devA, pathB, devB)
	}

	if (mntA != 0 || mntB != 0) && mntA != mntB {
		return fmt.Errorf("%w: %s (mount ID %d) and %s (mount ID %d) are across a mount boundary",
			ErrCrossDeviceStaging, pathA, mntA, pathB, mntB)
	}

	return nil
}

// syncParentDir flushes directory entries to disk by calling fsync on the parent directory descriptor.
func syncParentDir(filePath string) error {
	parentDir := filepath.Dir(filePath)
	dirFd, err := unix.Open(parentDir, syscall.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open parent directory %s for sync: %w", parentDir, err)
	}
	defer unix.Close(dirFd)

	if err := unix.Fsync(dirFd); err != nil {
		return fmt.Errorf("fsync parent directory %s: %w", parentDir, err)
	}
	return nil
}
