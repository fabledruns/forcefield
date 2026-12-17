package swarm

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"forcefield/internal/recovery"
	"forcefield/internal/task"
	"forcefield/internal/worker"
)

type stepExecutor interface {
	ExecuteUnit(ctx context.Context, pt *task.PersistentTask, step *task.PlanStep, lease *task.WorkerLease) (ExecutionResult, error)
}

// Orchestrator coordinates multi-agent swarm execution across a dependency-aware project DAG.
type Orchestrator struct {
	store          *Store
	conflict       *ConflictDetector
	integration    *IntegrationValidator
	runtimeFactory RuntimeFactory
	subprocessPool *worker.Pool
	subprocessCfg  SubprocessWorkerConfig
	workspaceDir   string
	config         SwarmConfig

	mu      sync.Mutex
	wakeups map[string]chan struct{}
}

// WithSubprocessPool configures the orchestrator to execute steps in isolated
// worker subprocesses managed by pool instead of in-process goroutines.
func (o *Orchestrator) WithSubprocessPool(pool *worker.Pool, cfg SubprocessWorkerConfig) *Orchestrator {
	o.subprocessPool = pool
	o.subprocessCfg = cfg
	return o
}

// NewOrchestrator creates a new Project Orchestrator instance.
func NewOrchestrator(
	store *Store,
	wsDir string,
	factory RuntimeFactory,
	cfg SwarmConfig,
) *Orchestrator {
	cfg = cfg.Normalize()
	return &Orchestrator{
		store:          store,
		conflict:       NewConflictDetector(),
		integration:    NewIntegrationValidator(wsDir),
		runtimeFactory: factory,
		workspaceDir:   wsDir,
		config:         cfg,
		wakeups:        make(map[string]chan struct{}),
	}
}

func (o *Orchestrator) registerWakeup(projectID string) (<-chan struct{}, func()) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.wakeups == nil {
		o.wakeups = make(map[string]chan struct{})
	}
	ch := make(chan struct{}, 1)
	o.wakeups[projectID] = ch
	cleanup := func() {
		o.mu.Lock()
		defer o.mu.Unlock()
		if o.wakeups[projectID] == ch {
			delete(o.wakeups, projectID)
		}
	}
	return ch, cleanup
}

func (o *Orchestrator) wakeProject(projectID string) {
	o.mu.Lock()
	ch := o.wakeups[projectID]
	o.mu.Unlock()
	if ch != nil {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

type releaseStage int

const (
	releaseStageExecutionFinished releaseStage = iota
	releaseStageQueued
	releaseStageInFlight
	releaseStageCommitted
)

type releaseEntry struct {
	req   StepReleaseRequest
	stage releaseStage
}

// releaseCoordinator provides an unbounded, thread-safe queue and two-phase
// batch commit/requeue lifecycle for worker step release requests.
type releaseCoordinator struct {
	mu       sync.Mutex
	notifyCh chan struct{}
	queued   []releaseEntry
	inFlight []releaseEntry
}

func newReleaseCoordinator() *releaseCoordinator {
	return &releaseCoordinator{
		notifyCh: make(chan struct{}, 1),
	}
}

func (c *releaseCoordinator) Enqueue(req StepReleaseRequest) {
	entry := releaseEntry{
		req:   req,
		stage: releaseStageExecutionFinished,
	}
	entry.stage = releaseStageQueued

	c.mu.Lock()
	c.queued = append(c.queued, entry)
	c.mu.Unlock()

	select {
	case c.notifyCh <- struct{}{}:
	default:
	}
}

func (c *releaseCoordinator) HasUncommitted() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.queued) > 0 || len(c.inFlight) > 0
}

func (c *releaseCoordinator) HasQueued() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.queued) > 0
}

func (c *releaseCoordinator) BeginBatch() []StepReleaseRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.queued) == 0 && len(c.inFlight) == 0 {
		return nil
	}
	for i := range c.queued {
		c.queued[i].stage = releaseStageInFlight
	}
	c.inFlight = append(c.inFlight, c.queued...)
	c.queued = nil

	batch := make([]StepReleaseRequest, len(c.inFlight))
	for i, entry := range c.inFlight {
		batch[i] = entry.req
	}
	return batch
}

func (c *releaseCoordinator) CommitBatch(summary *BatchReleaseSummary) {
	c.mu.Lock()
	committed := c.inFlight
	for i := range committed {
		committed[i].stage = releaseStageCommitted
	}
	c.inFlight = nil
	c.mu.Unlock()

	if summary == nil {
		return
	}
	for i, res := range summary.Results {
		if res.Err != nil && i < len(committed) && committed[i].req.Lease != nil && committed[i].req.Lease.IsValid() {
			_ = committed[i].req.Lease.Release()
		}
	}
}

func (c *releaseCoordinator) RequeueBatch() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.inFlight) == 0 {
		return
	}
	for i := range c.inFlight {
		c.inFlight[i].stage = releaseStageQueued
	}
	c.queued = append(c.inFlight, c.queued...)
	c.inFlight = nil
}

func (c *releaseCoordinator) DrainAll() []StepReleaseRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	total := len(c.inFlight) + len(c.queued)
	if total == 0 {
		return nil
	}
	remaining := make([]StepReleaseRequest, 0, total)
	for _, entry := range c.inFlight {
		remaining = append(remaining, entry.req)
	}
	for _, entry := range c.queued {
		remaining = append(remaining, entry.req)
	}
	c.inFlight = nil
	c.queued = nil
	return remaining
}

