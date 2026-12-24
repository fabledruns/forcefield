package runtime_test

import (
	"testing"

	"forcefield/internal/providers"
	"forcefield/internal/runtime"
)

func TestEvidence_GoTest_StructuredEvidence(t *testing.T) {
	wsDir := t.TempDir()

	t.Run("explicit PASS output populates zero failures", func(t *testing.T) {
		calls := []providers.ToolCall{
			{ID: "c1", Name: "shell", Arguments: map[string]any{"command": "go test ./..."}},
		}
		results := []runtime.ToolResult{
			{
				Name:        "shell",
				Success:     true,
				HasExitCode: true,
				ExitCode:    0,
				Stdout:      "ok  \tpkg/core\t0.012s\nPASS\n",
			},
		}

		ev := runtime.ExtractTurnEvidence(wsDir, calls, results)
		if !ev.Verification.Executed {
			t.Fatal("expected Verification.Executed = true")
		}
		if ev.Tests == nil {
			t.Fatal("expected Tests summary to be non-nil")
		}
		if !ev.Tests.RanTests {
			t.Error("expected RanTests = true")
		}
		if !ev.Tests.HasFailureCount || ev.Tests.FailingCount != 0 {
			t.Errorf("expected HasFailureCount=true, FailingCount=0; got HasFailureCount=%v, FailingCount=%d",
				ev.Tests.HasFailureCount, ev.Tests.FailingCount)
		}
	})

	t.Run("explicit FAIL output populates failure count", func(t *testing.T) {
		calls := []providers.ToolCall{
			{ID: "c1", Name: "shell", Arguments: map[string]any{"command": "go test ./..."}},
		}
		results := []runtime.ToolResult{
			{
				Name:           "shell",
				IsError:        true,
				CommandFailure: true,
				HasExitCode:    true,
				ExitCode:       1,
				Stdout:         "--- FAIL: TestA (0.01s)\n--- FAIL: TestB (0.02s)\nFAIL\n",
			},
		}

		ev := runtime.ExtractTurnEvidence(wsDir, calls, results)
		if ev.Tests == nil {
			t.Fatal("expected Tests summary to be non-nil")
		}
		if !ev.Tests.HasFailureCount || ev.Tests.FailingCount != 2 {
			t.Errorf("expected HasFailureCount=true, FailingCount=2; got HasFailureCount=%v, FailingCount=%d",
				ev.Tests.HasFailureCount, ev.Tests.FailingCount)
		}
	})

	t.Run("exit code 0 with missing PASS tokens preserves unknown failure count", func(t *testing.T) {
		calls := []providers.ToolCall{
			{ID: "c1", Name: "shell", Arguments: map[string]any{"command": "go test ./..."}},
		}
		results := []runtime.ToolResult{
			{
				Name:        "shell",
				Success:     true,
				HasExitCode: true,
				ExitCode:    0,
				Stdout:      "some unparsed build message without pass or ok\n",
			},
		}

		ev := runtime.ExtractTurnEvidence(wsDir, calls, results)
		if ev.Tests == nil {
			t.Fatal("expected Tests summary to be non-nil")
		}
		if ev.Tests.HasFailureCount {
			t.Error("HasFailureCount must be false when PASS or ok is missing, exit 0 alone must not infer 0 failures")
		}
	})

	t.Run("exit code 0 with truncated output preserves unknown failure count", func(t *testing.T) {
		calls := []providers.ToolCall{
			{ID: "c1", Name: "shell", Arguments: map[string]any{"command": "go test ./..."}},
		}
		results := []runtime.ToolResult{
			{
				Name:        "shell",
				Success:     true,
				HasExitCode: true,
				ExitCode:    0,
				Stdout:      "PASS\nok\tfoo\n[output truncated: 50 lines omitted]",
			},
		}

		ev := runtime.ExtractTurnEvidence(wsDir, calls, results)
		if ev.Tests == nil {
			t.Fatal("expected Tests summary to be non-nil")
		}
		if ev.Tests.HasFailureCount {
			t.Error("HasFailureCount must be false when output was truncated")
		}
	})
}

