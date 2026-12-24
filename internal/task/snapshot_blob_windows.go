//go:build windows

package task

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// queryReparseTagFromHandle queries the FileAttributeTagInfo from an already open Windows handle.
func queryReparseTagFromHandle(h windows.Handle) (tag uint32, isDir bool, err error) {
	var tagInfo fileAttributeTagInfo
	err = windows.GetFileInformationByHandleEx(
		h,
		windows.FileAttributeTagInfo,
		(*byte)(unsafe.Pointer(&tagInfo)),
		uint32(unsafe.Sizeof(tagInfo)),
	)
	if err != nil {
		return 0, false, err
	}
	isDir = (tagInfo.FileAttributes & windows.FILE_ATTRIBUTE_DIRECTORY) != 0
	return tagInfo.ReparseTag, isDir, nil
}

// openPathBeneathPlatform opens relPath safely beneath workspaceRoot on Windows.
// It verifies every intermediate directory component using FILE_FLAG_OPEN_REPARSE_POINT
// to guarantee that no intermediate component is a junction or symlink.
// For the final regular file component, it opens with FILE_FLAG_OPEN_REPARSE_POINT to prevent
// following symlinks, and validates the opened handle's physical kernel path via
// GetFinalPathNameByHandle against the canonical workspace root.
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

	// 1. Verify every intermediate directory component from rootResolved down to parent directory
	currentPath := rootResolved
	for i := 0; i < len(parts)-1; i++ {
		comp := parts[i]
		currentPath = filepath.Join(currentPath, comp)

		p16, err := windows.UTF16PtrFromString(currentPath)
		if err != nil {
			return nil, fmt.Errorf("encode path %s: %w", currentPath, err)
		}

		h, err := windows.CreateFile(
			p16,
			0, // query metadata only
			windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
			nil,
			windows.OPEN_EXISTING,
			windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS,
			0,
		)
		if err != nil {
			return nil, fmt.Errorf("open intermediate component %s: %w", comp, err)
		}

		tag, isDir, tagErr := queryReparseTagFromHandle(h)
		_ = windows.CloseHandle(h)

		if tagErr != nil {
			return nil, fmt.Errorf("query tag on intermediate component %s: %w", comp, tagErr)
		}
		if tag != 0 {
			return nil, fmt.Errorf("%w: intermediate directory component %q is a reparse point (tag 0x%08X)",
				ErrSymlinkEscape, comp, tag)
		}
		if !isDir {
			return nil, fmt.Errorf("intermediate component %q is not a directory", comp)
		}
	}

	// 2. Open final component without following symlinks or reparse points
	finalTarget := filepath.Join(rootResolved, relPath)
	p16, err := windows.UTF16PtrFromString(finalTarget)
	if err != nil {
		return nil, fmt.Errorf("encode final target %s: %w", finalTarget, err)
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

	// 3. Verify final component handle
	tag, isDir, tagErr := queryReparseTagFromHandle(h)
	if tagErr != nil {
		_ = windows.CloseHandle(h)
		return nil, fmt.Errorf("query tag on target file: %w", tagErr)
	}
	if tag != 0 {
		_ = windows.CloseHandle(h)
		return nil, fmt.Errorf("%w: final target %q is a reparse point (tag 0x%08X)",
			ErrSymlinkEscape, parts[len(parts)-1], tag)
	}
	if isDir {
		_ = windows.CloseHandle(h)
		return nil, fmt.Errorf("target %q is a directory, expected regular file", parts[len(parts)-1])
	}

	// 4. Physical handle path canonicalization check via GetFinalPathNameByHandle
	buf := make([]uint16, 1024)
	n, err := windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), 0)
	if err != nil {
		_ = windows.CloseHandle(h)
		return nil, fmt.Errorf("GetFinalPathNameByHandle failed: %w", err)
	}

	finalResolved := windows.UTF16ToString(buf[:n])
	// Strip Windows extended-path prefix `\\?\` if present
	if strings.HasPrefix(finalResolved, `\\?\UNC\`) {
		finalResolved = `\\` + finalResolved[8:]
	} else if strings.HasPrefix(finalResolved, `\\?\`) {
		finalResolved = finalResolved[4:]
	}

	relToRoot, err := filepath.Rel(rootResolved, finalResolved)
	if err != nil || strings.HasPrefix(relToRoot, "..") {
		_ = windows.CloseHandle(h)
		return nil, fmt.Errorf("%w: physical path %s escapes workspace %s",
			ErrSymlinkEscape, finalResolved, rootResolved)
	}

	return os.NewFile(uintptr(h), finalTarget), nil
}
