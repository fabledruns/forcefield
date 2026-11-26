package swarm

import (
	"errors"
	"fmt"
	"time"

	"forcefield/internal/task"
)

// SwarmStatus represents the macro lifecycle state of a swarm project.
type SwarmStatus string

const (
	SwarmPending   SwarmStatus = "pending"
	SwarmRunning   SwarmStatus = "running"
	SwarmPaused    SwarmStatus = "paused"
	SwarmBlocked   SwarmStatus = "blocked"
	SwarmComplete  SwarmStatus = "complete"
	SwarmFailed    SwarmStatus = "failed"
	SwarmCancelled SwarmStatus = "cancelled"
)

// WorkerStatus represents the operational state of an individual agent worker.
type WorkerStatus string

const (
	WorkerIdle      WorkerStatus = "idle"
	WorkerBusy      WorkerStatus = "busy"
	WorkerFailed    WorkerStatus = "failed"
	WorkerCompleted WorkerStatus = "completed"
	WorkerStopped   WorkerStatus = "stopped"
)

// AssignmentStatus represents the lifecycle of a single step execution assignment.
type AssignmentStatus string

const (
	AssignmentActive     AssignmentStatus = "active"
	AssignmentCompleted  AssignmentStatus = "completed"
	AssignmentFailed     AssignmentStatus = "failed"
	AssignmentAbandoned  AssignmentStatus = "abandoned"
	AssignmentReassigned AssignmentStatus = "reassigned"
	AssignmentPaused     AssignmentStatus = "paused"
	AssignmentCancelled  AssignmentStatus = "cancelled"
)

// StepOutcome represents the typed outcome of a step execution attempt.
type StepOutcome string

const (
	StepOutcomeCompleted StepOutcome = "completed"
	StepOutcomeFailed    StepOutcome = "failed"
	StepOutcomePaused    StepOutcome = "paused"
	StepOutcomeCancelled StepOutcome = "cancelled"
	StepOutcomeBlocked   StepOutcome = "blocked"
	StepOutcomeAbandoned StepOutcome = "abandoned"
)

// TerminationCause represents the structured reason a step execution ended.
type TerminationCause string

const (
	CauseNone               TerminationCause = ""
	CauseCompleted          TerminationCause = "completed"
	CauseRuntimeError       TerminationCause = "runtime_error"
	CauseVerificationFailed TerminationCause = "verification_failed"
	CauseOperatorPause      TerminationCause = "operator_pause"
	CauseOperatorCancel     TerminationCause = "operator_cancel"
	CauseContextCancelled   TerminationCause = "context_cancelled"
	CauseTimeout            TerminationCause = "timeout"
	CausePrerequisiteFailed TerminationCause = "prerequisite_failed"
	CauseWorkerAbandoned    TerminationCause = "worker_abandoned"
	CauseMaxRetriesExceeded TerminationCause = "max_retries_exceeded"
	CauseInvalidLease       TerminationCause = "invalid_lease"
)

// ExecutionResult captures the normalized typed outcome, cause, and resulting step status.
type ExecutionResult struct {
	StepOutcome StepOutcome
	Cause       TerminationCause
	StepStatus  task.StepStatus
	ErrReason   string
}

var (
	// ErrSwarmCancelled indicates the swarm project has been cancelled.
	ErrSwarmCancelled = errors.New("swarm project cancelled")
	// ErrProjectPaused indicates the swarm project is currently paused.
	ErrProjectPaused = errors.New("swarm project is paused")
	// ErrProjectCancelled indicates the swarm project is cancelled.
	ErrProjectCancelled = errors.New("swarm project is cancelled")
)

