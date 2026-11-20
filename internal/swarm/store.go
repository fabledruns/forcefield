package swarm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"forcefield/internal/task"
)

var (
	// ErrProjectNotFound indicates the swarm project does not exist on disk.
	ErrProjectNotFound = errors.New("swarm project not found")
	// ErrStepNotReady indicates an attempt to claim a step that is not ready for execution.
	ErrStepNotReady = errors.New("step is not in ready status")
	// ErrStepAlreadyClaimed indicates the step is already claimed by another worker.
	ErrStepAlreadyClaimed = errors.New("step is already claimed by an active worker")
	// ErrWorkerNotFound indicates the specified worker ID is not registered.
	ErrWorkerNotFound = errors.New("worker not found in swarm")
	// ErrUnsupportedVersion indicates the state file schema version is newer than supported.
	ErrUnsupportedVersion = errors.New("unsupported swarm schema version")
)

// CurrentSwarmSchemaVersion defines the latest supported SwarmState schema version.
const CurrentSwarmSchemaVersion = 1

func replaceSwarmFile(src, dst string) error {
	var err error
	for attempt := 0; attempt < 5; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * 10 * time.Millisecond)
		}
		if err = os.Rename(src, dst); err == nil {
			return nil
		}
	}
	return err
}

// Store coordinates durable swarm persistence alongside task.Store.
type Store struct {
	mu        sync.RWMutex
	taskStore *task.Store
}

// NewStore initializes a swarm store backed by taskStore.
func NewStore(taskStore *task.Store) *Store {
	if taskStore == nil {
		taskStore = task.DefaultStore()
	}
	return &Store{taskStore: taskStore}
}

// TaskStore returns the underlying task.Store.
func (s *Store) TaskStore() *task.Store {
	return s.taskStore
}

// SwarmPath returns the disk path to <project-id>.swarm.json.
func (s *Store) SwarmPath(projectID string) (string, error) {
	if !task.ValidID(projectID) {
		return "", fmt.Errorf("%w: %q", task.ErrInvalidTaskID, projectID)
	}
	return filepath.Join(s.taskStore.Dir(), projectID+".swarm.json"), nil
}

// LoadSwarm reads the SwarmState for projectID from disk with schema validation.
func (s *Store) LoadSwarm(projectID string) (*SwarmState, error) {
	path, err := s.SwarmPath(projectID)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("%w: %s", ErrProjectNotFound, projectID)
		}
		return nil, fmt.Errorf("reading swarm state %s: %w", projectID, err)
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("corrupted empty swarm state file %s", path)
	}
	var state SwarmState
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, fmt.Errorf("decoding swarm state %s: %w", projectID, err)
	}
	if state.Version > CurrentSwarmSchemaVersion {
		return nil, fmt.Errorf("%w: swarm state has version %d (supported up to %d)",
			ErrUnsupportedVersion, state.Version, CurrentSwarmSchemaVersion)
	}
	if state.Workers == nil {
		state.Workers = make(map[string]WorkerRecord)
	}
	return &state, nil
}

