package runtime_test

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"forcefield/internal/providers"
	"forcefield/internal/runtime"
	"forcefield/internal/task"
)

func sha256String(data string) string {
	h := sha256.Sum256([]byte(data))
	return hex.EncodeToString(h[:])
}

// -------------------------------------------------------------------------
// File Read Tests
// -------------------------------------------------------------------------

func TestEvidence_ReadFile_SuccessAndFailure(t *testing.T) {
	tmpDir := t.TempDir()
	ext := runtime.NewEvidenceExtractor(tmpDir)

	calls := []providers.ToolCall{
		{
			ID:   "call-read-success",
			Name: "read_file",
			Arguments: map[string]any{
				"path": "pkg/sub/file.go",
			},
		},
		{
			ID:   "call-read-fail",
			Name: "read_file",
			Arguments: map[string]any{
				"path": "nonexistent.go",
			},
		},
	}

	results := []runtime.ToolResult{
		{
			ToolCallID: "call-read-success",
			Name:       "read_file",
			Success:    true,
			IsError:    false,
			Content:    "package sub",
		},
		{
			ToolCallID: "call-read-fail",
			Name:       "read_file",
			Success:    false,
			IsError:    true,
			Content:    "cannot read nonexistent.go: file does not exist",
		},
	}

	ev := ext.ExtractTurnEvidence(calls, results)

	if len(ev.FilesVisited) != 1 || ev.FilesVisited[0] != "pkg/sub/file.go" {
		t.Fatalf("expected FilesVisited to contain only successful read [pkg/sub/file.go], got %v", ev.FilesVisited)
	}
}

// -------------------------------------------------------------------------
// File Write & Edit Tests
// -------------------------------------------------------------------------

func TestEvidence_WriteFile_SuccessAndFailure(t *testing.T) {
	tmpDir := t.TempDir()
	ext := runtime.NewEvidenceExtractor(tmpDir)

	content := "package main\n\nfunc main() {}\n"
	expectedHash := sha256String(content)

	// Create real file on disk in temp workspace to verify against actual disk state
	mainFile := filepath.Join(tmpDir, "main.go")
	if err := os.WriteFile(mainFile, []byte(content), 0644); err != nil {
		t.Fatalf("failed to write test file: %v", err)
	}

	calls := []providers.ToolCall{
		{
			ID:   "call-write-ok",
			Name: "write_file",
			Arguments: map[string]any{
				"path":    "main.go",
				"content": content,
			},
		},
		{
			ID:   "call-write-fail",
			Name: "write_file",
			Arguments: map[string]any{
				"path":    "readonly.go",
				"content": "invalid",
			},
		},
	}

	results := []runtime.ToolResult{
		{
			ToolCallID: "call-write-ok",
			Name:       "write_file",
			Success:    true,
			IsError:    false,
			Content:    "wrote 32 bytes to main.go",
		},
		{
			ToolCallID: "call-write-fail",
			Name:       "write_file",
			Success:    false,
			IsError:    true,
			Content:    "cannot write readonly.go: permission denied",
		},
	}

	ev := ext.ExtractTurnEvidence(calls, results)

	if len(ev.FilesModified) != 1 {
		t.Fatalf("expected 1 modified file, got %d", len(ev.FilesModified))
	}
	hash, ok := ev.FilesModified["main.go"]
	if !ok || hash != expectedHash {
		t.Fatalf("expected hash %s for main.go, got %s (ok=%v)", expectedHash, hash, ok)
	}
	if _, failedPresent := ev.FilesModified["readonly.go"]; failedPresent {
		t.Fatal("failed write must not be recorded in FilesModified")
	}
}

func TestEvidence_WriteFile_PostWriteDiskReadFailure(t *testing.T) {
	tmpDir := t.TempDir()
	ext := runtime.NewEvidenceExtractor(tmpDir)

	// Tool claims success, but file does not exist on disk in workspace
	calls := []providers.ToolCall{
		{
			ID:   "call-write-missing",
			Name: "write_file",
			Arguments: map[string]any{
				"path":    "ghost.go",
				"content": "package ghost\n",
			},
		},
	}
	results := []runtime.ToolResult{
		{
			ToolCallID: "call-write-missing",
			Name:       "write_file",
			Success:    true,
			IsError:    false,
			Content:    "wrote 15 bytes to ghost.go",
		},
	}

	ev := ext.ExtractTurnEvidence(calls, results)

	// Since file does not exist on disk, hash cannot be computed and must be left unknown
	if len(ev.FilesModified) != 0 {
		t.Fatalf("expected 0 modified files when disk read fails, got %v", ev.FilesModified)
	}
}

