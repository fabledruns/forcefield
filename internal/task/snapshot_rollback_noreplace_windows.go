//go:build windows

package task

import (
	"errors"
	"fmt"
	"os"
	"time"

	"golang.org/x/sys/windows"
)

var (
	windowsMoveFileExFunc = func(from *uint16, to *uint16, flags uint32) error {
		return windows.MoveFileEx(from, to, flags)
	}
)

// atomicMoveNoReplacePlatform implements atomic no-replace file relocation on Windows.
func atomicMoveNoReplacePlatform(src, dst string) error {
	fromP, err := windows.UTF16PtrFromString(src)
	if err != nil {
		return fmt.Errorf("encode source path %s: %w", src, err)
	}
	toP, err := windows.UTF16PtrFromString(dst)
	if err != nil {
		return fmt.Errorf("encode destination path %s: %w", dst, err)
	}

	// Bounded retry loop for transient Windows file sharing locks (AV scanners, indexers)
	var lastErr error
	for attempt := 0; attempt < renameAttempts; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * 10 * time.Millisecond)
		}

		// flags == 0 strictly enforces NO REPLACE (MoveFileEx without MOVEFILE_REPLACE_EXISTING)
		lastErr = windowsMoveFileExFunc(fromP, toP, 0)
		if lastErr == nil {
			return nil
		}

		// Destination exists errors: fail immediately without retry to preserve destination
		if errors.Is(lastErr, windows.ERROR_ALREADY_EXISTS) ||
			errors.Is(lastErr, windows.ERROR_FILE_EXISTS) {
			return newDestinationExistsError(dst, lastErr)
		}

		// Missing source or path errors: fail immediately
		if errors.Is(lastErr, windows.ERROR_FILE_NOT_FOUND) ||
			errors.Is(lastErr, windows.ERROR_PATH_NOT_FOUND) {
			return fmt.Errorf("source file %s does not exist: %w", src, os.ErrNotExist)
		}

		// Retry only for transient sharing violations
		if !errors.Is(lastErr, windows.ERROR_SHARING_VIOLATION) &&
			!errors.Is(lastErr, windows.ERROR_ACCESS_DENIED) {
			break
		}
	}

	return fmt.Errorf("MoveFileEx %s -> %s failed: %w", src, dst, lastErr)
}

// sameFileIdentityPlatform compares VolumeSerialNumber and 64-bit FileIndex on Windows.
func sameFileIdentityPlatform(pathA, pathB string) (bool, error) {
	infoA, err := getWindowsFileInformation(pathA)
	if err != nil {
		return false, err
	}
	infoB, err := getWindowsFileInformation(pathB)
	if err != nil {
		return false, err
	}

	sameVolume := infoA.VolumeSerialNumber == infoB.VolumeSerialNumber
	sameIndex := (infoA.FileIndexHigh == infoB.FileIndexHigh) && (infoA.FileIndexLow == infoB.FileIndexLow)
	return sameVolume && sameIndex, nil
}

func getWindowsFileInformation(path string) (*windows.ByHandleFileInformation, error) {
	p16, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, fmt.Errorf("encode path %s: %w", path, err)
	}

	h, err := windows.CreateFile(
		p16,
		0, // query metadata only
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT,
		0,
	)
	if err != nil {
		if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
			return nil, fmt.Errorf("%s does not exist: %w", path, os.ErrNotExist)
		}
		return nil, fmt.Errorf("open handle for %s: %w", path, err)
	}
	defer windows.CloseHandle(h)

	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return nil, fmt.Errorf("GetFileInformationByHandle for %s: %w", path, err)
	}
	return &info, nil
}