// WorkerRecord tracks identity, capability, and activity of a worker instance.
type WorkerRecord struct {
	WorkerID            string       `json:"worker_id"`
	AgentType           string       `json:"agent_type"`
	Status              WorkerStatus `json:"status"`
	CurrentStepID       string       `json:"current_step_id,omitempty"`
	AssignedAt          time.Time    `json:"assigned_at,omitempty"`
	LastHeartbeat       time.Time    `json:"last_heartbeat"`
	HeartbeatSeq        int64        `json:"heartbeat_seq,omitempty"`
	WorkerInstanceID    string       `json:"worker_instance_id,omitempty"`
	WorkerEpoch         int64        `json:"worker_epoch,omitempty"`
	CurrentAssignmentID string       `json:"current_assignment_id,omitempty"`
}

// AssignmentRecord records the historical execution assignment of a step to a worker.
type AssignmentRecord struct {
	AssignmentID     string           `json:"assignment_id"`
	StepID           string           `json:"step_id"`
	WorkerID         string           `json:"worker_id"`
	AgentType        string           `json:"agent_type"`
	Status           AssignmentStatus `json:"status"`
	StartedAt        time.Time        `json:"started_at"`
	CompletedAt      time.Time        `json:"completed_at,omitempty"`
	Error            string           `json:"error,omitempty"`
	WorkerInstanceID string           `json:"worker_instance_id,omitempty"`
	WorkerEpoch      int64            `json:"worker_epoch,omitempty"`
	RunID            string           `json:"run_id,omitempty"`
	Outcome          StepOutcome      `json:"outcome,omitempty"`
	Cause            TerminationCause `json:"cause,omitempty"`
}

// IntegrationScope identifies whether an integration check is scoped to a single assignment
// or to the overall project.
type IntegrationScope string

const (
	IntegrationScopeAssignment IntegrationScope = "assignment"
	IntegrationScopeProject    IntegrationScope = "project"
)

// IntegrationCheckRecord documents a multi-step integration verification run.
type IntegrationCheckRecord struct {
	StepID           string           `json:"step_id"`
	Command          []string         `json:"command"`
	ExitCode         int              `json:"exit_code"`
	Output           string           `json:"output"`
	Passed           bool             `json:"passed"`
	VerifiedAt       time.Time        `json:"verified_at"`
	AssignmentID     string           `json:"assignment_id,omitempty"`
	WorkerInstanceID string           `json:"worker_instance_id,omitempty"`
	WorkerEpoch      int64            `json:"worker_epoch,omitempty"`
	Scope            IntegrationScope `json:"scope,omitempty"`
	Generation       int64            `json:"generation,omitempty"`
}

// SwarmState persists the coordination layer state in <project-id>.swarm.json.
type SwarmState struct {
	Version            int                      `json:"version"` // Schema version 1
	ProjectID          string                   `json:"project_id"`
	Status             SwarmStatus              `json:"status"`
	MaxConcurrency     int                      `json:"max_concurrency"`
	Workers            map[string]WorkerRecord  `json:"workers"`
	Assignments        []AssignmentRecord       `json:"assignments"`
	Integration        []IntegrationCheckRecord `json:"integration_checks"`
	CreatedAt          time.Time                `json:"created_at"`
	UpdatedAt          time.Time                `json:"updated_at"`
	NextWorkerEpoch    int64                    `json:"next_worker_epoch,omitempty"`
	EvidenceGeneration int64                    `json:"evidence_generation,omitempty"`
}

// SwarmArchive persists historical terminal assignments in <project-id>.swarm.archive.json.
type SwarmArchive struct {
	Version     int                `json:"version"`
	ProjectID   string             `json:"project_id"`
	Assignments []AssignmentRecord `json:"assignments"`
	ArchivedAt  time.Time          `json:"archived_at"`
}

// StepClaimRequest represents a request to claim a single step within a batch.
type StepClaimRequest struct {
	StepID           string `json:"step_id"`
	WorkerID         string `json:"worker_id"`
	AgentType        string `json:"agent_type"`
	WorkerInstanceID string `json:"worker_instance_id,omitempty"`
}

