package task

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	// DefaultMaxConsecutiveRepairs bounds repeated attempts with identical fingerprints.
	DefaultMaxConsecutiveRepairs = 3

	// DefaultMaxPlanRepairs bounds total plan repairs across the lifetime of a task.
	DefaultMaxPlanRepairs = 10

	// DefaultRepairRecurrenceWindow defines the sliding window size of recent repair decisions
	// inspected for recurring identical fingerprints (such as alternating A-B-A-B cycles).
	DefaultRepairRecurrenceWindow = 6

	// DefaultMaxRecurrentRepairs defines the maximum allowed occurrences of an identical
	// fingerprint within the sliding recurrence window before anti-loop protection triggers.
	DefaultMaxRecurrentRepairs = 3
)

// ComputeRepairFingerprint generates a deterministic SHA-256 hash identifying a repair context.
// Identical (StepID + Strategy + RootCause) combinations yield identical fingerprints.
func ComputeRepairFingerprint(stepID string, strategy RepairStrategy, rootCause string) string {
	h := sha256.New()
	h.Write([]byte(fmt.Sprintf("%s:%s:%s", strings.TrimSpace(stepID), strategy, strings.TrimSpace(rootCause))))
	return hex.EncodeToString(h.Sum(nil))
}

// CheckRepairLoop inspects repair history to detect infinite repair loops or exceeded bounds.
// Returns ErrMaxRepairsExceeded if total repairs reach DefaultMaxPlanRepairs.
// Returns ErrRepairLoopDetected if:
//  1. The identical fingerprint occurs maxConsecutive times consecutively.
//  2. The identical fingerprint has already occurred DefaultMaxRecurrentRepairs times within the
//     sliding DefaultRepairRecurrenceWindow (catching alternating A-B-A-B recurrence early).
func CheckRepairLoop(history []RepairDecision, currentFingerprint string, maxConsecutive int) error {
	if len(history) >= DefaultMaxPlanRepairs {
		return fmt.Errorf("%w: total repairs reached ceiling of %d", ErrMaxRepairsExceeded, DefaultMaxPlanRepairs)
	}

	if maxConsecutive <= 0 {
		maxConsecutive = DefaultMaxConsecutiveRepairs
	}

	consecutive := 0
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].Fingerprint == currentFingerprint {
			consecutive++
		} else {
			break
		}
	}

	if consecutive >= maxConsecutive {
		return fmt.Errorf("%w: fingerprint %s attempted %d consecutive times", ErrRepairLoopDetected, currentFingerprint, consecutive)
	}

	// Bounded recent-history recurrence detection:
	// Inspect the last DefaultRepairRecurrenceWindow decisions in history.
	// If currentFingerprint has already appeared DefaultMaxRecurrentRepairs times
	// within this window, trigger loop detection to catch alternating cycles (e.g. A-B-A-B-A)
	// without waiting for the lifetime ceiling.
	windowStart := len(history) - DefaultRepairRecurrenceWindow
	if windowStart < 0 {
		windowStart = 0
	}

	recurrentCount := 0
	for i := windowStart; i < len(history); i++ {
		if history[i].Fingerprint == currentFingerprint {
			recurrentCount++
		}
	}

	if recurrentCount >= DefaultMaxRecurrentRepairs {
		return fmt.Errorf("%w: fingerprint %s recurred %d times within recent %d repairs",
			ErrRepairLoopDetected, currentFingerprint, recurrentCount, len(history)-windowStart)
	}

	return nil
}

