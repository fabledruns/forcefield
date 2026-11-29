package task

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
)

// CurrentSchemaVersion defines the current persistent task schema version.
const CurrentSchemaVersion = 2

// MaxRecentAssessments bounds the assessment ID history for bounded replay protection.
const MaxRecentAssessments = 16

// Sentinel errors for step lookup and validation.
var (
	ErrStepNotFound    = errors.New("step not found")
	ErrIntentMismatch  = errors.New("pinned step intent mismatch")
	ErrTerminalTask    = errors.New("cannot operate on terminal task")
	ErrEmptyDirective  = errors.New("steering directive cannot be empty")
	ErrPauseRequested  = errors.New("task pause requested by operator")
	ErrCancelRequested = errors.New("task cancellation requested by operator")

	// Budget and turn reservation errors
	ErrBudgetExhausted              = errors.New("task budget exhausted")
	ErrIterationBudgetExhausted     = fmt.Errorf("%w: total iterations ceiling reached", ErrBudgetExhausted)
	ErrRunTurnBudgetExhausted       = fmt.Errorf("%w: run turns ceiling reached", ErrBudgetExhausted)
	ErrRunBudgetExhausted           = fmt.Errorf("%w: total runs ceiling reached", ErrBudgetExhausted)
	ErrTokenBudgetExhausted         = fmt.Errorf("%w: total tokens ceiling reached", ErrBudgetExhausted)
	ErrUnknownTokenUsageUnderBudget = fmt.Errorf("%w: unmetered token usage occurred under configured MaxTokens ceiling", ErrBudgetExhausted)
	ErrOutOfOrderTurn               = errors.New("out of order turn reservation")
	ErrRunClosed                    = errors.New("task run is already closed")

	// Watermark and re-arm audit errors
	ErrCorruptWatermark    = errors.New("corrupt watermark in stall rearm audit history")
	ErrNegativeWatermark   = fmt.Errorf("%w: negative CumulativeStallsAtGrant", ErrCorruptWatermark)
	ErrFutureWatermark     = fmt.Errorf("%w: CumulativeStallsAtGrant exceeds CumulativeStalls", ErrCorruptWatermark)
	ErrDecreasingWatermark = fmt.Errorf("%w: CumulativeStallsAtGrant is non-monotonic", ErrCorruptWatermark)
)

// Process and run exit codes.
const (
	ExitOK            = 0
	ExitTerminal      = 2
	ExitRetryable     = 3
	ExitNeedsHuman    = 4
	ExitUnverified    = 5
	ExitYieldedBudget = 6
	ExitPaused        = 7
)

// IsPauseRequested reports whether err or ctx cancellation was caused by an operator pause request.
func IsPauseRequested(ctx context.Context, err error) bool {
	if errors.Is(err, ErrPauseRequested) {
		return true
	}
	if ctx != nil && errors.Is(context.Cause(ctx), ErrPauseRequested) {
		return true
	}
	return false
}

// IsCancelRequested reports whether err or ctx cancellation was caused by an operator cancel request.
func IsCancelRequested(ctx context.Context, err error) bool {
	if errors.Is(err, ErrCancelRequested) {
		return true
	}
	if ctx != nil && errors.Is(context.Cause(ctx), ErrCancelRequested) {
		return true
	}
	return false
}

// ReservationStatus distinguishes new reservations from idempotent duplicates.
type ReservationStatus string

const (
	// ReservationCreated confirms a new turn reservation was durably committed to disk.
	// The runtime is authorized to dispatch exactly one model call.
	ReservationCreated ReservationStatus = "created"

	// ReservationAlreadyReserved indicates this turn was already reserved and is in flight.
	// The runtime MUST NOT dispatch a model call.
	ReservationAlreadyReserved ReservationStatus = "already_reserved"

	// ReservationAlreadyReconciled indicates this turn was already completed and reconciled.
	// The runtime MUST NOT dispatch a model call.
	ReservationAlreadyReconciled ReservationStatus = "already_reconciled"
)

// ReservationResult carries the reservation outcome and current task snapshot.
type ReservationResult struct {
	Status    ReservationStatus
	Task      *PersistentTask
	TurnID    string
	TurnIndex int
}

// TurnReservation tracks a durable in-flight model call iteration.
type TurnReservation struct {
	TurnID     string    `json:"turn_id"`
	RunID      string    `json:"run_id"`
	TurnIndex  int       `json:"turn_index"`
	ReservedAt time.Time `json:"reserved_at"`
	Reconciled bool      `json:"reconciled"`
}

// UnknownTokenAuditRecord documents an explicit operator acknowledgement/reset of unmetered token usage.
type UnknownTokenAuditRecord struct {
	ResetAt                  time.Time `json:"reset_at"`
	Operator                 string    `json:"operator"`
	Reason                   string    `json:"reason"`
	PriorUnmeteredIterations int       `json:"prior_unmetered_iterations"`
	TotalTokensAtReset       int64     `json:"total_tokens_at_reset"`
}

// StallRearmAuditRecord documents an explicit operator rearm grant permitting bounded continuation.
type StallRearmAuditRecord struct {
	GrantID                 string     `json:"grant_id"`
	GrantedAt               time.Time  `json:"granted_at"`
	Operator                string     `json:"operator"`
	Reason                  string     `json:"reason"`
	CumulativeStallsAtGrant int        `json:"cumulative_stalls_at_grant"`
	PreviousTaskStatus      TaskStatus `json:"previous_task_status,omitempty"`
	PreviousStepStatus      StepStatus `json:"previous_step_status,omitempty"`
}

