package swarm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"forcefield/internal/task"
	"github.com/google/uuid"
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

	// saveFailure is a test-only fault-injection seam for SaveSwarm. When
	// non-nil, SaveSwarm returns it instead of writing.
	saveFailure error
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

// SetSaveFailureForTest injects a persistence failure into SaveSwarm. Passing
// nil restores normal saves. It exists so tests can exercise save-failure paths
// deterministically without depending on filesystem permission semantics.
func (s *Store) SetSaveFailureForTest(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.saveFailure = err
}

func (s *Store) saveFailureForTest() error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.saveFailure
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

	// Merge live per-worker heartbeat files into state.Workers
	for wID, w := range state.Workers {
		hbPath := filepath.Join(s.taskStore.Dir(), fmt.Sprintf("%s.%s.hb", projectID, wID))
		if data, err := os.ReadFile(hbPath); err == nil {
			raw := strings.TrimSpace(string(data))
			var t time.Time
			var seq int64
			var parseErr error
			if idx := strings.Index(raw, "|"); idx >= 0 {
				t, parseErr = time.Parse(time.RFC3339Nano, raw[:idx])
				seq, _ = strconv.ParseInt(raw[idx+1:], 10, 64)
			} else {
				t, parseErr = time.Parse(time.RFC3339Nano, raw)
			}
			if parseErr == nil {
				updated := false
				if t.After(w.LastHeartbeat) {
					w.LastHeartbeat = t
					updated = true
				}
				if seq > w.HeartbeatSeq {
					w.HeartbeatSeq = seq
					updated = true
				}
				if updated {
					state.Workers[wID] = w
				}
			}
		}
	}

	maxEpoch := state.NextWorkerEpoch
	for _, w := range state.Workers {
		if w.WorkerEpoch > maxEpoch {
			maxEpoch = w.WorkerEpoch
		}
	}
	for _, asgn := range state.Assignments {
		if asgn.WorkerEpoch > maxEpoch {
			maxEpoch = asgn.WorkerEpoch
		}
	}
	state.NextWorkerEpoch = maxEpoch

	return &state, nil
}

func maxStepEpoch(state *SwarmState, stepID string) int64 {
	if state == nil {
		return 0
	}
	var maxEpoch int64
	for _, asgn := range state.Assignments {
		if asgn.StepID == stepID && asgn.WorkerEpoch > maxEpoch {
			maxEpoch = asgn.WorkerEpoch
		}
	}
	return maxEpoch
}

func nextWorkerEpoch(state *SwarmState, step *task.PlanStep) int64 {
	var maxEpoch int64
	if state != nil {
		if state.NextWorkerEpoch > maxEpoch {
			maxEpoch = state.NextWorkerEpoch
		}
		if step != nil {
			if ep := maxStepEpoch(state, step.ID); ep > maxEpoch {
				maxEpoch = ep
			}
		}
	}
	if step != nil && step.WorkerEpoch > maxEpoch {
		maxEpoch = step.WorkerEpoch
	}
	next := maxEpoch + 1
	if state != nil {
		state.NextWorkerEpoch = next
	}
	return next
}