func TestEvidence_WriteFile_DiskContentAuthoritative(t *testing.T) {
	tmpDir := t.TempDir()
	ext := runtime.NewEvidenceExtractor(tmpDir)

	inMemoryArgsContent := "package main\n// in memory"
	actualDiskContent := "package main\n// persisted on disk"
	diskHash := sha256String(actualDiskContent)

	targetFile := filepath.Join(tmpDir, "persisted.go")
	if err := os.WriteFile(targetFile, []byte(actualDiskContent), 0644); err != nil {
		t.Fatalf("failed to write test file: %v", err)
	}

	calls := []providers.ToolCall{
		{
			ID:   "call-write-persisted",
			Name: "write_file",
			Arguments: map[string]any{
				"path":    "persisted.go",
				"content": inMemoryArgsContent,
			},
		},
	}
	results := []runtime.ToolResult{
		{
			ToolCallID: "call-write-persisted",
			Name:       "write_file",
			Success:    true,
			IsError:    false,
			Content:    "wrote bytes to persisted.go",
		},
	}

	ev := ext.ExtractTurnEvidence(calls, results)

	if hash, ok := ev.FilesModified["persisted.go"]; !ok || hash != diskHash {
		t.Fatalf("expected disk hash %s, got %s (in-memory hash was %s)", diskHash, hash, sha256String(inMemoryArgsContent))
	}
}

func TestEvidence_EditFile_SuccessAndSyntaxFailure(t *testing.T) {
	tmpDir := t.TempDir()
	ext := runtime.NewEvidenceExtractor(tmpDir)

	// Create real file on disk in temp workspace
	targetFile := filepath.Join(tmpDir, "calculator.go")
	newContent := "package calc\n\nfunc Add(a, b int) int { return a + b }\n"
	if err := os.WriteFile(targetFile, []byte(newContent), 0644); err != nil {
		t.Fatalf("failed to write test file: %v", err)
	}
	expectedHash := sha256String(newContent)

	calls := []providers.ToolCall{
		{
			ID:   "call-edit-ok",
			Name: "edit_file",
			Arguments: map[string]any{
				"path": "calculator.go",
			},
		},
		{
			ID:   "call-edit-syntax-fail",
			Name: "edit_file",
			Arguments: map[string]any{
				"path": "broken.go",
			},
		},
	}

	results := []runtime.ToolResult{
		{
			ToolCallID: "call-edit-ok",
			Name:       "edit_file",
			Success:    true,
			IsError:    false,
			Content:    "successfully applied 1 edit(s) to calculator.go (+1 lines)",
		},
		{
			ToolCallID: "call-edit-syntax-fail",
			Name:       "edit_file",
			Success:    false,
			IsError:    true,
			Content:    "cannot edit broken.go: syntax validation failed: broken.go:5:1: expected '}', found 'EOF'\nChanges were rejected to prevent corrupting the file.",
		},
	}

	ev := ext.ExtractTurnEvidence(calls, results)

	// 1. FilesModified contains successfully committed edit
	if hash, ok := ev.FilesModified["calculator.go"]; !ok || hash != expectedHash {
		t.Fatalf("expected calculator.go hash %s, got %s", expectedHash, hash)
	}
	if _, brokenPresent := ev.FilesModified["broken.go"]; brokenPresent {
		t.Fatal("broken.go must not be recorded in FilesModified")
	}

	// 2. Syntax validation captures the syntax failure
	if !ev.Syntax.Checked {
		t.Fatal("expected Syntax.Checked to be true")
	}
	if ev.Syntax.Valid {
		t.Fatal("expected Syntax.Valid to be false")
	}
	if !strings.Contains(ev.Syntax.Details, "expected '}'") {
		t.Fatalf("expected syntax error details, got %q", ev.Syntax.Details)
	}
}

// -------------------------------------------------------------------------
// Sensitive File Safety (Rule 8)
// -------------------------------------------------------------------------