// StepProgress tracks persistent progress evaluation and stall state for a single plan step.
//
// Bounded idempotency notice:
// The 16-entry assessment ID history provides bounded replay protection, not permanent
// exactly-once processing. When duplicate assessment IDs are present in the retained history,
// counters and evidence history are not mutated. Once an entry is evicted beyond the 16-entry
// window, replay protection for that specific ID expires.
type StepProgress struct {
	StallStreak         int                     `json:"stall_streak"`
	OscillationStreak   int                     `json:"oscillation_streak"`
	CumulativeStalls    int                     `json:"cumulative_stalls"`
	RearmAudits         []StallRearmAuditRecord `json:"rearm_audits,omitempty"`
	LastVerdict         ProgressVerdict         `json:"last_verdict,omitempty"`
	LastReason          string                  `json:"last_reason,omitempty"`
	LastEvaluatedAt     time.Time               `json:"last_evaluated_at,omitempty"`
	LastAssessmentID    string                  `json:"last_assessment_id,omitempty"`
	RecentAssessmentIDs []string                `json:"recent_assessment_ids,omitempty"`
	History             *StepEvaluationHistory  `json:"history,omitempty"`
}

// ValidateWatermarks validates the internal consistency and monotonicity of all rearm grants.
func (p *StepProgress) ValidateWatermarks() error {
	if p == nil {
		return nil
	}
	if p.CumulativeStalls < 0 {
		return fmt.Errorf("%w: negative cumulative stalls: %d", ErrCorruptWatermark, p.CumulativeStalls)
	}
	if len(p.RearmAudits) == 0 {
		return nil
	}

	lastWatermark := -1
	seenGrantIDs := make(map[string]struct{}, len(p.RearmAudits))

	for i, audit := range p.RearmAudits {
		if strings.TrimSpace(audit.GrantID) == "" {
			return fmt.Errorf("%w: grant [%d] has empty grant_id", ErrCorruptWatermark, i)
		}
		if _, exists := seenGrantIDs[audit.GrantID]; exists {
			return fmt.Errorf("%w: duplicate grant_id %q at index %d", ErrCorruptWatermark, audit.GrantID, i)
		}
		seenGrantIDs[audit.GrantID] = struct{}{}

		if audit.GrantedAt.IsZero() {
			return fmt.Errorf("%w: grant %q has zero granted_at", ErrCorruptWatermark, audit.GrantID)
		}
		if strings.TrimSpace(audit.Operator) == "" {
			return fmt.Errorf("%w: grant %q has empty operator", ErrCorruptWatermark, audit.GrantID)
		}
		if strings.TrimSpace(audit.Reason) == "" {
			return fmt.Errorf("%w: grant %q has empty reason", ErrCorruptWatermark, audit.GrantID)
		}
		if audit.CumulativeStallsAtGrant < 0 {
			return fmt.Errorf("%w: grant %q has negative watermark %d", ErrNegativeWatermark, audit.GrantID, audit.CumulativeStallsAtGrant)
		}
		if audit.CumulativeStallsAtGrant < lastWatermark {
			return fmt.Errorf("%w: grant %q watermark %d < previous watermark %d", ErrDecreasingWatermark, audit.GrantID, audit.CumulativeStallsAtGrant, lastWatermark)
		}
		if audit.CumulativeStallsAtGrant > p.CumulativeStalls {
			return fmt.Errorf("%w: grant %q watermark %d exceeds cumulative stalls %d", ErrFutureWatermark, audit.GrantID, audit.CumulativeStallsAtGrant, p.CumulativeStalls)
		}
		lastWatermark = audit.CumulativeStallsAtGrant
	}
	return nil
}

// StallsSinceLastGrant returns the unprogressing stalls accumulated since the most recent valid grant.
// If any audit record is corrupted, negative, decreasing, or points to a future stall count,
// it returns an explicit error, failing closed immediately.
func (p *StepProgress) StallsSinceLastGrant() (int, error) {
	if p == nil {
		return 0, nil
	}
	if err := p.ValidateWatermarks(); err != nil {
		return 0, err
	}
	if len(p.RearmAudits) == 0 {
		return p.CumulativeStalls, nil
	}
	latestWatermark := p.RearmAudits[len(p.RearmAudits)-1].CumulativeStallsAtGrant
	return p.CumulativeStalls - latestWatermark, nil
}

// Validate checks the semantic integrity of StepProgress.
func (p *StepProgress) Validate() error {
	if p == nil {
		return nil
	}
	if p.StallStreak < 0 {
		return fmt.Errorf("negative stall streak: %d", p.StallStreak)
	}
	if p.OscillationStreak < 0 {
		return fmt.Errorf("negative oscillation streak: %d", p.OscillationStreak)
	}
	if p.CumulativeStalls < 0 {
		return fmt.Errorf("negative cumulative stalls: %d", p.CumulativeStalls)
	}
	switch p.LastVerdict {
	case VerdictProgress, VerdictStalled, VerdictOscillating, VerdictInconclusive, "":
		// Valid
	default:
		return fmt.Errorf("invalid last verdict: %q", p.LastVerdict)
	}
	return nil
}

// -------------------------------------------------------------------------
// Task Lifecycle & Step Statuses
// -------------------------------------------------------------------------

// TaskStatus defines the macro lifecycle state of an objective.
type TaskStatus string

const (
	TaskPending    TaskStatus = "pending"
	TaskRunning    TaskStatus = "running"
	TaskPaused     TaskStatus = "paused"
	TaskBlocked    TaskStatus = "blocked"
	TaskNeedsHuman TaskStatus = "needs_human"
	TaskFailed     TaskStatus = "failed"
	TaskComplete   TaskStatus = "complete"
	TaskCancelled  TaskStatus = "cancelled"
)

// StepStatus additions for Babbage DAG PlanStep lifecycle.
// Note: StepPending, StepInProgress, StepDone, and StepBlocked are declared
// in state.go for single-run working memory compatibility.
const (
	StepReady     StepStatus = "ready"
	StepRunning   StepStatus = "running"
	StepComplete  StepStatus = "complete"
	StepTainted   StepStatus = "tainted"
	StepFailed    StepStatus = "failed"
	StepSkipped   StepStatus = "skipped"
	StepCancelled StepStatus = "cancelled"
)

// StepIntent categorizes what a step intends to accomplish for progress evaluation.
type StepIntent string

const (
	IntentResearch       StepIntent = "research"
	IntentImplementation StepIntent = "implementation"
	IntentDebugging      StepIntent = "debugging"
	IntentVerification   StepIntent = "verification"
)

// -------------------------------------------------------------------------
// Budgets and Usage Accounting
// -------------------------------------------------------------------------