// Decompose creates a well-formed DAG for an objective with specialized agent assignments.
func (o *Orchestrator) Decompose(title, objective string, verifyCmd []string) ([]task.PlanStep, error) {
	if title == "" {
		title = objective
	}
	if len(verifyCmd) == 0 {
		verifyCmd = []string{"go", "test", "./..."}
	}

	steps := []task.PlanStep{
		{
			ID:            "step-1",
			Title:         "Architecture and Interface Research",
			Description:   fmt.Sprintf("Survey workspace and establish specifications for: %s", title),
			Intent:        task.IntentResearch,
			Status:        task.StepReady,
			AssignedAgent: "research",
			MaxRetries:    o.config.MaxRetriesPerStep,
		},
		{
			ID:             "step-2",
			Title:          "Core Implementation",
			Description:    fmt.Sprintf("Implement code components for: %s", title),
			Intent:         task.IntentImplementation,
			Status:         task.StepPending,
			Dependencies:   []string{"step-1"},
			AssignedAgent:  "coding",
			DynamicTargets: true,
			MaxRetries:     o.config.MaxRetriesPerStep,
		},
		{
			ID:            "step-3",
			Title:         "Integration & Verification",
			Description:   fmt.Sprintf("Run complete test suite and verify integration for: %s", title),
			Intent:        task.IntentVerification,
			Status:        task.StepPending,
			Dependencies:  []string{"step-2"},
			AssignedAgent: "devops",
			Evidence: task.StepEvidence{
				VerificationCmd: verifyCmd,
			},
			MaxRetries: o.config.MaxRetriesPerStep,
		},
	}

	if err := task.ValidateDAG(steps); err != nil {
		return nil, fmt.Errorf("validating decomposed DAG: %w", err)
	}

	return steps, nil
}

// CreateProject initializes and persists a new swarm project with a decomposed DAG.
func (o *Orchestrator) CreateProject(ctx context.Context, id, title, objective string, steps []task.PlanStep) (*task.PersistentTask, *SwarmState, error) {
	if len(steps) == 0 {
		var err error
		steps, err = o.Decompose(title, objective, nil)
		if err != nil {
			return nil, nil, err
		}
	}

	// Ensure DAG readiness is calculated
	readySteps, err := task.RecalculateStepReadiness(steps)
	if err != nil {
		return nil, nil, err
	}

	var pt *task.PersistentTask
	if id != "" {
		pt = task.NewTaskWithID(id, title, objective)
	} else {
		pt = task.NewTask(title, objective)
	}
	pt.Steps = readySteps
	maxAttempts := o.config.MaxRetriesPerStep + 1
	if maxAttempts <= 1 {
		maxAttempts = 4
	}
	calculatedRuns := len(readySteps) * maxAttempts
	if calculatedRuns < 20 {
		calculatedRuns = 20
	}
	pt.Budget.MaxRuns = calculatedRuns
	pt.Budget.MaxTurnsPerRun = o.config.MaxTurnsPerStep

	swarmState := NewSwarmState(pt.ID, o.config.MaxConcurrency)

	if err := o.store.CreateProject(ctx, pt, swarmState); err != nil {
		return nil, nil, fmt.Errorf("creating swarm project: %w", err)
	}

	return pt, swarmState, nil
}

// Run executes the project orchestration loop with bounded concurrency and crash recovery.
func (o *Orchestrator) Run(ctx context.Context, projectID string) (exitCode int, retErr error) {
	orchestratorRunID := fmt.Sprintf("orch-%d", time.Now().UnixNano())

	// 1. Acquire exclusive Tier 2 Project Lease (only one orchestrator at a time)
	lease, err := o.store.taskStore.AcquireExecutionLease(ctx, projectID, orchestratorRunID, task.LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		return recovery.ExitNeedsHuman, fmt.Errorf("acquiring project orchestrator lease on %s: %w", projectID, err)
	}
	defer func() { _ = lease.Release() }()

	return o.runWithLease(ctx, projectID, lease)
}