func TestEvidence_SensitiveFilesNotReadFromDisk(t *testing.T) {
	tmpDir := t.TempDir()
	ext := runtime.NewEvidenceExtractor(tmpDir)

	// Create sensitive files on disk
	envFile := filepath.Join(tmpDir, ".env")
	if err := os.WriteFile(envFile, []byte("SECRET_API_KEY=supersecret12345"), 0600); err != nil {
		t.Fatalf("failed to write .env: %v", err)
	}
	rsaFile := filepath.Join(tmpDir, "id_rsa")
	if err := os.WriteFile(rsaFile, []byte("-----BEGIN OPENSSH PRIVATE KEY-----"), 0600); err != nil {
		t.Fatalf("failed to write id_rsa: %v", err)
	}

	// 1. edit_file on sensitive file
	calls := []providers.ToolCall{
		{
			ID:   "call-edit-env",
			Name: "edit_file",
			Arguments: map[string]any{
				"path": ".env",
			},
		},
	}
	results := []runtime.ToolResult{
		{
			ToolCallID: "call-edit-env",
			Name:       "edit_file",
			Success:    true,
			IsError:    false,
			Content:    "successfully applied 1 edit(s) to .env",
		},
	}
	ev := ext.ExtractTurnEvidence(calls, results)
	if _, present := ev.FilesModified[".env"]; present {
		t.Fatal("sensitive file must not have been read from disk into FilesModified via edit_file")
	}

	// 2. write_file on sensitive paths (.env, id_rsa, key.pem)
	writeCalls := []providers.ToolCall{
		{
			ID:   "call-write-env",
			Name: "write_file",
			Arguments: map[string]any{
				"path":    ".env",
				"content": "SECRET_API_KEY=anothersecret",
			},
		},
		{
			ID:   "call-write-rsa",
			Name: "write_file",
			Arguments: map[string]any{
				"path":    "id_rsa",
				"content": "-----BEGIN OPENSSH PRIVATE KEY-----",
			},
		},
		{
			ID:   "call-write-pem",
			Name: "write_file",
			Arguments: map[string]any{
				"path":    "certs/key.pem",
				"content": "-----BEGIN RSA PRIVATE KEY-----",
			},
		},
	}
	writeResults := []runtime.ToolResult{
		{ToolCallID: "call-write-env", Name: "write_file", Success: true, Content: "wrote .env"},
		{ToolCallID: "call-write-rsa", Name: "write_file", Success: true, Content: "wrote id_rsa"},
		{ToolCallID: "call-write-pem", Name: "write_file", Success: true, Content: "wrote key.pem"},
	}
	evWrite := ext.ExtractTurnEvidence(writeCalls, writeResults)
	if len(evWrite.FilesModified) != 0 {
		t.Fatalf("sensitive files must not be recorded in FilesModified via write_file, got %v", evWrite.FilesModified)
	}
}

// -------------------------------------------------------------------------
// Shell Execution & Verification Tests
// -------------------------------------------------------------------------

func TestEvidence_Shell_ExitCodeAndOutput(t *testing.T) {
	tmpDir := t.TempDir()
	ext := runtime.NewEvidenceExtractor(tmpDir)

	calls := []providers.ToolCall{
		{
			ID:   "call-shell-pass",
			Name: "shell",
			Arguments: map[string]any{
				"command": "go test ./...",
			},
		},
	}

	results := []runtime.ToolResult{
		{
			ToolCallID:  "call-shell-pass",
			Name:        "shell",
			Success:     true,
			IsError:     false,
			ExitCode:    0,
			HasExitCode: true,
			Stdout:      "ok   pkg 0.05s\nPASS\n",
		},
	}

	ev := ext.ExtractTurnEvidence(calls, results)

	if !ev.Verification.Executed {
		t.Fatal("expected Verification.Executed to be true")
	}
	if !ev.Verification.HasExitCode {
		t.Fatal("expected Verification.HasExitCode to be true")
	}
	if ev.Verification.ExitCode != 0 {
		t.Fatalf("expected ExitCode 0, got %d", ev.Verification.ExitCode)
	}
	if ev.Verification.Command != "go test ./..." {
		t.Fatalf("expected command 'go test ./...', got %q", ev.Verification.Command)
	}
}