// TaskBudget defines execution ceilings. 0 indicates unbounded turns/runs/time,
// but never disables system timeouts (300s) or output stream caps (8 MiB).
type TaskBudget struct {
	MaxIterations  int   `json:"max_iterations"`    // Total model turns allowed across all runs (0 = unlimited)
	MaxRuns        int   `json:"max_runs"`          // Total run attempts allowed (0 = unlimited; default: 10)
	MaxTurnsPerRun int   `json:"max_turns_per_run"` // Hard ceiling per bounded run attempt (default: 30)
	MaxStallStreak int   `json:"max_stall_streak"`  // Consecutive unprogressing turns before yield (default: 5)
	MaxMacroStalls int   `json:"max_macro_stalls"`  // Cumulative unprogressing turns across runs before task blocked (default: 15)
	MaxTimeSeconds int   `json:"max_time_seconds"`  // Total wall-clock time budget (0 = unlimited)
	MaxTokens      int64 `json:"max_tokens"`        // Total tokens across all runs (0 = unlimited)
}

// DefaultMaxMacroStalls defines the default ceiling for cumulative unprogressing stalls across runs.
const DefaultMaxMacroStalls = 15

// EffectiveMaxMacroStalls returns the configured MaxMacroStalls, or derives it from MaxStallStreak
// (3 * MaxStallStreak), falling back to DefaultMaxMacroStalls (15), ensuring legacy records or zero
// fields never disable the macro ceiling.
func (b TaskBudget) EffectiveMaxMacroStalls() int {
	if b.MaxMacroStalls > 0 {
		return b.MaxMacroStalls
	}
	if b.MaxStallStreak > 0 {
		return 3 * b.MaxStallStreak
	}
	return DefaultMaxMacroStalls
}

// CheckPreTurn verifies whether another turn may be reserved under budget.
func (b TaskBudget) CheckPreTurn(usage TaskUsage, runTurnsReserved int) error {
	if b.MaxIterations > 0 && usage.TotalIterations >= b.MaxIterations {
		return ErrIterationBudgetExhausted
	}
	if b.MaxTurnsPerRun > 0 && runTurnsReserved >= b.MaxTurnsPerRun {
		return ErrRunTurnBudgetExhausted
	}
	if b.MaxTokens > 0 {
		if usage.UnknownTokens {
			return ErrUnknownTokenUsageUnderBudget
		}
		if usage.TotalTokens >= b.MaxTokens {
			return ErrTokenBudgetExhausted
		}
	}
	return nil
}

// CheckPostTurn verifies whether token ceilings were reached after turn reconciliation.
func (b TaskBudget) CheckPostTurn(usage TaskUsage) error {
	if b.MaxTokens > 0 && usage.TotalTokens >= b.MaxTokens {
		return ErrTokenBudgetExhausted
	}
	return nil
}

// DefaultBudget returns standard resource ceilings for a persistent task.
func DefaultBudget() TaskBudget {
	return TaskBudget{
		MaxIterations:  0, // Unlimited across task
		MaxRuns:        10,
		MaxTurnsPerRun: 30,
		MaxStallStreak: 5,
		MaxMacroStalls: DefaultMaxMacroStalls,
		MaxTimeSeconds: 0,
		MaxTokens:      0,
	}
}

// TaskUsage records actual consumption metrics across the lifetime of a task.
type TaskUsage struct {
	TotalIterations     int            `json:"total_iterations"`
	TotalRuns           int            `json:"total_runs"`
	TotalDuration       time.Duration  `json:"total_duration"`
	TotalTokens         int64          `json:"total_tokens"`
	PromptTokens        int64          `json:"prompt_tokens"`
	CompletionTokens    int64          `json:"completion_tokens"`
	ToolCallCounts      map[string]int `json:"tool_call_counts,omitempty"`
	UnknownTokens       bool           `json:"unknown_tokens,omitempty"`
	UnmeteredIterations int            `json:"unmetered_iterations,omitempty"`
}

// -------------------------------------------------------------------------
// Run History & Records
// -------------------------------------------------------------------------

// RunOutcome represents the termination reason for one run attempt.
type RunOutcome string

const (
	RunCompleted      RunOutcome = "completed"
	RunYieldedBudget  RunOutcome = "yielded_budget"
	RunYieldedStalled RunOutcome = "yielded_stalled"
	RunInterrupted    RunOutcome = "interrupted"
	RunFailed         RunOutcome = "failed"
	RunNeedsHuman     RunOutcome = "needs_human"
)

// TaskRunRecord documents one executed run attempt in the task's history.
type TaskRunRecord struct {
	RunID              string        `json:"run_id"`
	SessionID          string        `json:"session_id"`
	WorkerID           string        `json:"worker_id,omitempty"`
	WorkerInstanceID   string        `json:"worker_instance_id,omitempty"`
	WorkerEpoch        int64         `json:"worker_epoch,omitempty"`
	AssignmentID       string        `json:"assignment_id,omitempty"`
	StartedAt          time.Time     `json:"started_at"`
	CompletedAt        time.Time     `json:"completed_at"`
	StartStepID        string        `json:"start_step_id,omitempty"`
	EndStepID          string        `json:"end_step_id,omitempty"`
	Outcome            RunOutcome    `json:"outcome"`
	ExitCode           int           `json:"exit_code"`
	TurnsUsed          int           `json:"turns_used"` // Current count of reserved turns in this run
	TurnsReserved      int           `json:"turns_reserved,omitempty"`
	LastReconciledTurn int           `json:"last_reconciled_turn,omitempty"`
	TokensUsed         int64         `json:"tokens_used"`
	TokensUnknown      bool          `json:"tokens_unknown,omitempty"`
	Duration           time.Duration `json:"duration,omitempty"`
	Summary            string        `json:"summary,omitempty"`
}

// -------------------------------------------------------------------------
// Steering Records
// -------------------------------------------------------------------------

// SteeringStatus tracks delivery of an operator directive.
type SteeringStatus string

const (
	SteeringPending      SteeringStatus = "pending"
	SteeringDelivered    SteeringStatus = "delivered"
	SteeringAcknowledged SteeringStatus = "acknowledged"
)