func (o *Orchestrator) runWithLease(ctx context.Context, projectID string, _ *task.ExecutionLease) (exitCode int, retErr error) {
	wakeCh, unregisterWakeup := o.registerWakeup(projectID)
	defer unregisterWakeup()

	// 2. Reconcile any abandoned worker assignments from prior crashed sessions
	if _, recErr := o.store.ReconcileAbandoned(ctx, projectID, o.config.HeartbeatTimeout); recErr != nil && !errors.Is(recErr, ErrProjectNotFound) {
		return recovery.ExitNeedsHuman, fmt.Errorf("reconciling abandoned assignments on %s: %w", projectID, recErr)
	}

	activeWorkers := make(map[string]context.CancelCauseFunc)
	var activeMu sync.Mutex
	var workersWg sync.WaitGroup
	releases := newReleaseCoordinator()
	var exitCause error
	consecutiveReleaseFailures := 0

	pollTicker := time.NewTicker(200 * time.Millisecond)
	defer pollTicker.Stop()
	lastReconcile := time.Now()

	defer func() {
		cause := exitCause
		if cause == nil {
			cause = context.Canceled
		}
		activeMu.Lock()
		for _, cancel := range activeWorkers {
			cancel(cause)
		}
		activeMu.Unlock()
		workersWg.Wait()

		// Drain and commit any remaining uncommitted releases under single lock
		if remaining := releases.DrainAll(); len(remaining) > 0 {
			summary, drainErr := o.store.ReleaseStepsBatch(context.Background(), projectID, remaining)
			if drainErr != nil {
				for _, r := range remaining {
					if r.Lease != nil && r.Lease.IsValid() {
						_ = r.Lease.Release()
					}
				}
				exitCode = recovery.ExitNeedsHuman
				retErr = errors.Join(retErr, fmt.Errorf("draining remaining step releases: %w", drainErr))
			} else if summary != nil {
				for i, res := range summary.Results {
					if res.Err != nil && i < len(remaining) && remaining[i].Lease != nil && remaining[i].Lease.IsValid() {
						_ = remaining[i].Lease.Release()
					}
				}
			}
		}
	}()

	for {
		// Flush queued releases before re-evaluating DAG or checking exit state
		if releases.HasQueued() {
			batch := releases.BeginBatch()
			summary, relErr := o.store.ReleaseStepsBatch(context.Background(), projectID, batch)
			if relErr != nil {
				releases.RequeueBatch()
				consecutiveReleaseFailures++
				if consecutiveReleaseFailures >= 5 {
					return recovery.ExitNeedsHuman, fmt.Errorf("releasing step batch after %d consecutive failures: %w", consecutiveReleaseFailures, relErr)
				}
			} else {
				releases.CommitBatch(summary)
				consecutiveReleaseFailures = 0
			}
		}

		// Check context cancellation / operator pause
		if err := ctx.Err(); err != nil {
			if task.IsPauseRequested(ctx, err) {
				exitCause = task.ErrPauseRequested
				return o.syncPausedOnCancel(projectID)
			}
			if isOperatorCancel(ctx, err) {
				exitCause = ErrSwarmCancelled
				return o.syncCancelledOnCancel(projectID)
			}
			exitCause = context.Cause(ctx)
			return recovery.ExitNeedsHuman, err
		}

		// Re-evaluate task state under data lock
		pt, err := o.reloadAndAdvanceDAG(ctx, projectID)
		if err != nil {
			if task.IsPauseRequested(ctx, err) {
				exitCause = task.ErrPauseRequested
				return o.syncPausedOnCancel(projectID)
			}
			if isOperatorCancel(ctx, err) {
				exitCause = ErrSwarmCancelled
				return o.syncCancelledOnCancel(projectID)
			}
			if ctx.Err() != nil {
				exitCause = context.Cause(ctx)
				return recovery.ExitNeedsHuman, err
			}
			return 1, err
		}

		// Check external operator directives from persisted state
		swarmState, err := o.store.LoadSwarm(projectID)
		if err != nil {
			return 1, err
		}
		if pt.Status == task.TaskCancelled || swarmState.Status == SwarmCancelled {
			exitCause = ErrSwarmCancelled
			if swarmState.Status != SwarmCancelled || pt.Status != task.TaskCancelled {
				if syncErr := o.transitionProjectStatus(context.Background(), projectID, func(pt *task.PersistentTask, state *SwarmState) (bool, bool, error) {
					return applyCancelTransition(pt, state, "cancelled by operator")
				}); syncErr != nil {
					return recovery.ExitNeedsHuman, syncErr
				}
			}
			return recovery.ExitTerminal, fmt.Errorf("swarm project %s cancelled by operator", projectID)
		}
		if pt.Status == task.TaskPaused || swarmState.Status == SwarmPaused {
			exitCause = task.ErrPauseRequested
			if swarmState.Status != SwarmPaused || pt.Status != task.TaskPaused {
				if syncErr := o.transitionProjectStatus(context.Background(), projectID, func(pt *task.PersistentTask, state *SwarmState) (bool, bool, error) {
					return applyPauseTransition(pt, state, "paused by operator")
				}); syncErr != nil {
					return recovery.ExitNeedsHuman, syncErr
				}
			}
			return recovery.ExitPaused, nil
		}
		if pt.Status == task.TaskBlocked || swarmState.Status == SwarmBlocked {
			return recovery.ExitNeedsHuman, fmt.Errorf("swarm project %s is blocked", projectID)
		}

		// Check if project DAG is completely finished
		activeMu.Lock()
		hasActiveWorkers := len(activeWorkers) > 0
		activeMu.Unlock()

		complete, _ := task.IsDAGComplete(pt.Steps)
		if complete && !releases.HasUncommitted() && !hasActiveWorkers {
			// Seal swarm completion atomically under single Tier 1 lock
			if err := o.transitionProjectStatus(context.Background(), projectID, func(pt *task.PersistentTask, state *SwarmState) (bool, bool, error) {
				if pt.Status == task.TaskCancelled || state.Status == SwarmCancelled {
					return false, false, fmt.Errorf("cannot mark cancelled swarm project %s complete", projectID)
				}
				if pt.Status == task.TaskPaused || state.Status == SwarmPaused {
					return false, false, fmt.Errorf("cannot mark paused swarm project %s complete without explicit resume", projectID)
				}
				if pt.Status == task.TaskComplete && state.Status == SwarmComplete {
					return false, false, nil
				}
				pt.Status = task.TaskComplete
				state.Status = SwarmComplete
				return true, true, nil
			}); err != nil {
				return recovery.ExitNeedsHuman, fmt.Errorf("marking swarm project %s complete: %w", projectID, err)
			}
			return recovery.ExitOK, nil
		}

		// Collect currently active target files across running workers
		activeTargets := make(map[string]struct{})
		for _, s := range pt.Steps {
			if s.Status == task.StepRunning {
				for _, f := range s.TargetFiles {
					norm := normalizePath(f)
					if norm != "" && norm != "." {
						activeTargets[norm] = struct{}{}
					}
				}
			}
		}

		// Find candidate ready steps
		readySteps := make([]task.PlanStep, 0)
		for _, s := range pt.Steps {
			if s.Status == task.StepReady {
				readySteps = append(readySteps, s)
			}
		}

		activeMu.Lock()
		currentBusy := len(activeWorkers)
		availableSlots := o.config.MaxConcurrency - currentBusy
		activeMu.Unlock()

		// Filter non-conflicting steps up to available concurrency slots
		candidateSteps := o.conflict.FilterNonConflicting(readySteps, activeTargets, availableSlots)

		// Dispatch candidate steps to worker slots using atomic batch claim
		if len(candidateSteps) > 0 {
			requests := make([]StepClaimRequest, len(candidateSteps))
			candidateMap := make(map[string]task.PlanStep, len(candidateSteps))
			for i, step := range candidateSteps {
				agentType := step.AssignedAgent
				if agentType == "" {
					agentType = o.config.DefaultAgent
				}
				workerID := fmt.Sprintf("worker-%s-%s", agentType, step.ID)
				workerInstanceID := "winst-" + uuid.NewString()
				requests[i] = StepClaimRequest{
					StepID:           step.ID,
					WorkerID:         workerID,
					AgentType:        agentType,
					WorkerInstanceID: workerInstanceID,
				}
				candidateMap[step.ID] = step
			}

			summary, claimErr := o.store.ClaimStepsBatch(ctx, projectID, requests)
			if claimErr != nil {
				if errors.Is(claimErr, ErrProjectPaused) || errors.Is(claimErr, ErrProjectCancelled) {
					continue
				}
				if task.IsPauseRequested(ctx, claimErr) || isOperatorCancel(ctx, claimErr) || ctx.Err() != nil {
					continue
				}
				return recovery.ExitNeedsHuman, claimErr
			} else if summary != nil {
				for idx, res := range summary.Results {
					if res.Err != nil || res.Lease == nil {
						continue
					}
					step := candidateMap[res.StepID]
					workerID := res.WorkerID
					agentType := res.AgentType
					workerLease := res.Lease

					// Validate prerequisite hashes before executing
					if err := o.integration.ValidatePrerequisiteHashes(summary.Task, step); err != nil {
						_, _, relErr := o.store.ReleaseStepWithResult(context.Background(), workerLease, ExecutionResult{
							StepOutcome: StepOutcomeBlocked,
							Cause:       CausePrerequisiteFailed,
							StepStatus:  task.StepBlocked,
							ErrReason:   err.Error(),
						})
						if relErr != nil {
							releases.Enqueue(StepReleaseRequest{
								Lease:            workerLease,
								Outcome:          task.StepBlocked,
								StepOutcome:      StepOutcomeBlocked,
								Cause:            CausePrerequisiteFailed,
								ErrReason:        err.Error(),
								AssignmentID:     res.AssignmentID,
								WorkerInstanceID: res.WorkerInstanceID,
								WorkerEpoch:      res.WorkerEpoch,
							})
							for _, rem := range summary.Results[idx+1:] {
								if rem.Err != nil || rem.Lease == nil {
									continue
								}
								releases.Enqueue(StepReleaseRequest{
									Lease:            rem.Lease,
									Outcome:          task.StepReady,
									StepOutcome:      StepOutcomePaused,
									Cause:            CauseOperatorPause,
									ErrReason:        "orchestrator aborting dispatch batch after prerequisite release failure",
									AssignmentID:     rem.AssignmentID,
									WorkerInstanceID: rem.WorkerInstanceID,
									WorkerEpoch:      rem.WorkerEpoch,
								})
							}
							return recovery.ExitNeedsHuman, relErr
						}
						continue
					}

					workerKey := res.AssignmentID
					if workerKey == "" {
						workerKey = res.WorkerInstanceID
					}
					if workerKey == "" {
						workerKey = workerID
					}

					workerCtx, workerCancel := context.WithCancelCause(ctx)
					activeMu.Lock()
					activeWorkers[workerKey] = workerCancel
					activeMu.Unlock()

					var exec stepExecutor
					if o.subprocessPool != nil {
						subCfg := o.subprocessCfg
						if subCfg.ProjectID == "" {
							subCfg.ProjectID = projectID
						}
						if subCfg.HeartbeatInterval <= 0 {
							subCfg.HeartbeatInterval = o.config.HeartbeatInterval
						}
						exec = NewSubprocessWorker(workerID, agentType, o.store, o.subprocessPool, o.workspaceDir, subCfg)
					} else {
						exec = NewWorker(workerID, agentType, o.store, o.workspaceDir, o.runtimeFactory, o.config).
							WithIdentity(res.WorkerInstanceID, res.WorkerEpoch, res.AssignmentID)
					}
					stepCopy := step
					claimRes := res

					workersWg.Add(1)
					go func(w stepExecutor, s task.PlanStep, l *task.WorkerLease, cRes StepClaimResult, wKey string, wCtx context.Context, wCancel context.CancelCauseFunc) {
						var releaseReq StepReleaseRequest
						finished := false
						defer func() {
							if r := recover(); r != nil {
								releaseReq = StepReleaseRequest{
									Lease:            l,
									AssignmentID:     cRes.AssignmentID,
									WorkerInstanceID: cRes.WorkerInstanceID,
									WorkerEpoch:      cRes.WorkerEpoch,
									Outcome:          task.StepFailed,
									StepOutcome:      StepOutcomeFailed,
									Cause:            CauseRuntimeError,
									ErrReason:        fmt.Sprintf("worker panic: %v", r),
								}
							} else if !finished {
								releaseReq = StepReleaseRequest{
									Lease:            l,
									AssignmentID:     cRes.AssignmentID,
									WorkerInstanceID: cRes.WorkerInstanceID,
									WorkerEpoch:      cRes.WorkerEpoch,
									Outcome:          task.StepFailed,
									StepOutcome:      StepOutcomeFailed,
									Cause:            CauseRuntimeError,
									ErrReason:        "worker exited abnormally without producing a release result",
								}
							}
							releases.Enqueue(releaseReq)
							wCancel(nil)

							activeMu.Lock()
							delete(activeWorkers, wKey)
							activeMu.Unlock()
							workersWg.Done()
						}()

						// If this is an integration verification step, run the verification check
						if s.Intent == task.IntentVerification && len(s.Evidence.VerificationCmd) > 0 {
							checkRec, checkErr := o.integration.RunIntegrationCheck(wCtx, s.ID, s.Evidence.VerificationCmd)
							checkRec.AssignmentID = cRes.AssignmentID
							checkRec.WorkerInstanceID = cRes.WorkerInstanceID
							checkRec.WorkerEpoch = cRes.WorkerEpoch
							checkRec.Scope = IntegrationScopeAssignment
							checkRec.Generation = cRes.WorkerEpoch

							var stepOutcome StepOutcome
							var cause TerminationCause
							var stepStatus task.StepStatus
							var errReason string

							switch {
							case task.IsPauseRequested(wCtx, checkErr):
								stepOutcome = StepOutcomePaused
								cause = CauseOperatorPause
								stepStatus = task.StepReady
								errReason = "verification paused by operator"
							case errors.Is(checkErr, ErrSwarmCancelled) || errors.Is(context.Cause(wCtx), ErrSwarmCancelled) || task.IsCancelRequested(wCtx, checkErr):
								stepOutcome = StepOutcomeCancelled
								cause = CauseOperatorCancel
								stepStatus = task.StepCancelled
								errReason = "verification cancelled by operator"
							case errors.Is(checkErr, context.DeadlineExceeded) || (checkErr == nil && errors.Is(wCtx.Err(), context.DeadlineExceeded)):
								stepOutcome = StepOutcomeFailed
								cause = CauseTimeout
								stepStatus = task.StepFailed
								if checkErr != nil {
									errReason = fmt.Sprintf("integration verification timed out: %v", checkErr)
								} else {
									errReason = fmt.Sprintf("integration verification timed out: %v", wCtx.Err())
								}
								_ = o.store.RecordIntegration(context.Background(), projectID, checkRec)
							case errors.Is(checkErr, context.Canceled) || (checkErr == nil && errors.Is(wCtx.Err(), context.Canceled)):
								stepOutcome = StepOutcomeFailed
								cause = CauseContextCancelled
								stepStatus = task.StepFailed
								if checkErr != nil {
									errReason = fmt.Sprintf("integration verification cancelled: %v", checkErr)
								} else {
									errReason = fmt.Sprintf("integration verification cancelled: %v", wCtx.Err())
								}
							default:
								if recErr := o.store.RecordIntegration(context.Background(), projectID, checkRec); recErr != nil {
									stepOutcome = StepOutcomeFailed
									cause = CauseRuntimeError
									stepStatus = task.StepFailed
									errReason = fmt.Sprintf("recording integration check result: %v", recErr)
								} else if checkErr != nil || !checkRec.Passed {
									stepOutcome = StepOutcomeFailed
									cause = CauseVerificationFailed
									stepStatus = task.StepFailed
									if checkErr != nil {
										errReason = fmt.Sprintf("integration check execution failed: %v", checkErr)
									} else {
										errReason = fmt.Sprintf("integration verification failed (exit code %d)", checkRec.ExitCode)
									}
								} else {
									stepOutcome = StepOutcomeCompleted
									cause = CauseCompleted
									stepStatus = task.StepComplete
								}
							}

							releaseReq = StepReleaseRequest{
								Lease:            l,
								AssignmentID:     cRes.AssignmentID,
								WorkerInstanceID: cRes.WorkerInstanceID,
								WorkerEpoch:      cRes.WorkerEpoch,
								Outcome:          stepStatus,
								StepOutcome:      stepOutcome,
								Cause:            cause,
								ErrReason:        errReason,
							}
							finished = true
							return
						}

						execRes, execErr := w.ExecuteUnit(wCtx, summary.Task, &s, l)
						if execErr != nil && execRes.ErrReason == "" {
							execRes.ErrReason = execErr.Error()
						}
						releaseReq = StepReleaseRequest{
							Lease:            l,
							AssignmentID:     cRes.AssignmentID,
							WorkerInstanceID: cRes.WorkerInstanceID,
							WorkerEpoch:      cRes.WorkerEpoch,
							Outcome:          execRes.StepStatus,
							StepOutcome:      execRes.StepOutcome,
							Cause:            execRes.Cause,
							ErrReason:        execRes.ErrReason,
						}
						finished = true
					}(exec, stepCopy, workerLease, claimRes, workerKey, workerCtx, workerCancel)
				}
			}
		}

		// Check if any work can proceed or if project is stalled/blocked
		activeMu.Lock()
		busyCount := len(activeWorkers)
		activeMu.Unlock()

		if busyCount == 0 && len(readySteps) == 0 && !releases.HasUncommitted() {
			// No active workers, no uncommitted releases, and no ready steps, but DAG is incomplete: forward progress is impossible.
			_ = o.transitionProjectStatus(context.Background(), projectID, func(pt *task.PersistentTask, state *SwarmState) (bool, bool, error) {
				if pt.Status == task.TaskCancelled || state.Status == SwarmCancelled {
					return false, false, fmt.Errorf("cannot mark cancelled swarm project %s blocked", projectID)
				}
				if pt.Status == task.TaskPaused || state.Status == SwarmPaused {
					return false, false, fmt.Errorf("cannot mark paused swarm project %s blocked", projectID)
				}
				if pt.Status == task.TaskComplete || state.Status == SwarmComplete {
					return false, false, fmt.Errorf("cannot mark completed swarm project %s blocked", projectID)
				}
				if pt.Status == task.TaskBlocked && state.Status == SwarmBlocked {
					return false, false, nil
				}
				pt.Status = task.TaskBlocked
				state.Status = SwarmBlocked
				return true, true, nil
			})
			return recovery.ExitNeedsHuman, fmt.Errorf("swarm project %s blocked: DAG is incomplete but no steps are ready or executable", projectID)
		}

		// If releases are already queued, flush immediately or back off on repeated persistence failures
		if releases.HasQueued() {
			if consecutiveReleaseFailures == 0 {
				continue
			}
			backoff := time.Duration(consecutiveReleaseFailures) * 100 * time.Millisecond
			if backoff > time.Second {
				backoff = time.Second
			}
			timer := time.NewTimer(backoff)
			select {
			case <-timer.C:
				continue
			case <-ctx.Done():
				timer.Stop()
				err := ctx.Err()
				if task.IsPauseRequested(ctx, err) {
					exitCause = task.ErrPauseRequested
					return o.syncPausedOnCancel(projectID)
				}
				if isOperatorCancel(ctx, err) {
					exitCause = ErrSwarmCancelled
					return o.syncCancelledOnCancel(projectID)
				}
				exitCause = context.Cause(ctx)
				return recovery.ExitNeedsHuman, err
			}
		}

		// Wait for next event (worker release, operator wakeup, periodic poll/reconcile, or cancellation)
		select {
		case <-releases.notifyCh:
		case <-wakeCh:
		case <-pollTicker.C:
			if time.Since(lastReconcile) >= 2*time.Second {
				_, _ = o.store.ReconcileAbandoned(ctx, projectID, o.config.HeartbeatTimeout)
				lastReconcile = time.Now()
			}
		case <-ctx.Done():
			err := ctx.Err()
			if task.IsPauseRequested(ctx, err) {
				exitCause = task.ErrPauseRequested
				return o.syncPausedOnCancel(projectID)
			}
			if isOperatorCancel(ctx, err) {
				exitCause = ErrSwarmCancelled
				return o.syncCancelledOnCancel(projectID)
			}
			exitCause = context.Cause(ctx)
			return recovery.ExitNeedsHuman, err
		}
	}
}