// StepClaimResult holds the outcome of an individual step claim attempt within a batch.
type StepClaimResult struct {
	StepID           string            `json:"step_id"`
	WorkerID         string            `json:"worker_id"`
	AgentType        string            `json:"agent_type"`
	Lease            *task.WorkerLease `json:"-"`
	Err              error             `json:"error,omitempty"`
	WorkerInstanceID string            `json:"worker_instance_id,omitempty"`
	WorkerEpoch      int64             `json:"worker_epoch,omitempty"`
	AssignmentID     string            `json:"assignment_id,omitempty"`
	RunID            string            `json:"run_id,omitempty"`
}

// BatchClaimSummary summarizes the outcome of a ClaimStepsBatch operation.
type BatchClaimSummary struct {
	Results      []StepClaimResult    `json:"results"`
	ClaimedCount int                  `json:"claimed_count"`
	SkippedCount int                  `json:"skipped_count"`
	Task         *task.PersistentTask `json:"task,omitempty"`
	Swarm        *SwarmState          `json:"swarm,omitempty"`
}

// StepReleaseRequest represents an individual step release request within a batch.
type StepReleaseRequest struct {
	Lease            *task.WorkerLease `json:"-"`
	Outcome          task.StepStatus   `json:"outcome"`
	ErrReason        string            `json:"err_reason,omitempty"`
	AssignmentID     string            `json:"assignment_id,omitempty"`
	WorkerInstanceID string            `json:"worker_instance_id,omitempty"`
	WorkerEpoch      int64             `json:"worker_epoch,omitempty"`
	StepOutcome      StepOutcome       `json:"step_outcome,omitempty"`
	Cause            TerminationCause  `json:"cause,omitempty"`
}

// StepReleaseResult holds the outcome of an individual step release attempt within a batch.
type StepReleaseResult struct {
	StepID           string           `json:"step_id"`
	WorkerID         string           `json:"worker_id"`
	Outcome          task.StepStatus  `json:"outcome"`
	Err              error            `json:"error,omitempty"`
	WorkerInstanceID string           `json:"worker_instance_id,omitempty"`
	WorkerEpoch      int64            `json:"worker_epoch,omitempty"`
	AssignmentID     string           `json:"assignment_id,omitempty"`
	StepOutcome      StepOutcome      `json:"step_outcome,omitempty"`
	Cause            TerminationCause `json:"cause,omitempty"`
}

// BatchReleaseSummary summarizes the outcome of a ReleaseStepsBatch operation.
type BatchReleaseSummary struct {
	Results       []StepReleaseResult  `json:"results"`
	ReleasedCount int                  `json:"released_count"`
	SkippedCount  int                  `json:"skipped_count"`
	Task          *task.PersistentTask `json:"task,omitempty"`
	Swarm         *SwarmState          `json:"swarm,omitempty"`
}

// SwarmConfig defines operational parameters for a swarm project.
type SwarmConfig struct {
	MaxConcurrency         int           `json:"max_concurrency"`                    // Maximum concurrent worker slots (default: 3)
	DefaultAgent           string        `json:"default_agent"`                      // Default agent specialization (default: "coding")
	MaxTurnsPerStep        int           `json:"max_turns_per_step"`                 // Per-worker model turn limit per step run (default: 30)
	MaxRetriesPerStep      int           `json:"max_retries_per_step"`               // Max attempts per step before blocking (default: 3)
	HeartbeatInterval      time.Duration `json:"heartbeat_interval"`                 // Interval between worker heartbeats (default: 2s)
	HeartbeatTimeout       time.Duration `json:"heartbeat_timeout"`                  // Inactivity threshold before reclaiming (default: 30s)
	MaxRetainedAssignments int           `json:"max_retained_assignments,omitempty"` // Terminal assignments retained before archival (default: 100)
}