// EvaluateRepairStrategy determines the appropriate adaptive repair strategy based on failure diagnosis and task history.
func EvaluateRepairStrategy(diagnosis StepFailureDiagnosis, t *PersistentTask) RepairDecision {
	now := time.Now()
	taskID := ""
	var history []RepairDecision
	var steps []PlanStep
	if t != nil {
		taskID = t.ID
		history = t.RepairHistory
		steps = t.Steps
	}

	var strategy RepairStrategy
	var reason string

	var currentStep *PlanStep
	if diagnosis.StepID != "" {
		currentStep, _ = FindStepByID(steps, diagnosis.StepID)
	}

	switch {
	case diagnosis.RequiresHuman:
		strategy = StrategyEscalateHuman
		reason = diagnosis.RootCause

	case diagnosis.IsTransient:
		strategy = StrategyRetryStep
		reason = fmt.Sprintf("retry transient failure: %s", diagnosis.RootCause)

	case diagnosis.Category == FailureVerification:
		if currentStep != nil && currentStep.Intent == IntentImplementation {
			strategy = StrategySwitchToDebug
			reason = "verification failed during implementation; switching step intent to debugging"
		} else if currentStep != nil && currentStep.Intent == IntentDebugging {
			strategy = StrategyInsertStep
			reason = "verification failed repeatedly in debugging; inserting prerequisite investigation step"
		} else {
			strategy = StrategyRetryStep
			reason = "verification failed; retrying step"
		}

	case diagnosis.Category == FailureCompilation:
		if currentStep != nil && currentStep.Intent == IntentImplementation {
			strategy = StrategySwitchToDebug
			reason = "compilation failed during implementation; switching step intent to debugging"
		} else {
			strategy = StrategyInsertStep
			reason = "compilation failed in debugging; inserting fix step"
		}

	case diagnosis.Category == FailureTainted:
		strategy = StrategyTaintCascade
		reason = fmt.Sprintf("re-running step invalidated by taint: %s", diagnosis.RootCause)

	case diagnosis.Category == FailureStallStreak:
		if currentStep != nil && currentStep.Intent == IntentImplementation {
			strategy = StrategySwitchToDebug
			reason = "stall streak reached during implementation; switching step intent to debugging"
		} else {
			strategy = StrategySplitStep
			reason = "stall streak reached in debugging; splitting step into smaller focused sub-steps"
		}

	case diagnosis.Category == FailureMacroStall:
		strategy = StrategyEscalateHuman
		reason = fmt.Sprintf("macro stall ceiling reached: %s", diagnosis.RootCause)

	default:
		strategy = StrategyEscalateHuman
		reason = fmt.Sprintf("unhandled failure category: %s (%s)", diagnosis.Category, diagnosis.RootCause)
	}

	fingerprint := ComputeRepairFingerprint(diagnosis.StepID, strategy, diagnosis.RootCause)

	// Check if this decision would trigger a repair loop or exceeds total repair bounds
	if err := CheckRepairLoop(history, fingerprint, DefaultMaxConsecutiveRepairs); err != nil {
		// Adaptively escalate to human instead of getting stuck in a loop
		strategy = StrategyEscalateHuman
		reason = fmt.Sprintf("anti-loop protection triggered: %v", err)
		fingerprint = ComputeRepairFingerprint(diagnosis.StepID, strategy, reason)
	}

	return RepairDecision{
		ID:           uuid.NewString(),
		TaskID:       taskID,
		FailedStepID: diagnosis.StepID,
		Strategy:     strategy,
		Diagnosis:    diagnosis,
		Reason:       reason,
		DecidedAt:    now,
		Fingerprint:  fingerprint,
	}
}

