//go:build windows

package task

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// lockByteOffset is the byte offset locked by LockFileEx.
// We lock offset 4096 so that diagnostic JSON metadata stored at bytes 0..512
// remains readable by contending processes without triggering ERROR_LOCK_VIOLATION.
const lockByteOffset = 4096

// CheckLockIdentity verifies that the open file matches the disk file identity.
// On Windows, kernel locking and sharing flags prevent file replacement while held,
// so this is a no-op returning nil.
func CheckLockIdentity(f *os.File, path string) error {
	return nil
}

// disableHandleInheritance clears the HANDLE_FLAG_INHERIT flag on Windows to ensure
// child processes cannot accidentally inherit lock handles and extend their lifetime.
func disableHandleInheritance(f *os.File) error {
	if f == nil {
		return nil
	}
	return windows.SetHandleInformation(windows.Handle(f.Fd()), windows.HANDLE_FLAG_INHERIT, 0)
}

func osLock(f *os.File, path string, exclusive bool, nonblocking bool) error {
	var flags uint32
	if exclusive {
		flags |= windows.LOCKFILE_EXCLUSIVE_LOCK
	}
	if nonblocking {
		flags |= windows.LOCKFILE_FAIL_IMMEDIATELY
	}

	var ov windows.Overlapped
	ov.Offset = lockByteOffset

	err := windows.LockFileEx(windows.Handle(f.Fd()), flags, 0, 1, 0, &ov)
	if err != nil {
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) || errors.Is(err, windows.ERROR_IO_PENDING) {
			return ErrLockContended
		}
		return err
	}
	return nil
}

func osUnlock(f *os.File) error {
	var ov windows.Overlapped
	ov.Offset = lockByteOffset

	err := windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &ov)
	if err != nil {
		return err
	}
	return nil
}
