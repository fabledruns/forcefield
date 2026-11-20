package task_test

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"forcefield/internal/task"
)

func TestCanonicalizeTargetFiles_Valid(t *testing.T) {
	tests := []struct {
		name     string
		input    []string
		expected []string
	}{
		{
			name:     "empty slice",
			input:    []string{},
			expected: nil,
		},
		{
			name:     "nil slice",
			input:    nil,
			expected: nil,
		},
		{
			name:     "standard relative paths with duplicate",
			input:    []string{"pkg/foo.go", "pkg/bar.go", "pkg/foo.go"},
			expected: []string{"pkg/bar.go", "pkg/foo.go"},
		},
		{
			name:     "windows backslashes and whitespace",
			input:    []string{"  pkg\\sub\\file.go  ", "pkg/sub/file.go", "  alpha.go"},
			expected: []string{"alpha.go", "pkg/sub/file.go"},
		},
		{
			name:     "harmless dot slash prefix",
			input:    []string{"./pkg/foo.go", "pkg/foo.go"},
			expected: []string{"pkg/foo.go"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := task.CanonicalizeTargetFiles(tt.input)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(got) == 0 && len(tt.expected) == 0 {
				return
			}
			if !reflect.DeepEqual(got, tt.expected) {
				t.Errorf("CanonicalizeTargetFiles(%v) = %v, want %v", tt.input, got, tt.expected)
			}
		})
	}
}

func TestCanonicalizeTargetFiles_Invalid(t *testing.T) {
	invalidCases := []struct {
		name  string
		input []string
	}{
		{name: "empty string element", input: []string{"pkg/foo.go", ""}},
		{name: "whitespace only", input: []string{"   "}},
		{name: "dot only", input: []string{"."}},
		{name: "slash only", input: []string{"/"}},
		{name: "traversal relative", input: []string{"../escape.go"}},
		{name: "traversal mid path", input: []string{"pkg/../../escape.go"}},
		{name: "posix absolute", input: []string{"/etc/hosts"}},
		{name: "posix root file", input: []string{"/foo.go"}},
		{name: "windows drive absolute", input: []string{"C:\\foo.go"}},
		{name: "windows drive lowercase forward", input: []string{"c:/foo.go"}},
		{name: "windows drive relative", input: []string{"C:foo.go"}},
		{name: "unc backslash", input: []string{"\\\\server\\share\\foo.go"}},
		{name: "unc forward", input: []string{"//server/share/foo.go"}},
	}

	for _, tt := range invalidCases {
		t.Run(tt.name, func(t *testing.T) {
			_, err := task.CanonicalizeTargetFiles(tt.input)
			if err == nil {
				t.Fatalf("CanonicalizeTargetFiles(%v) expected error, got nil", tt.input)
			}
			if !errors.Is(err, task.ErrInvalidTargetPath) {
				t.Errorf("error = %v, want ErrInvalidTargetPath", err)
			}
		})
	}
}

