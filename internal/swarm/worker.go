package swarm

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"forcefield/internal/providers"
	"forcefield/internal/runtime"
	"forcefield/internal/task"
)

// RuntimeFactory creates an isolated, configured runtime instance for a worker.
type RuntimeFactory func(agentType string) (*runtime.Runtime, error)

// Worker executes an assigned plan step on behalf of the swarm.
type Worker struct {
	WorkerID         string
	WorkerInstanceID string
	WorkerEpoch      int64
	AssignmentID     string
	AgentType        string
	Store            *Store
	WorkspaceDir     string
	RuntimeFactory   RuntimeFactory
	Config           SwarmConfig
}

// WithIdentity binds lease-scoped instance identity and assignment metadata to the worker.
func (w *Worker) WithIdentity(workerInstanceID string, workerEpoch int64, assignmentID string) *Worker {
	if w == nil {
		return nil
	}
	w.WorkerInstanceID = workerInstanceID
	w.WorkerEpoch = workerEpoch
	w.AssignmentID = assignmentID
	return w
}

// NewWorker initializes an isolated Worker instance.
func NewWorker(
	workerID string,
	agentType string,
	store *Store,
	wsDir string,
	factory RuntimeFactory,
	cfg SwarmConfig,
) *Worker {
	if agentType == "" {
		agentType = cfg.DefaultAgent
	}
	if agentType == "" {
		agentType = "coding"
	}
	return &Worker{
		WorkerID:       workerID,
		AgentType:      agentType,
		Store:          store,
		WorkspaceDir:   wsDir,
		RuntimeFactory: factory,
		Config:         cfg,
	}
}

// BuildStepPrompt constructs a structured prompt injecting step objectives, target boundaries,
// and upstream dependency discoveries for cross-agent context handoff.
func (w *Worker) BuildStepPrompt(pt *task.PersistentTask, step *task.PlanStep) string {
	return buildStepPrompt(pt, step)
}

func buildStepPrompt(pt *task.PersistentTask, step *task.PlanStep) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Swarm Worker Task Assignment: %s (Step %s)\n\n", step.Title, step.ID)
	fmt.Fprintf(&b, "**Objective:** %s\n", pt.Objective)
	fmt.Fprintf(&b, "**Intent:** %s\n", step.Intent)
	if step.Description != "" {
		fmt.Fprintf(&b, "**Description:** %s\n", step.Description)
	}

	if len(step.TargetFiles) > 0 {
		fmt.Fprintf(&b, "\n**Declared Target Files:**\n")
		for _, f := range step.TargetFiles {
			fmt.Fprintf(&b, "- `%s`\n", f)
		}
	} else if step.DynamicTargets {
		fmt.Fprintf(&b, "\n**Target Scope:** Dynamic target bootstrap mode enabled. Explore repository minimally and declare/modify targets.\n")
	}

	if len(step.Evidence.VerificationCmd) > 0 {
		fmt.Fprintf(&b, "\n**Authorized Verification Command:** `%s`\n", strings.Join(step.Evidence.VerificationCmd, " "))
	}

	// Cross-Agent Result Handoff: inject upstream discoveries and artifact baselines
	hasUpstream := false
	for _, depID := range step.Dependencies {
		dep := pt.FindStep(depID)
		if dep == nil {
			continue
		}
		if !hasUpstream {
			fmt.Fprintf(&b, "\n### Upstream Prerequisite Discoveries & Evidence:\n")
			hasUpstream = true
		}
		fmt.Fprintf(&b, "- **Prerequisite %s (%s):**\n", dep.ID, dep.Title)
		if len(dep.Evidence.Discoveries) > 0 {
			for _, disc := range dep.Evidence.Discoveries {
				fmt.Fprintf(&b, "  - Discovery: %s\n", disc)
			}
		}
		if len(dep.Evidence.FileHashes) > 0 {
			for fPath := range dep.Evidence.FileHashes {
				fmt.Fprintf(&b, "  - Verified Artifact: `%s`\n", fPath)
			}
		}
	}

	fmt.Fprintf(&b, "\nExecute this assigned unit of work thoroughly, verify your changes, and conclude when complete.\n")
	return b.String()
}

// Execute runs the step execution loop with heartbeat maintenance and atomic settlement.
func (w *Worker) Execute(ctx context.Context, pt *task.PersistentTask, step *task.PlanStep, lease *task.WorkerLease) (*task.PlanStep, error) {
	res, err := w.ExecuteUnit(ctx, pt, step, lease)
	if err != nil {
		if lease != nil && lease.IsValid() {
			if _, _, releaseErr := w.Store.ReleaseStepWithResult(context.Background(), lease, res); releaseErr != nil {
				return nil, errors.Join(err, fmt.Errorf("worker %s releasing step: %w", w.WorkerID, releaseErr))
			}
		}
		return nil, err
	}
	updatedTask, _, releaseErr := w.Store.ReleaseStepWithResult(context.Background(), lease, res)
	if releaseErr != nil {
		return nil, fmt.Errorf("worker %s releasing step: %w", w.WorkerID, releaseErr)
	}
	if updatedTask == nil {
		return nil, nil
	}

	return updatedTask.FindStep(step.ID), nil
}