// SteeringRecord captures an operator intervention.
type SteeringRecord struct {
	ID             string         `json:"id"`
	TaskID         string         `json:"task_id"`
	Directive      string         `json:"directive"`
	Status         SteeringStatus `json:"status"`
	IssuedAt       time.Time      `json:"issued_at"`
	InjectedAt     *time.Time     `json:"injected_at,omitempty"`
	AcknowledgedAt *time.Time     `json:"acknowledged_at,omitempty"`
	RunID          string         `json:"run_id,omitempty"`
}

// -------------------------------------------------------------------------
// Checkpoints & Blobs
// -------------------------------------------------------------------------

// PreservedBlob captures actual content of local configs, .env, and ignored files.
type PreservedBlob struct {
	RelPath    string      `json:"rel_path"`
	SHA256     string      `json:"sha256"`
	Size       int64       `json:"size"`
	Mode       os.FileMode `json:"mode"`
	ModTime    time.Time   `json:"mod_time"`
	StorageRel string      `json:"storage_rel"` // Relative path in .forcefield/tasks/<id>/blobs/<sha256>
}

// StepCheckpoint stores the complete non-destructive workspace snapshot.
type StepCheckpoint struct {
	StepID         string                   `json:"step_id"`
	CreatedAt      time.Time                `json:"created_at"`
	ShadowTreeHash string                   `json:"shadow_tree_hash,omitempty"`
	IgnoredBlobs   map[string]PreservedBlob `json:"ignored_blobs,omitempty"`
	FileHashes     map[string]string        `json:"file_hashes,omitempty"`
	UntrackedFiles []string                 `json:"untracked_files,omitempty"`
}

// MaxHistoricalVerifications defines the maximum retained historical verification audit records
// per step (16). When exceeded, oldest records are evicted deterministically (FIFO).
const MaxHistoricalVerifications = 16

// VerificationAuditRecord documents a historical verification execution that was subsequently
// invalidated due to target file changes or inspection failures.
type VerificationAuditRecord struct {
	CompletedAt      time.Time         `json:"completed_at"`
	InvalidatedAt    time.Time         `json:"invalidated_at"`
	InvalidReason    string            `json:"invalid_reason"`
	VerificationCmd  []string          `json:"verification_cmd,omitempty"`
	ExecutedCmd      string            `json:"executed_cmd,omitempty"`
	ExecutedArgs     []string          `json:"executed_args,omitempty"`
	VerificationExit int               `json:"verification_exit"`
	VerificationOut  string            `json:"verification_out,omitempty"`
	FileHashes       map[string]string `json:"file_hashes,omitempty"`
}

// StepEvidence records concrete artifacts validating step completion.
type StepEvidence struct {
	CompletedAt             time.Time                 `json:"completed_at,omitempty"`
	CommittedTreeHash       string                    `json:"committed_tree_hash,omitempty"`
	FileHashes              map[string]string         `json:"file_hashes,omitempty"`
	Discoveries             []string                  `json:"discoveries,omitempty"`
	VerificationCmd         []string                  `json:"verification_cmd,omitempty"`
	ExecutedCmd             string                    `json:"executed_cmd,omitempty"`
	ExecutedArgs            []string                  `json:"executed_args,omitempty"`
	VerificationExit        int                       `json:"verification_exit,omitempty"`
	VerificationOut         string                    `json:"verification_out,omitempty"`
	HistoricalVerifications []VerificationAuditRecord `json:"historical_verifications,omitempty"`
}

// -------------------------------------------------------------------------
// Plan Steps & Root Task
// -------------------------------------------------------------------------

// PlanStep represents a single node in the task execution DAG.
type PlanStep struct {
	ID                 string          `json:"id"`
	Title              string          `json:"title"`
	Description        string          `json:"description,omitempty"`
	Intent             StepIntent      `json:"intent"`
	Dependencies       []string        `json:"dependencies,omitempty"`
	Status             StepStatus      `json:"status"`
	AssignedRun        string          `json:"assigned_run,omitempty"`
	AssignedAgent      string          `json:"assigned_agent,omitempty"`
	AssignedWorker     string          `json:"assigned_worker,omitempty"`
	WorkerInstanceID   string          `json:"worker_instance_id,omitempty"`
	WorkerEpoch        int64           `json:"worker_epoch,omitempty"`
	ActiveAssignmentID string          `json:"active_assignment_id,omitempty"`
	RetryCount         int             `json:"retry_count,omitempty"`
	MaxRetries         int             `json:"max_retries,omitempty"`
	TargetFiles        []string        `json:"target_files,omitempty"`
	DynamicTargets     bool            `json:"dynamic_targets,omitempty"`
	ModifiedFiles      []string        `json:"modified_files,omitempty"`
	Evidence           StepEvidence    `json:"evidence,omitempty"`
	Checkpoint         *StepCheckpoint `json:"checkpoint,omitempty"`
	Progress           *StepProgress   `json:"progress,omitempty"`
	TaintReason        string          `json:"taint_reason,omitempty"`
	Error              string          `json:"error,omitempty"`
}

// PersistentTask is the root state persisted in .forcefield/tasks/<task-id>.json.
type PersistentTask struct {
	Version            int                         `json:"version"` // Schema version (2)
	ID                 string                      `json:"id"`
	Title              string                      `json:"title"`
	Objective          string                      `json:"objective"`
	Status             TaskStatus                  `json:"status"`
	CreatedAt          time.Time                   `json:"created_at"`
	UpdatedAt          time.Time                   `json:"updated_at"`
	ActiveRunID        string                      `json:"active_run_id,omitempty"`
	ActiveStepID       string                      `json:"active_step_id,omitempty"`
	ActiveReservation  *TurnReservation            `json:"active_reservation,omitempty"`
	ActiveReservations map[string]*TurnReservation `json:"active_reservations,omitempty"`
	Budget             TaskBudget                  `json:"budget"`
	Usage              TaskUsage                   `json:"usage"`
	Steps              []PlanStep                  `json:"steps"`
	Runs               []TaskRunRecord             `json:"runs"`
	Steering           []SteeringRecord            `json:"steering"`
	UnknownTokenAudits []UnknownTokenAuditRecord   `json:"unknown_token_audits,omitempty"`
	PlanHistory        []PlanRevision              `json:"plan_history,omitempty"`
	RepairHistory      []RepairDecision            `json:"repair_history,omitempty"`
}