func TestEvidence_Pytest_StructuredEvidence(t *testing.T) {
	wsDir := t.TempDir()

	t.Run("explicit passed output populates zero failures", func(t *testing.T) {
		calls := []providers.ToolCall{
			{ID: "c1", Name: "shell", Arguments: map[string]any{"command": "pytest"}},
		}
		results := []runtime.ToolResult{
			{
				Name:        "shell",
				Success:     true,
				HasExitCode: true,
				ExitCode:    0,
				Stdout:      "====== 5 passed in 0.12s ======\n",
			},
		}

		ev := runtime.ExtractTurnEvidence(wsDir, calls, results)
		if ev.Tests == nil {
			t.Fatal("expected Tests summary to be non-nil")
		}
		if !ev.Tests.HasFailureCount || ev.Tests.FailingCount != 0 {
			t.Errorf("expected HasFailureCount=true, FailingCount=0; got HasFailureCount=%v, FailingCount=%d",
				ev.Tests.HasFailureCount, ev.Tests.FailingCount)
		}
	})

	t.Run("explicit failed output populates failure count", func(t *testing.T) {
		calls := []providers.ToolCall{
			{ID: "c1", Name: "shell", Arguments: map[string]any{"command": "pytest"}},
		}
		results := []runtime.ToolResult{
			{
				Name:           "shell",
				IsError:        true,
				CommandFailure: true,
				HasExitCode:    true,
				ExitCode:       1,
				Stdout:         "====== 3 failed, 2 passed in 0.45s ======\n",
			},
		}

		ev := runtime.ExtractTurnEvidence(wsDir, calls, results)
		if ev.Tests == nil {
			t.Fatal("expected Tests summary to be non-nil")
		}
		if !ev.Tests.HasFailureCount || ev.Tests.FailingCount != 3 {
			t.Errorf("expected HasFailureCount=true, FailingCount=3; got HasFailureCount=%v, FailingCount=%d",
				ev.Tests.HasFailureCount, ev.Tests.FailingCount)
		}
	})

	t.Run("exit code 0 without passed pattern preserves unknown failure count", func(t *testing.T) {
		calls := []providers.ToolCall{
			{ID: "c1", Name: "shell", Arguments: map[string]any{"command": "pytest"}},
		}
		results := []runtime.ToolResult{
			{
				Name:        "shell",
				Success:     true,
				HasExitCode: true,
				ExitCode:    0,
				Stdout:      "collected 0 items\nno tests ran\n",
			},
		}

		ev := runtime.ExtractTurnEvidence(wsDir, calls, results)
		if ev.Tests == nil {
			t.Fatal("expected Tests summary to be non-nil")
		}
		if ev.Tests.HasFailureCount {
			t.Error("HasFailureCount must be false when pytestPassedRegex did not match")
		}
	})

	t.Run("exit code 0 with truncated output preserves unknown failure count", func(t *testing.T) {
		calls := []providers.ToolCall{
			{ID: "c1", Name: "shell", Arguments: map[string]any{"command": "pytest"}},
		}
		results := []runtime.ToolResult{
			{
				Name:        "shell",
				Success:     true,
				HasExitCode: true,
				ExitCode:    0,
				Stdout:      "====== 5 passed in 0.12s ======\n[output truncated: 100 lines omitted]",
			},
		}

		ev := runtime.ExtractTurnEvidence(wsDir, calls, results)
		if ev.Tests == nil {
			t.Fatal("expected Tests summary to be non-nil")
		}
		if ev.Tests.HasFailureCount {
			t.Error("HasFailureCount must be false when output is truncated")
		}
	})
}

func TestEvidence_ArbitraryCommands_NeverProduceVerificationOrTests(t *testing.T) {
	wsDir := t.TempDir()

	arbitraryCommands := []string{
		"echo hello",
		"pwd",
		"git status",
		"ls -la",
		"cat README.md",
	}

	for _, cmd := range arbitraryCommands {
		t.Run(cmd, func(t *testing.T) {
			calls := []providers.ToolCall{
				{ID: "c1", Name: "shell", Arguments: map[string]any{"command": cmd}},
			}
			results := []runtime.ToolResult{
				{
					Name:        "shell",
					Success:     true,
					HasExitCode: true,
					ExitCode:    0,
					Stdout:      "arbitrary output\n",
				},
			}

			ev := runtime.ExtractTurnEvidence(wsDir, calls, results)
			if ev.Verification.Executed {
				t.Errorf("command %q must not populate Verification.Executed", cmd)
			}
			if ev.Tests != nil {
				t.Errorf("command %q must not populate Tests summary", cmd)
			}
		})
	}
}

func TestEvidence_GenericTestRunner_ExitZero_PreservesUnknownCount(t *testing.T) {
	wsDir := t.TempDir()

	// bun test is in testRunnerPatterns, but its output format is not go or pytest
	calls := []providers.ToolCall{
		{ID: "c1", Name: "shell", Arguments: map[string]any{"command": "bun test"}},
	}
	results := []runtime.ToolResult{
		{
			Name:        "shell",
			Success:     true,
			HasExitCode: true,
			ExitCode:    0,
			Stdout:      "bun tests finished successfully\n",
		},
	}

	ev := runtime.ExtractTurnEvidence(wsDir, calls, results)
	if !ev.Verification.Executed {
		t.Fatal("expected Verification.Executed = true for recognized test runner")
	}
	if ev.Tests == nil {
		t.Fatal("expected Tests summary to be non-nil")
	}
	if !ev.Tests.RanTests {
		t.Error("expected RanTests = true")
	}
	if ev.Tests.HasFailureCount {
		t.Error("HasFailureCount must be false for generic runner: never infer zero failures from exit code alone")
	}
}
