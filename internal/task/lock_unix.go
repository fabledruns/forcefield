//go:build unix

package task

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// CheckLockIdentity verifies that the open file descriptor f matches the
// file identity (device and inode) currently at path on disk.
func CheckLockIdentity(f *os.File, path string) error {
	if path == "" {
		return nil
	}
	var stFile unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &stFile); err != nil {
		return fmt.Errorf("fstat lock descriptor: %w", err)
	}

	var stDisk unix.Stat_t
	if err := unix.Stat(path, &stDisk); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return ErrLockFileUnlinked
		}
		return fmt.Errorf("stat lock path %s: %w", path, err)
	}

	if stFile.Dev != stDisk.Dev || stFile.Ino != stDisk.Ino {
		return ErrLockFileUnlinked
	}
	return nil
}

// disableHandleInheritance sets FD_CLOEXEC on Unix file descriptors to ensure
// child processes cannot accidentally inherit lock handles and extend their lifetime.
func disableHandleInheritance(f *os.File) error {
	if f == nil {
		return nil
	}
	unix.CloseOnExec(int(f.Fd()))
	return nil
}

func osLock(f *os.File, path string, exclusive bool, nonblocking bool) error {
	var flag int
	if exclusive {
		flag = unix.LOCK_EX
	} else {
		flag = unix.LOCK_SH
	}
	if nonblocking {
		flag |= unix.LOCK_NB
	}

	err := unix.Flock(int(f.Fd()), flag)
	if err != nil {
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return ErrLockContended
		}
		return err
	}

	// POSIX Inode Identity Validation:
	// Verify that the file descriptor we locked still matches the directory entry
	// at path (detecting whether the file was unlinked or replaced between Open and Flock).
	if err := CheckLockIdentity(f, path); err != nil {
		_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
		return err
	}

	return nil
}

func osUnlock(f *os.File) error {
	err := unix.Flock(int(f.Fd()), unix.LOCK_UN)
	if err != nil {
		return err
	}
	return nil
}