// DefaultConfig returns safe, conservative operational defaults for swarm execution.
func DefaultConfig() SwarmConfig {
	return SwarmConfig{
		MaxConcurrency:         3,
		DefaultAgent:           "coding",
		MaxTurnsPerStep:        30,
		MaxRetriesPerStep:      3,
		HeartbeatInterval:      2 * time.Second,
		HeartbeatTimeout:       30 * time.Second,
		MaxRetainedAssignments: 100,
	}
}

// Normalize returns a copy of SwarmConfig with zero/invalid fields defaulted
// and interval/timeout bounds clamped to valid operational ranges.
func (c SwarmConfig) Normalize() SwarmConfig {
	defaults := DefaultConfig()

	if c.MaxConcurrency <= 0 {
		c.MaxConcurrency = defaults.MaxConcurrency
	} else if c.MaxConcurrency > 32 {
		c.MaxConcurrency = 32
	}

	if c.DefaultAgent == "" {
		c.DefaultAgent = defaults.DefaultAgent
	}

	if c.MaxTurnsPerStep <= 0 {
		c.MaxTurnsPerStep = defaults.MaxTurnsPerStep
	}

	if c.MaxRetriesPerStep <= 0 {
		c.MaxRetriesPerStep = defaults.MaxRetriesPerStep
	}

	if c.HeartbeatInterval <= 0 {
		c.HeartbeatInterval = defaults.HeartbeatInterval
	} else if c.HeartbeatInterval < time.Second {
		c.HeartbeatInterval = time.Second
	} else if c.HeartbeatInterval > 60*time.Second {
		c.HeartbeatInterval = 60 * time.Second
	}

	minTimeout := 5 * c.HeartbeatInterval
	if minTimeout < 15*time.Second {
		minTimeout = 15 * time.Second
	}
	if c.HeartbeatTimeout <= 0 {
		c.HeartbeatTimeout = defaults.HeartbeatTimeout
	}
	if c.HeartbeatTimeout < minTimeout {
		c.HeartbeatTimeout = minTimeout
	} else if c.HeartbeatTimeout > 24*time.Hour {
		c.HeartbeatTimeout = 24 * time.Hour
	}

	if c.MaxRetainedAssignments < 0 {
		c.MaxRetainedAssignments = defaults.MaxRetainedAssignments
	}

	return c
}

// Validate checks operational bounds on SwarmConfig.
func (c SwarmConfig) Validate() error {
	if c.MaxConcurrency <= 0 || c.MaxConcurrency > 32 {
		return errors.New("max_concurrency must be between 1 and 32")
	}
	if c.MaxRetainedAssignments < 0 {
		return errors.New("max_retained_assignments cannot be negative")
	}
	if c.HeartbeatInterval < time.Second {
		return errors.New("heartbeat_interval must be >= 1s")
	}
	if c.HeartbeatInterval > 60*time.Second {
		return errors.New("heartbeat_interval must be <= 60s")
	}
	minTimeout := 5 * c.HeartbeatInterval
	if minTimeout < 15*time.Second {
		minTimeout = 15 * time.Second
	}
	if c.HeartbeatTimeout < minTimeout {
		return fmt.Errorf("heartbeat_timeout must be >= 5*heartbeat_interval (min %s)", minTimeout)
	}
	if c.HeartbeatTimeout > 24*time.Hour {
		return errors.New("heartbeat_timeout must be <= 24h")
	}
	return nil
}

// NewSwarmState initializes a clean SwarmState instance.
func NewSwarmState(projectID string, maxConcurrency int) *SwarmState {
	if maxConcurrency <= 0 {
		maxConcurrency = 3
	}
	now := time.Now()
	return &SwarmState{
		Version:        1,
		ProjectID:      projectID,
		Status:         SwarmPending,
		MaxConcurrency: maxConcurrency,
		Workers:        make(map[string]WorkerRecord),
		Assignments:    make([]AssignmentRecord, 0),
		Integration:    make([]IntegrationCheckRecord, 0),
		CreatedAt:      now,
		UpdatedAt:      now,
	}
}
