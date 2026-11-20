package swarm

import (
	"context"
	"fmt"
	"sync"
	"time"

	"forcefield/internal/recovery"
	"forcefield/internal/task"
)

// Orchestrator coordinates multi-agent swarm execution across a dependency-aware project DAG.
type Orchestrator struct {
	store          *Store
	conflict       *ConflictDetector
	integration    *IntegrationValidator
	runtimeFactory RuntimeFactory
	workspaceDir   string
	config         SwarmConfig
}

// NewOrchestrator creates a new Project Orchestrator instance.
func NewOrchestrator(
	store *Store,
	wsDir string,
	factory RuntimeFactory,
	cfg SwarmConfig,
) *Orchestrator {
	if cfg.MaxConcurrency <= 0 {
		cfg.MaxConcurrency = 3
	}
	return &Orchestrator{
		store:          store,
		conflict:       NewConflictDetector(),
		integration:    NewIntegrationValidator(wsDir),
		runtimeFactory: factory,
		workspaceDir:   wsDir,
		config:         cfg,
	}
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
	pt.Budget.MaxRuns = 20
	pt.Budget.MaxTurnsPerRun = o.config.MaxTurnsPerStep

	swarmState := NewSwarmState(pt.ID, o.config.MaxConcurrency)

	if err := o.store.CreateProject(ctx, pt, swarmState); err != nil {
		return nil, nil, fmt.Errorf("creating swarm project: %w", err)
	}

	return pt, swarmState, nil
}