func TestEvidence_Shell_NonZeroExitFailure(t *testing.T) {
	tmpDir := t.TempDir()
	ext := runtime.NewEvidenceExtractor(tmpDir)

	calls := []providers.ToolCall{
		{
			ID:   "call-shell-fail",
			Name: "shell",
			Arguments: map[string]any{
				"command": "go test ./...",
			},
		},
	}

	results := []runtime.ToolResult{
		{
			ToolCallID:     "call-shell-fail",
			Name:           "shell",
			Success:        false,
			IsError:        true,
			CommandFailure: true,
			ExitCode:       1,
			HasExitCode:    true,
			Stdout:         "--- FAIL: TestFoo (0.01s)\nFAIL\n",
			Stderr:         "",
		},
	}

	ev := ext.ExtractTurnEvidence(calls, results)

	if !ev.Verification.Executed {
		t.Fatal("expected Verification.Executed to be true")
	}
	if !ev.Verification.HasExitCode {
		t.Fatal("expected HasExitCode to be true for completed process")
	}
	if ev.Verification.ExitCode != 1 {
		t.Fatalf("expected ExitCode 1, got %d", ev.Verification.ExitCode)
	}
}

func TestEvidence_Shell_InterruptedOrTimeout(t *testing.T) {
	tmpDir := t.TempDir()
	ext := runtime.NewEvidenceExtractor(tmpDir)

	// Case 1: Interrupted/timed out command with HasExitCode=false, ExitCode=-1
	calls := []providers.ToolCall{
		{
			ID:   "call-shell-timeout",
			Name: "shell",
			Arguments: map[string]any{
				"command": "go test -timeout 1s ./...",
			},
		},
	}

	results := []runtime.ToolResult{
		{
			ToolCallID:       "call-shell-timeout",
			Name:             "shell",
			Success:          false,
			IsError:          true,
			ExecutionFailure: true, // interrupted / timed out!
			ExitCode:         -1,
			HasExitCode:      false,
			Content:          "command timed out",
		},
	}

	ev := ext.ExtractTurnEvidence(calls, results)

	if !ev.Verification.Executed {
		t.Fatal("expected Verification.Executed to be true")
	}
	if ev.Verification.HasExitCode {
		t.Fatal("interrupted execution must have HasExitCode = false")
	}
	if ev.Verification.ExitCode == 0 {
		t.Fatal("interrupted execution must never fabricate ExitCode = 0")
	}
	if ev.Verification.ExitCode != -1 {
		t.Fatalf("expected ExitCode -1, got %d", ev.Verification.ExitCode)
	}

	// Case 2: Interrupted execution where raw ExitCode was 0 (e.g. process launcher error)
	resultsZeroRaw := []runtime.ToolResult{
		{
			ToolCallID:       "call-shell-timeout",
			Name:             "shell",
			Success:          false,
			IsError:          true,
			ExecutionFailure: true,
			ExitCode:         0,
			HasExitCode:      false,
			Content:          "failed to launch process",
		},
	}
	evZeroRaw := ext.ExtractTurnEvidence(calls, resultsZeroRaw)
	if evZeroRaw.Verification.HasExitCode {
		t.Fatal("execution failure must have HasExitCode = false")
	}
	if evZeroRaw.Verification.ExitCode == 0 {
		t.Fatal("execution failure must never propagate ExitCode = 0")
	}
	if evZeroRaw.Verification.ExitCode != -1 {
		t.Fatalf("expected ExitCode -1, got %d", evZeroRaw.Verification.ExitCode)
	}

	// Evaluator verification: verify that interrupted verification evidence does NOT produce VerdictProgress
	stepHist := task.NewStepEvaluationHistory()
	assessment := task.EvaluateTurnProgress(task.IntentVerification, stepHist, ev)
	if assessment.Verdict == task.VerdictProgress {
		t.Fatalf("interrupted execution must not result in VerdictProgress, got %s", assessment.Verdict)
	}
}

