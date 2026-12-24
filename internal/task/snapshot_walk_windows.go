//go:build windows

package task

import (
	"errors"
	"fmt"
	"os"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Windows Reparse Tags defined by Microsoft in WinNT.h
const (
	IO_REPARSE_TAG_MOUNT_POINT = 0xA0000003 // Directory junction or volume mount point
	IO_REPARSE_TAG_SYMLINK     = 0xA000000C // Symbolic link (file or directory)
	IO_REPARSE_TAG_APPEXECLINK = 0x8000001B // App execution alias
	IO_REPARSE_TAG_WOF         = 0x80000017 // Windows Overlay Filter (compact OS compression)
	IO_REPARSE_TAG_ONEDRIVE    = 0x80000021 // OneDrive / Cloud files placeholder
	IO_REPARSE_TAG_AF_UNIX     = 0x80000023 // Windows UNIX domain socket
)

type fileAttributeTagInfo struct {
	FileAttributes uint32
	ReparseTag     uint32
}

// queryReparseTag opens the reparse point without following it (using FILE_FLAG_OPEN_REPARSE_POINT)
// and retrieves the genuine 32-bit ReparseTag via GetFileInformationByHandleEx(FileAttributeTagInfo).
func queryReparseTag(path string) (tag uint32, isDir bool, err error) {
	p16, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, false, err
	}

	h, err := windows.CreateFile(
		p16,
		0, // FILE_READ_ATTRIBUTES / 0 access is sufficient to query metadata
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS,
		0,
	)
	if err != nil {
		return 0, false, fmt.Errorf("open reparse point handle: %w", err)
	}
	defer windows.CloseHandle(h)

	var tagInfo fileAttributeTagInfo
	err = windows.GetFileInformationByHandleEx(
		h,
		windows.FileAttributeTagInfo,
		(*byte)(unsafe.Pointer(&tagInfo)),
		uint32(unsafe.Sizeof(tagInfo)),
	)
	if err != nil {
		return 0, false, fmt.Errorf("GetFileInformationByHandleEx(FileAttributeTagInfo): %w", err)
	}

	isDir = (tagInfo.FileAttributes & windows.FILE_ATTRIBUTE_DIRECTORY) != 0
	return tagInfo.ReparseTag, isDir, nil
}

// QueryWindowsReparseTag retrieves the exact 32-bit reparse tag for path via GetFileInformationByHandleEx.
func QueryWindowsReparseTag(path string) (uint32, error) {
	tag, _, err := queryReparseTag(path)
	return tag, err
}

// inspectReparsePoint checks whether info represents a Windows reparse point (junction, symlink,
// or other reparse point) by querying the actual reparse tag using GetFileInformationByHandleEx(FileAttributeTagInfo).
// It verifies genuine reparse tags rather than merely checking FILE_ATTRIBUTE_REPARSE_POINT.
func inspectReparsePoint(path string, info os.FileInfo) (isReparse bool, isDir bool, isLink bool, target string, err error) {
	if info == nil {
		return false, false, false, "", nil
	}

	isDir = info.IsDir()
	hasReparseAttr := false

	if sys, ok := info.Sys().(*syscall.Win32FileAttributeData); ok && sys != nil {
		if (sys.FileAttributes & syscall.FILE_ATTRIBUTE_REPARSE_POINT) != 0 {
			hasReparseAttr = true
		}
		if (sys.FileAttributes & syscall.FILE_ATTRIBUTE_DIRECTORY) != 0 {
			isDir = true
		}
	}
	if info.Mode()&os.ModeSymlink != 0 {
		hasReparseAttr = true
	}

	if !hasReparseAttr {
		return false, isDir, false, "", nil
	}

	isReparse = true

	// Genuinely query the actual Reparse Tag using GetFileInformationByHandleEx(FileAttributeTagInfo)
	tag, tagIsDir, tagErr := queryReparseTag(path)
	if tagErr != nil {
		// Could not query reparse tag; treat as unsupported/unresolvable reparse point
		return true, isDir, false, "", fmt.Errorf("failed to retrieve reparse tag: %w", tagErr)
	}
	if tagIsDir {
		isDir = true
	}

	// Classify based on actual ReparseTag
	switch tag {
	case IO_REPARSE_TAG_MOUNT_POINT:
		// Directory Junction or Volume Mount Point
		isDir = true
		rawTarget, readErr := os.Readlink(path)
		if readErr != nil {
			return true, isDir, false, "", fmt.Errorf("readlink junction %s failed: %w", path, readErr)
		}
		return true, isDir, true, rawTarget, nil

	case IO_REPARSE_TAG_SYMLINK:
		// Symbolic Link
		rawTarget, readErr := os.Readlink(path)
		if readErr != nil {
			return true, isDir, false, "", fmt.Errorf("readlink symlink %s failed: %w", path, readErr)
		}
		return true, isDir, true, rawTarget, nil

	case IO_REPARSE_TAG_AF_UNIX:
		// Windows UNIX domain socket: treat as special file (not a symlink, never entered or read)
		return true, false, false, "", fmt.Errorf("AF_UNIX socket reparse point")

	default:
		// Unsupported or non-link reparse tag (e.g. IO_REPARSE_TAG_APPEXECLINK, IO_REPARSE_TAG_ONEDRIVE, etc.)
		return true, isDir, false, "", fmt.Errorf("unsupported reparse tag 0x%08X", tag)
	}
}

// openFileForInspection opens path on Windows safely without following symlinks or reparse points
// by supplying FILE_FLAG_OPEN_REPARSE_POINT and FILE_FLAG_BACKUP_SEMANTICS to CreateFile.
func openFileForInspection(path string) (*os.File, error) {
	p16, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(
		p16,
		windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS,
		0,
	)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(h), path), nil
}

// isSymlinkOpenError checks whether open error indicates a symlink/reparse point condition.
func isSymlinkOpenError(err error) bool {
	return errors.Is(err, windows.ERROR_CANT_RESOLVE_FILENAME) || errors.Is(err, windows.ERROR_STOPPED_ON_SYMLINK)
}

// detectFilesystemCaseSensitivity reports whether the filesystem at rootAbs is case-sensitive on Windows.
func detectFilesystemCaseSensitivity(rootAbs string) bool {
	// Try read-only probe on root directory or its entries
	if sens, ok := probeCaseSensitivity(rootAbs); ok {
		return sens
	}

	// Documented conservative fallback for Windows hosts: case-insensitive
	return false
}