// SaveSwarm atomically saves SwarmState to <project-id>.swarm.json with fsync and replacement retries.
func (s *Store) SaveSwarm(state *SwarmState) error {
	if state == nil {
		return errors.New("nil swarm state")
	}
	if state.Version > CurrentSwarmSchemaVersion {
		return fmt.Errorf("%w: refusing to save version %d (supported up to %d)",
			ErrUnsupportedVersion, state.Version, CurrentSwarmSchemaVersion)
	}
	if state.Version <= 0 {
		state.Version = CurrentSwarmSchemaVersion
	}

	path, err := s.SwarmPath(state.ProjectID)
	if err != nil {
		return err
	}

	// Refuse to overwrite a future version on disk
	if existingData, err := os.ReadFile(path); err == nil {
		var probe struct {
			Version int `json:"version"`
		}
		if jsonErr := json.Unmarshal(existingData, &probe); jsonErr == nil {
			if probe.Version > CurrentSwarmSchemaVersion {
				return fmt.Errorf("%w: existing file has future version %d, refusing to overwrite",
					ErrUnsupportedVersion, probe.Version)
			}
		}
	}

	state.UpdatedAt = time.Now()
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("encoding swarm state: %w", err)
	}

	tmp, err := os.CreateTemp(s.taskStore.Dir(), state.ProjectID+".swarm.tmp-*")
	if err != nil {
		return fmt.Errorf("create temp swarm file: %w", err)
	}
	tmpPath := tmp.Name()
	committed := false
	defer func() {
		if !committed {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		return fmt.Errorf("writing temp swarm state %s: %w", tmpPath, err)
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("flushing temp swarm state %s: %w", tmpPath, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("closing temp swarm state %s: %w", tmpPath, err)
	}

	if err := replaceSwarmFile(tmpPath, path); err != nil {
		return fmt.Errorf("committing swarm state %s: %w", path, err)
	}
	committed = true
	return nil
}

// CreateProject initializes and persists both PersistentTask and SwarmState.
func (s *Store) CreateProject(ctx context.Context, pt *task.PersistentTask, state *SwarmState) error {
	if pt == nil || state == nil {
		return errors.New("task and swarm state required")
	}
	if err := s.taskStore.CreateTask(ctx, pt); err != nil {
		return err
	}
	state.ProjectID = pt.ID
	state.Status = SwarmPending
	return s.SaveSwarm(state)
}

// ClaimStep atomically claims stepID on projectID for workerID under Tier 1 lock and acquires Tier 3 WorkerLease.
func (s *Store) ClaimStep(
	ctx context.Context,
	projectID string,
	stepID string,
	workerID string,
	agentType string,
) (*task.WorkerLease, *task.PersistentTask, *SwarmState, error) {
	lock, err := s.taskStore.AcquireLock(ctx, projectID, task.LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("acquiring data lock to claim step: %w", err)
	}
	defer lock.Release()

	pt, err := s.taskStore.Load(projectID)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("loading task %s: %w", projectID, err)
	}

	state, err := s.LoadSwarm(projectID)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("loading swarm %s: %w", projectID, err)
	}

	step := pt.FindStep(stepID)
	if step == nil {
		return nil, nil, nil, fmt.Errorf("step %s not found in task %s", stepID, projectID)
	}

	if step.Status != task.StepReady {
		return nil, nil, nil, fmt.Errorf("%w: step %s is %s", ErrStepNotReady, stepID, step.Status)
	}
	if step.AssignedWorker != "" && step.AssignedWorker != workerID {
		return nil, nil, nil, fmt.Errorf("%w: step %s assigned to %s", ErrStepAlreadyClaimed, stepID, step.AssignedWorker)
	}

	// Acquire Tier 3 WorkerLease (non-blocking)
	lease, err := s.taskStore.TryAcquireWorkerLease(projectID, stepID, workerID)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("acquiring worker lease for step %s: %w", stepID, err)
	}

	now := time.Now()

	// Update step in plan
	step.Status = task.StepRunning
	step.AssignedWorker = workerID
	step.AssignedAgent = agentType
	step.RetryCount++
	if step.MaxRetries <= 0 {
		step.MaxRetries = 3
	}
	pt.UpdatedAt = now

	// Update SwarmState
	assignmentID := fmt.Sprintf("asgn-%s-%s-%d", stepID, workerID, now.Unix())
	state.Assignments = append(state.Assignments, AssignmentRecord{
		AssignmentID: assignmentID,
		StepID:       stepID,
		WorkerID:     workerID,
		AgentType:    agentType,
		Status:       AssignmentActive,
		StartedAt:    now,
	})

	state.Workers[workerID] = WorkerRecord{
		WorkerID:      workerID,
		AgentType:     agentType,
		Status:        WorkerBusy,
		CurrentStepID: stepID,
		AssignedAt:    now,
		LastHeartbeat: now,
	}
	state.Status = SwarmRunning
	state.UpdatedAt = now

	// Atomically persist changes
	if err := s.taskStore.Save(pt); err != nil {
		_ = lease.Release()
		return nil, nil, nil, fmt.Errorf("saving task state after claim: %w", err)
	}
	if err := s.SaveSwarm(state); err != nil {
		_ = lease.Release()
		// Rollback step state in pt to prevent stranded StepRunning state on disk
		step.Status = task.StepReady
		step.AssignedWorker = ""
		if step.RetryCount > 0 {
			step.RetryCount--
		}
		_ = s.taskStore.Save(pt)
		return nil, nil, nil, fmt.Errorf("saving swarm state after claim: %w", err)
	}

	return lease, pt, state, nil
}

