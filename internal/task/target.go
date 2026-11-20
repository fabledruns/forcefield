package task

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	"forcefield/internal/tools/filesystem"
)

// ErrSensitiveTargetPath indicates a target file matches credentials or sensitive secrets.
var ErrSensitiveTargetPath = errors.New("target file is a sensitive path")

// CanonicalizeTargetFiles normalizes, validates, deduplicates, and sorts a list
// of declared target file paths. It fails closed if any target path contains
// traversal, an absolute path, or invalid characters.
func CanonicalizeTargetFiles(targets []string) ([]string, error) {
	if len(targets) == 0 {
		return []string{}, nil
	}
	seen := make(map[string]struct{}, len(targets))
	canonical := make([]string, 0, len(targets))

	for _, t := range targets {
		clean, err := CleanWorkspacePath(t)
		if err != nil {
			return nil, fmt.Errorf("canonicalize target %q: %w", t, err)
		}
		if _, exists := seen[clean]; !exists {
			seen[clean] = struct{}{}
			canonical = append(canonical, clean)
		}
	}
	sort.Strings(canonical)
	return canonical, nil
}

// PartitionModifiedFiles splits an observed map of modified files into those belonging
// to the declared target scope and those outside of it (unrelated files).
//
// If targets is non-empty:
// - Declared target files are canonicalized.
// - Files matching targets are placed into targetMod.
// - Files not matching targets are placed into unrelatedMod as diagnostic evidence.
//
// If targets is empty:
// - targetMod is empty (no targets declared).
// - All modified files are placed into unrelatedMod.
func PartitionModifiedFiles(
	modFiles map[string]string,
	targets []string,
) (targetMod map[string]string, unrelatedMod map[string]string, err error) {
	canonicalTargets, err := CanonicalizeTargetFiles(targets)
	if err != nil {
		return nil, nil, err
	}

	targetSet := make(map[string]struct{}, len(canonicalTargets))
	for _, t := range canonicalTargets {
		targetSet[t] = struct{}{}
	}

	targetMod = make(map[string]string)
	unrelatedMod = make(map[string]string)

	for p, hash := range modFiles {
		clean, err := CleanWorkspacePath(p)
		if err != nil {
			// Uncleanable / traversal paths are kept in unrelatedMod as invalid diagnostics
			unrelatedMod[p] = hash
			continue
		}
		if _, ok := targetSet[clean]; ok {
			targetMod[clean] = hash
		} else {
			unrelatedMod[clean] = hash
		}
	}

	return targetMod, unrelatedMod, nil
}

// HashTargetFile securely computes the SHA-256 digest of a target file beneath workspaceRoot.
//
// Security & Invariants:
//  1. Path is validated via CleanWorkspacePath (no traversal, no volume IDs, no absolute paths).
//  2. Sensitive files (such as .env, secret keys) are rejected to prevent sensitive content leaks.
//  3. Opened via openPathBeneath, which verifies component-by-component that no intermediate directory
//     or final file is a symlink, junction, or reparse point escaping the workspace root.
//  4. Verifies the target is a regular file (rejecting directories, device files, FIFOs).
//  5. Bounds reading to 100 MiB.
//  6. Fails closed (non-nil error) on missing, unreadable, special, or sensitive files.
func HashTargetFile(workspaceRoot, relPath string) (string, error) {
	cleanRel, err := CleanWorkspacePath(relPath)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidTargetPath, err)
	}

	if filesystem.IsSensitivePath(cleanRel) {
		return "", fmt.Errorf("%w: %q", ErrSensitiveTargetPath, cleanRel)
	}

	f, err := openPathBeneath(workspaceRoot, cleanRel)
	if err != nil {
		return "", fmt.Errorf("open target %s beneath %s: %w", cleanRel, workspaceRoot, err)
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("stat target %s: %w", cleanRel, err)
	}
	if fi.IsDir() {
		return "", fmt.Errorf("target %s is a directory, expected regular file", cleanRel)
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("target %s is not a regular file (mode: %s)", cleanRel, fi.Mode())
	}

	h := sha256.New()
	buf := make([]byte, 64*1024)
	if _, err := io.CopyBuffer(h, io.LimitReader(f, 100*1024*1024), buf); err != nil {
		return "", fmt.Errorf("hash target %s: %w", cleanRel, err)
	}

	return hex.EncodeToString(h.Sum(nil)), nil
}

// ValidateAdoptableTargetPaths validates and canonicalizes candidate target paths for dynamic adoption.
//
// Invariants enforced:
// 1. Every path must pass CleanWorkspacePath (relative, no traversal, no drive/volume ID, no absolute path).
// 2. Sensitive paths (e.g. .env, secret keys) are rejected with ErrSensitiveTargetPath.
// 3. Traversal escaping workspace root is rejected.
// 4. Paths are deduplicated, normalized, and sorted.
// 5. If workspaceRoot is provided and non-empty:
//   - Every path must reside beneath workspaceRoot without escaping symlinks (via openPathBeneath).
//   - Directories, device files, and non-regular files are rejected.
func ValidateAdoptableTargetPaths(candidates []string, workspaceRoot ...string) ([]string, error) {
	if len(candidates) == 0 {
		return []string{}, nil
	}

	canonical, err := CanonicalizeTargetFiles(candidates)
	if err != nil {
		return nil, fmt.Errorf("validating candidate target files: %w", err)
	}

	ws := ""
	if len(workspaceRoot) > 0 {
		ws = strings.TrimSpace(workspaceRoot[0])
	}

	for _, p := range canonical {
		if filesystem.IsSensitivePath(p) {
			return nil, fmt.Errorf("%w: %q", ErrSensitiveTargetPath, p)
		}
		if ws != "" {
			f, err := openPathBeneath(ws, p)
			if err != nil {
				return nil, fmt.Errorf("validating candidate target %s beneath %s: %w", p, ws, err)
			}
			fi, statErr := f.Stat()
			f.Close()
			if statErr != nil {
				return nil, fmt.Errorf("stat candidate target %s: %w", p, statErr)
			}
			if fi.IsDir() {
				return nil, fmt.Errorf("candidate target %s is a directory, expected regular file", p)
			}
			if !fi.Mode().IsRegular() {
				return nil, fmt.Errorf("candidate target %s is not a regular file (mode: %s)", p, fi.Mode())
			}
		}
	}

	return canonical, nil
}