func TestEvidence_ArbitraryShellCommandsCannotSatisfyVerification(t *testing.T) {
	tmpDir := t.TempDir()
	ext := runtime.NewEvidenceExtractor(tmpDir)

	arbitraryCommands := []string{
		"echo hello",
		"pwd",
		"git status",
		"ls -la",
		"mkdir -p build",
		"cat README.md",
		"find . -name '*.go'",
	}

	for _, cmd := range arbitraryCommands {
		calls := []providers.ToolCall{
			{
				ID:   "call-arb",
				Name: "shell",
				Arguments: map[string]any{
					"command": cmd,
				},
			},
		}
		results := []runtime.ToolResult{
			{
				ToolCallID:  "call-arb",
				Name:        "shell",
				Success:     true,
				IsError:     false,
				ExitCode:    0,
				HasExitCode: true,
				Stdout:      "success output",
			},
		}

		ev := ext.ExtractTurnEvidence(calls, results)

		if ev.Verification.Executed {
			t.Fatalf("command %q must not populate Verification.Executed (got true)", cmd)
		}
		if ev.Verification.Command != "" {
			t.Fatalf("command %q must not populate Verification.Command (got %q)", cmd, ev.Verification.Command)
		}
		if ev.Verification.HasExitCode {
			t.Fatalf("command %q must not populate Verification.HasExitCode", cmd)
		}
		if ev.Tests != nil {
			t.Fatalf("command %q must not populate Tests summary", cmd)
		}

		// When evaluated as verification intent, it must not count as a verification pass
		stepHist := task.NewStepEvaluationHistory()
		assessment := task.EvaluateTurnProgress(task.IntentVerification, stepHist, ev)
		if assessment.Verdict == task.VerdictProgress {
			t.Fatalf("arbitrary command %q with exit code 0 must never evaluate to VerdictProgress", cmd)
		}
	}
}

func TestEvidence_MixedShellCommands_TestRunnerPrecedence(t *testing.T) {
	tmpDir := t.TempDir()
	ext := runtime.NewEvidenceExtractor(tmpDir)

	// Arbitrary command followed by test runner
	calls1 := []providers.ToolCall{
		{
			ID:        "c1",
			Name:      "shell",
			Arguments: map[string]any{"command": "git status"},
		},
		{
			ID:        "c2",
			Name:      "shell",
			Arguments: map[string]any{"command": "go test ./..."},
		},
	}
	results1 := []runtime.ToolResult{
		{ToolCallID: "c1", Name: "shell", Success: true, HasExitCode: true, ExitCode: 0, Stdout: "clean"},
		{ToolCallID: "c2", Name: "shell", Success: true, HasExitCode: true, ExitCode: 0, Stdout: "PASS\nok\n"},
	}

	ev1 := ext.ExtractTurnEvidence(calls1, results1)
	if !ev1.Verification.Executed || ev1.Verification.Command != "go test ./..." {
		t.Fatalf("expected verification to record 'go test ./...', got %+v", ev1.Verification)
	}

	// Test runner followed by arbitrary command
	calls2 := []providers.ToolCall{
		{
			ID:        "c3",
			Name:      "shell",
			Arguments: map[string]any{"command": "go test ./..."},
		},
		{
			ID:        "c4",
			Name:      "shell",
			Arguments: map[string]any{"command": "echo done"},
		},
	}
	results2 := []runtime.ToolResult{
		{ToolCallID: "c3", Name: "shell", Success: true, HasExitCode: true, ExitCode: 0, Stdout: "PASS\nok\n"},
		{ToolCallID: "c4", Name: "shell", Success: true, HasExitCode: true, ExitCode: 0, Stdout: "done"},
	}

	ev2 := ext.ExtractTurnEvidence(calls2, results2)
	if !ev2.Verification.Executed || ev2.Verification.Command != "go test ./..." {
		t.Fatalf("arbitrary subsequent command must not overwrite test runner verification, got %+v", ev2.Verification)
	}
}

func TestEvidence_Shell_BoundedOutput(t *testing.T) {
	tmpDir := t.TempDir()
	ext := runtime.NewEvidenceExtractor(tmpDir)

	// Create output exceeding 64 KiB
	hugeStdout := strings.Repeat("test output line\n", 5000) // ~85 KiB

	calls := []providers.ToolCall{
		{
			ID:   "call-shell-huge",
			Name: "shell",
			Arguments: map[string]any{
				"command": "go test -v ./...",
			},
		},
	}

	results := []runtime.ToolResult{
		{
			ToolCallID:  "call-shell-huge",
			Name:        "shell",
			Success:     true,
			HasExitCode: true,
			ExitCode:    0,
			Stdout:      hugeStdout,
		},
	}

	ev := ext.ExtractTurnEvidence(calls, results)

	if len(ev.Verification.Output) > runtime.DefaultMaxEvidenceOutputBytes {
		t.Fatalf("output must be bounded to %d bytes, got %d", runtime.DefaultMaxEvidenceOutputBytes, len(ev.Verification.Output))
	}
	if !strings.Contains(ev.Verification.Output, "[output truncated:") {
		t.Fatal("expected truncation indicator in bounded output")
	}
}

