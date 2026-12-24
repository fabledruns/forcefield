package task

import (
	"errors"
	"time"
)

// Sentinel errors for DAG validation, plan repair, and re-planning.
var (
	ErrDAGCycle                 = errors.New("cycle detected in plan step dependencies")
	ErrDAGMissingDependency     = errors.New("dependency step not found in plan")
	ErrDAGSelfDependency        = errors.New("step cannot depend on itself")
	ErrDAGInvalidStep           = errors.New("step validation failed in DAG")
	ErrRepairLoopDetected       = errors.New("repeated equivalent repair decisions detected (anti-loop protection)")
	ErrIncompletePlanCompletion = errors.New("cannot complete task: required plan steps are incomplete or tainted")
	ErrMaxRepairsExceeded       = errors.New("maximum plan repair attempts exceeded for task")
)

// FailureCategory classifies the root cause of a plan step failure.
type FailureCategory string

const (
	FailureNone         FailureCategory = "none"
	FailureVerification FailureCategory = "verification"  // Test or check command failed (exit code != 0, assertions failed)
	FailureCompilation  FailureCategory = "compilation"   // Build, syntax, or type check error
	FailureDependency   FailureCategory = "dependency"    // Upstream dependency step failed or was tainted
	FailureStallStreak  FailureCategory = "stall_streak"  // Repeated turns without progress
	FailureMacroStall   FailureCategory = "macro_stall"   // Reached cumulative macro stall ceiling
	FailureTainted      FailureCategory = "tainted"       // Target files modified out of order by another step
	FailureCommandError FailureCategory = "command_error" // Tool execution error (missing file, OS error)
	FailurePermission   FailureCategory = "permission"    // Permission denied by security or operator
	FailureTimeout      FailureCategory = "timeout"       // Execution timed out
)

// StepFailureDiagnosis contains evidence-based root-cause analysis for a step failure.
type StepFailureDiagnosis struct {
	StepID          string          `json:"step_id"`
	Category        FailureCategory `json:"category"`
	RootCause       string          `json:"root_cause"`
	FailedCommand   string          `json:"failed_command,omitempty"`
	CommandExitCode int             `json:"command_exit_code,omitempty"`
	CommandOutput   string          `json:"command_output,omitempty"`
	FailingTests    int             `json:"failing_tests,omitempty"`
	FailedAssertion string          `json:"failed_assertion,omitempty"`
	AffectedTargets []string        `json:"affected_targets,omitempty"`
	DownstreamSteps []string        `json:"downstream_steps,omitempty"`
	IsTransient     bool            `json:"is_transient"`
	RequiresHuman   bool            `json:"requires_human"`
	DiagnosedAt     time.Time       `json:"diagnosed_at"`
}

// RepairStrategy specifies the adaptive action taken to resolve a failure.
type RepairStrategy string

const (
	StrategyRetryStep     RepairStrategy = "retry_step"      // Transient failure: reset step to ready for retry
	StrategySwitchToDebug RepairStrategy = "switch_to_debug" // Verification failure: switch intent from implementation to debugging
	StrategyInsertStep    RepairStrategy = "insert_step"     // Insert a prerequisite or fix step before the current step
	StrategyReplaceStep   RepairStrategy = "replace_step"    // Replace failed step with alternative plan steps
	StrategySplitStep     RepairStrategy = "split_step"      // Split an overly complex step into smaller steps
	StrategyTaintCascade  RepairStrategy = "taint_cascade"   // Propagate taint to downstream steps requiring re-run
	StrategyEscalateHuman RepairStrategy = "escalate_human"  // Unresolvable automatically: escalate to operator
)

// RepairDecision captures a single adaptive repair choice made by the plan repair engine.
type RepairDecision struct {
	ID               string               `json:"id"`
	TaskID           string               `json:"task_id"`
	FailedStepID     string               `json:"failed_step_id"`
	Strategy         RepairStrategy       `json:"strategy"`
	Diagnosis        StepFailureDiagnosis `json:"diagnosis"`
	Reason           string               `json:"reason"`
	DecidedAt        time.Time            `json:"decided_at"`
	Fingerprint      string               `json:"fingerprint"` // Hash of (FailedStepID + Strategy + Diagnosis.RootCause) to detect repair loops
	PreviousPlanHash string               `json:"previous_plan_hash,omitempty"`
	RepairedPlanHash string               `json:"repaired_plan_hash,omitempty"`
	InsertedStepIDs  []string             `json:"inserted_step_ids,omitempty"`
	ReplacedStepIDs  []string             `json:"replaced_step_ids,omitempty"`
	TaintedStepIDs   []string             `json:"tainted_step_ids,omitempty"`
}

// PlanRevision captures a historical snapshot of the task plan before a repair was applied.
type PlanRevision struct {
	RevisionNumber int        `json:"revision_number"`
	CreatedAt      time.Time  `json:"created_at"`
	Trigger        string     `json:"trigger"`
	RepairID       string     `json:"repair_id,omitempty"`
	Steps          []PlanStep `json:"steps"`
	PlanHash       string     `json:"plan_hash"`
}