func isOperatorCancel(ctx context.Context, err error) bool {
	return task.IsCancelRequested(ctx, err) ||
		errors.Is(err, ErrSwarmCancelled) ||
		(ctx != nil && (task.IsCancelRequested(ctx, context.Cause(ctx)) || errors.Is(context.Cause(ctx), ErrSwarmCancelled)))
}

func (o *Orchestrator) transitionProjectStatus(
	ctx context.Context,
	projectID string,
	fn func(pt *task.PersistentTask, state *SwarmState) (saveTask bool, saveSwarm bool, err error),
) error {
	lock, err := o.store.taskStore.AcquireLock(ctx, projectID, task.LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		return err
	}
	defer lock.Release()

	pt, err := o.store.taskStore.Load(projectID)
	if err != nil {
		return err
	}
	state, err := o.store.LoadSwarm(projectID)
	if err != nil {
		return err
	}

	origPt := pt.Clone()
	saveTask, saveSwarm, err := fn(pt, state)
	if err != nil {
		return err
	}
	if saveTask {
		if err := o.store.taskStore.Save(pt); err != nil {
			return err
		}
	}
	if saveSwarm {
		if err := o.store.SaveSwarm(state); err != nil {
			if saveTask {
				if rbErr := o.store.taskStore.Save(origPt); rbErr != nil {
					return errors.Join(err, fmt.Errorf("rolling back task state: %w", rbErr))
				}
			}
			return err
		}
	}
	return nil
}