// NewTask initializes a new PersistentTask with a generated UUID.
func NewTask(title, objective string) *PersistentTask {
	return NewTaskWithID(uuid.NewString(), title, objective)
}

// NewTaskWithID initializes a PersistentTask with an explicit ID.
func NewTaskWithID(id, title, objective string) *PersistentTask {
	now := time.Now()
	return &PersistentTask{
		Version:   CurrentSchemaVersion,
		ID:        id,
		Title:     title,
		Objective: objective,
		Status:    TaskPending,
		CreatedAt: now,
		UpdatedAt: now,
		Budget:    DefaultBudget(),
		Usage: TaskUsage{
			ToolCallCounts: make(map[string]int),
		},
		Steps:              make([]PlanStep, 0),
		Runs:               make([]TaskRunRecord, 0),
		Steering:           make([]SteeringRecord, 0),
		UnknownTokenAudits: make([]UnknownTokenAuditRecord, 0),
		PlanHistory:        make([]PlanRevision, 0),
		RepairHistory:      make([]RepairDecision, 0),
	}
}

// Validate checks the structural and semantic integrity of a PersistentTask.
func (t *PersistentTask) Validate() error {
	if t == nil {
		return errors.New("task is nil")
	}
	if !validID(t.ID) {
		return fmt.Errorf("%w: %q", ErrInvalidTaskID, t.ID)
	}
	if t.Version > CurrentSchemaVersion {
		return fmt.Errorf("%w: version %d (supported up to %d)", ErrUnsupportedVersion, t.Version, CurrentSchemaVersion)
	}
	if t.Title == "" {
		return errors.New("task title must not be empty")
	}
	if t.Objective == "" {
		return errors.New("task objective must not be empty")
	}

	switch t.Status {
	case TaskPending, TaskRunning, TaskPaused, TaskBlocked, TaskNeedsHuman, TaskFailed, TaskComplete, TaskCancelled:
		// Valid
	default:
		return fmt.Errorf("unknown task status: %q", t.Status)
	}

	stepIDs := make(map[string]struct{}, len(t.Steps))
	for i, step := range t.Steps {
		if step.ID == "" {
			return fmt.Errorf("step [%d] missing id", i)
		}
		if _, exists := stepIDs[step.ID]; exists {
			return fmt.Errorf("duplicate step id %q", step.ID)
		}
		stepIDs[step.ID] = struct{}{}

		switch step.Intent {
		case IntentResearch, IntentImplementation, IntentDebugging, IntentVerification, "":
			// Valid
		default:
			return fmt.Errorf("step %q has invalid intent %q", step.ID, step.Intent)
		}

		switch step.Status {
		case StepPending, StepInProgress, StepDone, StepBlocked, StepReady, StepRunning, StepComplete, StepTainted, StepFailed, StepSkipped, StepCancelled, "":
			// Valid
		default:
			return fmt.Errorf("step %q has invalid status %q", step.ID, step.Status)
		}

		if step.Progress != nil {
			if err := step.Progress.Validate(); err != nil {
				return fmt.Errorf("step %q has invalid progress: %w", step.ID, err)
			}
		}
	}

	return nil
}

// clonePlanSteps creates an independent deep copy of a slice of PlanStep,
// cloning all nested slices, maps, audit records, checkpoints, and progress objects.
func clonePlanSteps(steps []PlanStep) []PlanStep {
	if steps == nil {
		return nil
	}
	out := make([]PlanStep, len(steps))
	for i, s := range steps {
		stepCopy := s
		if s.Dependencies != nil {
			stepCopy.Dependencies = append([]string(nil), s.Dependencies...)
		}
		if s.TargetFiles != nil {
			stepCopy.TargetFiles = append([]string(nil), s.TargetFiles...)
		}
		if s.ModifiedFiles != nil {
			stepCopy.ModifiedFiles = append([]string(nil), s.ModifiedFiles...)
		}
		if s.Evidence.FileHashes != nil {
			stepCopy.Evidence.FileHashes = make(map[string]string, len(s.Evidence.FileHashes))
			for k, v := range s.Evidence.FileHashes {
				stepCopy.Evidence.FileHashes[k] = v
			}
		}
		if s.Evidence.Discoveries != nil {
			stepCopy.Evidence.Discoveries = append([]string(nil), s.Evidence.Discoveries...)
		}
		if s.Evidence.VerificationCmd != nil {
			stepCopy.Evidence.VerificationCmd = append([]string(nil), s.Evidence.VerificationCmd...)
		}
		if s.Evidence.ExecutedArgs != nil {
			stepCopy.Evidence.ExecutedArgs = append([]string(nil), s.Evidence.ExecutedArgs...)
		}
		if s.Evidence.HistoricalVerifications != nil {
			stepCopy.Evidence.HistoricalVerifications = make([]VerificationAuditRecord, len(s.Evidence.HistoricalVerifications))
			for hvIdx, hv := range s.Evidence.HistoricalVerifications {
				hvCopy := hv
				if hv.VerificationCmd != nil {
					hvCopy.VerificationCmd = append([]string(nil), hv.VerificationCmd...)
				}
				if hv.ExecutedArgs != nil {
					hvCopy.ExecutedArgs = append([]string(nil), hv.ExecutedArgs...)
				}
				if hv.FileHashes != nil {
					hvCopy.FileHashes = make(map[string]string, len(hv.FileHashes))
					for k, v := range hv.FileHashes {
						hvCopy.FileHashes[k] = v
					}
				}
				stepCopy.Evidence.HistoricalVerifications[hvIdx] = hvCopy
			}
		}
		if s.Checkpoint != nil {
			ckptCopy := *s.Checkpoint
			if s.Checkpoint.IgnoredBlobs != nil {
				ckptCopy.IgnoredBlobs = make(map[string]PreservedBlob, len(s.Checkpoint.IgnoredBlobs))
				for k, v := range s.Checkpoint.IgnoredBlobs {
					ckptCopy.IgnoredBlobs[k] = v
				}
			}
			if s.Checkpoint.FileHashes != nil {
				ckptCopy.FileHashes = make(map[string]string, len(s.Checkpoint.FileHashes))
				for k, v := range s.Checkpoint.FileHashes {
					ckptCopy.FileHashes[k] = v
				}
			}
			if s.Checkpoint.UntrackedFiles != nil {
				ckptCopy.UntrackedFiles = append([]string(nil), s.Checkpoint.UntrackedFiles...)
			}
			stepCopy.Checkpoint = &ckptCopy
		}
		if s.Progress != nil {
			progCopy := *s.Progress
			if s.Progress.RearmAudits != nil {
				progCopy.RearmAudits = append([]StallRearmAuditRecord(nil), s.Progress.RearmAudits...)
			}
			if s.Progress.RecentAssessmentIDs != nil {
				progCopy.RecentAssessmentIDs = append([]string(nil), s.Progress.RecentAssessmentIDs...)
			}
			if s.Progress.History != nil {
				progCopy.History = s.Progress.History.Clone()
			}
			stepCopy.Progress = &progCopy
		}
		out[i] = stepCopy
	}
	return out
}

