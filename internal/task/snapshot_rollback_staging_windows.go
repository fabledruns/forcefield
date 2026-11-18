//go:build windows

package task

import (
	"fmt"

	"golang.org/x/sys/windows"
)

// queryWindowsVolumeSerial opens path (or its nearest ancestor) and retrieves its volume serial number.
func queryWindowsVolumeSerial(path string) (uint32, error) {
	existing := resolveExistingAncestor(path)
	p16, err := windows.UTF16PtrFromString(existing)
	if err != nil {
		return 0, fmt.Errorf("encode path %s: %w", existing, err)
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
		return 0, fmt.Errorf("open handle for %s: %w", existing, err)
	}
	defer windows.CloseHandle(h)

	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return 0, fmt.Errorf("GetFileInformationByHandle for %s: %w", existing, err)
	}

	return info.VolumeSerialNumber, nil
}

// verifySameFilesystem checks whether pathA and pathB reside on the same Windows volume.
func verifySameFilesystem(pathA, pathB string) error {
	volA, errA := queryWindowsVolumeSerial(pathA)
	if errA != nil {
		return fmt.Errorf("%w: cannot query volume serial for %s: %v", ErrCrossDeviceStaging, pathA, errA)
	}

	volB, errB := queryWindowsVolumeSerial(pathB)
	if errB != nil {
		return fmt.Errorf("%w: cannot query volume serial for %s: %v", ErrCrossDeviceStaging, pathB, errB)
	}

	if volA != volB {
		return fmt.Errorf("%w: %s (vol 0x%08X) and %s (vol 0x%08X) are on different volumes",
			ErrCrossDeviceStaging, pathA, volA, pathB, volB)
	}

	return nil
}

// syncParentDir documents Windows durability semantics.
// On Windows, NTFS transactions commit directory index mutations automatically.
// Calling FlushFileBuffers on directory handles returns ERROR_ACCESS_DENIED.
// File payload flush is performed via FlushFileBuffers on individual file handles during staging.
func syncParentDir(filePath string) error {
	// No-op on Windows: directory handles do not support FlushFileBuffers
	return nil
}