func applyPauseTransition(pt *task.PersistentTask, state *SwarmState, reason string) (bool, bool, error) {
	if pt.Status == task.TaskComplete || pt.Status == task.TaskFailed || pt.Status == task.TaskCancelled ||
		state.Status == SwarmComplete || state.Status == SwarmFailed || state.Status == SwarmCancelled {
		return false, false, fmt.Errorf("%w: cannot pause terminal swarm project %s (task=%q, swarm=%q)", task.ErrTerminalTask, pt.ID, pt.Status, state.Status)
	}
	if pt.Status == task.TaskBlocked || state.Status == SwarmBlocked {
		return false, false, fmt.Errorf("cannot pause blocked swarm project %s: task is awaiting operator intervention", pt.ID)
	}

	targetRunID := pt.ActiveRunID
	if targetRunID == "" && len(pt.Runs) > 0 && pt.Runs[len(pt.Runs)-1].Outcome == task.RunInterrupted {
		targetRunID = pt.Runs[len(pt.Runs)-1].RunID
	}

	taskAlreadyPaused := pt.Status == task.TaskPaused && (targetRunID == "" || (len(pt.Runs) > 0 && pt.Runs[len(pt.Runs)-1].ExitCode == recovery.ExitPaused))
	if taskAlreadyPaused && state.Status == SwarmPaused {
		return false, false, nil
	}

	now := time.Now().UTC()
	saveSwarm := state.Status != SwarmPaused
	state.Status = SwarmPaused

	saveTask := !taskAlreadyPaused
	if saveTask {
		pt.Status = task.TaskPaused
		pt.UpdatedAt = now
		if targetRunID != "" {
			for i := range pt.Runs {
				if pt.Runs[i].RunID == targetRunID {
					if pt.Runs[i].CompletedAt.IsZero() {
						pt.Runs[i].CompletedAt = now
						if pt.Runs[i].Duration == 0 {
							pt.Runs[i].Duration = now.Sub(pt.Runs[i].StartedAt)
						}
					}
					pt.Runs[i].Outcome = task.RunInterrupted
					pt.Runs[i].ExitCode = recovery.ExitPaused
					pauseSummary := "task paused by operator"
					if trimmed := strings.TrimSpace(reason); trimmed != "" {
						pauseSummary = fmt.Sprintf("task paused by operator: %s", trimmed)
					}
					pt.Runs[i].Summary = pauseSummary
					break
				}
			}
			pt.ActiveRunID = ""
		}
	}
	return saveTask, saveSwarm, nil
}