// ReleaseStep concludes a step assignment, records outcome and updates worker state under Tier 1 lock.
func (s *Store) ReleaseStep(
	ctx context.Context,
	lease *task.WorkerLease,
	outcome task.StepStatus,
	errReason string,
) (*task.PersistentTask, *SwarmState, error) {
	if lease == nil || !lease.IsValid() {
		return nil, nil, errors.New("valid worker lease required to release step")
	}
	projectID := lease.TaskID()
	stepID := lease.StepID()
	workerID := lease.WorkerID()

	lock, err := s.taskStore.AcquireLock(ctx, projectID, task.LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		return nil, nil, fmt.Errorf("acquiring data lock to release step: %w", err)
	}
	defer lock.Release()
	defer func() { _ = lease.Release() }()

	pt, err := s.taskStore.Load(projectID)
	if err != nil {
		return nil, nil, fmt.Errorf("loading task %s: %w", projectID, err)
	}

	state, err := s.LoadSwarm(projectID)
	if err != nil {
		return nil, nil, fmt.Errorf("loading swarm %s: %w", projectID, err)
	}

	now := time.Now()
	step := pt.FindStep(stepID)

	// Invariant: Stale workers must never mutate or release reassigned or abandoned steps.
	hasActiveAsgn := false
	for _, asgn := range state.Assignments {
		if asgn.StepID == stepID && asgn.WorkerID == workerID && asgn.Status == AssignmentActive {
			hasActiveAsgn = true
			break
		}
	}
	if !hasActiveAsgn || (step != nil && step.AssignedWorker != workerID) {
		return nil, nil, fmt.Errorf("stale worker release: assignment for step %s by worker %s is not active", stepID, workerID)
	}

	if step != nil {
		if outcome == task.StepComplete && step.Intent == task.IntentImplementation && len(step.Evidence.VerificationCmd) > 0 {
			if step.Evidence.ExecutedCmd == "" || step.Evidence.VerificationExit != 0 {
				outcome = task.StepFailed
				if errReason == "" {
					errReason = fmt.Sprintf("cannot mark step %s complete without successful verification execution", stepID)
				}
			}
		}
		if outcome == task.StepComplete && step.Intent == task.IntentVerification && len(step.Evidence.VerificationCmd) > 0 {
			passed := false
			if step.Evidence.ExecutedCmd != "" && step.Evidence.VerificationExit == 0 {
				passed = true
			}
			for _, rec := range state.Integration {
				if rec.StepID == stepID && rec.Passed {
					passed = true
					break
				}
			}
			if !passed {
				outcome = task.StepFailed
				if errReason == "" {
					errReason = fmt.Sprintf("cannot mark verification step %s complete without successful verification execution", stepID)
				}
			}
		}
		step.Status = outcome
		step.AssignedWorker = ""
		if errReason != "" {
			step.Error = errReason
		}
		if outcome == task.StepFailed && step.RetryCount < step.MaxRetries {
			// Step can be retried; revert to StepReady
			step.Status = task.StepReady
		} else if outcome == task.StepFailed {
			step.Status = task.StepBlocked
		}
	}
	pt.UpdatedAt = now

	// Update assignment record
	for i := len(state.Assignments) - 1; i >= 0; i-- {
		asgn := &state.Assignments[i]
		if asgn.StepID == stepID && asgn.WorkerID == workerID && asgn.Status == AssignmentActive {
			if outcome == task.StepComplete {
				asgn.Status = AssignmentCompleted
			} else {
				asgn.Status = AssignmentFailed
			}
			asgn.CompletedAt = now
			asgn.Error = errReason
			break
		}
	}

	// Update worker record
	if w, ok := state.Workers[workerID]; ok {
		w.Status = WorkerIdle
		w.CurrentStepID = ""
		w.LastHeartbeat = now
		state.Workers[workerID] = w
	}
	state.UpdatedAt = now

	if err := s.taskStore.Save(pt); err != nil {
		return nil, nil, fmt.Errorf("saving task on release: %w", err)
	}
	if err := s.SaveSwarm(state); err != nil {
		return nil, nil, fmt.Errorf("saving swarm on release: %w", err)
	}

	return pt, state, nil
}

// Heartbeat updates the worker's heartbeat timestamp under the Tier 1 lock.
func (s *Store) Heartbeat(ctx context.Context, projectID, workerID string) error {
	lock, err := s.taskStore.AcquireLock(ctx, projectID, task.LockOptions{Timeout: 3 * time.Second})
	if err != nil {
		return err
	}
	defer lock.Release()

	state, err := s.LoadSwarm(projectID)
	if err != nil {
		return err
	}
	w, ok := state.Workers[workerID]
	if !ok {
		return fmt.Errorf("%w: %s", ErrWorkerNotFound, workerID)
	}
	w.LastHeartbeat = time.Now()
	state.Workers[workerID] = w
	return s.SaveSwarm(state)
}

// RecordIntegration records an integration verification check record under the Tier 1 lock.
func (s *Store) RecordIntegration(ctx context.Context, projectID string, rec IntegrationCheckRecord) error {
	lock, err := s.taskStore.AcquireLock(ctx, projectID, task.LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		return err
	}
	defer lock.Release()

	state, err := s.LoadSwarm(projectID)
	if err != nil {
		return err
	}
	state.Integration = append(state.Integration, rec)
	return s.SaveSwarm(state)
}

