package swarm

import (
	"strings"
	"time"

	"forcefield/internal/task"
)

// clearAttemptEvidence invalidates attempt-scoped verification and completion evidence on step.
func clearAttemptEvidence(step *task.PlanStep, now time.Time, reason string) {
	if step == nil {
		return
	}
	step.ClearAttemptEvidence(now, reason)
}

// hasPriorStepAttempt reports whether state already records any assignment for stepID.
func hasPriorStepAttempt(state *SwarmState, stepID string) bool {
	if state == nil {
		return false
	}
	for _, asgn := range state.Assignments {
		if asgn.StepID == stepID {
			return true
		}
	}
	return false
}

// isStepVerificationAuthorized reports whether the recorded verification execution on step
// exited cleanly and matches the step's configured verification command.
func isStepVerificationAuthorized(step *task.PlanStep) bool {
	if step == nil || len(step.Evidence.VerificationCmd) == 0 {
		return false
	}
	if step.Evidence.ExecutedCmd == "" || step.Evidence.VerificationExit != 0 {
		return false
	}

	cmdFields := strings.Fields(step.Evidence.ExecutedCmd)
	if len(cmdFields) == 0 {
		return false
	}

	var expected []string
	for _, part := range step.Evidence.VerificationCmd {
		expected = append(expected, strings.Fields(part)...)
	}
	if len(expected) == 0 {
		return false
	}

	if len(cmdFields) > 1 {
		if !step.IsVerificationAuthorized(step.Evidence.ExecutedCmd, nil) {
			return false
		}
		if len(step.Evidence.ExecutedArgs) > 0 && !step.IsVerificationAuthorized(step.Evidence.ExecutedCmd, step.Evidence.ExecutedArgs) {
			return false
		}
		return true
	}

	// Single-token ExecutedCmd (e.g. "go" with args, or single-word command).
	if cmdFields[0] != expected[0] {
		return false
	}
	if step.IsVerificationAuthorized("", step.Evidence.ExecutedArgs) {
		return true
	}
	if len(step.Evidence.ExecutedArgs) > 0 && step.Evidence.ExecutedArgs[0] != expected[0] {
		withCmd := make([]string, 0, 1+len(step.Evidence.ExecutedArgs))
		withCmd = append(withCmd, cmdFields[0])
		withCmd = append(withCmd, step.Evidence.ExecutedArgs...)
		if step.IsVerificationAuthorized("", withCmd) {
			return true
		}
	}
	if len(step.Evidence.ExecutedArgs) == 0 && step.IsVerificationAuthorized(step.Evidence.ExecutedCmd, nil) {
		return true
	}
	return false
}

// isFreshAuthorizedIntegrationCheck reports whether rec is a passing, authorized integration
// check produced during activeAsgn for step.
func isFreshAuthorizedIntegrationCheck(rec IntegrationCheckRecord, step *task.PlanStep, activeAsgn *AssignmentRecord) bool {
	if step == nil || activeAsgn == nil {
		return false
	}
	if rec.Scope == IntegrationScopeProject {
		return false
	}
	if rec.AssignmentID == "" || rec.AssignmentID != activeAsgn.AssignmentID {
		return false
	}
	if rec.WorkerEpoch <= 0 || (activeAsgn.WorkerEpoch != 0 && rec.WorkerEpoch != activeAsgn.WorkerEpoch) {
		return false
	}
	if rec.StepID != step.ID || !rec.Passed || rec.ExitCode != 0 {
		return false
	}
	if !step.IsVerificationAuthorized("", rec.Command) {
		return false
	}
	if rec.VerifiedAt.IsZero() {
		return false
	}
	return true
}