// SaveSwarm atomically saves SwarmState to <project-id>.swarm.json with fsync and replacement retries.
func (s *Store) SaveSwarm(state *SwarmState) error {
	if state == nil {
		return errors.New("nil swarm state")
	}
	if err := s.saveFailureForTest(); err != nil {
		return err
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

	// Refuse to overwrite a corrupt or future-version file on disk.
	if existingData, err := os.ReadFile(path); err == nil {
		var probe struct {
			Version int `json:"version"`
		}
		if jsonErr := json.Unmarshal(existingData, &probe); jsonErr != nil {
			return fmt.Errorf("existing swarm file %s is corrupt (%v); refusing to overwrite",
				path, jsonErr)
		} else if probe.Version > CurrentSwarmSchemaVersion {
			return fmt.Errorf("%w: existing file has future version %d, refusing to overwrite",
				ErrUnsupportedVersion, probe.Version)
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
	if !task.ValidID(projectID) {
		return nil, nil, nil, fmt.Errorf("%w: %q", task.ErrInvalidTaskID, projectID)
	}
	if !task.ValidID(stepID) {
		return nil, nil, nil, fmt.Errorf("invalid step id: %q", stepID)
	}
	if !task.ValidID(workerID) {
		return nil, nil, nil, fmt.Errorf("invalid worker id: %q", workerID)
	}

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

	if state.Status == SwarmCancelled || pt.Status == task.TaskCancelled {
		return nil, nil, nil, ErrProjectCancelled
	}
	if state.Status == SwarmPaused || pt.Status == task.TaskPaused {
		return nil, nil, nil, ErrProjectPaused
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

	workerInstanceID := "winst-" + uuid.NewString()
	epoch := nextWorkerEpoch(state, step)
	assignmentID := "asgn-" + uuid.NewString()
	runID := "wrun-" + uuid.NewString()

	// Acquire Tier 3 WorkerLease (non-blocking)
	lease, err := s.taskStore.AcquireWorkerLease(ctx, projectID, stepID, workerID, task.LockOptions{
		Timeout:          0,
		RunID:            runID,
		WorkerInstanceID: workerInstanceID,
		AssignmentID:     assignmentID,
		WorkerEpoch:      epoch,
	})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("acquiring worker lease for step %s: %w", stepID, err)
	}

	now := time.Now()
	origPt := pt.Clone()

	// Invalidate attempt-scoped evidence on retry/reclaim before incrementing RetryCount.
	if step.RetryCount > 0 || hasPriorStepAttempt(state, step.ID) {
		clearAttemptEvidence(step, now, "attempt evidence cleared on retry/reclaim")
	}

	// Update step in plan
	step.Status = task.StepRunning
	step.AssignedWorker = workerID
	step.WorkerInstanceID = workerInstanceID
	step.WorkerEpoch = epoch
	step.ActiveAssignmentID = assignmentID
	step.AssignedRun = runID
	step.AssignedAgent = agentType
	step.RetryCount++
	if step.MaxRetries <= 0 {
		step.MaxRetries = 3
	}
	pt.UpdatedAt = now

	// Update SwarmState
	state.Assignments = append(state.Assignments, AssignmentRecord{
		AssignmentID:     assignmentID,
		StepID:           stepID,
		WorkerID:         workerID,
		WorkerInstanceID: workerInstanceID,
		WorkerEpoch:      epoch,
		RunID:            runID,
		AgentType:        agentType,
		Status:           AssignmentActive,
		StartedAt:        now,
	})

	state.Workers[workerID] = WorkerRecord{
		WorkerID:            workerID,
		WorkerInstanceID:    workerInstanceID,
		WorkerEpoch:         epoch,
		CurrentAssignmentID: assignmentID,
		AgentType:           agentType,
		Status:              WorkerBusy,
		CurrentStepID:       stepID,
		AssignedAt:          now,
		LastHeartbeat:       now,
	}
	state.Status = SwarmRunning
	state.EvidenceGeneration++
	state.UpdatedAt = now

	// Atomically persist changes
	if err := s.taskStore.Save(pt); err != nil {
		_ = lease.Release()
		return nil, nil, nil, fmt.Errorf("saving task state after claim: %w", err)
	}
	if err := s.SaveSwarm(state); err != nil {
		_ = lease.Release()
		_ = s.taskStore.Save(origPt)
		return nil, nil, nil, fmt.Errorf("saving swarm state after claim: %w", err)
	}

	return lease, pt, state, nil
}

// ClaimStepsBatch atomically claims up to len(requests) candidate steps under a single
// Tier 1 lock acquisition, guaranteeing target disjointness, prerequisite satisfaction,
// and all-or-nothing rollback on lease acquisition or dual-write failure.
func (s *Store) ClaimStepsBatch(
	ctx context.Context,
	projectID string,
	requests []StepClaimRequest,
) (*BatchClaimSummary, error) {
	if len(requests) == 0 {
		return &BatchClaimSummary{
			Results:      nil,
			ClaimedCount: 0,
			SkippedCount: 0,
		}, nil
	}
	if !task.ValidID(projectID) {
		return nil, fmt.Errorf("%w: %q", task.ErrInvalidTaskID, projectID)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	lock, err := s.taskStore.AcquireLock(ctx, projectID, task.LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		return nil, fmt.Errorf("acquiring data lock to claim batch: %w", err)
	}
	defer lock.Release()

	// Double check context after acquiring lock
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	pt, err := s.taskStore.Load(projectID)
	if err != nil {
		return nil, fmt.Errorf("loading task %s for batch claim: %w", projectID, err)
	}

	state, err := s.LoadSwarm(projectID)
	if err != nil {
		return nil, fmt.Errorf("loading swarm %s for batch claim: %w", projectID, err)
	}

	if state.Status == SwarmCancelled || pt.Status == task.TaskCancelled {
		return nil, ErrProjectCancelled
	}
	if state.Status == SwarmPaused || pt.Status == task.TaskPaused {
		return nil, ErrProjectPaused
	}

	// Collect currently active targets from running steps in pt
	activeTargets := make(map[string]struct{})
	for _, st := range pt.Steps {
		if st.Status == task.StepRunning {
			for _, f := range st.TargetFiles {
				norm := normalizePath(f)
				if norm != "" && norm != "." {
					activeTargets[norm] = struct{}{}
				}
			}
		}
	}

	detector := NewConflictDetector()
	batchClaimedTargets := make(map[string]struct{})
	for k, v := range activeTargets {
		batchClaimedTargets[k] = v
	}

	summary := &BatchClaimSummary{
		Results:      make([]StepClaimResult, len(requests)),
		ClaimedCount: 0,
		SkippedCount: 0,
	}

	type validatedCandidate struct {
		reqIndex         int
		step             *task.PlanStep
		req              StepClaimRequest
		workerInstanceID string
		epoch            int64
		assignmentID     string
		runID            string
	}
	var candidates []validatedCandidate

	for i, req := range requests {
		summary.Results[i] = StepClaimResult{
			StepID:    req.StepID,
			WorkerID:  req.WorkerID,
			AgentType: req.AgentType,
		}

		if !task.ValidID(req.StepID) {
			summary.Results[i].Err = fmt.Errorf("invalid step id: %q", req.StepID)
			summary.SkippedCount++
			continue
		}
		if !task.ValidID(req.WorkerID) {
			summary.Results[i].Err = fmt.Errorf("invalid worker id: %q", req.WorkerID)
			summary.SkippedCount++
			continue
		}
		workerInstanceID := req.WorkerInstanceID
		if workerInstanceID != "" {
			if !task.ValidID(workerInstanceID) {
				summary.Results[i].Err = fmt.Errorf("invalid worker instance id: %q", req.WorkerInstanceID)
				summary.SkippedCount++
				continue
			}
		} else {
			workerInstanceID = "winst-" + uuid.NewString()
		}

		step := pt.FindStep(req.StepID)
		if step == nil {
			summary.Results[i].Err = fmt.Errorf("step %s not found in task %s", req.StepID, projectID)
			summary.SkippedCount++
			continue
		}

		if step.Status != task.StepReady {
			summary.Results[i].Err = fmt.Errorf("%w: step %s is %s", ErrStepNotReady, req.StepID, step.Status)
			summary.SkippedCount++
			continue
		}

		if step.AssignedWorker != "" && step.AssignedWorker != req.WorkerID {
			summary.Results[i].Err = fmt.Errorf("%w: step %s assigned to %s", ErrStepAlreadyClaimed, req.StepID, step.AssignedWorker)
			summary.SkippedCount++
			continue
		}

		// Verify prerequisites are complete
		depsSatisfied := true
		for _, depID := range step.Dependencies {
			dep := pt.FindStep(depID)
			if dep == nil || dep.Status != task.StepComplete {
				depsSatisfied = false
				break
			}
		}
		if !depsSatisfied {
			summary.Results[i].Err = fmt.Errorf("dependencies not satisfied for step %s", req.StepID)
			summary.SkippedCount++
			continue
		}

		// Verify no target conflicts with active targets or earlier steps in this batch
		if detector.ConflictsWithActive(*step, batchClaimedTargets) {
			summary.Results[i].Err = fmt.Errorf("target conflict with active worker or batch target for step %s", req.StepID)
			summary.SkippedCount++
			continue
		}

		// Record step targets in batchClaimedTargets
		for _, p := range step.TargetFiles {
			norm := normalizePath(p)
			if norm != "" && norm != "." {
				batchClaimedTargets[norm] = struct{}{}
			}
		}

		candidates = append(candidates, validatedCandidate{
			reqIndex:         i,
			step:             step,
			req:              req,
			workerInstanceID: workerInstanceID,
		})
	}

	if len(candidates) == 0 {
		summary.Task = pt
		summary.Swarm = state
		return summary, nil
	}

	// Acquire Tier 3 worker leases for all validated candidates
	acquiredLeases := make([]*task.WorkerLease, 0, len(candidates))
	rollbackLeases := func() {
		for _, l := range acquiredLeases {
			if l != nil && l.IsValid() {
				_ = l.Release()
			}
		}
		acquiredLeases = nil
	}

	for idx := range candidates {
		cand := &candidates[idx]
		cand.epoch = nextWorkerEpoch(state, cand.step)
		cand.assignmentID = "asgn-" + uuid.NewString()
		cand.runID = "wrun-" + uuid.NewString()

		lease, err := s.taskStore.AcquireWorkerLease(ctx, projectID, cand.req.StepID, cand.req.WorkerID, task.LockOptions{
			Timeout:          0,
			RunID:            cand.runID,
			WorkerInstanceID: cand.workerInstanceID,
			AssignmentID:     cand.assignmentID,
			WorkerEpoch:      cand.epoch,
		})
		if err != nil {
			// CRITICAL: If acquisition of any Tier 3 lease fails:
			// 1. Release every lease acquired earlier in the batch.
			// 2. Do not persist partially updated task or swarm state.
			// 3. Do not leave orphaned lease handles.
			// 4. Return a precise error identifying the failure.
			rollbackLeases()
			return nil, fmt.Errorf("acquiring worker lease for step %s (worker %s) failed: %w", cand.req.StepID, cand.req.WorkerID, err)
		}
		acquiredLeases = append(acquiredLeases, lease)
	}

	now := time.Now()
	origPt := pt.Clone()

	// Mutate task and swarm state in-memory for all acquired candidates
	for idx, cand := range candidates {
		lease := acquiredLeases[idx]
		step := cand.step
		req := cand.req

		// Invalidate attempt-scoped evidence on retry/reclaim before incrementing RetryCount.
		if step.RetryCount > 0 || hasPriorStepAttempt(state, step.ID) {
			clearAttemptEvidence(step, now, "attempt evidence cleared on retry/reclaim")
		}

		step.Status = task.StepRunning
		step.AssignedWorker = req.WorkerID
		step.WorkerInstanceID = cand.workerInstanceID
		step.WorkerEpoch = cand.epoch
		step.ActiveAssignmentID = cand.assignmentID
		step.AssignedRun = cand.runID
		step.AssignedAgent = req.AgentType
		step.RetryCount++
		if step.MaxRetries <= 0 {
			step.MaxRetries = 3
		}

		state.Assignments = append(state.Assignments, AssignmentRecord{
			AssignmentID:     cand.assignmentID,
			StepID:           req.StepID,
			WorkerID:         req.WorkerID,
			WorkerInstanceID: cand.workerInstanceID,
			WorkerEpoch:      cand.epoch,
			RunID:            cand.runID,
			AgentType:        req.AgentType,
			Status:           AssignmentActive,
			StartedAt:        now,
		})

		state.Workers[req.WorkerID] = WorkerRecord{
			WorkerID:            req.WorkerID,
			WorkerInstanceID:    cand.workerInstanceID,
			WorkerEpoch:         cand.epoch,
			CurrentAssignmentID: cand.assignmentID,
			AgentType:           req.AgentType,
			Status:              WorkerBusy,
			CurrentStepID:       req.StepID,
			AssignedAt:          now,
			LastHeartbeat:       now,
		}

		summary.Results[cand.reqIndex].Lease = lease
		summary.Results[cand.reqIndex].WorkerInstanceID = cand.workerInstanceID
		summary.Results[cand.reqIndex].WorkerEpoch = cand.epoch
		summary.Results[cand.reqIndex].AssignmentID = cand.assignmentID
		summary.Results[cand.reqIndex].RunID = cand.runID
		summary.ClaimedCount++
	}

	pt.UpdatedAt = now
	state.Status = SwarmRunning
	state.EvidenceGeneration++
	state.UpdatedAt = now

	// Atomically persist task.json
	if err := s.taskStore.Save(pt); err != nil {
		rollbackLeases()
		return nil, fmt.Errorf("saving task state after batch claim: %w", err)
	}

	// Atomically persist swarm.json
	if err := s.SaveSwarm(state); err != nil {
		rollbackLeases()
		_ = s.taskStore.Save(origPt)
		return nil, fmt.Errorf("saving swarm state after batch claim: %w", err)
	}

	summary.Task = pt
	summary.Swarm = state
	return summary, nil
}

// ReleaseStepsBatch concludes up to len(requests) step assignments under a single
// Tier 1 lock acquisition, updating assignment records, worker states, and step
// statuses with atomic dual-write consistency.
func (s *Store) ReleaseStepsBatch(
	ctx context.Context,
	projectID string,
	requests []StepReleaseRequest,
) (*BatchReleaseSummary, error) {
	if len(requests) == 0 {
		return &BatchReleaseSummary{
			Results:       nil,
			ReleasedCount: 0,
			SkippedCount:  0,
		}, nil
	}
	if !task.ValidID(projectID) {
		return nil, fmt.Errorf("%w: %q", task.ErrInvalidTaskID, projectID)
	}

	lock, err := s.taskStore.AcquireLock(ctx, projectID, task.LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		return nil, fmt.Errorf("acquiring data lock to release batch: %w", err)
	}
	defer lock.Release()

	pt, err := s.taskStore.Load(projectID)
	if err != nil {
		return nil, fmt.Errorf("loading task %s for batch release: %w", projectID, err)
	}
	origPt := pt.Clone()

	state, err := s.LoadSwarm(projectID)
	if err != nil {
		return nil, fmt.Errorf("loading swarm %s for batch release: %w", projectID, err)
	}

	now := time.Now()
	summary := &BatchReleaseSummary{
		Results:       make([]StepReleaseResult, len(requests)),
		ReleasedCount: 0,
		SkippedCount:  0,
	}

	type leaseReleaseItem struct {
		lease  *task.WorkerLease
		hbPath string
	}
	var toRelease []leaseReleaseItem

	for i, req := range requests {
		if req.Lease == nil || !req.Lease.IsValid() {
			summary.Results[i].Err = errors.New("valid worker lease required to release step")
			summary.SkippedCount++
			continue
		}
		stepID := req.Lease.StepID()
		workerID := req.Lease.WorkerID()
		summary.Results[i].StepID = stepID
		summary.Results[i].WorkerID = workerID
		summary.Results[i].Outcome = req.Outcome

		if req.Lease.TaskID() != projectID {
			summary.Results[i].Err = fmt.Errorf("lease task %q does not match project %q", req.Lease.TaskID(), projectID)
			summary.SkippedCount++
			continue
		}
		if !task.ValidID(stepID) {
			summary.Results[i].Err = fmt.Errorf("invalid step id in lease: %q", stepID)
			summary.SkippedCount++
			continue
		}
		if !task.ValidID(workerID) {
			summary.Results[i].Err = fmt.Errorf("invalid worker id in lease: %q", workerID)
			summary.SkippedCount++
			continue
		}

		leaseAsgnID := req.Lease.AssignmentID()
		leaseInstID := req.Lease.WorkerInstanceID()
		leaseEpoch := req.Lease.WorkerEpoch()

		if req.AssignmentID != "" && leaseAsgnID != "" && req.AssignmentID != leaseAsgnID {
			summary.Results[i].Err = fmt.Errorf("stale worker release: assignment id %q does not match lease %q", req.AssignmentID, leaseAsgnID)
			summary.SkippedCount++
			continue
		}
		if req.WorkerInstanceID != "" && leaseInstID != "" && req.WorkerInstanceID != leaseInstID {
			summary.Results[i].Err = fmt.Errorf("stale worker release: worker instance id %q does not match lease %q", req.WorkerInstanceID, leaseInstID)
			summary.SkippedCount++
			continue
		}
		if req.WorkerEpoch != 0 && leaseEpoch != 0 && req.WorkerEpoch != leaseEpoch {
			summary.Results[i].Err = fmt.Errorf("stale worker release: worker epoch %d does not match lease %d", req.WorkerEpoch, leaseEpoch)
			summary.SkippedCount++
			continue
		}

		reqAsgnID := req.AssignmentID
		if reqAsgnID == "" {
			reqAsgnID = leaseAsgnID
		}
		reqInstID := req.WorkerInstanceID
		if reqInstID == "" {
			reqInstID = leaseInstID
		}
		reqEpoch := req.WorkerEpoch
		if reqEpoch == 0 {
			reqEpoch = leaseEpoch
		}

		var activeAsgn *AssignmentRecord
		for aIdx := len(state.Assignments) - 1; aIdx >= 0; aIdx-- {
			a := &state.Assignments[aIdx]
			if a.StepID == stepID && a.WorkerID == workerID && a.Status == AssignmentActive {
				activeAsgn = a
				break
			}
		}
		if activeAsgn == nil {
			summary.Results[i].Err = fmt.Errorf("stale worker release: assignment for step %s by worker %s is not active", stepID, workerID)
			summary.SkippedCount++
			continue
		}
		if activeAsgn.AssignmentID != "" && activeAsgn.AssignmentID != reqAsgnID {
			summary.Results[i].Err = fmt.Errorf("stale worker release: assignment %q does not match active assignment %q", reqAsgnID, activeAsgn.AssignmentID)
			summary.SkippedCount++
			continue
		}
		if activeAsgn.WorkerEpoch > 0 && reqEpoch != activeAsgn.WorkerEpoch {
			summary.Results[i].Err = fmt.Errorf("stale worker release: epoch %d does not match active assignment epoch %d", reqEpoch, activeAsgn.WorkerEpoch)
			summary.SkippedCount++
			continue
		}
		if activeAsgn.WorkerInstanceID != "" && activeAsgn.WorkerInstanceID != reqInstID {
			summary.Results[i].Err = fmt.Errorf("stale worker release: worker instance %q does not match active assignment %q", reqInstID, activeAsgn.WorkerInstanceID)
			summary.SkippedCount++
			continue
		}

		step := pt.FindStep(stepID)
		if step != nil {
			if step.AssignedWorker != "" && step.AssignedWorker != workerID {
				summary.Results[i].Err = fmt.Errorf("stale worker release: step %s assigned to %s, not %s", stepID, step.AssignedWorker, workerID)
				summary.SkippedCount++
				continue
			}
			if step.ActiveAssignmentID != "" && reqAsgnID != "" && step.ActiveAssignmentID != reqAsgnID {
				summary.Results[i].Err = fmt.Errorf("stale worker release: step %s active assignment %q does not match %q", stepID, step.ActiveAssignmentID, reqAsgnID)
				summary.SkippedCount++
				continue
			}
			if step.WorkerEpoch > 0 && reqEpoch != step.WorkerEpoch {
				summary.Results[i].Err = fmt.Errorf("stale worker release: step %s epoch %d does not match %d", stepID, step.WorkerEpoch, reqEpoch)
				summary.SkippedCount++
				continue
			}
			if step.WorkerInstanceID != "" && reqInstID != "" && step.WorkerInstanceID != reqInstID {
				summary.Results[i].Err = fmt.Errorf("stale worker release: step %s worker instance %q does not match %q", stepID, step.WorkerInstanceID, reqInstID)
				summary.SkippedCount++
				continue
			}
		}

		if w, ok := state.Workers[workerID]; ok {
			if w.CurrentAssignmentID != "" && reqAsgnID != "" && w.CurrentAssignmentID != reqAsgnID {
				summary.Results[i].Err = fmt.Errorf("stale worker release: worker %s active assignment %q does not match %q", workerID, w.CurrentAssignmentID, reqAsgnID)
				summary.SkippedCount++
				continue
			}
			if w.WorkerEpoch > 0 && reqEpoch > 0 && w.WorkerEpoch != reqEpoch {
				summary.Results[i].Err = fmt.Errorf("stale worker release: worker %s epoch %d does not match %d", workerID, w.WorkerEpoch, reqEpoch)
				summary.SkippedCount++
				continue
			}
		}

		stepOutcome, cause, mappedStatus := normalizeReleaseRequest(req, state, pt)
		errReason := req.ErrReason

		if step != nil && stepOutcome == StepOutcomeCompleted && len(step.Evidence.VerificationCmd) > 0 {
			stepEvidenceValid := isStepVerificationAuthorized(step)
			if step.Intent == task.IntentVerification {
				integValid := false
				for _, rec := range state.Integration {
					if isFreshAuthorizedIntegrationCheck(rec, step, activeAsgn) {
						integValid = true
						break
					}
				}
				if !stepEvidenceValid && !integValid {
					stepOutcome = StepOutcomeFailed
					cause = CauseVerificationFailed
					mappedStatus = task.StepFailed
					if errReason == "" {
						errReason = fmt.Sprintf("cannot mark verification step %s complete without successful verification execution", stepID)
					}
				}
			} else if !stepEvidenceValid {
				stepOutcome = StepOutcomeFailed
				cause = CauseVerificationFailed
				mappedStatus = task.StepFailed
				if errReason == "" {
					errReason = fmt.Sprintf("cannot mark step %s complete without successful verification execution", stepID)
				}
			}
		}

		if step != nil {
			switch stepOutcome {
			case StepOutcomeCompleted:
				step.Status = task.StepComplete
			case StepOutcomePaused:
				step.Status = task.StepReady
				if step.RetryCount > 0 {
					step.RetryCount--
				}
			case StepOutcomeCancelled:
				step.Status = task.StepCancelled
			case StepOutcomeBlocked:
				step.Status = task.StepBlocked
			default:
				if step.RetryCount < step.MaxRetries {
					step.Status = task.StepReady
				} else {
					step.Status = task.StepBlocked
				}
			}

			if stepOutcome != StepOutcomeCompleted {
				clearAttemptEvidence(step, now, fmt.Sprintf("step released without completion (%s)", cause))
			}

			step.AssignedWorker = ""
			step.WorkerInstanceID = ""
			step.WorkerEpoch = 0
			step.ActiveAssignmentID = ""
			step.AssignedRun = ""

			if errReason != "" {
				step.Error = errReason
			} else if stepOutcome == StepOutcomeCompleted || stepOutcome == StepOutcomePaused {
				step.Error = ""
			}
		}

		if stepOutcome != StepOutcomeCompleted {
			state.EvidenceGeneration++
		}

		switch stepOutcome {
		case StepOutcomeCompleted:
			activeAsgn.Status = AssignmentCompleted
		case StepOutcomePaused:
			activeAsgn.Status = AssignmentPaused
		case StepOutcomeCancelled:
			activeAsgn.Status = AssignmentCancelled
		case StepOutcomeAbandoned:
			activeAsgn.Status = AssignmentAbandoned
		default:
			activeAsgn.Status = AssignmentFailed
		}
		activeAsgn.Outcome = stepOutcome
		activeAsgn.Cause = cause
		activeAsgn.CompletedAt = now
		activeAsgn.Error = errReason

		if w, ok := state.Workers[workerID]; ok {
			if stepOutcome == StepOutcomeCancelled {
				w.Status = WorkerStopped
			} else {
				w.Status = WorkerIdle
			}
			w.CurrentStepID = ""
			w.CurrentAssignmentID = ""
			w.LastHeartbeat = now
			state.Workers[workerID] = w
		}

		hbPath := filepath.Join(s.taskStore.Dir(), fmt.Sprintf("%s.%s.hb", pt.ID, workerID))
		toRelease = append(toRelease, leaseReleaseItem{
			lease:  req.Lease,
			hbPath: hbPath,
		})

		resInstID := activeAsgn.WorkerInstanceID
		if resInstID == "" {
			resInstID = reqInstID
		}
		resEpoch := activeAsgn.WorkerEpoch
		if resEpoch == 0 {
			resEpoch = reqEpoch
		}

		summary.Results[i].Outcome = mappedStatus
		summary.Results[i].StepOutcome = stepOutcome
		summary.Results[i].Cause = cause
		summary.Results[i].WorkerInstanceID = resInstID
		summary.Results[i].WorkerEpoch = resEpoch
		summary.Results[i].AssignmentID = activeAsgn.AssignmentID
		summary.ReleasedCount++
	}

	if len(toRelease) == 0 {
		summary.Task = pt
		summary.Swarm = state
		return summary, nil
	}

	pt.UpdatedAt = now
	state.UpdatedAt = now

	if err := s.taskStore.Save(pt); err != nil {
		return nil, fmt.Errorf("saving task on batch release: %w", err)
	}
	if err := s.SaveSwarm(state); err != nil {
		if rollbackErr := s.taskStore.Save(origPt); rollbackErr != nil {
			return nil, errors.Join(
				fmt.Errorf("saving swarm on batch release: %w", err),
				fmt.Errorf("rolling back task on batch release: %w", rollbackErr),
			)
		}
		return nil, fmt.Errorf("saving swarm on batch release: %w", err)
	}

	// Post-commit ONLY: remove heartbeat files and release OS file lease handles.
	for _, item := range toRelease {
		_ = os.Remove(item.hbPath)
		_ = item.lease.Release()
	}

	summary.Task = pt
	summary.Swarm = state
	return summary, nil
}

// ReleaseStep concludes a single step assignment using ReleaseStepsBatch for consistent atomicity.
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
	summary, err := s.ReleaseStepsBatch(ctx, projectID, []StepReleaseRequest{
		{Lease: lease, Outcome: outcome, ErrReason: errReason},
	})
	if err != nil {
		return nil, nil, err
	}
	if len(summary.Results) > 0 && summary.Results[0].Err != nil {
		return nil, nil, summary.Results[0].Err
	}
	return summary.Task, summary.Swarm, nil
}

// ReleaseStepWithResult concludes a single step assignment using a typed ExecutionResult.
func (s *Store) ReleaseStepWithResult(
	ctx context.Context,
	lease *task.WorkerLease,
	res ExecutionResult,
) (*task.PersistentTask, *SwarmState, error) {
	if lease == nil || !lease.IsValid() {
		return nil, nil, errors.New("valid worker lease required to release step")
	}
	projectID := lease.TaskID()
	summary, err := s.ReleaseStepsBatch(ctx, projectID, []StepReleaseRequest{
		{
			Lease:            lease,
			Outcome:          res.StepStatus,
			ErrReason:        res.ErrReason,
			AssignmentID:     lease.AssignmentID(),
			WorkerInstanceID: lease.WorkerInstanceID(),
			WorkerEpoch:      lease.WorkerEpoch(),
			StepOutcome:      res.StepOutcome,
			Cause:            res.Cause,
		},
	})
	if err != nil {
		return nil, nil, err
	}
	if len(summary.Results) > 0 && summary.Results[0].Err != nil {
		return nil, nil, summary.Results[0].Err
	}
	return summary.Task, summary.Swarm, nil
}

// Heartbeat updates the worker's heartbeat timestamp without global data lock contention
// using atomic temporary write and atomic rename to prevent torn reads.
func (s *Store) Heartbeat(ctx context.Context, projectID, workerID string) error {
	if !task.ValidID(projectID) {
		return fmt.Errorf("%w: %q", task.ErrInvalidTaskID, projectID)
	}
	cleanWorker := strings.TrimSpace(workerID)
	if !task.ValidID(cleanWorker) {
		return fmt.Errorf("invalid worker id: %q", workerID)
	}

	hbPath := filepath.Join(s.taskStore.Dir(), fmt.Sprintf("%s.%s.hb", projectID, cleanWorker))
	now := time.Now()

	var lastSeq int64
	if prevData, err := os.ReadFile(hbPath); err == nil {
		prevStr := strings.TrimSpace(string(prevData))
		if idx := strings.Index(prevStr, "|"); idx >= 0 {
			if sVal, err := strconv.ParseInt(prevStr[idx+1:], 10, 64); err == nil {
				lastSeq = sVal
			}
		}
	}
	nextSeq := lastSeq + 1
	data := []byte(fmt.Sprintf("%s|%d", now.Format(time.RFC3339Nano), nextSeq))

	tmp, err := os.CreateTemp(s.taskStore.Dir(), fmt.Sprintf("%s.%s.hb.tmp-*", projectID, cleanWorker))
	if err != nil {
		return fmt.Errorf("create temp worker heartbeat: %w", err)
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
		return fmt.Errorf("writing worker heartbeat: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("flushing worker heartbeat: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("closing worker heartbeat: %w", err)
	}

	if err := replaceSwarmFile(tmpPath, hbPath); err != nil {
		return fmt.Errorf("committing worker heartbeat: %w", err)
	}
	committed = true
	return nil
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
	if rec.Scope == "" {
		if rec.AssignmentID != "" {
			rec.Scope = IntegrationScopeAssignment
		} else {
			rec.Scope = IntegrationScopeProject
		}
	}
	if rec.Generation == 0 {
		if rec.Scope == IntegrationScopeAssignment {
			var matchedEpoch int64
			for i := len(state.Assignments) - 1; i >= 0; i-- {
				if state.Assignments[i].AssignmentID == rec.AssignmentID {
					matchedEpoch = state.Assignments[i].WorkerEpoch
					break
				}
			}
			if matchedEpoch > 0 {
				rec.Generation = matchedEpoch
			} else {
				rec.Generation = state.EvidenceGeneration
			}
		} else {
			rec.Generation = state.EvidenceGeneration
		}
	}
	state.Integration = append(state.Integration, rec)
	return s.SaveSwarm(state)
}

type workerLeaseState int

const (
	workerLeaseAbsent workerLeaseState = iota
	workerLeaseHeld
	workerLeaseAmbiguous
)

// probeWorkerLease inspects the authoritative Tier 3 worker lease for (projectID, stepID).
// Only an explicit nil error from TryAcquireWorkerLease confirms lease absence;
// ErrExecutionLeaseHeld confirms live ownership; any other error is ambiguous and
// must fail safely without settling potentially live executions.
func (s *Store) probeWorkerLease(projectID, stepID, probeWorkerID string) (workerLeaseState, error) {
	state, _, err := s.probeWorkerLeaseWithDiag(projectID, stepID, probeWorkerID)
	return state, err
}

func (s *Store) probeWorkerLeaseWithDiag(projectID, stepID, probeWorkerID string) (workerLeaseState, task.LockDiagnostic, error) {
	lease, err := s.taskStore.TryAcquireWorkerLease(projectID, stepID, probeWorkerID)
	if err == nil {
		_ = lease.Release()
		return workerLeaseAbsent, task.LockDiagnostic{}, nil
	}
	var lockErr *task.TaskLockError
	if errors.As(err, &lockErr) && errors.Is(err, task.ErrExecutionLeaseHeld) {
		return workerLeaseHeld, lockErr.Diagnostic, nil
	}
	if errors.Is(err, task.ErrExecutionLeaseHeld) {
		return workerLeaseHeld, task.LockDiagnostic{}, nil
	}
	return workerLeaseAmbiguous, task.LockDiagnostic{}, err
}

func isSupersededAssignment(asgn AssignmentRecord, pt *task.PersistentTask) bool {
	if pt == nil {
		return true
	}
	step := pt.FindStep(asgn.StepID)
	if step == nil {
		return true
	}
	if step.Status != task.StepRunning {
		return true
	}
	if step.ActiveAssignmentID != "" && step.ActiveAssignmentID != asgn.AssignmentID {
		return true
	}
	if step.AssignedWorker != "" && asgn.WorkerID != "" && step.AssignedWorker != asgn.WorkerID {
		return true
	}
	if step.WorkerInstanceID != "" && asgn.WorkerInstanceID != "" && step.WorkerInstanceID != asgn.WorkerInstanceID {
		return true
	}
	// Worker epochs must agree exactly. A higher epoch than the step records is
	// just as disqualifying as a lower one: the step is the authoritative record
	// of the attempt that is running now, so an assignment whose epoch does not
	// match it (either direction) has not been adopted by that attempt and must
	// not be treated as its live successor. Zero means "unknown" on either side
	// and is not comparable.
	if step.WorkerEpoch > 0 && asgn.WorkerEpoch > 0 && asgn.WorkerEpoch != step.WorkerEpoch {
		return true
	}
	if step.AssignedRun != "" && asgn.RunID != "" && step.AssignedRun != asgn.RunID {
		return true
	}
	return false
}

// leaseDiagMatchesAssignment reports whether the worker lease diagnostic
// identifies asgn as the lease holder.
//
// Identity fields are compared by strength, not by requiring every shared field
// to agree: AssignmentID is the strongest identity, then RunID, then
// WorkerInstanceID, then WorkerID. Only the strongest field that both sides
// actually recorded decides the match, because a lease label and an assignment
// record legitimately differ on weaker fields (a probe worker id, an operator
// restart with a recycled worker name) while still naming the same attempt.
//
// identified is false when the diagnostic and the record share no recorded
// identity field at all, including the degenerate case of a lease written by a
// caller that persisted no identity. Callers must then fail safe and assume the
// lease could belong to any candidate rather than claiming it is not ours.
//
// Worker epochs are a separate fence that applies regardless of which identity
// field matched: an epoch present on both sides must be exactly equal, because a
// lease held by a different epoch belongs to a different attempt even when the
// assignment id, run id, or worker id agree.
func leaseDiagMatchesAssignment(diag task.LockDiagnostic, asgn AssignmentRecord) (match bool, identified bool) {
	if diag.WorkerEpoch != 0 && asgn.WorkerEpoch != 0 && diag.WorkerEpoch != asgn.WorkerEpoch {
		return false, true
	}
	switch {
	case diag.AssignmentID != "" && asgn.AssignmentID != "":
		return diag.AssignmentID == asgn.AssignmentID, true
	case diag.RunID != "" && asgn.RunID != "":
		return diag.RunID == asgn.RunID, true
	case diag.WorkerInstanceID != "" && asgn.WorkerInstanceID != "":
		return diag.WorkerInstanceID == asgn.WorkerInstanceID, true
	case diag.WorkerID != "" && asgn.WorkerID != "":
		return diag.WorkerID == asgn.WorkerID, true
	}
	return false, false
}

// workerRecordOwnsAssignment reports whether a worker record positively
// identifies asgn as the assignment that worker is currently holding.
//
// CurrentAssignmentID is authoritative when present: the record may only be
// cleared for that exact assignment, so a newer attempt by the same worker on
// the same step is never clobbered by repair applied to an older duplicate.
// Records written before assignment ids were persisted have no
// CurrentAssignmentID, so they fall back to step identity and are additionally
// fenced by worker instance and epoch when both sides record them.
func workerRecordOwnsAssignment(w WorkerRecord, asgn AssignmentRecord) bool {
	if w.WorkerID != "" && asgn.WorkerID != "" && w.WorkerID != asgn.WorkerID {
		return false
	}
	if w.CurrentAssignmentID != "" {
		return asgn.AssignmentID != "" && w.CurrentAssignmentID == asgn.AssignmentID
	}
	if w.CurrentStepID == "" || w.CurrentStepID != asgn.StepID {
		return false
	}
	if w.WorkerInstanceID != "" && asgn.WorkerInstanceID != "" && w.WorkerInstanceID != asgn.WorkerInstanceID {
		return false
	}
	if w.WorkerEpoch > 0 && asgn.WorkerEpoch > 0 && w.WorkerEpoch != asgn.WorkerEpoch {
		return false
	}
	return true
}

func protectStepRunIDs(step *task.PlanStep, pt *task.PersistentTask, activeRunIDs map[string]struct{}) {
	if step == nil || step.Status != task.StepRunning {
		return
	}
	if step.AssignedRun != "" {
		activeRunIDs[step.AssignedRun] = struct{}{}
		return
	}
	if pt == nil {
		return
	}
	for i := range pt.Runs {
		r := &pt.Runs[i]
		if !r.CompletedAt.IsZero() || r.RunID == "" || r.StartStepID != step.ID {
			continue
		}
		if step.ActiveAssignmentID != "" && r.AssignmentID != "" && r.AssignmentID != step.ActiveAssignmentID {
			continue
		}
		if step.WorkerInstanceID != "" && r.WorkerInstanceID != "" && r.WorkerInstanceID != step.WorkerInstanceID {
			continue
		}
		// Run records are fenced by worker epoch: a record left over from an
		// earlier (or never-adopted) attempt must not keep a run reservation
		// alive on behalf of the current attempt, even when it shares the step
		// id and worker identity. Zero on either side means "unknown" and is not
		// comparable.
		if step.WorkerEpoch > 0 && r.WorkerEpoch > 0 && r.WorkerEpoch != step.WorkerEpoch {
			continue
		}
		if step.AssignedWorker != "" && r.WorkerID != "" && r.WorkerID != step.AssignedWorker {
			continue
		}
		activeRunIDs[r.RunID] = struct{}{}
	}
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
	origPt := pt.Clone()
	state, err := s.LoadSwarm(projectID)
	if err != nil {
		return nil, err
	}

	now := time.Now()
	reclaimedSteps := make([]string, 0)
	var probeErrs []error
	taskDirty := false
	swarmDirty := false
	isCancelledProject := (state.Status == SwarmCancelled || pt.Status == task.TaskCancelled)
	isPausedProject := (state.Status == SwarmPaused || pt.Status == task.TaskPaused)

	for i := range state.Assignments {
		asgn := &state.Assignments[i]
		if asgn.Status != AssignmentActive {
			continue
		}

		// Check if worker lease file is currently locked by a live process.
		leaseState, probeErr := s.probeWorkerLease(projectID, asgn.StepID, "probe-reconcile")
		if leaseState == workerLeaseAmbiguous {
			probeErrs = append(probeErrs, fmt.Errorf("probing worker lease for step %s (assignment %s): %w", asgn.StepID, asgn.AssignmentID, probeErr))
		}
		leaseUnheld := leaseState == workerLeaseAbsent

		workerRec, hasWorker := state.Workers[asgn.WorkerID]

		// Under lease-validity primacy, workers holding valid OS execution leases
		// are actively executing and protected against premature reclaim caused by
		// system wall-clock adjustments (such as forward NTP steps).
		// An assignment is abandoned when its OS execution lease is NOT held (process
		// terminated, crashed, or lease lost).
		if leaseUnheld {
			step := pt.FindStep(asgn.StepID)
			matchesRunningStep := step != nil &&
				step.Status == task.StepRunning &&
				(step.AssignedWorker == "" || step.AssignedWorker == asgn.WorkerID) &&
				(step.ActiveAssignmentID == "" || step.ActiveAssignmentID == asgn.AssignmentID)

			if matchesRunningStep {
				isCancelled := isCancelledProject || asgn.Cause == CauseOperatorCancel
				isPaused := isPausedProject || asgn.Cause == CauseOperatorPause

				var nextWorkerStatus WorkerStatus
				if isCancelled {
					asgn.Status = AssignmentCancelled
					asgn.Outcome = StepOutcomeCancelled
					asgn.Cause = CauseOperatorCancel
					asgn.CompletedAt = now
					asgn.Error = fmt.Sprintf("worker %s assignment cancelled by operator", asgn.WorkerID)
					step.Status = task.StepCancelled
					nextWorkerStatus = WorkerStopped
				} else if isPaused {
					asgn.Status = AssignmentPaused
					asgn.Outcome = StepOutcomePaused
					asgn.Cause = CauseOperatorPause
					asgn.CompletedAt = now
					asgn.Error = fmt.Sprintf("worker %s assignment paused by operator", asgn.WorkerID)
					step.Status = task.StepReady
					if step.RetryCount > 0 {
						step.RetryCount-- // Operator pause must not consume a retry attempt
					}
					nextWorkerStatus = WorkerStopped
				} else {
					asgn.Status = AssignmentAbandoned
					asgn.Outcome = StepOutcomeAbandoned
					asgn.Cause = CauseWorkerAbandoned
					asgn.CompletedAt = now
					asgn.Error = fmt.Sprintf("worker %s abandoned assignment (lease not held, process terminated)", asgn.WorkerID)
					if step.RetryCount < step.MaxRetries {
						step.Status = task.StepReady
					} else {
						step.Status = task.StepBlocked
						step.Error = "max retries exceeded after abandoned worker assignment"
					}
					nextWorkerStatus = WorkerFailed
				}

				exitCode := task.ExitTerminal
				if isPaused {
					exitCode = task.ExitPaused
				}
				if pt.SettleAbandonedRun(asgn.RunID, asgn.Error, exitCode, now) {
					taskDirty = true
				}
				if step.AssignedRun != "" && step.AssignedRun != asgn.RunID {
					if pt.SettleAbandonedRun(step.AssignedRun, asgn.Error, exitCode, now) {
						taskDirty = true
					}
				}

				step.AssignedWorker = ""
				step.WorkerInstanceID = ""
				step.WorkerEpoch = 0
				step.ActiveAssignmentID = ""
				step.AssignedRun = ""
				clearAttemptEvidence(step, now, fmt.Sprintf("step reclaimed without completion (%s)", asgn.Cause))

				if hasWorker && workerRecordOwnsAssignment(workerRec, *asgn) {
					workerRec.Status = nextWorkerStatus
					workerRec.CurrentStepID = ""
					workerRec.CurrentAssignmentID = ""
					state.Workers[asgn.WorkerID] = workerRec
					hbPath := filepath.Join(s.taskStore.Dir(), fmt.Sprintf("%s.%s.hb", projectID, asgn.WorkerID))
					_ = os.Remove(hbPath)
				}

				state.EvidenceGeneration++
				taskDirty = true
				swarmDirty = true
				reclaimedSteps = append(reclaimedSteps, step.ID)
			} else {
				// Split-brain reconciliation: reconcile assignment & worker from step.Status
				// without mutating step or consuming retries.
				asgn.CompletedAt = now
				if step == nil {
					if isCancelledProject || asgn.Cause == CauseOperatorCancel {
						asgn.Status = AssignmentCancelled
						asgn.Outcome = StepOutcomeCancelled
						asgn.Cause = CauseOperatorCancel
						if asgn.Error == "" {
							asgn.Error = "reconciled assignment: cancelled (step missing)"
						}
					} else if isPausedProject || asgn.Cause == CauseOperatorPause {
						asgn.Status = AssignmentPaused
						asgn.Outcome = StepOutcomePaused
						asgn.Cause = CauseOperatorPause
						if asgn.Error == "" {
							asgn.Error = "reconciled assignment: paused (step missing)"
						}
					} else {
						asgn.Status = AssignmentAbandoned
						asgn.Outcome = StepOutcomeAbandoned
						asgn.Cause = CauseWorkerAbandoned
						if asgn.Error == "" {
							asgn.Error = fmt.Sprintf("worker %s assignment orphaned (step %s missing)", asgn.WorkerID, asgn.StepID)
						}
					}
				} else {
					switch {
					case step.Status == task.StepComplete || step.Status == task.StepDone:
						asgn.Status = AssignmentCompleted
						asgn.Outcome = StepOutcomeCompleted
						asgn.Cause = CauseCompleted
					case step.Status == task.StepCancelled || isCancelledProject || asgn.Cause == CauseOperatorCancel:
						asgn.Status = AssignmentCancelled
						asgn.Outcome = StepOutcomeCancelled
						asgn.Cause = CauseOperatorCancel
						if asgn.Error == "" {
							asgn.Error = "reconciled assignment: cancelled"
						}
					case step.Status == task.StepReady && (isPausedProject || asgn.Cause == CauseOperatorPause):
						asgn.Status = AssignmentPaused
						asgn.Outcome = StepOutcomePaused
						asgn.Cause = CauseOperatorPause
						if asgn.Error == "" {
							asgn.Error = "reconciled assignment: paused"
						}
					case step.Status == task.StepFailed || step.Status == task.StepBlocked:
						asgn.Status = AssignmentFailed
						asgn.Outcome = StepOutcomeFailed
						asgn.Cause = CauseRuntimeError
						if asgn.Error == "" {
							asgn.Error = fmt.Sprintf("reconciled assignment: step status %s", step.Status)
						}
					default:
						asgn.Status = AssignmentAbandoned
						asgn.Outcome = StepOutcomeAbandoned
						asgn.Cause = CauseWorkerAbandoned
						if asgn.Error == "" {
							asgn.Error = fmt.Sprintf("reconciled assignment: step status %s", step.Status)
						}
					}
				}

				if asgn.RunID != "" && (step == nil || (step.Status != task.StepComplete && step.Status != task.StepDone)) {
					exitCode := task.ExitTerminal
					if asgn.Status == AssignmentPaused {
						exitCode = task.ExitPaused
					}
					if pt.SettleAbandonedRun(asgn.RunID, asgn.Error, exitCode, now) {
						taskDirty = true
					}
				}

				if hasWorker {
					if workerRecordOwnsAssignment(workerRec, *asgn) {
						workerRec.CurrentStepID = ""
						workerRec.CurrentAssignmentID = ""
						switch asgn.Status {
						case AssignmentCompleted:
							workerRec.Status = WorkerIdle
						case AssignmentPaused, AssignmentCancelled:
							workerRec.Status = WorkerStopped
						default:
							workerRec.Status = WorkerFailed
						}
						state.Workers[asgn.WorkerID] = workerRec
						hbPath := filepath.Join(s.taskStore.Dir(), fmt.Sprintf("%s.%s.hb", projectID, asgn.WorkerID))
						_ = os.Remove(hbPath)
					}
				} else {
					hbPath := filepath.Join(s.taskStore.Dir(), fmt.Sprintf("%s.%s.hb", projectID, asgn.WorkerID))
					_ = os.Remove(hbPath)
				}

				swarmDirty = true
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
			// Stranded StepRunning step! Probe lease to see if any process is executing it.
			leaseState, probeErr := s.probeWorkerLease(projectID, step.ID, "probe-stranded")
			switch leaseState {
			case workerLeaseAbsent:
				// No worker process is running this step; reclaim step and settle its run.
				strandedRunID := step.AssignedRun
				step.AssignedWorker = ""
				step.WorkerInstanceID = ""
				step.WorkerEpoch = 0
				step.ActiveAssignmentID = ""
				step.AssignedRun = ""
				clearAttemptEvidence(step, now, "attempt evidence cleared on stranded running step")
				if strandedRunID != "" {
					exitCode := task.ExitTerminal
					if isPausedProject {
						exitCode = task.ExitPaused
					}
					pt.SettleAbandonedRun(strandedRunID, "stranded running step reclaimed", exitCode, now)
				}

				if isCancelledProject {
					step.Status = task.StepCancelled
				} else if isPausedProject {
					step.Status = task.StepReady
					if step.RetryCount > 0 {
						step.RetryCount-- // Operator pause must not consume a retry attempt
					}
				} else {
					if step.RetryCount < step.MaxRetries {
						step.Status = task.StepReady
					} else {
						step.Status = task.StepBlocked
						step.Error = "max retries exceeded after orphaned/stranded step running"
					}
				}
				taskDirty = true
				reclaimedSteps = append(reclaimedSteps, step.ID)
			case workerLeaseAmbiguous:
				probeErrs = append(probeErrs, fmt.Errorf("probing worker lease for stranded step %s: %w", step.ID, probeErr))
			}
		}
	}

	// Dangling reservation sweep: settle any active turn reservations not backed by
	// a live worker lease (either via non-superseded active assignment or a live StepRunning step).
	activeRunIDs := make(map[string]struct{})
	for _, asgn := range state.Assignments {
		if asgn.Status == AssignmentActive && asgn.RunID != "" && !isSupersededAssignment(asgn, pt) {
			activeRunIDs[asgn.RunID] = struct{}{}
		}
	}
	for i := range pt.Steps {
		step := &pt.Steps[i]
		if step.Status == task.StepRunning {
			// Any step still in StepRunning here had a held or ambiguous Tier 3 WorkerLease.
			protectStepRunIDs(step, pt, activeRunIDs)
		}
	}
	danglingSet := make(map[string]struct{})
	for runID := range pt.ActiveReservations {
		if runID == "" {
			continue
		}
		if _, active := activeRunIDs[runID]; !active {
			danglingSet[runID] = struct{}{}
		}
	}
	if pt.ActiveReservation != nil && pt.ActiveReservation.RunID != "" {
		if _, active := activeRunIDs[pt.ActiveReservation.RunID]; !active {
			danglingSet[pt.ActiveReservation.RunID] = struct{}{}
		}
	}
	if len(danglingSet) > 0 {
		danglingRunIDs := make([]string, 0, len(danglingSet))
		for runID := range danglingSet {
			danglingRunIDs = append(danglingRunIDs, runID)
		}
		sort.Strings(danglingRunIDs)
		for _, runID := range danglingRunIDs {
			if pt.SettleAbandonedRun(runID, "dangling worker turn reservation reconciled", task.ExitTerminal, now) {
				taskDirty = true
			}
		}
	}

	if taskDirty {
		pt.UpdatedAt = now
		if err := s.taskStore.Save(pt); err != nil {
			return nil, err
		}
	}
	if swarmDirty {
		state.UpdatedAt = now
		if err := s.SaveSwarm(state); err != nil {
			if taskDirty {
				if rollbackErr := s.taskStore.Save(origPt); rollbackErr != nil {
					return nil, errors.Join(
						fmt.Errorf("saving swarm on reconcile: %w", err),
						fmt.Errorf("rolling back task on reconcile: %w", rollbackErr),
					)
				}
			}
			return nil, err
		}
	}

	if len(probeErrs) > 0 {
		return reclaimedSteps, errors.Join(probeErrs...)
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

// ArchivePath returns the disk path to <project-id>.swarm.archive.json.
func (s *Store) ArchivePath(projectID string) (string, error) {
	if !task.ValidID(projectID) {
		return "", fmt.Errorf("%w: %q", task.ErrInvalidTaskID, projectID)
	}
	return filepath.Join(s.taskStore.Dir(), projectID+".swarm.archive.json"), nil
}

func assignmentIdentity(a *AssignmentRecord) string {
	if a == nil {
		return ""
	}
	if a.AssignmentID != "" {
		return a.AssignmentID
	}
	return fmt.Sprintf("%s:%s:%d", a.StepID, a.WorkerID, a.StartedAt.UnixNano())
}

// LoadArchive loads the historical assignment archive for projectID.
func (s *Store) LoadArchive(projectID string) (*SwarmArchive, error) {
	path, err := s.ArchivePath(projectID)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return &SwarmArchive{
				Version:     CurrentSwarmSchemaVersion,
				ProjectID:   projectID,
				Assignments: []AssignmentRecord{},
			}, nil
		}
		return nil, fmt.Errorf("reading swarm archive %s: %w", projectID, err)
	}
	if len(data) == 0 {
		return &SwarmArchive{
			Version:     CurrentSwarmSchemaVersion,
			ProjectID:   projectID,
			Assignments: []AssignmentRecord{},
		}, nil
	}
	var archive SwarmArchive
	if err := json.Unmarshal(data, &archive); err != nil {
		return nil, fmt.Errorf("decoding swarm archive %s: %w", projectID, err)
	}
	if archive.Assignments == nil {
		archive.Assignments = []AssignmentRecord{}
	}
	return &archive, nil
}

// ArchiveAssignments trims terminal assignments older than maxRetained into <projectID>.swarm.archive.json under Tier 1 lock.
// Active assignments (AssignmentActive) are NEVER archived.
// Archival is strictly idempotent using stable assignment identity. Interrupted writes between archive commit
// and swarm state commit will not lose or duplicate historical records.
func (s *Store) ArchiveAssignments(ctx context.Context, projectID string, maxRetained int) (int, error) {
	if !task.ValidID(projectID) {
		return 0, fmt.Errorf("%w: %q", task.ErrInvalidTaskID, projectID)
	}
	if maxRetained <= 0 {
		maxRetained = 100
	}

	lock, err := s.taskStore.AcquireLock(ctx, projectID, task.LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		return 0, fmt.Errorf("acquiring lock for assignment archival: %w", err)
	}
	defer lock.Release()

	state, err := s.LoadSwarm(projectID)
	if err != nil {
		return 0, err
	}

	// 1. Separate active assignments from terminal assignments.
	// Active assignments (AssignmentActive) are ALWAYS retained in SwarmState and NEVER archived.
	activeAssignments := make([]AssignmentRecord, 0)
	terminalAssignments := make([]AssignmentRecord, 0)

	for _, asgn := range state.Assignments {
		if asgn.Status == AssignmentActive {
			activeAssignments = append(activeAssignments, asgn)
		} else {
			terminalAssignments = append(terminalAssignments, asgn)
		}
	}

	// 2. Load existing archive safely.
	archive, err := s.LoadArchive(projectID)
	if err != nil {
		return 0, err
	}

	// 3. Build a set of already-archived assignment identities and deduplicate existing archive in-place.
	archivedIDSet := make(map[string]bool, len(archive.Assignments))
	dedupedArchive := make([]AssignmentRecord, 0, len(archive.Assignments))
	for _, a := range archive.Assignments {
		id := assignmentIdentity(&a)
		if id != "" && !archivedIDSet[id] {
			archivedIDSet[id] = true
			dedupedArchive = append(dedupedArchive, a)
		}
	}
	archiveChanged := len(dedupedArchive) != len(archive.Assignments)
	archive.Assignments = dedupedArchive

	// 4. Identify any terminal assignments in state that are ALREADY in the archive
	// (e.g. from an interrupted prior archival pass at Boundary B where archive was written but state was not saved).
	// Also identify unarchived terminal assignments.
	unarchivedTerminal := make([]AssignmentRecord, 0, len(terminalAssignments))
	orphanAlreadyArchivedCount := 0
	for _, a := range terminalAssignments {
		id := assignmentIdentity(&a)
		if archivedIDSet[id] {
			orphanAlreadyArchivedCount++
		} else {
			unarchivedTerminal = append(unarchivedTerminal, a)
		}
	}

	// 5. Determine if any unarchived terminal assignments need to be archived to satisfy maxRetained.
	var newlyArchived []AssignmentRecord
	if len(unarchivedTerminal) > maxRetained {
		numToArchive := len(unarchivedTerminal) - maxRetained
		newlyArchived = unarchivedTerminal[:numToArchive]
	}

	// If nothing was newly archived, no orphans from prior crash, and archive on disk had no duplicates:
	if len(newlyArchived) == 0 && orphanAlreadyArchivedCount == 0 && !archiveChanged {
		return 0, nil // State and archive are already consistent and within maxRetained
	}

	// 6. Append newly archived assignments to archive, ensuring strict stable identity deduplication.
	for _, a := range newlyArchived {
		id := assignmentIdentity(&a)
		if id != "" && !archivedIDSet[id] {
			archivedIDSet[id] = true
			archive.Assignments = append(archive.Assignments, a)
			archiveChanged = true
		}
	}

	// 7. Persist archive atomically if changes were made.
	if archiveChanged {
		archive.ArchivedAt = time.Now()
		archive.Version = CurrentSwarmSchemaVersion
		archive.ProjectID = projectID

		archivePath, err := s.ArchivePath(projectID)
		if err != nil {
			return 0, err
		}
		archiveData, err := json.MarshalIndent(archive, "", "  ")
		if err != nil {
			return 0, fmt.Errorf("encoding swarm archive: %w", err)
		}

		tmp, err := os.CreateTemp(s.taskStore.Dir(), projectID+".swarm.archive.tmp-*")
		if err != nil {
			return 0, fmt.Errorf("create temp archive file: %w", err)
		}
		tmpPath := tmp.Name()
		committed := false
		defer func() {
			if !committed {
				_ = tmp.Close()
				_ = os.Remove(tmpPath)
			}
		}()

		if _, err := tmp.Write(archiveData); err != nil {
			return 0, fmt.Errorf("writing archive: %w", err)
		}
		if err := tmp.Sync(); err != nil {
			return 0, fmt.Errorf("flushing archive: %w", err)
		}
		if err := tmp.Close(); err != nil {
			return 0, fmt.Errorf("closing archive: %w", err)
		}
		if err := replaceSwarmFile(tmpPath, archivePath); err != nil {
			return 0, fmt.Errorf("committing archive file: %w", err)
		}
		committed = true
	}

	// 8. Rebuild state.Assignments:
	// All active assignments are preserved.
	// Only terminal assignments that are NOT in archivedIDSet are retained in state.
	newStateAssignments := make([]AssignmentRecord, 0, len(state.Assignments))
	for _, a := range state.Assignments {
		if a.Status == AssignmentActive {
			newStateAssignments = append(newStateAssignments, a)
		} else {
			id := assignmentIdentity(&a)
			if !archivedIDSet[id] {
				newStateAssignments = append(newStateAssignments, a)
			}
		}
	}
	state.Assignments = newStateAssignments

	// 9. Persist updated swarm state atomically.
	if err := s.SaveSwarm(state); err != nil {
		return 0, fmt.Errorf("saving swarm state after archival: %w", err)
	}

	return len(newlyArchived) + orphanAlreadyArchivedCount, nil
}