// Clone creates a deep copy of PersistentTask to isolate memory changes.
func (t *PersistentTask) Clone() *PersistentTask {
	if t == nil {
		return nil
	}
	cp := *t

	if t.Usage.ToolCallCounts != nil {
		cp.Usage.ToolCallCounts = make(map[string]int, len(t.Usage.ToolCallCounts))
		for k, v := range t.Usage.ToolCallCounts {
			cp.Usage.ToolCallCounts[k] = v
		}
	}

	if t.Steps != nil {
		cp.Steps = clonePlanSteps(t.Steps)
	}

	if t.Runs != nil {
		cp.Runs = append([]TaskRunRecord(nil), t.Runs...)
	}

	if t.Steering != nil {
		cp.Steering = make([]SteeringRecord, len(t.Steering))
		for i, st := range t.Steering {
			stCopy := st
			if st.InjectedAt != nil {
				tCopy := *st.InjectedAt
				stCopy.InjectedAt = &tCopy
			}
			if st.AcknowledgedAt != nil {
				tCopy := *st.AcknowledgedAt
				stCopy.AcknowledgedAt = &tCopy
			}
			cp.Steering[i] = stCopy
		}
	}

	if t.PlanHistory != nil {
		cp.PlanHistory = make([]PlanRevision, len(t.PlanHistory))
		for i, rev := range t.PlanHistory {
			revCopy := rev
			if rev.Steps != nil {
				revCopy.Steps = clonePlanSteps(rev.Steps)
			}
			cp.PlanHistory[i] = revCopy
		}
	}

	if t.RepairHistory != nil {
		cp.RepairHistory = make([]RepairDecision, len(t.RepairHistory))
		for i, rd := range t.RepairHistory {
			rdCopy := rd
			if rd.Diagnosis.AffectedTargets != nil {
				rdCopy.Diagnosis.AffectedTargets = append([]string(nil), rd.Diagnosis.AffectedTargets...)
			}
			if rd.Diagnosis.DownstreamSteps != nil {
				rdCopy.Diagnosis.DownstreamSteps = append([]string(nil), rd.Diagnosis.DownstreamSteps...)
			}
			if rd.InsertedStepIDs != nil {
				rdCopy.InsertedStepIDs = append([]string(nil), rd.InsertedStepIDs...)
			}
			if rd.ReplacedStepIDs != nil {
				rdCopy.ReplacedStepIDs = append([]string(nil), rd.ReplacedStepIDs...)
			}
			if rd.TaintedStepIDs != nil {
				rdCopy.TaintedStepIDs = append([]string(nil), rd.TaintedStepIDs...)
			}
			cp.RepairHistory[i] = rdCopy
		}
	}

	if t.ActiveReservation != nil {
		resCopy := *t.ActiveReservation
		cp.ActiveReservation = &resCopy
	}

	if t.ActiveReservations != nil {
		cp.ActiveReservations = make(map[string]*TurnReservation, len(t.ActiveReservations))
		for k, res := range t.ActiveReservations {
			if res != nil {
				resCopy := *res
				cp.ActiveReservations[k] = &resCopy
			} else {
				cp.ActiveReservations[k] = nil
			}
		}
	}

	if t.UnknownTokenAudits != nil {
		cp.UnknownTokenAudits = append([]UnknownTokenAuditRecord(nil), t.UnknownTokenAudits...)
	}

	return &cp
}

// FindStep locates a PlanStep by ID.
func (t *PersistentTask) FindStep(id string) *PlanStep {
	for i := range t.Steps {
		if t.Steps[i].ID == id {
			return &t.Steps[i]
		}
	}
	return nil
}

// IsVerificationAuthorized reports whether cmd and args match the trusted
// verification command configured for this step. If no verification command
// is configured (s.Evidence.VerificationCmd is empty), it returns false.
func (s *PlanStep) IsVerificationAuthorized(cmd string, args []string) bool {
	if s == nil || len(s.Evidence.VerificationCmd) == 0 {
		return false
	}
	var expected []string
	for _, part := range s.Evidence.VerificationCmd {
		expected = append(expected, strings.Fields(part)...)
	}
	if len(expected) == 0 {
		return false
	}

	var actual []string
	if len(args) > 0 {
		for _, part := range args {
			actual = append(actual, strings.Fields(part)...)
		}
	} else if strings.TrimSpace(cmd) != "" {
		actual = strings.Fields(cmd)
	}
	if len(actual) == 0 {
		return false
	}

	if len(expected) != len(actual) {
		return false
	}
	for i := range expected {
		if expected[i] != actual[i] {
			return false
		}
	}
	return true
}