// Run executes the project orchestration loop with bounded concurrency and crash recovery.
func (o *Orchestrator) Run(ctx context.Context, projectID string) (int, error) {
	orchestratorRunID := fmt.Sprintf("orch-%d", time.Now().UnixNano())

	// 1. Acquire exclusive Tier 2 Project Lease (only one orchestrator at a time)
	lease, err := o.store.taskStore.AcquireExecutionLease(ctx, projectID, orchestratorRunID, task.LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		return recovery.ExitNeedsHuman, fmt.Errorf("acquiring project orchestrator lease on %s: %w", projectID, err)
	}
	defer func() { _ = lease.Release() }()

	// 2. Reconcile any abandoned worker assignments from prior crashed sessions
	_, _ = o.store.ReconcileAbandoned(ctx, projectID, o.config.HeartbeatTimeout)

	activeWorkers := make(map[string]context.CancelFunc)
	var activeMu sync.Mutex
	workerDone := make(chan string, 16)

	defer func() {
		activeMu.Lock()
		for _, cancel := range activeWorkers {
			cancel()
		}
		activeMu.Unlock()
	}()

	for {
		// Check context cancellation / operator pause
		if err := ctx.Err(); err != nil {
			if task.IsPauseRequested(ctx, err) {
				_ = o.setSwarmStatus(projectID, SwarmPaused)
				return recovery.ExitPaused, nil
			}
			return recovery.ExitNeedsHuman, err
		}

		// Re-evaluate task state under data lock
		pt, err := o.reloadAndAdvanceDAG(ctx, projectID)
		if err != nil {
			return 1, err
		}

		// Check external operator directives from persisted state
		swarmState, err := o.store.LoadSwarm(projectID)
		if err == nil {
			if pt.Status == task.TaskPaused || swarmState.Status == SwarmPaused {
				_ = o.setSwarmStatus(projectID, SwarmPaused)
				return recovery.ExitPaused, nil
			}
			if pt.Status == task.TaskCancelled || swarmState.Status == SwarmCancelled {
				_ = o.setSwarmStatus(projectID, SwarmCancelled)
				return recovery.ExitTerminal, fmt.Errorf("swarm project %s cancelled by operator", projectID)
			}
			if pt.Status == task.TaskBlocked || swarmState.Status == SwarmBlocked {
				return recovery.ExitNeedsHuman, fmt.Errorf("swarm project %s is blocked", projectID)
			}
		}

		// Check if project DAG is completely finished
		complete, _ := task.IsDAGComplete(pt.Steps)
		if complete {
			// Seal swarm completion
			_ = o.setSwarmStatus(projectID, SwarmComplete)
			_ = o.setTaskStatus(projectID, task.TaskComplete)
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

		// Dispatch candidate steps to worker slots
		for _, step := range candidateSteps {
			stepID := step.ID
			agentType := step.AssignedAgent
			if agentType == "" {
				agentType = o.config.DefaultAgent
			}
			workerID := fmt.Sprintf("worker-%s-%s", agentType, stepID)

			workerLease, _, _, claimErr := o.store.ClaimStep(ctx, projectID, stepID, workerID, agentType)
			if claimErr != nil {
				// Failed claim: another process or conflict, continue
				continue
			}

			// Validate prerequisite hashes before executing
			if err := o.integration.ValidatePrerequisiteHashes(pt, step); err != nil {
				_, _, _ = o.store.ReleaseStep(ctx, workerLease, task.StepBlocked, err.Error())
				continue
			}

			workerCtx, workerCancel := context.WithCancel(ctx)
			activeMu.Lock()
			activeWorkers[workerID] = workerCancel
			activeMu.Unlock()

			worker := NewWorker(workerID, agentType, o.store, o.workspaceDir, o.runtimeFactory, o.config)
			stepCopy := step

			go func(w *Worker, s task.PlanStep, l *task.WorkerLease) {
				defer func() {
					activeMu.Lock()
					delete(activeWorkers, w.WorkerID)
					activeMu.Unlock()
					workerDone <- w.WorkerID
				}()

				// If this is an integration verification step, run the verification check
				if s.Intent == task.IntentVerification && len(s.Evidence.VerificationCmd) > 0 {
					checkRec, checkErr := o.integration.RunIntegrationCheck(workerCtx, s.ID, s.Evidence.VerificationCmd)
					_ = o.store.RecordIntegration(context.Background(), projectID, checkRec)
					if checkErr == nil && checkRec.Passed {
						_, _, _ = o.store.ReleaseStep(context.Background(), l, task.StepComplete, "")
						return
					}
					failReason := fmt.Sprintf("integration verification failed (exit code %d)", checkRec.ExitCode)
					if checkErr != nil {
						failReason = fmt.Sprintf("integration check execution failed: %v", checkErr)
					}
					_, _, _ = o.store.ReleaseStep(context.Background(), l, task.StepFailed, failReason)
					return
				}

				_, _ = w.Execute(workerCtx, pt, &s, l)
			}(worker, stepCopy, workerLease)
		}

		// Check if any work can proceed or if project is stalled/blocked
		activeMu.Lock()
		busyCount := len(activeWorkers)
		activeMu.Unlock()

		if busyCount == 0 && len(readySteps) == 0 {
			// No active workers and no ready steps, but DAG is incomplete: forward progress is impossible.
			_ = o.setSwarmStatus(projectID, SwarmBlocked)
			_ = o.setTaskStatus(projectID, task.TaskBlocked)
			return recovery.ExitNeedsHuman, fmt.Errorf("swarm project %s blocked: DAG is incomplete but no steps are ready or executable", projectID)
		}

		// Wait for next event (worker finished, timeout, or cancellation)
		select {
		case <-workerDone:
			// Worker finished; immediately re-evaluate DAG in next iteration
		case <-time.After(2 * time.Second):
			// Periodic tick: check abandoned workers and rearm
			_, _ = o.store.ReconcileAbandoned(ctx, projectID, o.config.HeartbeatTimeout)
		case <-ctx.Done():
			if task.IsPauseRequested(ctx, ctx.Err()) {
				_ = o.setSwarmStatus(projectID, SwarmPaused)
				return recovery.ExitPaused, nil
			}
			return recovery.ExitNeedsHuman, ctx.Err()
		}
	}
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
	if err := o.setSwarmStatus(projectID, SwarmPaused); err != nil {
		return err
	}
	return o.store.taskStore.PauseTask(ctx, projectID, reason)
}

// Cancel permanently cancels a swarm project.
func (o *Orchestrator) Cancel(ctx context.Context, projectID, reason string) error {
	if reason == "" {
		reason = "cancelled by operator"
	}
	if err := o.setSwarmStatus(projectID, SwarmCancelled); err != nil {
		return err
	}
	return o.store.taskStore.CancelTask(ctx, projectID, reason)
}

// Resume resumes execution of a paused or yielding swarm project.
func (o *Orchestrator) Resume(ctx context.Context, projectID string) (int, error) {
	lock, err := o.store.taskStore.AcquireLock(ctx, projectID, task.LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		return 1, err
	}
	pt, err := o.store.taskStore.Load(projectID)
	if err != nil {
		lock.Release()
		return 1, err
	}
	if pt.Status == task.TaskCancelled {
		lock.Release()
		return recovery.ExitTerminal, fmt.Errorf("swarm project %q is cancelled and cannot be resumed", projectID)
	}
	if pt.Status == task.TaskComplete {
		lock.Release()
		return recovery.ExitOK, fmt.Errorf("swarm project %q is already complete", projectID)
	}
	if pt.Status == task.TaskBlocked {
		lock.Release()
		return recovery.ExitNeedsHuman, fmt.Errorf("swarm project %q is blocked; resolve blocked steps before resuming", projectID)
	}

	state, err := o.store.LoadSwarm(projectID)
	if err != nil {
		lock.Release()
		return 1, err
	}
	state.Status = SwarmRunning
	pt.Status = task.TaskPending
	_ = o.store.SaveSwarm(state)
	_ = o.store.taskStore.Save(pt)
	lock.Release()

	return o.Run(ctx, projectID)
}

// RunIntegration executes an integration verification check for the project.
func (o *Orchestrator) RunIntegration(ctx context.Context, projectID string) (*IntegrationCheckRecord, error) {
	pt, err := o.store.taskStore.Load(projectID)
	if err != nil {
		return nil, fmt.Errorf("loading project task: %w", err)
	}

	var stepID string
	var cmd []string
	for _, s := range pt.Steps {
		if s.Intent == task.IntentVerification && len(s.Evidence.VerificationCmd) > 0 {
			stepID = s.ID
			cmd = s.Evidence.VerificationCmd
			break
		}
	}
	if len(cmd) == 0 {
		for _, s := range pt.Steps {
			if len(s.Evidence.VerificationCmd) > 0 {
				stepID = s.ID
				cmd = s.Evidence.VerificationCmd
				break
			}
		}
	}
	if len(cmd) == 0 {
		stepID = "integration"
		cmd = []string{"go", "test", "./..."}
	}

	rec, checkErr := o.integration.RunIntegrationCheck(ctx, stepID, cmd)
	lock, err := o.store.taskStore.AcquireLock(ctx, projectID, task.LockOptions{Timeout: 5 * time.Second})
	if err == nil {
		state, err := o.store.LoadSwarm(projectID)
		if err == nil {
			state.Integration = append(state.Integration, rec)
			_ = o.store.SaveSwarm(state)
		}
		lock.Release()
	}
	return &rec, checkErr
}