func TestPartitionModifiedFiles(t *testing.T) {
	t.Run("partitions target and unrelated correctly", func(t *testing.T) {
		targets := []string{"pkg/foo.go", "pkg/bar.go"}
		modified := map[string]string{
			"pkg/foo.go":     "hash-foo",
			"pkg/bar.go":     "hash-bar",
			"docs/readme.md": "hash-readme",
			"other.go":       "hash-other",
		}

		targetMod, unrelatedMod, err := task.PartitionModifiedFiles(modified, targets)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if len(targetMod) != 2 {
			t.Errorf("targetMod len = %d, want 2", len(targetMod))
		}
		if targetMod["pkg/foo.go"] != "hash-foo" || targetMod["pkg/bar.go"] != "hash-bar" {
			t.Errorf("unexpected targetMod: %v", targetMod)
		}

		if len(unrelatedMod) != 2 {
			t.Errorf("unrelatedMod len = %d, want 2", len(unrelatedMod))
		}
		if unrelatedMod["docs/readme.md"] != "hash-readme" || unrelatedMod["other.go"] != "hash-other" {
			t.Errorf("unexpected unrelatedMod: %v", unrelatedMod)
		}
	})

	t.Run("empty targets partitions all to unrelated", func(t *testing.T) {
		modified := map[string]string{
			"pkg/foo.go": "hash-foo",
		}
		targetMod, unrelatedMod, err := task.PartitionModifiedFiles(modified, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(targetMod) != 0 {
			t.Errorf("targetMod len = %d, want 0", len(targetMod))
		}
		if len(unrelatedMod) != 1 || unrelatedMod["pkg/foo.go"] != "hash-foo" {
			t.Errorf("unexpected unrelatedMod: %v", unrelatedMod)
		}
	})

	t.Run("windows path separator normalization in modified map", func(t *testing.T) {
		targets := []string{"pkg/foo.go"}
		modified := map[string]string{
			"pkg\\foo.go": "hash-foo",
		}
		targetMod, unrelatedMod, err := task.PartitionModifiedFiles(modified, targets)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(targetMod) != 1 || targetMod["pkg/foo.go"] != "hash-foo" {
			t.Errorf("expected normalized match in targetMod, got: %v", targetMod)
		}
		if len(unrelatedMod) != 0 {
			t.Errorf("unrelatedMod len = %d, want 0", len(unrelatedMod))
		}
	})

	t.Run("invalid paths in modified map are safely quarantined to unrelated", func(t *testing.T) {
		targets := []string{"pkg/foo.go"}
		modified := map[string]string{
			"../escape.go": "bad-hash",
			"pkg/foo.go":   "good-hash",
		}
		targetMod, unrelatedMod, err := task.PartitionModifiedFiles(modified, targets)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(targetMod) != 1 || targetMod["pkg/foo.go"] != "good-hash" {
			t.Errorf("targetMod = %v, want pkg/foo.go", targetMod)
		}
		if _, inTarget := targetMod["../escape.go"]; inTarget {
			t.Errorf("invalid path must not be in targetMod")
		}
		if unrelatedMod["../escape.go"] != "bad-hash" {
			t.Errorf("expected invalid path preserved in unrelatedMod as diagnostic evidence, got: %v", unrelatedMod)
		}
	})

	t.Run("invalid target returns error", func(t *testing.T) {
		targets := []string{"../escape.go"}
		modified := map[string]string{
			"pkg/foo.go": "hash-foo",
		}
		_, _, err := task.PartitionModifiedFiles(modified, targets)
		if err == nil {
			t.Fatal("expected error for invalid target, got nil")
		}
		if !errors.Is(err, task.ErrInvalidTargetPath) {
			t.Errorf("error = %v, want ErrInvalidTargetPath", err)
		}
	})
}

func TestHashTargetFile(t *testing.T) {
	wsDir := t.TempDir()

	// 1. Regular file hash
	content := []byte("hello world verification target\n")
	sum := sha256.Sum256(content)
	expectedHex := hex.EncodeToString(sum[:])

	relPath := filepath.Join("sub", "target.txt")
	absPath := filepath.Join(wsDir, relPath)
	if err := os.MkdirAll(filepath.Dir(absPath), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(absPath, content, 0644); err != nil {
		t.Fatal(err)
	}

	gotHash, err := task.HashTargetFile(wsDir, "sub/target.txt")
	if err != nil {
		t.Fatalf("HashTargetFile failed: %v", err)
	}
	if gotHash != expectedHex {
		t.Errorf("HashTargetFile = %q, want %q", gotHash, expectedHex)
	}

	// 2. Missing file fails closed
	_, err = task.HashTargetFile(wsDir, "sub/nonexistent.txt")
	if err == nil {
		t.Fatal("expected error for nonexistent file, got nil")
	}

	// 3. Directory fails closed
	dirRel := "sub"
	_, err = task.HashTargetFile(wsDir, dirRel)
	if err == nil {
		t.Fatal("expected error for directory target, got nil")
	}

	// 4. Sensitive path fails closed
	envPath := filepath.Join(wsDir, ".env")
	if err := os.WriteFile(envPath, []byte("SECRET=123\n"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err = task.HashTargetFile(wsDir, ".env")
	if err == nil {
		t.Fatal("expected error for sensitive path (.env), got nil")
	}

	// 5. Traversal path fails closed
	_, err = task.HashTargetFile(wsDir, "../outside.txt")
	if err == nil {
		t.Fatal("expected error for traversal path, got nil")
	}
}

func TestValidateAdoptableTargetPaths(t *testing.T) {
	wsDir := t.TempDir()

	// Create valid files
	file1 := filepath.Join(wsDir, "main.go")
	if err := os.WriteFile(file1, []byte("package main\n"), 0644); err != nil {
		t.Fatal(err)
	}
	subDir := filepath.Join(wsDir, "pkg")
	if err := os.MkdirAll(subDir, 0755); err != nil {
		t.Fatal(err)
	}
	file2 := filepath.Join(subDir, "server.go")
	if err := os.WriteFile(file2, []byte("package pkg\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// 1. Valid candidates with workspaceRoot
	got, err := task.ValidateAdoptableTargetPaths([]string{"main.go", "pkg/server.go", "./main.go"}, wsDir)
	if err != nil {
		t.Fatalf("unexpected error for valid files: %v", err)
	}
	expected := []string{"main.go", "pkg/server.go"}
	if !reflect.DeepEqual(got, expected) {
		t.Errorf("ValidateAdoptableTargetPaths = %v, want %v", got, expected)
	}

	// 2. Valid candidates without workspaceRoot (lexical validation)
	gotLex, err := task.ValidateAdoptableTargetPaths([]string{"pkg/server.go", "main.go"})
	if err != nil {
		t.Fatalf("unexpected error for lexical files: %v", err)
	}
	if !reflect.DeepEqual(gotLex, expected) {
		t.Errorf("lexical ValidateAdoptableTargetPaths = %v, want %v", gotLex, expected)
	}

	// 3. Sensitive file rejected
	if err := os.WriteFile(filepath.Join(wsDir, ".env"), []byte("SECRET=123\n"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err = task.ValidateAdoptableTargetPaths([]string{"main.go", ".env"}, wsDir)
	if err == nil || !errors.Is(err, task.ErrSensitiveTargetPath) {
		t.Errorf("expected ErrSensitiveTargetPath for .env, got: %v", err)
	}

	// 4. Directory rejected
	_, err = task.ValidateAdoptableTargetPaths([]string{"pkg"}, wsDir)
	if err == nil {
		t.Error("expected error for directory path, got nil")
	}

	// 5. Traversal escaping workspace rejected
	_, err = task.ValidateAdoptableTargetPaths([]string{"../outside.go"}, wsDir)
	if err == nil {
		t.Error("expected error for traversal path, got nil")
	}

	// 6. Absolute path rejected
	_, err = task.ValidateAdoptableTargetPaths([]string{"/etc/hosts"}, wsDir)
	if err == nil {
		t.Error("expected error for absolute path, got nil")
	}

	// 7. Empty candidates returns empty slice
	empty, err := task.ValidateAdoptableTargetPaths(nil, wsDir)
	if err != nil || len(empty) != 0 {
		t.Errorf("expected empty slice, got: %v, err: %v", empty, err)
	}
}
