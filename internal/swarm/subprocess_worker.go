package swarm

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"forcefield/internal/task"
	"forcefield/internal/worker"
)

const (
	defaultSubprocessHeartbeat = 5 * time.Second
	defaultSubprocessCancel    = 3 * time.Second
	defaultSubprocessShutdown  = 5 * time.Second
)

// SubprocessWorkerConfig configures a Swarm worker adapter backed by worker.Pool.
type SubprocessWorkerConfig struct {
	HeartbeatInterval time.Duration
	CancelGrace       time.Duration
	ShutdownGrace     time.Duration
	ParentBootNonce   string
	ProjectID         string
}

// SubprocessWorker executes an assigned plan step in an isolated worker subprocess
// via worker.Pool and worker.Client while preserving the 3-tier locking contract:
//   - Parent retains ownership of Tier 1 task state and Tier 2 execution lease.
//   - Caller holds and releases Tier 3 worker.Lease (commit-before-release).
type SubprocessWorker struct {
	WorkerID     string
	AgentType    string
	Store        *Store
	Pool         *worker.Pool
	WorkspaceDir string
	Config       SubprocessWorkerConfig
}

// NewSubprocessWorker constructs a SubprocessWorker adapter.
func NewSubprocessWorker(
	workerID string,
	agentType string,
	store *Store,
	pool *worker.Pool,
	wsDir string,
	cfg SubprocessWorkerConfig,
) *SubprocessWorker {
	if agentType == "" {
		agentType = "coding"
	}
	if cfg.HeartbeatInterval <= 0 {
		cfg.HeartbeatInterval = defaultSubprocessHeartbeat
	}
	if cfg.CancelGrace <= 0 {
		cfg.CancelGrace = defaultSubprocessCancel
	}
	if cfg.ShutdownGrace <= 0 {
		cfg.ShutdownGrace = defaultSubprocessShutdown
	}
	return &SubprocessWorker{
		WorkerID:     workerID,
		AgentType:    agentType,
		Store:        store,
		Pool:         pool,
		WorkspaceDir: wsDir,
		Config:       cfg,
	}
}