// ClearAttemptEvidence archives any prior completion or verification evidence for this step
// into HistoricalVerifications (bounded FIFO to MaxHistoricalVerifications) and resets
// attempt-specific evidence fields while preserving VerificationCmd, Discoveries, and history.
func (s *PlanStep) ClearAttemptEvidence(now time.Time, reason string) {
	if s == nil {
		return
	}

	if !s.Evidence.CompletedAt.IsZero() || (s.Evidence.ExecutedCmd != "" && s.Evidence.VerificationExit == 0) || len(s.Evidence.FileHashes) > 0 {
		var hashesCopy map[string]string
		if s.Evidence.FileHashes != nil {
			hashesCopy = make(map[string]string, len(s.Evidence.FileHashes))
			for k, v := range s.Evidence.FileHashes {
				hashesCopy[k] = v
			}
		}
		var cmdCopy []string
		if s.Evidence.VerificationCmd != nil {
			cmdCopy = append([]string(nil), s.Evidence.VerificationCmd...)
		}
		var argsCopy []string
		if s.Evidence.ExecutedArgs != nil {
			argsCopy = append([]string(nil), s.Evidence.ExecutedArgs...)
		}

		auditRecord := VerificationAuditRecord{
			CompletedAt:      s.Evidence.CompletedAt,
			InvalidatedAt:    now,
			InvalidReason:    reason,
			VerificationCmd:  cmdCopy,
			ExecutedCmd:      s.Evidence.ExecutedCmd,
			ExecutedArgs:     argsCopy,
			VerificationExit: s.Evidence.VerificationExit,
			VerificationOut:  s.Evidence.VerificationOut,
			FileHashes:       hashesCopy,
		}

		s.Evidence.HistoricalVerifications = append(
			append([]VerificationAuditRecord(nil), s.Evidence.HistoricalVerifications...),
			auditRecord,
		)
		if len(s.Evidence.HistoricalVerifications) > MaxHistoricalVerifications {
			s.Evidence.HistoricalVerifications = s.Evidence.HistoricalVerifications[len(s.Evidence.HistoricalVerifications)-MaxHistoricalVerifications:]
		}
	}

	s.Evidence.CompletedAt = time.Time{}
	s.Evidence.CommittedTreeHash = ""
	s.Evidence.FileHashes = nil
	s.Evidence.ExecutedCmd = ""
	s.Evidence.ExecutedArgs = nil
	s.Evidence.VerificationExit = -1
	s.Evidence.VerificationOut = ""
}

// RecordAssessment records an accepted progress assessment on the step, updating
// the stall streak, oscillation streak, and multi-turn evaluation history.
//
// Bounded Replay Protection:
// Assessment IDs are checked against the bounded 16-entry history (RecentAssessmentIDs).
// If assessmentID matches LastAssessmentID or any entry in RecentAssessmentIDs,
// the call is a no-op and returns (false, nil) without mutating streaks or history.
// Note: This provides bounded replay protection within the retained history window,
// not permanent exactly-once processing.
//
// Streak transition rules:
// - VerdictProgress: resets StallStreak to 0 and OscillationStreak to 0.
// - VerdictStalled: increments StallStreak by 1, resets OscillationStreak to 0.
// - VerdictOscillating: increments StallStreak by 1 and OscillationStreak by 1.
// - VerdictInconclusive: leaves both StallStreak and OscillationStreak unchanged.
func (s *PlanStep) RecordAssessment(
	assessmentID string,
	assessment ProgressAssessment,
	evidence TurnEvidence,
	evaluatedAt time.Time,
) (bool, error) {
	if s == nil {
		return false, errors.New("cannot record assessment on nil step")
	}

	// Validate assessment verdict
	switch assessment.Verdict {
	case VerdictProgress, VerdictStalled, VerdictOscillating, VerdictInconclusive:
		// Valid
	default:
		return false, fmt.Errorf("invalid assessment verdict: %q", assessment.Verdict)
	}

	if s.Progress == nil {
		s.Progress = &StepProgress{
			History: NewStepEvaluationHistory(),
		}
	}
	if s.Progress.History == nil {
		s.Progress.History = NewStepEvaluationHistory()
	}

	// Bounded idempotency check
	cleanID := strings.TrimSpace(assessmentID)
	if cleanID != "" {
		if s.Progress.LastAssessmentID == cleanID {
			return false, nil // duplicate replay
		}
		for _, id := range s.Progress.RecentAssessmentIDs {
			if id == cleanID {
				return false, nil // duplicate replay
			}
		}
	}

	// Terminal step check: completed or terminal steps must not accumulate stall streaks.
	// Evidence is committed to history for audit purposes, but streaks remain unchanged.
	isTerminal := (s.Status == StepComplete || s.Status == StepDone || s.Status == StepFailed || s.Status == StepSkipped || s.Status == StepCancelled)
	if isTerminal {
		s.Progress.LastVerdict = assessment.Verdict
		if assessment.Reason != "" {
			s.Progress.LastReason = fmt.Sprintf("terminal step (%s): streaks not accumulated; %s", s.Status, assessment.Reason)
		} else {
			s.Progress.LastReason = fmt.Sprintf("terminal step (%s): streaks not accumulated", s.Status)
		}
		s.Progress.LastEvaluatedAt = evaluatedAt
		if cleanID != "" {
			s.Progress.LastAssessmentID = cleanID
			s.Progress.RecentAssessmentIDs = append(s.Progress.RecentAssessmentIDs, cleanID)
			if len(s.Progress.RecentAssessmentIDs) > MaxRecentAssessments {
				s.Progress.RecentAssessmentIDs = s.Progress.RecentAssessmentIDs[len(s.Progress.RecentAssessmentIDs)-MaxRecentAssessments:]
			}
		}
		s.Progress.History.Apply(evidence, s.TargetFiles)
		return true, nil
	}

	// Apply streak and cumulative stall transitions
	switch assessment.Verdict {
	case VerdictProgress:
		s.Progress.StallStreak = 0
		s.Progress.OscillationStreak = 0
	case VerdictStalled:
		s.Progress.StallStreak++
		s.Progress.OscillationStreak = 0
		s.Progress.CumulativeStalls++
	case VerdictOscillating:
		s.Progress.StallStreak++
		s.Progress.OscillationStreak++
		s.Progress.CumulativeStalls++
	case VerdictInconclusive:
		if assessment.ResetStallStreak {
			s.Progress.StallStreak = 0
			s.Progress.OscillationStreak = 0
		}
		// Neither streak nor cumulative stalls change
	}

	// Update assessment metadata
	s.Progress.LastVerdict = assessment.Verdict
	s.Progress.LastReason = assessment.Reason
	s.Progress.LastEvaluatedAt = evaluatedAt
	if cleanID != "" {
		s.Progress.LastAssessmentID = cleanID
		s.Progress.RecentAssessmentIDs = append(s.Progress.RecentAssessmentIDs, cleanID)
		if len(s.Progress.RecentAssessmentIDs) > MaxRecentAssessments {
			s.Progress.RecentAssessmentIDs = s.Progress.RecentAssessmentIDs[len(s.Progress.RecentAssessmentIDs)-MaxRecentAssessments:]
		}
	}

	// Commit evidence to step history
	s.Progress.History.Apply(evidence, s.TargetFiles)

	return true, nil
}