// -------------------------------------------------------------------------
// Structured Test Parsing Tests
// -------------------------------------------------------------------------

func TestEvidence_Tests_GoTestParsing(t *testing.T) {
	tmpDir := t.TempDir()
	ext := runtime.NewEvidenceExtractor(tmpDir)

	// 1. Multiple failures
	goTestOutput := `
=== RUN   TestAlpha
--- FAIL: TestAlpha (0.01s)
=== RUN   TestBeta
--- PASS: TestBeta (0.00s)
=== RUN   TestGamma
--- FAIL: TestGamma (0.02s)
FAIL
FAIL	forcefield/internal/task	0.05s
`
	calls := []providers.ToolCall{
		{
			ID:        "c1",
			Name:      "shell",
			Arguments: map[string]any{"command": "go test ./internal/task"},
		},
	}
	results := []runtime.ToolResult{
		{
			ToolCallID:  "c1",
			Name:        "shell",
			Success:     false,
			ExitCode:    1,
			HasExitCode: true,
			Stdout:      goTestOutput,
		},
	}

	ev := ext.ExtractTurnEvidence(calls, results)
	if ev.Tests == nil {
		t.Fatal("expected Tests summary to be non-nil")
	}
	if !ev.Tests.RanTests {
		t.Fatal("expected RanTests to be true")
	}
	if !ev.Tests.HasFailureCount {
		t.Fatal("expected HasFailureCount to be true")
	}
	if ev.Tests.FailingCount != 2 {
		t.Fatalf("expected 2 failing tests, got %d", ev.Tests.FailingCount)
	}

	// 2. Clean pass
	resultsPass := []runtime.ToolResult{
		{
			ToolCallID:  "c1",
			Name:        "shell",
			Success:     true,
			ExitCode:    0,
			HasExitCode: true,
			Stdout:      "=== RUN   TestAlpha\n--- PASS: TestAlpha (0.00s)\nPASS\nok  \tpkg\t0.01s\n",
		},
	}
	evPass := ext.ExtractTurnEvidence(calls, resultsPass)
	if evPass.Tests == nil || !evPass.Tests.HasFailureCount || evPass.Tests.FailingCount != 0 {
		t.Fatalf("expected 0 failing tests for clean pass, got %+v", evPass.Tests)
	}

	// 3. Build failure before tests could run -> HasFailureCount must be false!
	resultsBuildFail := []runtime.ToolResult{
		{
			ToolCallID:  "c1",
			Name:        "shell",
			Success:     false,
			ExitCode:    1,
			HasExitCode: true,
			Stdout:      "# pkg [build failed]\nfoo.go:10:2: syntax error: unexpected newline\nFAIL\tpkg [build failed]\n",
		},
	}
	evBuildFail := ext.ExtractTurnEvidence(calls, resultsBuildFail)
	if evBuildFail.Tests == nil {
		t.Fatal("expected Tests summary on build fail")
	}
	if evBuildFail.Tests.HasFailureCount {
		t.Fatal("build failed must leave HasFailureCount = false (unknown)")
	}

	// 4. Malformed output -> HasFailureCount must remain false
	resultsMalformed := []runtime.ToolResult{
		{
			ToolCallID:  "c1",
			Name:        "shell",
			Success:     false,
			ExitCode:    1,
			HasExitCode: true,
			Stdout:      "unrecognized error message without test runner markers",
		},
	}
	evMalformed := ext.ExtractTurnEvidence(calls, resultsMalformed)
	if evMalformed.Tests == nil || evMalformed.Tests.HasFailureCount {
		t.Fatal("malformed test output must leave HasFailureCount = false")
	}
}

