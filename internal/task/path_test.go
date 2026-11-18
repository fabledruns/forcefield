package task_test

import (
	"errors"
	"testing"

	"forcefield/internal/task"
)

func TestCleanWorkspacePath_Valid(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"foo.go", "foo.go"},
		{"pkg/foo.go", "pkg/foo.go"},
		{"pkg/sub/foo.go", "pkg/sub/foo.go"},
		{"./pkg/foo.go", "pkg/foo.go"},
		{".\\pkg\\foo.go", "pkg/foo.go"},
		{"pkg\\foo.go", "pkg/foo.go"},
		{"pkg\\sub\\foo.go", "pkg/sub/foo.go"},
		{"pkg/foo.go/", "pkg/foo.go"},
		{"pkg\\foo.go\\", "pkg/foo.go"},
		{"pkg//foo.go", "pkg/foo.go"},
		{"pkg\\\\foo.go", "pkg/foo.go"},
		{"a/b/../c/foo.go", "a/c/foo.go"},
		{"a\\b\\..\\c\\foo.go", "a/c/foo.go"},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got, err := task.CleanWorkspacePath(tt.input)
			if err != nil {
				t.Fatalf("CleanWorkspacePath(%q) unexpected error: %v", tt.input, err)
			}
			if got != tt.want {
				t.Errorf("CleanWorkspacePath(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestCleanWorkspacePath_InvalidRejections(t *testing.T) {
	tests := []struct {
		name  string
		input string
	}{
		{"empty string", ""},
		{"whitespace string", "   "},
		{"dot root", "."},
		{"double dot root", ".."},
		{"posix absolute root", "/"},
		{"posix absolute path", "/etc/passwd"},
		{"posix absolute nested", "/foo/bar.go"},
		{"windows backslash root", "\\"},
		{"windows drive absolute backslash", `C:\Windows\System32`},
		{"windows drive absolute forward slash", "C:/Windows/System32"},
		{"windows drive relative", `C:foo.go`},
		{"windows drive forward relative", `c:foo.go`},
		{"unc path backslash", `\\server\share\file.go`},
		{"unc path forward slash", "//server/share/file.go"},
		{"traversal leading", "../foo.go"},
		{"traversal backslash leading", `..\foo.go`},
		{"traversal nested escape", "foo/../../bar.go"},
		{"traversal backslash nested escape", `foo\..\..\bar.go`},
		{"traversal trailing escape", "foo/.."},
		{"colon in filename", "foo:bar.txt"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := task.CleanWorkspacePath(tt.input)
			if err == nil {
				t.Fatalf("CleanWorkspacePath(%q) expected error, but got %q", tt.input, got)
			}
			if !errors.Is(err, task.ErrInvalidTargetPath) {
				t.Errorf("CleanWorkspacePath(%q) error = %v, want ErrInvalidTargetPath", tt.input, err)
			}
		})
	}
}