// ReconcileAbandoned checks active assignments and reclaims steps whose workers have died or exceeded timeout.
func (s *Store) ReconcileAbandoned(ctx context.Context, projectID string, timeout time.Duration) ([]string, error) {
	lock, err := s.taskStore.AcquireLock(ctx, projectID, task.LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		return nil, err
	}
	defer lock.Release()

	pt, err := s.taskStore.Load(projectID)
	if err != nil {
		return nil, err
	}
	state, err := s.LoadSwarm(projectID)
	if err != nil {
		return nil, err
	}

	now := time.Now()
	reclaimedSteps := make([]string, 0)

	for i := range state.Assignments {
		asgn := &state.Assignments[i]
		if asgn.Status != AssignmentActive {
			continue
		}

		// Check if worker lease file is currently locked by a live process
		workerLocked := false
		testLease, err := s.taskStore.TryAcquireWorkerLease(projectID, asgn.StepID, "probe-reconcile")
		if err == nil {
			// Successfully acquired lease -> NO active worker is holding it!
			_ = testLease.Release()
		} else if errors.Is(err, task.ErrExecutionLeaseHeld) {
			workerLocked = true
		}

		workerRec, hasWorker := state.Workers[asgn.WorkerID]
		isTimedOut := hasWorker && now.Sub(workerRec.LastHeartbeat) > timeout

		if !workerLocked || isTimedOut {
			// Abandoned assignment detected!
			asgn.Status = AssignmentAbandoned
			asgn.CompletedAt = now
			asgn.Error = fmt.Sprintf("worker %s abandoned assignment (locked=%v, timedOut=%v)", asgn.WorkerID, workerLocked, isTimedOut)

			step := pt.FindStep(asgn.StepID)
			if step != nil && step.Status == task.StepRunning {
				step.AssignedWorker = ""
				if step.RetryCount < step.MaxRetries {
					step.Status = task.StepReady
				} else {
					step.Status = task.StepBlocked
					step.Error = "max retries exceeded after abandoned worker assignment"
				}
				reclaimedSteps = append(reclaimedSteps, step.ID)
			}

			if hasWorker {
				workerRec.Status = WorkerFailed
				workerRec.CurrentStepID = ""
				state.Workers[asgn.WorkerID] = workerRec
			}
		}
	}

	// In addition to assignment records, sweep all steps in pt.Steps to catch any
	// stranded StepRunning steps (e.g. from crash between dual writes or corrupted swarm state).
	for i := range pt.Steps {
		step := &pt.Steps[i]
		if step.Status != task.StepRunning {
			continue
		}

		// Check if this step is already accounted for in an active assignment
		hasActiveAsgn := false
		for _, a := range state.Assignments {
			if a.StepID == step.ID && a.Status == AssignmentActive {
				hasActiveAsgn = true
				break
			}
		}

		if !hasActiveAsgn {
			// Stranded StepRunning step! Probe lease to see if any process is executing it
			testLease, err := s.taskStore.TryAcquireWorkerLease(projectID, step.ID, "probe-stranded")
			if err == nil {
				// Successfully acquired lease -> No worker process is running this step!
				_ = testLease.Release()
				step.AssignedWorker = ""
				if step.RetryCount < step.MaxRetries {
					step.Status = task.StepReady
				} else {
					step.Status = task.StepBlocked
					step.Error = "max retries exceeded after orphaned/stranded step running"
				}
				reclaimedSteps = append(reclaimedSteps, step.ID)
			}
		}
	}

	if len(reclaimedSteps) > 0 {
		pt.UpdatedAt = now
		state.UpdatedAt = now
		if err := s.taskStore.Save(pt); err != nil {
			return nil, err
		}
		if err := s.SaveSwarm(state); err != nil {
			return nil, err
		}
	}

	return reclaimedSteps, nil
}

// ListProjects scans the store directory and returns all persistent SwarmState records.
func (s *Store) ListProjects() ([]*SwarmState, error) {
	entries, err := os.ReadDir(s.taskStore.Dir())
	if os.IsNotExist(err) {
		return []*SwarmState{}, nil
	} else if err != nil {
		return nil, fmt.Errorf("listing swarm projects directory: %w", err)
	}

	projects := make([]*SwarmState, 0)
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".swarm.json") {
			continue
		}
		if strings.Contains(entry.Name(), ".tmp.") {
			continue
		}
		projID := strings.TrimSuffix(entry.Name(), ".swarm.json")
		state, err := s.LoadSwarm(projID)
		if err != nil {
			continue
		}
		projects = append(projects, state)
	}
	return projects, nil
}