// ExecuteUnit runs the step in an isolated worker subprocess, drives ping-backed
// heartbeats, propagates cancellation via MsgCancel, retires the worker on exit,
// and returns the classified ExecutionResult without releasing lease.
func (w *SubprocessWorker) ExecuteUnit(ctx context.Context, pt *task.PersistentTask, step *task.PlanStep, lease *task.WorkerLease) (ExecutionResult, error) {
	if pt == nil || step == nil {
		return ExecutionResult{
			StepOutcome: StepOutcomeFailed,
			Cause:       CauseRuntimeError,
			StepStatus:  task.StepFailed,
			ErrReason:   "task and step are required",
		}, fmt.Errorf("subprocess worker %s: task and step are required", w.WorkerID)
	}
	if lease == nil || !lease.IsValid() {
		return ExecutionResult{
			StepOutcome: StepOutcomeFailed,
			Cause:       CauseInvalidLease,
			StepStatus:  task.StepFailed,
			ErrReason:   "valid worker lease required",
		}, fmt.Errorf("subprocess worker %s: valid worker lease required to execute step %s", w.WorkerID, step.ID)
	}
	if w.Pool == nil {
		return ExecutionResult{
			StepOutcome: StepOutcomeFailed,
			Cause:       CauseRuntimeError,
			StepStatus:  task.StepFailed,
			ErrReason:   "worker pool is required",
		}, fmt.Errorf("subprocess worker %s: worker pool is nil", w.WorkerID)
	}

	projectID := strings.TrimSpace(w.Config.ProjectID)
	if projectID == "" {
		projectID = pt.ID
	}
	parentNonce := strings.TrimSpace(w.Config.ParentBootNonce)
	if parentNonce == "" {
		generated, err := worker.NewBootNonce()
		if err != nil {
			return classifyExecutionError(ctx, pt, err), fmt.Errorf("subprocess worker %s: %w", w.WorkerID, err)
		}
		parentNonce = generated
	}

	fencing := worker.FencingHeader{
		ProjectID:        projectID,
		WorkerID:         w.WorkerID,
		WorkerInstanceID: lease.WorkerInstanceID(),
		WorkerEpoch:      lease.WorkerEpoch(),
		AssignmentID:     lease.AssignmentID(),
		RunID:            lease.RunID(),
		PID:              os.Getpid(),
		BootNonce:        parentNonce,
		ParentBootNonce:  parentNonce,
	}

	poolKey := fmt.Sprintf("%s:%s:%s", w.WorkerID, lease.AssignmentID(), step.ID)
	mw, err := w.Pool.Acquire(ctx, poolKey, fencing, worker.HelloPayload{
		AgentType:    w.AgentType,
		WorkspaceDir: w.WorkspaceDir,
	})
	if err != nil {
		return classifyExecutionError(ctx, pt, err), fmt.Errorf("subprocess worker %s acquire: %w", w.WorkerID, err)
	}

	// Wire parent-mediated persistence broker when a Swarm store is configured.
	// Register SetBrokerHandler(nil) BEFORE defer retireNow() so that LIFO
	// unwinding always finishes retiring the child (and serving any final
	// reconcile_usage / finish_run RPCs during ShutdownGrace) before clearing the
	// broker handler.
	if w.Store != nil && w.Store.TaskStore() != nil {
		mw.Client.SetBrokerHandler(NewTaskBrokerHandler(w.Store.TaskStore(), lease, pt.ID, step.ID))
		defer mw.Client.SetBrokerHandler(nil)
	}

	retireReason := "execution complete"
	retired := false
	retireNow := func() {
		if retired {
			return
		}
		retired = true
		shutCtx, cancel := context.WithTimeout(context.Background(), w.Config.ShutdownGrace)
		defer cancel()
		_ = w.Pool.Retire(shutCtx, poolKey, retireReason)
	}
	defer retireNow()

	// Start ping-backed heartbeat loop: only refresh store heartbeat when child answers Pong.
	hbCtx, cancelHB := context.WithCancel(ctx)
	var hbWg sync.WaitGroup
	hbWg.Add(1)
	go func() {
		defer hbWg.Done()
		ticker := time.NewTicker(w.Config.HeartbeatInterval)
		defer ticker.Stop()

		for {
			select {
			case <-hbCtx.Done():
				return
			case <-mw.Client.Done():
				return
			case <-ticker.C:
				pingTimeout := w.Config.HeartbeatInterval / 2
				if pingTimeout <= 0 || pingTimeout > 5*time.Second {
					pingTimeout = 2 * time.Second
				}
				pingCtx, cancelPing := context.WithTimeout(hbCtx, pingTimeout)
				_, pingErr := mw.Client.Ping(pingCtx, time.Now().Unix())
				cancelPing()
				if pingErr == nil && w.Store != nil {
					_ = w.Store.Heartbeat(context.Background(), pt.ID, w.WorkerID)
				}
			}
		}
	}()
	defer func() {
		cancelHB()
		hbWg.Wait()
	}()

	reqID := fmt.Sprintf("exec-%s-%s", lease.AssignmentID(), step.ID)
	execPayload := worker.ExecutePayload{
		StepID:       step.ID,
		Title:        step.Title,
		Description:  step.Description,
		Intent:       string(step.Intent),
		Prompt:       buildStepPrompt(pt, step),
		AgentType:    w.AgentType,
		WorkspaceDir: w.WorkspaceDir,
		TargetFiles:  append([]string(nil), step.TargetFiles...),
	}

	type execOutcome struct {
		res worker.ResultPayload
		err error
	}
	resCh := make(chan execOutcome, 1)
	execDone := make(chan struct{})
	execCtx, cancelExec := context.WithCancel(context.Background())
	defer cancelExec()

	go func() {
		defer close(execDone)
		res, execErr := mw.Client.ExecuteWithID(execCtx, reqID, execPayload)
		resCh <- execOutcome{res: res, err: execErr}
	}()

	select {
	case out := <-resCh:
		if out.err != nil {
			retireReason = "execution error"
			cancelHB()
			hbWg.Wait()
			// Wait for Retire (which waits for cmd.Wait() / mw.Done()) so stderr
			// from fast-exiting crashes is fully drained before reading it.
			retireNow()
			stderr := strings.TrimSpace(mw.Stderr())
			wrappedErr := out.err
			if stderr != "" {
				wrappedErr = fmt.Errorf("%w (stderr: %s)", out.err, stderr)
			}
			return classifyExecutionError(ctx, pt, wrappedErr), fmt.Errorf("subprocess worker %s execute step %s: %w", w.WorkerID, step.ID, wrappedErr)
		}
		return mapWorkerResult(ctx, pt, out.res), nil

	case <-ctx.Done():
		retireReason = "context cancelled"
		cancelCtx, cancelTimeout := context.WithTimeout(context.Background(), w.Config.CancelGrace)
		_ = mw.Client.Cancel(cancelCtx, reqID, contextCauseString(ctx))
		cancelTimeout()

		// Give the child a bounded grace window to acknowledge cancellation with MsgResult.
		waitTimer := time.NewTimer(w.Config.CancelGrace)
		defer waitTimer.Stop()
		select {
		case out := <-resCh:
			res := classifyExecutionError(ctx, pt, ctxError(ctx))
			if out.err != nil && res.ErrReason != "" {
				res.ErrReason = fmt.Sprintf("%s (worker err: %v)", res.ErrReason, out.err)
			} else if !out.res.Success && out.res.Error != "" && res.ErrReason != "" {
				res.ErrReason = fmt.Sprintf("%s (worker: %s)", res.ErrReason, out.res.Error)
			}
			return res, nil
		case <-waitTimer.C:
			cancelExec()
			retireNow()
			// Wait (bounded) for the ExecuteWithID goroutine to exit after
			// cancelling and retiring so cleanup never overlaps subsequent reuse.
			joinTimer := time.NewTimer(w.Config.CancelGrace)
			defer joinTimer.Stop()
			select {
			case <-execDone:
			case <-joinTimer.C:
			}
		}
		return classifyExecutionError(ctx, pt, ctxError(ctx)), nil
	}
}