func applyCancelTransition(pt *task.PersistentTask, state *SwarmState, reason string) (bool, bool, error) {
	if pt.Status == task.TaskComplete || state.Status == SwarmComplete {
		return false, false, fmt.Errorf("%w: cannot cancel completed swarm project %s", task.ErrTerminalTask, pt.ID)
	}
	if pt.Status == task.TaskCancelled && state.Status == SwarmCancelled {
		return false, false, nil
	}

	now := time.Now().UTC()
	saveSwarm := state.Status != SwarmCancelled
	state.Status = SwarmCancelled

	saveTask := pt.Status != task.TaskCancelled
	if saveTask {
		pt.Status = task.TaskCancelled
		pt.UpdatedAt = now
		if pt.ActiveRunID != "" {
			staleRunID := pt.ActiveRunID
			for i := range pt.Runs {
				if pt.Runs[i].RunID == staleRunID && pt.Runs[i].CompletedAt.IsZero() {
					pt.Runs[i].CompletedAt = now
					pt.Runs[i].Outcome = task.RunInterrupted
					pt.Runs[i].ExitCode = recovery.ExitTerminal
					if pt.Runs[i].Duration == 0 {
						pt.Runs[i].Duration = now.Sub(pt.Runs[i].StartedAt)
					}
					cancelSummary := "task cancelled by operator"
					if trimmed := strings.TrimSpace(reason); trimmed != "" {
						cancelSummary = fmt.Sprintf("task cancelled by operator: %s", trimmed)
					}
					pt.Runs[i].Summary = cancelSummary
					break
				}
			}
			pt.ActiveRunID = ""
		}
		if pt.ActiveStepID != "" {
			if st := pt.FindStep(pt.ActiveStepID); st != nil && (st.Status == task.StepRunning || st.Status == task.StepReady) {
				st.Status = task.StepSkipped
			}
		}
	}
	return saveTask, saveSwarm, nil
}