// ExecuteUnit runs the step execution loop, drives the model runtime, monitors evidence,
// and returns the determined ExecutionResult without releasing the worker lease.
func (w *Worker) ExecuteUnit(ctx context.Context, pt *task.PersistentTask, step *task.PlanStep, lease *task.WorkerLease) (ExecutionResult, error) {
	if lease == nil || !lease.IsValid() {
		return ExecutionResult{
			StepOutcome: StepOutcomeFailed,
			Cause:       CauseInvalidLease,
			StepStatus:  task.StepFailed,
			ErrReason:   "valid worker lease required",
		}, fmt.Errorf("worker %s: valid worker lease required to execute step %s", w.WorkerID, step.ID)
	}

	// 1. Start background heartbeat loop
	hbCtx, cancelHB := context.WithCancel(ctx)
	var hbWg sync.WaitGroup
	hbWg.Add(1)
	go func() {
		defer hbWg.Done()
		interval := w.Config.HeartbeatInterval
		if interval <= 0 {
			interval = 5 * time.Second
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		for {
			select {
			case <-hbCtx.Done():
				return
			case <-ticker.C:
				_ = w.Store.Heartbeat(context.Background(), pt.ID, w.WorkerID)
			}
		}
	}()
	defer func() {
		cancelHB()
		hbWg.Wait()
	}()

	// 2. Instantiate isolated runtime for this worker's specialized agent
	rt, err := w.RuntimeFactory(w.AgentType)
	if err != nil {
		return classifyExecutionError(ctx, pt, err), fmt.Errorf("worker %s creating runtime (%s): %w", w.WorkerID, w.AgentType, err)
	}

	// 3. Prepare task binding for runtime execution
	binding := runtime.TaskBinding{
		TaskID:           pt.ID,
		StepID:           step.ID,
		Store:            w.Store.TaskStore(),
		WorkspaceDir:     w.WorkspaceDir,
		WorkerLease:      lease,
		RunID:            lease.RunID(),
		AssignmentID:     lease.AssignmentID(),
		WorkerInstanceID: lease.WorkerInstanceID(),
		WorkerEpoch:      lease.WorkerEpoch(),
	}
	stepCtx := runtime.WithTaskBinding(ctx, binding)

	// 4. Build prompt and invoke StreamChat
	prompt := w.BuildStepPrompt(pt, step)
	msgs := []providers.Message{
		{
			Role:    providers.UserRole,
			Content: prompt,
		},
	}

	events, err := rt.StreamChat(stepCtx, msgs)
	if err != nil {
		return classifyExecutionError(ctx, pt, err), fmt.Errorf("worker %s StreamChat failed: %w", w.WorkerID, err)
	}

	// 5. Drain events and monitor for errors or cancellations
	var finalErr error
	for ev := range events {
		switch ev.Type {
		case runtime.EventError:
			if ev.Err != nil {
				finalErr = ev.Err
			}
		case runtime.EventCancelled:
			if ev.Err != nil {
				finalErr = ev.Err
			} else if finalErr == nil {
				if cause := context.Cause(stepCtx); cause != nil {
					finalErr = cause
				} else if cause := context.Cause(ctx); cause != nil {
					finalErr = cause
				} else {
					finalErr = context.Canceled
				}
			}
		}
	}
	if finalErr == nil {
		if err := ctx.Err(); err != nil {
			if cause := context.Cause(ctx); cause != nil {
				finalErr = cause
			} else {
				finalErr = err
			}
		} else if err := stepCtx.Err(); err != nil {
			if cause := context.Cause(stepCtx); cause != nil {
				finalErr = cause
			} else {
				finalErr = err
			}
		}
	}

	// 6. Inspect step state on disk to determine actual outcome
	loadedTask, err := w.Store.TaskStore().Load(pt.ID)
	if err != nil {
		return classifyExecutionError(ctx, nil, err), fmt.Errorf("worker %s loading task after run: %w", w.WorkerID, err)
	}

	loadedStep := loadedTask.FindStep(step.ID)
	if loadedStep == nil {
		return ExecutionResult{
			StepOutcome: StepOutcomeFailed,
			Cause:       CauseRuntimeError,
			StepStatus:  task.StepFailed,
			ErrReason:   "step missing after run",
		}, fmt.Errorf("worker %s: step %s not found after run", w.WorkerID, step.ID)
	}

	errReason := ""
	if finalErr != nil {
		errReason = finalErr.Error()
	} else if loadedStep.Error != "" {
		errReason = loadedStep.Error
	}

	// If step status wasn't finalized on disk, determine outcome from finalErr and verification evidence.
	switch loadedStep.Status {
	case task.StepRunning:
		if finalErr != nil {
			return classifyExecutionError(ctx, loadedTask, finalErr), nil
		}
		if len(loadedStep.Evidence.VerificationCmd) > 0 && !isStepVerificationAuthorized(loadedStep) {
			return ExecutionResult{
				StepOutcome: StepOutcomeFailed,
				Cause:       CauseVerificationFailed,
				StepStatus:  task.StepFailed,
				ErrReason:   fmt.Sprintf("step %s ended without satisfying authorized verification evidence", step.ID),
			}, nil
		}
		return ExecutionResult{
			StepOutcome: StepOutcomeCompleted,
			Cause:       CauseCompleted,
			StepStatus:  task.StepComplete,
		}, nil

	case task.StepComplete:
		if finalErr == nil && len(loadedStep.Evidence.VerificationCmd) > 0 && !isStepVerificationAuthorized(loadedStep) {
			return ExecutionResult{
				StepOutcome: StepOutcomeFailed,
				Cause:       CauseVerificationFailed,
				StepStatus:  task.StepFailed,
				ErrReason:   fmt.Sprintf("step %s ended without satisfying authorized verification evidence", step.ID),
			}, nil
		}
		return ExecutionResult{
			StepOutcome: StepOutcomeCompleted,
			Cause:       CauseCompleted,
			StepStatus:  task.StepComplete,
		}, nil

	case task.StepBlocked:
		return ExecutionResult{
			StepOutcome: StepOutcomeBlocked,
			Cause:       CausePrerequisiteFailed,
			StepStatus:  task.StepBlocked,
			ErrReason:   errReason,
		}, nil

	case task.StepCancelled:
		if errReason == "" {
			errReason = "step execution cancelled by operator"
		}
		return ExecutionResult{
			StepOutcome: StepOutcomeCancelled,
			Cause:       CauseOperatorCancel,
			StepStatus:  task.StepCancelled,
			ErrReason:   errReason,
		}, nil

	case task.StepFailed:
		return ExecutionResult{
			StepOutcome: StepOutcomeFailed,
			Cause:       CauseRuntimeError,
			StepStatus:  task.StepFailed,
			ErrReason:   errReason,
		}, nil

	default:
		if finalErr != nil {
			return classifyExecutionError(ctx, loadedTask, finalErr), nil
		}
		return classifyExecutionError(ctx, loadedTask, fmt.Errorf("unexpected step status %q after run", loadedStep.Status)), nil
	}
}

func classifyExecutionError(ctx context.Context, loadedTask *task.PersistentTask, err error) ExecutionResult {
	var ctxCause error
	if ctx != nil {
		ctxCause = context.Cause(ctx)
	}

	if task.IsPauseRequested(ctx, err) {
		return ExecutionResult{
			StepOutcome: StepOutcomePaused,
			Cause:       CauseOperatorPause,
			StepStatus:  task.StepReady,
			ErrReason:   "step execution paused by operator",
		}
	}
	if errors.Is(err, ErrSwarmCancelled) || errors.Is(ctxCause, ErrSwarmCancelled) || task.IsCancelRequested(ctx, err) {
		return ExecutionResult{
			StepOutcome: StepOutcomeCancelled,
			Cause:       CauseOperatorCancel,
			StepStatus:  task.StepCancelled,
			ErrReason:   "step execution cancelled by operator",
		}
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctxCause, context.DeadlineExceeded) {
		reason := context.DeadlineExceeded.Error()
		if err != nil {
			reason = err.Error()
		}
		return ExecutionResult{
			StepOutcome: StepOutcomeFailed,
			Cause:       CauseTimeout,
			StepStatus:  task.StepFailed,
			ErrReason:   reason,
		}
	}
	if errors.Is(err, context.Canceled) || errors.Is(ctxCause, context.Canceled) {
		reason := context.Canceled.Error()
		if err != nil {
			reason = err.Error()
		}
		return ExecutionResult{
			StepOutcome: StepOutcomeFailed,
			Cause:       CauseContextCancelled,
			StepStatus:  task.StepFailed,
			ErrReason:   reason,
		}
	}
	if loadedTask != nil {
		if loadedTask.Status == task.TaskCancelled {
			return ExecutionResult{
				StepOutcome: StepOutcomeCancelled,
				Cause:       CauseOperatorCancel,
				StepStatus:  task.StepCancelled,
				ErrReason:   "step execution cancelled by operator",
			}
		}
		if loadedTask.Status == task.TaskPaused {
			return ExecutionResult{
				StepOutcome: StepOutcomePaused,
				Cause:       CauseOperatorPause,
				StepStatus:  task.StepReady,
				ErrReason:   "step execution paused by operator",
			}
		}
	}

	reason := "step execution failed"
	if err != nil {
		reason = err.Error()
	}
	return ExecutionResult{
		StepOutcome: StepOutcomeFailed,
		Cause:       CauseRuntimeError,
		StepStatus:  task.StepFailed,
		ErrReason:   reason,
	}
}
