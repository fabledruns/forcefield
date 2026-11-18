package task

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// ErrDestinationExists indicates that an atomic no-replace operation aborted because
// a file already exists at the destination path.
var ErrDestinationExists = errors.New("destination already exists")

// destinationExistsError wraps both ErrDestinationExists and os.ErrExist so callers
// can inspect either sentinel error using errors.Is.
type destinationExistsError struct {
	path string
	err  error
}

func (e *destinationExistsError) Error() string {
	if e.err != nil {
		return fmt.Sprintf("destination %s already exists: %v", e.path, e.err)
	}
	return fmt.Sprintf("destination %s already exists", e.path)
}

func (e *destinationExistsError) Unwrap() error {
	return e.err
}

func (e *destinationExistsError) Is(target error) bool {
	return target == ErrDestinationExists || target == os.ErrExist
}

func newDestinationExistsError(path string, underlying error) error {
	return &destinationExistsError{
		path: path,
		err:  underlying,
	}
}

// AtomicMoveNoReplace moves src to dst using platform-native atomic no-replace semantics.
//
// Invariants:
// 1. If dst already exists, the operation MUST fail without modifying dst or src.
// 2. Returns an error satisfying errors.Is(err, ErrDestinationExists) and errors.Is(err, os.ErrExist).
// 3. If src is missing, returns an error satisfying errors.Is(err, os.ErrNotExist).
// 4. If the platform or filesystem lacks safe atomic no-replace semantics, fails closed with ErrRollbackUnsupported.
func AtomicMoveNoReplace(src, dst string) error {
	cleanSrc := filepath.Clean(src)
	cleanDst := filepath.Clean(dst)

	if cleanSrc == cleanDst {
		return fmt.Errorf("source and destination are identical: %s", cleanSrc)
	}

	return atomicMoveNoReplacePlatform(cleanSrc, cleanDst)
}

func atomicMoveNoReplace(src, dst string) error {
	return AtomicMoveNoReplace(src, dst)
}

// SameFileIdentity reports whether pathA and pathB refer to the exact same physical file
// by comparing filesystem-level unique identifiers (both device and inode on Unix, volume
// serial and file index on Windows).
func SameFileIdentity(pathA, pathB string) (bool, error) {
	cleanA := filepath.Clean(pathA)
	cleanB := filepath.Clean(pathB)
	return sameFileIdentityPlatform(cleanA, cleanB)
}

func sameFileIdentity(pathA, pathB string) (bool, error) {
	return SameFileIdentity(pathA, pathB)
}