func (o *Orchestrator) syncPausedOnCancel(projectID string) (int, error) {
	if syncErr := o.transitionProjectStatus(context.Background(), projectID, func(pt *task.PersistentTask, state *SwarmState) (bool, bool, error) {
		return applyPauseTransition(pt, state, "paused by operator")
	}); syncErr != nil {
		return recovery.ExitNeedsHuman, syncErr
	}
	return recovery.ExitPaused, nil
}

func (o *Orchestrator) syncCancelledOnCancel(projectID string) (int, error) {
	if syncErr := o.transitionProjectStatus(context.Background(), projectID, func(pt *task.PersistentTask, state *SwarmState) (bool, bool, error) {
		return applyCancelTransition(pt, state, "cancelled by operator")
	}); syncErr != nil {
		return recovery.ExitNeedsHuman, syncErr
	}
	return recovery.ExitTerminal, fmt.Errorf("swarm project %s cancelled by operator", projectID)
}

func (o *Orchestrator) reloadAndAdvanceDAG(ctx context.Context, projectID string) (*task.PersistentTask, error) {
	lock, err := o.store.taskStore.AcquireLock(ctx, projectID, task.LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		return nil, err
	}
	defer lock.Release()

	pt, err := o.store.taskStore.Load(projectID)
	if err != nil {
		return nil, err
	}

	updatedSteps, err := task.RecalculateStepReadiness(pt.Steps)
	if err != nil {
		return nil, err
	}
	pt.Steps = updatedSteps
	if err := o.store.taskStore.Save(pt); err != nil {
		return nil, err
	}
	return pt, nil
}

func (o *Orchestrator) setSwarmStatus(projectID string, status SwarmStatus) error {
	lock, err := o.store.taskStore.AcquireLock(context.Background(), projectID, task.LockOptions{Timeout: 3 * time.Second})
	if err != nil {
		return err
	}
	defer lock.Release()

	state, err := o.store.LoadSwarm(projectID)
	if err != nil {
		return err
	}
	// Invariant: Operator cancellation is irreversible.
	if state.Status == SwarmCancelled && status != SwarmCancelled {
		return fmt.Errorf("cannot transition cancelled swarm project %s to %s", projectID, status)
	}
	// Invariant: Completed swarm is terminal success.
	if state.Status == SwarmComplete && status != SwarmComplete {
		return fmt.Errorf("cannot transition completed swarm project %s to %s", projectID, status)
	}
	// Invariant: Operator pause directive always wins over stale execution completion.
	if state.Status == SwarmPaused && status == SwarmComplete {
		return fmt.Errorf("cannot mark paused swarm project %s complete without explicit resume", projectID)
	}
	state.Status = status
	return o.store.SaveSwarm(state)
}

func (o *Orchestrator) setTaskStatus(projectID string, status task.TaskStatus) error {
	lock, err := o.store.taskStore.AcquireLock(context.Background(), projectID, task.LockOptions{Timeout: 3 * time.Second})
	if err != nil {
		return err
	}
	defer lock.Release()

	pt, err := o.store.taskStore.Load(projectID)
	if err != nil {
		return err
	}
	// Invariant: Operator cancellation is irreversible.
	if pt.Status == task.TaskCancelled && status != task.TaskCancelled {
		return fmt.Errorf("cannot transition cancelled task %s to %s", projectID, status)
	}
	// Invariant: Operator pause directive always wins over stale execution completion.
	if pt.Status == task.TaskPaused && status == task.TaskComplete {
		return fmt.Errorf("cannot mark paused task %s complete without explicit resume", projectID)
	}
	pt.Status = status
	return o.store.taskStore.Save(pt)
}

// Pause gracefully pauses a running swarm project.
func (o *Orchestrator) Pause(ctx context.Context, projectID, reason string) error {
	if reason == "" {
		reason = "paused by operator"
	}
	if err := o.transitionProjectStatus(ctx, projectID, func(pt *task.PersistentTask, state *SwarmState) (bool, bool, error) {
		return applyPauseTransition(pt, state, reason)
	}); err != nil {
		return err
	}
	o.wakeProject(projectID)
	return nil
}