// ApplyPlanRepair applies an evaluated RepairDecision to a task, taking a versioned snapshot of the
// previous plan, mutating steps according to the strategy, validating the repaired DAG, recalculating
// readiness, and preserving valid work. If the repair produces an invalid DAG (e.g. cycle), the task
// is left completely unmodified and an error is returned.
func ApplyPlanRepair(t *PersistentTask, decision RepairDecision, newSteps []PlanStep) (*PersistentTask, error) {
	if t == nil {
		return nil, fmt.Errorf("task cannot be nil")
	}
	if t.Status == TaskComplete || t.Status == TaskCancelled {
		return nil, ErrTerminalTask
	}

	// Deep clone to ensure atomic rollback on validation failure
	taskCopy := t.Clone()

	// Capture versioned plan revision before modifying steps
	prevHash := ComputePlanHash(taskCopy.Steps)
	decision.PreviousPlanHash = prevHash

	revision := PlanRevision{
		RevisionNumber: len(taskCopy.PlanHistory) + 1,
		CreatedAt:      time.Now(),
		Trigger:        fmt.Sprintf("%s: %s", decision.Strategy, decision.Reason),
		RepairID:       decision.ID,
		Steps:          taskCopy.Clone().Steps,
		PlanHash:       prevHash,
	}
	taskCopy.PlanHistory = append(taskCopy.PlanHistory, revision)

	failedStep, failedIdx := FindStepByID(taskCopy.Steps, decision.FailedStepID)

	switch decision.Strategy {
	case StrategySwitchToDebug:
		if failedStep == nil {
			return nil, fmt.Errorf("%w: %s", ErrStepNotFound, decision.FailedStepID)
		}
		failedStep.Intent = IntentDebugging
		failedStep.Status = StepReady
		failedStep.Error = ""
		if failedStep.Progress != nil {
			failedStep.Progress.StallStreak = 0
		}

	case StrategyRetryStep:
		if failedStep == nil {
			return nil, fmt.Errorf("%w: %s", ErrStepNotFound, decision.FailedStepID)
		}
		failedStep.Status = StepReady
		failedStep.Error = ""
		if failedStep.Progress != nil {
			failedStep.Progress.StallStreak = 0
		}

	case StrategyInsertStep:
		if failedStep == nil {
			return nil, fmt.Errorf("%w: %s", ErrStepNotFound, decision.FailedStepID)
		}
		if len(newSteps) == 0 {
			return nil, fmt.Errorf("insert_step strategy requires at least one new step")
		}

		insertedIDs := make([]string, 0, len(newSteps))
		stepsToInsert := make([]PlanStep, len(newSteps))
		for i, ns := range newSteps {
			cloned := ns
			if len(cloned.Dependencies) == 0 {
				cloned.Dependencies = append([]string(nil), failedStep.Dependencies...)
			}
			cloned.Status = StepPending
			stepsToInsert[i] = cloned
			insertedIDs = append(insertedIDs, cloned.ID)
		}
		decision.InsertedStepIDs = insertedIDs

		// Failed step now depends on the inserted steps
		failedStep.Dependencies = append(failedStep.Dependencies, insertedIDs...)
		failedStep.Dependencies = dedupeStrings(failedStep.Dependencies)
		failedStep.Status = StepPending

		// Splice steps: before failedIdx, inserted steps, failedStep, after failedIdx
		newStepList := make([]PlanStep, 0, len(taskCopy.Steps)+len(stepsToInsert))
		newStepList = append(newStepList, taskCopy.Steps[:failedIdx]...)
		newStepList = append(newStepList, stepsToInsert...)
		newStepList = append(newStepList, taskCopy.Steps[failedIdx:]...)
		taskCopy.Steps = newStepList

	case StrategyReplaceStep:
		if failedStep == nil {
			return nil, fmt.Errorf("%w: %s", ErrStepNotFound, decision.FailedStepID)
		}
		if len(newSteps) == 0 {
			return nil, fmt.Errorf("replace_step strategy requires at least one replacement step")
		}

		replacedID := failedStep.ID
		decision.ReplacedStepIDs = []string{replacedID}

		stepsToInsert := make([]PlanStep, len(newSteps))
		insertedIDs := make(map[string]struct{}, len(newSteps))
		for i, ns := range newSteps {
			cloned := ns
			if len(cloned.Dependencies) == 0 {
				cloned.Dependencies = append([]string(nil), failedStep.Dependencies...)
			}
			cloned.Status = StepPending
			stepsToInsert[i] = cloned
			insertedIDs[cloned.ID] = struct{}{}
		}

		// Identify terminal leaves of the replacement subgraph:
		// replacement steps that are NOT dependencies of another replacement step.
		internalDeps := make(map[string]struct{}, len(stepsToInsert))
		for _, s := range stepsToInsert {
			for _, dep := range s.Dependencies {
				if _, exists := insertedIDs[dep]; exists {
					internalDeps[dep] = struct{}{}
				}
			}
		}

		terminalLeaves := make([]string, 0, len(stepsToInsert))
		for _, s := range stepsToInsert {
			if _, isDep := internalDeps[s.ID]; !isDep {
				terminalLeaves = append(terminalLeaves, s.ID)
			}
		}

		if len(terminalLeaves) == 0 {
			// Fallback to the last replacement step if all steps appear mutually dependent
			terminalLeaves = []string{stepsToInsert[len(stepsToInsert)-1].ID}
		}

		// Update downstream steps that depended on the failed step to depend on ALL terminal leaves.
		for i := range taskCopy.Steps {
			if taskCopy.Steps[i].ID == replacedID {
				continue
			}
			hasReplaced := false
			for _, dep := range taskCopy.Steps[i].Dependencies {
				if dep == replacedID {
					hasReplaced = true
					break
				}
			}
			if !hasReplaced {
				continue
			}

			newDeps := make([]string, 0, len(taskCopy.Steps[i].Dependencies)+len(terminalLeaves)-1)
			for _, dep := range taskCopy.Steps[i].Dependencies {
				if dep == replacedID {
					newDeps = append(newDeps, terminalLeaves...)
				} else {
					newDeps = append(newDeps, dep)
				}
			}
			taskCopy.Steps[i].Dependencies = dedupeStrings(newDeps)
		}

		// Replace failed step with replacement steps
		newStepList := make([]PlanStep, 0, len(taskCopy.Steps)-1+len(stepsToInsert))
		newStepList = append(newStepList, taskCopy.Steps[:failedIdx]...)
		newStepList = append(newStepList, stepsToInsert...)
		if failedIdx+1 < len(taskCopy.Steps) {
			newStepList = append(newStepList, taskCopy.Steps[failedIdx+1:]...)
		}
		taskCopy.Steps = newStepList

	case StrategySplitStep:
		if failedStep == nil {
			return nil, fmt.Errorf("%w: %s", ErrStepNotFound, decision.FailedStepID)
		}
		if len(newSteps) < 2 {
			return nil, fmt.Errorf("split_step strategy requires at least 2 sub-steps")
		}

		splitID := failedStep.ID
		decision.ReplacedStepIDs = []string{splitID}

		stepsToInsert := make([]PlanStep, len(newSteps))
		for i, ns := range newSteps {
			cloned := ns
			if i == 0 {
				if len(cloned.Dependencies) == 0 {
					cloned.Dependencies = append([]string(nil), failedStep.Dependencies...)
				}
			} else {
				cloned.Dependencies = []string{stepsToInsert[i-1].ID}
			}
			cloned.Status = StepPending
			stepsToInsert[i] = cloned
		}

		lastSubStepID := stepsToInsert[len(stepsToInsert)-1].ID

		// Update downstream steps that depended on failed step to depend on last sub-step
		for i := range taskCopy.Steps {
			if taskCopy.Steps[i].ID == splitID {
				continue
			}
			for dIdx, dep := range taskCopy.Steps[i].Dependencies {
				if dep == splitID {
					taskCopy.Steps[i].Dependencies[dIdx] = lastSubStepID
				}
			}
			taskCopy.Steps[i].Dependencies = dedupeStrings(taskCopy.Steps[i].Dependencies)
		}

		newStepList := make([]PlanStep, 0, len(taskCopy.Steps)-1+len(stepsToInsert))
		newStepList = append(newStepList, taskCopy.Steps[:failedIdx]...)
		newStepList = append(newStepList, stepsToInsert...)
		if failedIdx+1 < len(taskCopy.Steps) {
			newStepList = append(newStepList, taskCopy.Steps[failedIdx+1:]...)
		}
		taskCopy.Steps = newStepList

	case StrategyTaintCascade:
		if failedStep == nil {
			return nil, fmt.Errorf("%w: %s", ErrStepNotFound, decision.FailedStepID)
		}
		failedStep.Status = StepPending
		failedStep.TaintReason = ""
		if failedStep.Progress != nil {
			failedStep.Progress.StallStreak = 0
		}
		var taintedIDs []string
		taskCopy.Steps, taintedIDs = PropagateTaint(taskCopy.Steps, failedStep.ID, decision.Reason)
		decision.TaintedStepIDs = taintedIDs

	case StrategyEscalateHuman:
		taskCopy.Status = TaskNeedsHuman
		if failedStep != nil {
			failedStep.Status = StepBlocked
			failedStep.Error = decision.Reason
		}

	default:
		return nil, fmt.Errorf("unknown repair strategy: %q", decision.Strategy)
	}

	// Recalculate DAG readiness. This validates DAG acyclicity and updates pending -> ready.
	// If the repaired graph contains a cycle or missing dependency, ValidateDAG fails and returns error.
	updatedSteps, err := RecalculateStepReadiness(taskCopy.Steps)
	if err != nil {
		return nil, fmt.Errorf("validating repaired DAG: %w", err)
	}
	taskCopy.Steps = updatedSteps

	decision.RepairedPlanHash = ComputePlanHash(taskCopy.Steps)
	taskCopy.RepairHistory = append(taskCopy.RepairHistory, decision)

	// Update active step ID
	if taskCopy.Status != TaskNeedsHuman {
		nextReady := FindNextReadyStep(taskCopy.Steps)
		if nextReady != nil {
			taskCopy.ActiveStepID = nextReady.ID
			if taskCopy.Status == TaskPending {
				taskCopy.Status = TaskRunning
			}
		}
	}

	taskCopy.UpdatedAt = time.Now()
	return taskCopy, nil
}

func dedupeStrings(slice []string) []string {
	if len(slice) == 0 {
		return slice
	}
	seen := make(map[string]struct{}, len(slice))
	out := make([]string, 0, len(slice))
	for _, s := range slice {
		clean := strings.TrimSpace(s)
		if clean == "" {
			continue
		}
		if _, exists := seen[clean]; !exists {
			seen[clean] = struct{}{}
			out = append(out, clean)
		}
	}
	return out
}
