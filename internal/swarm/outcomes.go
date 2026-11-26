package swarm

import "forcefield/internal/task"

// normalizeReleaseRequest resolves a step release request into a canonical
// StepOutcome, TerminationCause, and resulting task.StepStatus without
// inspecting error strings.
func normalizeReleaseRequest(req StepReleaseRequest, state *SwarmState, pt *task.PersistentTask) (StepOutcome, TerminationCause, task.StepStatus) {
	completed := req.StepOutcome == StepOutcomeCompleted || (req.StepOutcome == "" && req.Outcome == task.StepComplete)

	if (state != nil && state.Status == SwarmCancelled) || (pt != nil && pt.Status == task.TaskCancelled) {
		if completed {
			return StepOutcomeCompleted, CauseCompleted, task.StepComplete
		}
		return StepOutcomeCancelled, CauseOperatorCancel, task.StepCancelled
	}

	if req.StepOutcome != "" {
		return normalizeTypedOutcome(req.StepOutcome, req.Cause)
	}

	if req.Cause != CauseNone {
		return normalizeCauseOnly(req.Cause)
	}

	return normalizeLegacyOutcome(req.Outcome, state, pt)
}

func normalizeTypedOutcome(outcome StepOutcome, reqCause TerminationCause) (StepOutcome, TerminationCause, task.StepStatus) {
	var defaultCause TerminationCause
	var status task.StepStatus

	switch outcome {
	case StepOutcomeCompleted:
		defaultCause = CauseCompleted
		status = task.StepComplete
	case StepOutcomePaused:
		defaultCause = CauseOperatorPause
		status = task.StepReady
	case StepOutcomeCancelled:
		defaultCause = CauseOperatorCancel
		status = task.StepCancelled
	case StepOutcomeBlocked:
		defaultCause = CausePrerequisiteFailed
		status = task.StepBlocked
	case StepOutcomeAbandoned:
		defaultCause = CauseWorkerAbandoned
		status = task.StepFailed
	default:
		outcome = StepOutcomeFailed
		defaultCause = CauseRuntimeError
		status = task.StepFailed
	}

	cause := reqCause
	if cause == CauseNone {
		cause = defaultCause
	}
	return outcome, cause, status
}

func normalizeCauseOnly(cause TerminationCause) (StepOutcome, TerminationCause, task.StepStatus) {
	switch cause {
	case CauseCompleted:
		return StepOutcomeCompleted, CauseCompleted, task.StepComplete
	case CauseOperatorPause:
		return StepOutcomePaused, CauseOperatorPause, task.StepReady
	case CauseOperatorCancel:
		return StepOutcomeCancelled, CauseOperatorCancel, task.StepCancelled
	case CausePrerequisiteFailed:
		return StepOutcomeBlocked, CausePrerequisiteFailed, task.StepBlocked
	case CauseWorkerAbandoned:
		return StepOutcomeAbandoned, CauseWorkerAbandoned, task.StepFailed
	default:
		return StepOutcomeFailed, cause, task.StepFailed
	}
}

func normalizeLegacyOutcome(outcome task.StepStatus, state *SwarmState, pt *task.PersistentTask) (StepOutcome, TerminationCause, task.StepStatus) {
	switch outcome {
	case task.StepComplete:
		return StepOutcomeCompleted, CauseCompleted, task.StepComplete
	case task.StepCancelled:
		return StepOutcomeCancelled, CauseOperatorCancel, task.StepCancelled
	case task.StepBlocked:
		return StepOutcomeBlocked, CausePrerequisiteFailed, task.StepBlocked
	case task.StepReady:
		if (state != nil && state.Status == SwarmPaused) || (pt != nil && pt.Status == task.TaskPaused) {
			return StepOutcomePaused, CauseOperatorPause, task.StepReady
		}
		return StepOutcomeFailed, CauseRuntimeError, task.StepFailed
	default:
		return StepOutcomeFailed, CauseRuntimeError, task.StepFailed
	}
}
