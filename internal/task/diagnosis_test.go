package task_test

import (
	"testing"

	"forcefield/internal/task"
)

func TestDiagnoseStepFailure_PermissionDenied(t *testing.T) {
	step := &task.PlanStep{
		ID:          "step-write",
		Title:       "Write Config",
		TargetFiles: []string{"/etc/hosts"},
	}
	ev := task.TurnEvidence{
		Verification: task.VerificationExecution{
			Executed:    true,
			Command:     "tee /etc/hosts",
			HasExitCode: true,
			ExitCode:    1,
			Output:      "tee: /etc/hosts: Permission denied",
		},
	}

	diag := task.DiagnoseStepFailure(step, ev, nil, nil, nil, nil)
	if diag.Category != task.FailurePermission {
		t.Fatalf("expected FailurePermission, got: %s", diag.Category)
	}
	if !diag.RequiresHuman {
		t.Fatalf("expected RequiresHuman = true for permission error")
	}
	if diag.IsTransient {
		t.Fatalf("expected IsTransient = false for permission error")
	}
}

func TestDiagnoseStepFailure_Timeout(t *testing.T) {
	step := &task.PlanStep{
		ID:    "step-run",
		Title: "Run Long Process",
	}
	ev := task.TurnEvidence{
		Verification: task.VerificationExecution{
			Executed:    true,
			Command:     "go test ./...",
			HasExitCode: true,
			ExitCode:    1,
			Output:      "context deadline exceeded: command timed out after 300s",
		},
	}

	diag := task.DiagnoseStepFailure(step, ev, nil, nil, nil, nil)
	if diag.Category != task.FailureTimeout {
		t.Fatalf("expected FailureTimeout, got: %s", diag.Category)
	}
	if !diag.IsTransient {
		t.Fatalf("expected IsTransient = true for timeout")
	}
	if diag.RequiresHuman {
		t.Fatalf("expected RequiresHuman = false for timeout")
	}
}

func TestDiagnoseStepFailure_SyntaxFailure(t *testing.T) {
	step := &task.PlanStep{
		ID:    "step-edit",
		Title: "Edit Code",
	}
	ev := task.TurnEvidence{
		Syntax: task.SyntaxValidation{
			Checked: true,
			Valid:   false,
			Details: "unexpected semicolon on line 42",
		},
	}

	diag := task.DiagnoseStepFailure(step, ev, nil, nil, nil, nil)
	if diag.Category != task.FailureCompilation {
		t.Fatalf("expected FailureCompilation for invalid syntax, got: %s", diag.Category)
	}
	if diag.RootCause != "syntax error: unexpected semicolon on line 42" {
		t.Fatalf("unexpected root cause: %s", diag.RootCause)
	}
}

func TestDiagnoseStepFailure_CompilationError(t *testing.T) {
	step := &task.PlanStep{
		ID:    "step-build",
		Title: "Compile Service",
	}
	ev := task.TurnEvidence{
		Verification: task.VerificationExecution{
			Executed:    true,
			Command:     "go build ./...",
			HasExitCode: true,
			ExitCode:    2,
			Output:      "./main.go:12: undefined: FooBar\nbuild failed",
		},
	}

	diag := task.DiagnoseStepFailure(step, ev, nil, nil, nil, nil)
	if diag.Category != task.FailureCompilation {
		t.Fatalf("expected FailureCompilation for build failure, got: %s", diag.Category)
	}
	if diag.CommandExitCode != 2 {
		t.Fatalf("expected exit code 2, got: %d", diag.CommandExitCode)
	}
}

func TestDiagnoseStepFailure_VerificationFailure(t *testing.T) {
	step := &task.PlanStep{
		ID:          "step-test",
		Title:       "Unit Tests",
		TargetFiles: []string{"service.go"},
	}
	ev := task.TurnEvidence{
		Verification: task.VerificationExecution{
			Executed:    true,
			Command:     "go test -v ./...",
			HasExitCode: true,
			ExitCode:    1,
			Output:      "--- FAIL: TestService (0.01s)",
		},
		Tests: &task.TestExecutionSummary{
			RanTests:        true,
			HasFailureCount: true,
			FailingCount:    2,
			FailedAssertion: "expected status 200, got 500",
		},
	}

	diag := task.DiagnoseStepFailure(step, ev, nil, nil, nil, nil)
	if diag.Category != task.FailureVerification {
		t.Fatalf("expected FailureVerification, got: %s", diag.Category)
	}
	if diag.FailingTests != 2 {
		t.Fatalf("expected 2 failing tests, got: %d", diag.FailingTests)
	}
	if diag.FailedAssertion != "expected status 200, got 500" {
		t.Fatalf("unexpected assertion: %s", diag.FailedAssertion)
	}
}

func TestDiagnoseStepFailure_Tainted(t *testing.T) {
	step := &task.PlanStep{
		ID:          "step-cache",
		Title:       "Warm Cache",
		Status:      task.StepTainted,
		TaintReason: "data model changed by upstream step",
	}

	diag := task.DiagnoseStepFailure(step, task.TurnEvidence{}, nil, nil, nil, nil)
	if diag.Category != task.FailureTainted {
		t.Fatalf("expected FailureTainted, got: %s", diag.Category)
	}
	if diag.RootCause != "data model changed by upstream step" {
		t.Fatalf("unexpected root cause: %s", diag.RootCause)
	}
}

func TestDiagnoseStepFailure_MacroStall(t *testing.T) {
	budget := task.DefaultBudget()
	budget.MaxMacroStalls = 10

	step := &task.PlanStep{
		ID:    "step-work",
		Title: "Complex Refactor",
		Progress: &task.StepProgress{
			CumulativeStalls: 10,
			StallStreak:      2,
		},
	}

	diag := task.DiagnoseStepFailure(step, task.TurnEvidence{}, nil, nil, nil, &budget)
	if diag.Category != task.FailureMacroStall {
		t.Fatalf("expected FailureMacroStall, got: %s", diag.Category)
	}
	if !diag.RequiresHuman {
		t.Fatalf("expected RequiresHuman = true for macro stall")
	}
}

func TestDiagnoseStepFailure_StallStreak(t *testing.T) {
	budget := task.DefaultBudget()
	budget.MaxStallStreak = 5

	step := &task.PlanStep{
		ID:    "step-work",
		Title: "Refactor",
		Progress: &task.StepProgress{
			CumulativeStalls: 3,
			StallStreak:      5,
		},
	}

	diag := task.DiagnoseStepFailure(step, task.TurnEvidence{}, nil, nil, nil, &budget)
	if diag.Category != task.FailureStallStreak {
		t.Fatalf("expected FailureStallStreak, got: %s", diag.Category)
	}
	if diag.RequiresHuman {
		t.Fatalf("expected RequiresHuman = false for stall streak (adaptive replan can handle)")
	}
}

func TestDiagnoseStepFailure_NilStep(t *testing.T) {
	diag := task.DiagnoseStepFailure(nil, task.TurnEvidence{}, nil, nil, nil, nil)
	if diag.Category != task.FailureNone {
		t.Fatalf("expected FailureNone for nil step, got: %s", diag.Category)
	}
}