func mapWorkerResult(ctx context.Context, pt *task.PersistentTask, res worker.ResultPayload) ExecutionResult {
	if res.Success {
		return ExecutionResult{
			StepOutcome: StepOutcomeCompleted,
			Cause:       CauseCompleted,
			StepStatus:  task.StepComplete,
		}
	}
	if ctx != nil && ctx.Err() != nil {
		return classifyExecutionError(ctx, pt, ctxError(ctx))
	}
	reason := strings.TrimSpace(res.Error)
	if reason == "" {
		reason = fmt.Sprintf("worker exited with code %d", res.ExitCode)
	}
	switch StepOutcome(res.Outcome) {
	case StepOutcomePaused:
		return ExecutionResult{
			StepOutcome: StepOutcomePaused,
			Cause:       CauseOperatorPause,
			StepStatus:  task.StepReady,
			ErrReason:   reason,
		}
	case StepOutcomeCancelled:
		return ExecutionResult{
			StepOutcome: StepOutcomeCancelled,
			Cause:       CauseOperatorCancel,
			StepStatus:  task.StepCancelled,
			ErrReason:   reason,
		}
	case StepOutcomeBlocked:
		cause := TerminationCause(res.Cause)
		if cause == "" {
			cause = CausePrerequisiteFailed
		}
		return ExecutionResult{
			StepOutcome: StepOutcomeBlocked,
			Cause:       cause,
			StepStatus:  task.StepBlocked,
			ErrReason:   reason,
		}
	default:
		cause := TerminationCause(res.Cause)
		if cause == "" {
			cause = CauseRuntimeError
		}
		return ExecutionResult{
			StepOutcome: StepOutcomeFailed,
			Cause:       cause,
			StepStatus:  task.StepFailed,
			ErrReason:   reason,
		}
	}
}

func ctxError(ctx context.Context) error {
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	return ctx.Err()
}

func contextCauseString(ctx context.Context) string {
	if err := ctxError(ctx); err != nil {
		return err.Error()
	}
	return "cancelled"
}
