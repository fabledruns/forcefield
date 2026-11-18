package task

import (
	"fmt"
	"strings"
	"time"
)

// DiagnoseStepFailure analyzes evidence from the active step execution, evaluation history,
// and progress assessments to determine the root cause and classification of failure.
func DiagnoseStepFailure(
	step *PlanStep,
	ev TurnEvidence,
	history *StepEvaluationHistory,
	assessment *ProgressAssessment,
	allSteps []PlanStep,
	budget *TaskBudget,
) StepFailureDiagnosis {
	if step == nil {
		return StepFailureDiagnosis{
			Category:    FailureNone,
			DiagnosedAt: time.Now(),
		}
	}

	diag := StepFailureDiagnosis{
		StepID:          step.ID,
		Category:        FailureNone,
		AffectedTargets: append([]string(nil), step.TargetFiles...),
		DownstreamSteps: GetDownstreamStepIDs(allSteps, step.ID),
		DiagnosedAt:     time.Now(),
	}

	outLower := ""
	if ev.Verification.Executed {
		diag.FailedCommand = ev.Verification.Command
		if len(ev.Verification.Args) > 0 {
			diag.FailedCommand = fmt.Sprintf("%s %s", ev.Verification.Command, strings.Join(ev.Verification.Args, " "))
		}
		if ev.Verification.HasExitCode {
			diag.CommandExitCode = ev.Verification.ExitCode
		}
		diag.CommandOutput = ev.Verification.Output
		outLower = strings.ToLower(ev.Verification.Output)
	}

	if step.Error != "" {
		outLower = outLower + " " + strings.ToLower(step.Error)
	}

	// 1. Permission / Access Denied
	if strings.Contains(outLower, "permission denied") ||
		strings.Contains(outLower, "access denied") ||
		strings.Contains(outLower, "eacces") ||
		strings.Contains(outLower, "operation not permitted") {
		diag.Category = FailurePermission
		diag.RootCause = "permission denied during execution"
		diag.RequiresHuman = true
		diag.IsTransient = false
		return diag
	}

	// 2. Timeout
	if strings.Contains(outLower, "timed out") ||
		strings.Contains(outLower, "context deadline exceeded") ||
		strings.Contains(outLower, "i/o timeout") {
		diag.Category = FailureTimeout
		diag.RootCause = "execution timed out"
		diag.IsTransient = true
		diag.RequiresHuman = false
		return diag
	}

	// 3. Compilation / Build / Syntax Failure
	if ev.Syntax.Checked && !ev.Syntax.Valid {
		diag.Category = FailureCompilation
		if ev.Syntax.Details != "" {
			diag.RootCause = fmt.Sprintf("syntax error: %s", ev.Syntax.Details)
		} else {
			diag.RootCause = "syntax validation failed"
		}
		diag.IsTransient = false
		diag.RequiresHuman = false
		return diag
	}

	if ev.Verification.Executed && ev.Verification.HasExitCode && ev.Verification.ExitCode != 0 {
		if strings.Contains(outLower, "build failed") ||
			strings.Contains(outLower, "compile error") ||
			strings.Contains(outLower, "compilation error") ||
			strings.Contains(outLower, "syntax error") ||
			strings.Contains(outLower, "undefined:") ||
			strings.Contains(outLower, "cannot find package") ||
			strings.Contains(outLower, "cannot use") ||
			strings.Contains(outLower, "type error") {
			diag.Category = FailureCompilation
			diag.RootCause = fmt.Sprintf("compilation failed with exit code %d", ev.Verification.ExitCode)
			diag.IsTransient = false
			diag.RequiresHuman = false
			return diag
		}
	}

	// 4. Verification / Test Suite Failure
	if ev.Tests != nil && ev.Tests.RanTests && ev.Tests.HasFailureCount && ev.Tests.FailingCount > 0 {
		diag.Category = FailureVerification
		diag.FailingTests = ev.Tests.FailingCount
		diag.FailedAssertion = ev.Tests.FailedAssertion
		if diag.FailedAssertion != "" {
			diag.RootCause = fmt.Sprintf("%d test(s) failed: assertion: %s", ev.Tests.FailingCount, ev.Tests.FailedAssertion)
		} else {
			diag.RootCause = fmt.Sprintf("%d test(s) failed", ev.Tests.FailingCount)
		}
		diag.IsTransient = false
		diag.RequiresHuman = false
		return diag
	}

	if ev.Verification.Executed && ev.Verification.HasExitCode && ev.Verification.ExitCode != 0 {
		diag.Category = FailureVerification
		diag.RootCause = fmt.Sprintf("verification command failed with exit code %d", ev.Verification.ExitCode)
		diag.IsTransient = false
		diag.RequiresHuman = false
		return diag
	}

	// 5. Tainted Step
	if step.Status == StepTainted {
		diag.Category = FailureTainted
		if step.TaintReason != "" {
			diag.RootCause = step.TaintReason
		} else {
			diag.RootCause = "step invalidated by upstream or file modifications"
		}
		diag.IsTransient = false
		diag.RequiresHuman = false
		return diag
	}

	// 6. Macro Stall
	macroCeiling := DefaultMaxMacroStalls
	if budget != nil {
		macroCeiling = budget.EffectiveMaxMacroStalls()
	}
	if step.Progress != nil && step.Progress.CumulativeStalls >= macroCeiling {
		diag.Category = FailureMacroStall
		diag.RootCause = fmt.Sprintf("cumulative macro stall ceiling reached (%d >= %d)", step.Progress.CumulativeStalls, macroCeiling)
		diag.RequiresHuman = true
		diag.IsTransient = false
		return diag
	}

	// 7. Stall Streak
	streakCeiling := 5
	if budget != nil && budget.MaxStallStreak > 0 {
		streakCeiling = budget.MaxStallStreak
	}
	if step.Progress != nil && step.Progress.StallStreak >= streakCeiling {
		diag.Category = FailureStallStreak
		diag.RootCause = fmt.Sprintf("stall streak limit reached (%d consecutive turns without progress)", step.Progress.StallStreak)
		diag.IsTransient = false
		diag.RequiresHuman = false
		return diag
	}

	// 8. Generic Step Error
	if step.Error != "" {
		diag.Category = FailureCommandError
		diag.RootCause = step.Error
		diag.IsTransient = false
		diag.RequiresHuman = false
		return diag
	}

	return diag
}
