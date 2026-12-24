package task

import (
	"errors"
	"fmt"
	"path"
	"strings"
)

var (
	// ErrInvalidTargetPath indicates a path contains traversal, absolute root, volume, or invalid characters.
	ErrInvalidTargetPath = errors.New("invalid workspace target path")
)

// CleanWorkspacePath validates and normalizes path into a canonical workspace-relative
// forward-slash representation.
//
// Cross-platform validation rules (enforced identically on Windows, Linux, and macOS):
// - Rejects empty paths and "."
// - Rejects UNC paths (starting with "//" or `\\`)
// - Rejects Windows drive paths and volume identifiers (e.g. "C:", "c:\", "D:/")
// - Rejects POSIX absolute paths (starting with "/")
// - Rejects traversal paths containing ".." components or escaping the workspace root
// - Normalizes Windows backslashes `\` to forward slashes `/`
// - Strips harmless leading `./` and trailing separators
// - Validates that every individual component is non-empty and contains no ':'
func CleanWorkspacePath(raw string) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "" {
		return "", fmt.Errorf("%w: empty path", ErrInvalidTargetPath)
	}

	// 1. Check for UNC paths before and after backslash normalization
	if strings.HasPrefix(p, `\\`) || strings.HasPrefix(p, `//`) {
		return "", fmt.Errorf("%w: UNC paths are not permitted: %q", ErrInvalidTargetPath, raw)
	}

	// 2. Normalize Windows backslashes to forward slashes
	p = strings.ReplaceAll(p, `\`, `/`)

	if strings.HasPrefix(p, `//`) {
		return "", fmt.Errorf("%w: UNC paths are not permitted: %q", ErrInvalidTargetPath, raw)
	}

	// 3. Reject Windows drive letter / volume identifiers anywhere before or in path
	// (e.g. "C:", "c:/", "foo:bar")
	if strings.Contains(p, ":") {
		return "", fmt.Errorf("%w: volume identifiers and drive letters are not permitted: %q", ErrInvalidTargetPath, raw)
	}

	// 4. Reject absolute paths (starting with forward slash)
	if strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("%w: absolute paths are not permitted: %q", ErrInvalidTargetPath, raw)
	}

	// 5. Clean lexical path using path.Clean (pure forward-slash, platform-independent)
	cleaned := path.Clean(p)
	cleaned = strings.TrimPrefix(cleaned, "./")
	cleaned = strings.TrimSuffix(cleaned, "/")

	if cleaned == "" || cleaned == "." {
		return "", fmt.Errorf("%w: path resolves to empty or dot root: %q", ErrInvalidTargetPath, raw)
	}

	// 6. Reject traversal paths
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.Contains(cleaned, "/../") || strings.HasSuffix(cleaned, "/..") {
		return "", fmt.Errorf("%w: directory traversal ('..') is not permitted: %q", ErrInvalidTargetPath, raw)
	}

	// 7. Verify all path components
	parts := strings.Split(cleaned, "/")
	for _, comp := range parts {
		if comp == "" || comp == "." || comp == ".." {
			return "", fmt.Errorf("%w: invalid path component in %q", ErrInvalidTargetPath, raw)
		}
	}

	return cleaned, nil
}