// Cancel permanently cancels a swarm project.
func (o *Orchestrator) Cancel(ctx context.Context, projectID, reason string) error {
	if reason == "" {
		reason = "cancelled by operator"
	}
	if err := o.transitionProjectStatus(ctx, projectID, func(pt *task.PersistentTask, state *SwarmState) (bool, bool, error) {
		return applyCancelTransition(pt, state, reason)
	}); err != nil {
		return err
	}
	o.wakeProject(projectID)
	return nil
}

// Resume resumes execution of a paused or yielding swarm project.
func (o *Orchestrator) Resume(ctx context.Context, projectID string) (int, error) {
	orchestratorRunID := fmt.Sprintf("orch-%d", time.Now().UnixNano())
	lease, err := o.store.taskStore.AcquireExecutionLease(ctx, projectID, orchestratorRunID, task.LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		return recovery.ExitNeedsHuman, fmt.Errorf("acquiring project orchestrator lease on %s: %w", projectID, err)
	}
	defer func() { _ = lease.Release() }()

	lock, _, _, code, err := o.loadAndCheckResumable(ctx, projectID)
	if err != nil {
		return code, err
	}
	lock.Release()

	// Reconcile while still SwarmPaused so paused in-flight steps restore to StepReady without consuming retries.
	if _, recErr := o.store.ReconcileAbandoned(ctx, projectID, o.config.HeartbeatTimeout); recErr != nil {
		return 1, fmt.Errorf("reconciling abandoned assignments on resume: %w", recErr)
	}

	resumeCode := 1
	if err := o.transitionProjectStatus(ctx, projectID, func(pt *task.PersistentTask, state *SwarmState) (bool, bool, error) {
		if code, checkErr := checkResumable(projectID, pt, state); checkErr != nil {
			resumeCode = code
			return false, false, checkErr
		}
		state.Status = SwarmRunning
		pt.Status = task.TaskPending
		return true, true, nil
	}); err != nil {
		return resumeCode, err
	}

	return o.runWithLease(ctx, projectID, lease)
}

func checkResumable(projectID string, pt *task.PersistentTask, state *SwarmState) (int, error) {
	if pt.Status == task.TaskCancelled || state.Status == SwarmCancelled {
		return recovery.ExitTerminal, fmt.Errorf("swarm project %q is cancelled and cannot be resumed", projectID)
	}
	if pt.Status == task.TaskComplete || state.Status == SwarmComplete {
		return recovery.ExitOK, fmt.Errorf("swarm project %q is already complete", projectID)
	}
	if pt.Status == task.TaskBlocked || state.Status == SwarmBlocked {
		return recovery.ExitNeedsHuman, fmt.Errorf("swarm project %q is blocked; resolve blocked steps before resuming", projectID)
	}
	return 0, nil
}

func (o *Orchestrator) loadAndCheckResumable(ctx context.Context, projectID string) (*task.TaskLock, *task.PersistentTask, *SwarmState, int, error) {
	lock, err := o.store.taskStore.AcquireLock(ctx, projectID, task.LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		return nil, nil, nil, 1, err
	}
	pt, err := o.store.taskStore.Load(projectID)
	if err != nil {
		lock.Release()
		return nil, nil, nil, 1, err
	}
	state, err := o.store.LoadSwarm(projectID)
	if err != nil {
		lock.Release()
		return nil, nil, nil, 1, err
	}
	if code, err := checkResumable(projectID, pt, state); err != nil {
		lock.Release()
		return nil, nil, nil, code, err
	}
	return lock, pt, state, 0, nil
}

// RunIntegration executes an integration verification check for the project.
func (o *Orchestrator) RunIntegration(ctx context.Context, projectID string) (*IntegrationCheckRecord, error) {
	lock, err := o.store.taskStore.AcquireLock(ctx, projectID, task.LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		return nil, fmt.Errorf("acquiring lock for integration check: %w", err)
	}

	pt, err := o.store.taskStore.Load(projectID)
	if err != nil {
		lock.Release()
		return nil, fmt.Errorf("loading project task: %w", err)
	}
	state, err := o.store.LoadSwarm(projectID)
	if err != nil {
		lock.Release()
		return nil, fmt.Errorf("loading swarm state: %w", err)
	}
	gen := state.EvidenceGeneration

	var stepID string
	var cmd []string
	for _, s := range pt.Steps {
		if s.Intent == task.IntentVerification && len(s.Evidence.VerificationCmd) > 0 {
			stepID = s.ID
			cmd = append([]string(nil), s.Evidence.VerificationCmd...)
			break
		}
	}
	if len(cmd) == 0 {
		for _, s := range pt.Steps {
			if len(s.Evidence.VerificationCmd) > 0 {
				stepID = s.ID
				cmd = append([]string(nil), s.Evidence.VerificationCmd...)
				break
			}
		}
	}
	if len(cmd) == 0 {
		stepID = "integration"
		cmd = []string{"go", "test", "./..."}
	}
	lock.Release()

	rec, checkErr := o.integration.RunIntegrationCheck(ctx, stepID, cmd)
	rec.Scope = IntegrationScopeProject
	rec.AssignmentID = ""
	rec.WorkerEpoch = 0
	rec.Generation = gen

	lock, err = o.store.taskStore.AcquireLock(ctx, projectID, task.LockOptions{Timeout: 5 * time.Second})
	if err == nil {
		state, loadErr := o.store.LoadSwarm(projectID)
		if loadErr == nil {
			state.Integration = append(state.Integration, rec)
			_ = o.store.SaveSwarm(state)
		}
		lock.Release()
	}
	return &rec, checkErr
}