// RecordStepAssessment updates progress and stall tracking for the specified step ID.
func (t *PersistentTask) RecordStepAssessment(
	stepID, assessmentID string,
	assessment ProgressAssessment,
	evidence TurnEvidence,
	evaluatedAt time.Time,
) (bool, error) {
	if t == nil {
		return false, errors.New("cannot record assessment on nil task")
	}
	step := t.FindStep(stepID)
	if step == nil {
		return false, fmt.Errorf("step %q not found in task %s", stepID, t.ID)
	}
	applied, err := step.RecordAssessment(assessmentID, assessment, evidence, evaluatedAt)
	if err != nil {
		return false, err
	}
	if applied {
		t.UpdatedAt = evaluatedAt
	}
	return applied, nil
}

// SettleAbandonedRun reconciles any active turn reservation and marks an open
// run record as interrupted when a worker run is abandoned or crashes.
func (t *PersistentTask) SettleAbandonedRun(runID, reason string, exitCode int, now time.Time) bool {
	if t == nil || strings.TrimSpace(runID) == "" {
		return false
	}

	res, hasRes := t.ActiveReservations[runID]
	if res == nil && t.ActiveReservation != nil && t.ActiveReservation.RunID == runID {
		res = t.ActiveReservation
	}

	changed := false
	if res != nil {
		if !res.Reconciled {
			t.Usage.UnknownTokens = true
			t.Usage.UnmeteredIterations++
			for i := range t.Runs {
				if t.Runs[i].RunID == runID {
					t.Runs[i].TokensUnknown = true
					break
				}
			}
		}
		if hasRes {
			delete(t.ActiveReservations, runID)
		}
		if t.ActiveReservation != nil && t.ActiveReservation.RunID == runID {
			t.ActiveReservation = nil
		}
		changed = true
	}

	for i := range t.Runs {
		if t.Runs[i].RunID == runID && t.Runs[i].CompletedAt.IsZero() {
			t.Runs[i].CompletedAt = now
			t.Runs[i].Outcome = RunInterrupted
			if exitCode == 0 {
				exitCode = ExitTerminal
			}
			t.Runs[i].ExitCode = exitCode
			if t.Runs[i].Duration == 0 {
				t.Runs[i].Duration = now.Sub(t.Runs[i].StartedAt)
			}
			if t.Runs[i].Summary == "" && reason != "" {
				t.Runs[i].Summary = reason
			}
			changed = true
			break
		}
	}

	return changed
}

// -------------------------------------------------------------------------
// Atomic File-Write Transactions & Durable Recovery Records
// -------------------------------------------------------------------------

// TxState defines the state of a file-write transaction.
type TxState string

const (
	TxPending   TxState = "pending"
	TxStaged    TxState = "staged"
	TxCommitted TxState = "committed"
	TxAborted   TxState = "aborted"
)

// WriteTransaction records intent and pre-state before any disk write.
type WriteTransaction struct {
	TxID          string      `json:"tx_id"`
	StepID        string      `json:"step_id"`
	RunID         string      `json:"run_id"`
	Path          string      `json:"path"`             // Relative to workspace
	Action        string      `json:"action,omitempty"` // "write", "create", "modify", "delete"
	ExistedBefore bool        `json:"existed_before"`   // Whether file existed before tx
	PreSHA256     string      `json:"pre_sha256,omitempty"`
	PreMode       os.FileMode `json:"pre_mode,omitempty"`
	TargetSHA256  string      `json:"target_sha256,omitempty"` // Expected SHA256 of completed write
	TargetBytes   int64       `json:"target_bytes,omitempty"`
	StagingRel    string      `json:"staging_rel,omitempty"` // Path in .forcefield/tasks/<id>/staging/<tx_id>.tmp
	State         TxState     `json:"state"`
	CreatedAt     time.Time   `json:"created_at"`
}

// DurableRecoveryRecord logs an automatic or operator-supervised recovery action.
type DurableRecoveryRecord struct {
	RecoveryID string    `json:"recovery_id"`
	RunID      string    `json:"run_id"`
	StepID     string    `json:"step_id,omitempty"`
	TxID       string    `json:"tx_id,omitempty"`
	Action     string    `json:"action"` // e.g. "reconciled_write", "cleaned_uncommitted", "quarantined_conflict"
	TargetPath string    `json:"target_path,omitempty"`
	Outcome    string    `json:"outcome"`
	Timestamp  time.Time `json:"timestamp"`
	Details    string    `json:"details,omitempty"`
}

// LockDiagnostic is stored inside .forcefield/tasks/<task-id>.lock purely for diagnostics.
type LockDiagnostic struct {
	PID              int       `json:"pid"`
	Hostname         string    `json:"hostname"`
	AcquiredAt       time.Time `json:"acquired_at"`
	RunID            string    `json:"run_id"`
	WorkerID         string    `json:"worker_id,omitempty"`
	WorkerInstanceID string    `json:"worker_instance_id,omitempty"`
	AssignmentID     string    `json:"assignment_id,omitempty"`
	WorkerEpoch      int64     `json:"worker_epoch,omitempty"`
}
