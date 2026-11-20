package swarm

import (
	"time"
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
)

// WorkerRecord tracks identity, capability, and activity of a worker instance.
type WorkerRecord struct {
	WorkerID      string       `json:"worker_id"`
	AgentType     string       `json:"agent_type"`
	Status        WorkerStatus `json:"status"`
	CurrentStepID string       `json:"current_step_id,omitempty"`
	AssignedAt    time.Time    `json:"assigned_at,omitempty"`
	LastHeartbeat time.Time    `json:"last_heartbeat"`
}

// AssignmentRecord records the historical execution assignment of a step to a worker.
type AssignmentRecord struct {
	AssignmentID string           `json:"assignment_id"`
	StepID       string           `json:"step_id"`
	WorkerID     string           `json:"worker_id"`
	AgentType    string           `json:"agent_type"`
	Status       AssignmentStatus `json:"status"`
	StartedAt    time.Time        `json:"started_at"`
	CompletedAt  time.Time        `json:"completed_at,omitempty"`
	Error        string           `json:"error,omitempty"`
}

// IntegrationCheckRecord documents a multi-step integration verification run.
type IntegrationCheckRecord struct {
	StepID     string    `json:"step_id"`
	Command    []string  `json:"command"`
	ExitCode   int       `json:"exit_code"`
	Output     string    `json:"output"`
	Passed     bool      `json:"passed"`
	VerifiedAt time.Time `json:"verified_at"`
}

// SwarmState persists the coordination layer state in <project-id>.swarm.json.
type SwarmState struct {
	Version        int                      `json:"version"` // Schema version 1
	ProjectID      string                   `json:"project_id"`
	Status         SwarmStatus              `json:"status"`
	MaxConcurrency int                      `json:"max_concurrency"`
	Workers        map[string]WorkerRecord  `json:"workers"`
	Assignments    []AssignmentRecord       `json:"assignments"`
	Integration    []IntegrationCheckRecord `json:"integration_checks"`
	CreatedAt      time.Time                `json:"created_at"`
	UpdatedAt      time.Time                `json:"updated_at"`
}

// SwarmConfig defines operational parameters for a swarm project.
type SwarmConfig struct {
	MaxConcurrency    int           `json:"max_concurrency"`      // Maximum concurrent worker slots (default: 3)
	DefaultAgent      string        `json:"default_agent"`        // Default agent specialization (default: "coding")
	MaxTurnsPerStep   int           `json:"max_turns_per_step"`   // Per-worker model turn limit per step run (default: 30)
	MaxRetriesPerStep int           `json:"max_retries_per_step"` // Max attempts per step before blocking (default: 3)
	HeartbeatInterval time.Duration `json:"heartbeat_interval"`   // Interval between worker heartbeats (default: 2s)
	HeartbeatTimeout  time.Duration `json:"heartbeat_timeout"`    // Inactivity threshold before reclaiming (default: 30s)
}

// DefaultConfig returns safe, conservative operational defaults for swarm execution.
func DefaultConfig() SwarmConfig {
	return SwarmConfig{
		MaxConcurrency:    3,
		DefaultAgent:      "coding",
		MaxTurnsPerStep:   30,
		MaxRetriesPerStep: 3,
		HeartbeatInterval: 2 * time.Second,
		HeartbeatTimeout:  30 * time.Second,
	}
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