func TestEvidence_Tests_PytestParsing(t *testing.T) {
	tmpDir := t.TempDir()
	ext := runtime.NewEvidenceExtractor(tmpDir)

	calls := []providers.ToolCall{
		{
			ID:        "c-py",
			Name:      "shell",
			Arguments: map[string]any{"command": "pytest test_api.py"},
		},
	}

	results := []runtime.ToolResult{
		{
			ToolCallID:  "c-py",
			Name:        "shell",
			Success:     false,
			ExitCode:    1,
			HasExitCode: true,
			Stdout:      "FAILED test_api.py::test_create - AssertionError\n=================== 3 failed, 12 passed in 0.45s ===================\n",
		},
	}

	ev := ext.ExtractTurnEvidence(calls, results)
	if ev.Tests == nil || !ev.Tests.HasFailureCount || ev.Tests.FailingCount != 3 {
		t.Fatalf("expected 3 pytest failures, got %+v", ev.Tests)
	}
}

// -------------------------------------------------------------------------
// Duplicate & Normalization Tests
// -------------------------------------------------------------------------

func TestEvidence_DuplicateCallIDs(t *testing.T) {
	tmpDir := t.TempDir()
	ext := runtime.NewEvidenceExtractor(tmpDir)

	// Same call ID executed twice (e.g. provider cache replay)
	calls := []providers.ToolCall{
		{
			ID:        "repeat-id",
			Name:      "read_file",
			Arguments: map[string]any{"path": "file.go"},
		},
		{
			ID:        "repeat-id",
			Name:      "read_file",
			Arguments: map[string]any{"path": "file.go"},
		},
	}

	results := []runtime.ToolResult{
		{ToolCallID: "repeat-id", Name: "read_file", Success: true, Content: "content"},
		{ToolCallID: "repeat-id", Name: "read_file", Success: true, Content: "content"},
	}

	ev := ext.ExtractTurnEvidence(calls, results)
	if len(ev.FilesVisited) != 1 {
		t.Fatalf("duplicate call ID must only be processed once, got %v", ev.FilesVisited)
	}
}

func TestEvidence_PathNormalization(t *testing.T) {
	tmpDir := t.TempDir()
	ext := runtime.NewEvidenceExtractor(tmpDir)

	// Mix of Windows backslashes, leading ./, and workspace absolute path
	absPath := filepath.Join(tmpDir, "internal", "config.go")

	calls := []providers.ToolCall{
		{ID: "c1", Name: "read_file", Arguments: map[string]any{"path": "pkg\\sub\\a.go"}},
		{ID: "c2", Name: "read_file", Arguments: map[string]any{"path": "./pkg/sub/b.go"}},
		{ID: "c3", Name: "read_file", Arguments: map[string]any{"path": absPath}},
	}
	results := []runtime.ToolResult{
		{ToolCallID: "c1", Name: "read_file", Success: true},
		{ToolCallID: "c2", Name: "read_file", Success: true},
		{ToolCallID: "c3", Name: "read_file", Success: true},
	}

	ev := ext.ExtractTurnEvidence(calls, results)

	expected := []string{"internal/config.go", "pkg/sub/a.go", "pkg/sub/b.go"}
	if len(ev.FilesVisited) != len(expected) {
		t.Fatalf("expected %v, got %v", expected, ev.FilesVisited)
	}
	for i, exp := range expected {
		if ev.FilesVisited[i] != exp {
			t.Fatalf("index %d: want %s, got %s", i, exp, ev.FilesVisited[i])
		}
	}
}

func TestEvidence_MissingEvidence_Unknown(t *testing.T) {
	ext := runtime.NewEvidenceExtractor("")

	// Empty calls
	ev := ext.ExtractTurnEvidence(nil, nil)

	if len(ev.FilesVisited) != 0 {
		t.Fatalf("expected empty FilesVisited, got %v", ev.FilesVisited)
	}
	if len(ev.FilesModified) != 0 {
		t.Fatalf("expected empty FilesModified, got %v", ev.FilesModified)
	}
	if ev.Verification.Executed {
		t.Fatal("Verification.Executed must be false when no shell command ran")
	}
	if ev.Tests != nil {
		t.Fatal("Tests must be nil when no test runner ran")
	}
	if ev.Syntax.Checked {
		t.Fatal("Syntax.Checked must be false when no syntax check ran")
	}
	if len(ev.Discoveries) != 0 {
		t.Fatal("Discoveries must be empty")
	}
	if len(ev.SymbolsVisited) != 0 {
		t.Fatal("SymbolsVisited must be empty")
	}
}
