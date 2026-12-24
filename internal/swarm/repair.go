package swarm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"forcefield/internal/task"
)

// RepairSeverity classifies the impact of an anomaly found during swarm repair.
type RepairSeverity string

const (
	SeverityInfo     RepairSeverity = "info"
	SeverityWarning  RepairSeverity = "warning"
	SeverityCritical RepairSeverity = "critical"
)

// RepairFinding records one detected anomaly and the action taken or recommended.
type RepairFinding struct {
	Code        string         `json:"code"`
	Severity    RepairSeverity `json:"severity"`
	Description string         `json:"description"`
	Fixed       bool           `json:"fixed"`
	SkippedFix  bool           `json:"skipped_fix"`
	CanAutoFix  bool           `json:"can_auto_fix"`
	FixNote     string         `json:"fix_note,omitempty"`
}

// RepairReport contains the full audit and remediation results of RepairSwarm.
type RepairReport struct {
	ProjectID       string          `json:"project_id"`
	DryRun          bool            `json:"dry_run"`
	Findings        []RepairFinding `json:"findings"`
	TmpFilesRemoved []string        `json:"tmp_files_removed,omitempty"`
	Repaired        bool            `json:"repaired"`
	FatalErr        error           `json:"fatal_err,omitempty"`
}

// Sentinel repair errors
var (
	ErrRepairRunning       = errors.New("orchestrator is active; stop it before repairing")
	ErrRepairUnsafeVersion = errors.New("swarm schema version too new to repair safely")
	ErrRepairCannotLoad    = errors.New("both swarm state and task file unreadable; manual recovery required")
)

// RepairSwarm audits and safely repairs inconsistent or corrupted swarm persistence state.
// If dryRun is true, diagnostics are performed but no files are modified.
func (s *Store) RepairSwarm(ctx context.Context, projectID string, dryRun bool) (*RepairReport, error) {
	if !task.ValidID(projectID) {
		return nil, fmt.Errorf("%w: %q", task.ErrInvalidTaskID, projectID)
	}

	report := &RepairReport{
		ProjectID:       projectID,
		DryRun:          dryRun,
		Findings:        make([]RepairFinding, 0),
		TmpFilesRemoved: make([]string, 0),
	}

	// 1. Tier 2 Execution Lease: Ensure no orchestrator or task run is currently active
	execLease, err := s.taskStore.TryAcquireExecutionLease(projectID, "swarm-repair")
	if err != nil {
		if errors.Is(err, task.ErrExecutionLeaseHeld) {
			report.FatalErr = ErrRepairRunning
			return nil, ErrRepairRunning
		}
		return nil, fmt.Errorf("acquiring repair execution lease: %w", err)
	}
	defer func() {
		_ = execLease.Release()
	}()

	// Phase 0: Stale temporary files cleanup
	s.repairCleanupTmpFiles(projectID, dryRun, report)

	// 2. Tier 1 Data Lock: Protect read-modify-write across both task and swarm stores
	lock, err := s.taskStore.AcquireLock(ctx, projectID, task.LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		return nil, fmt.Errorf("acquiring repair data lock: %w", err)
	}
	defer lock.Release()

	// Phase 1: File readability and basic schema compatibility
	pt, taskErr := s.taskStore.Load(projectID)
	state, swarmErr := s.loadSwarmForRepair(projectID)

	if taskErr != nil && swarmErr != nil {
		report.Findings = append(report.Findings, RepairFinding{
			Code:        "BOTH_FILES_UNREADABLE",
			Severity:    SeverityCritical,
			Description: fmt.Sprintf("Both task and swarm files are unreadable: task(%v), swarm(%v)", taskErr, swarmErr),
			CanAutoFix:  false,
		})
		report.FatalErr = ErrRepairCannotLoad
		return report, ErrRepairCannotLoad
	}

	if taskErr != nil {
		report.Findings = append(report.Findings, RepairFinding{
			Code:        "MISSING_TASK_FILE",
			Severity:    SeverityCritical,
			Description: fmt.Sprintf("Task file is unreadable or missing (%v) while swarm state exists", taskErr),
			CanAutoFix:  false,
		})
		report.FatalErr = ErrRepairCannotLoad
		return report, ErrRepairCannotLoad
	}

	if errors.Is(swarmErr, ErrUnsupportedVersion) || (state != nil && state.Version > CurrentSwarmSchemaVersion) {
		report.Findings = append(report.Findings, RepairFinding{
			Code:        "UNSUPPORTED_SWARM_VERSION",
			Severity:    SeverityCritical,
			Description: "Swarm state has a newer schema version than supported by this binary",
			CanAutoFix:  false,
		})
		report.FatalErr = ErrRepairUnsafeVersion
		return report, ErrRepairUnsafeVersion
	}

	swarmSynthesized := false
	if swarmErr != nil {
		if !errors.Is(swarmErr, ErrProjectNotFound) {
			finding := RepairFinding{
				Code:        "CORRUPT_SWARM_STATE",
				Severity:    SeverityCritical,
				Description: fmt.Sprintf("Swarm state is corrupt or unreadable: %v", swarmErr),
				CanAutoFix:  true,
			}
			if dryRun {
				finding.SkippedFix = true
				finding.FixNote = "Would back up corrupt swarm state and synthesize recovery SwarmState with derived NextWorkerEpoch (run 'ff swarm resume' to restart)"
				report.Findings = append(report.Findings, finding)
				return report, nil
			}
			swarmPath, pathErr := s.SwarmPath(projectID)
			if pathErr != nil {
				finding.FixNote = fmt.Sprintf("Failed to resolve swarm state path for backup: %v", pathErr)
				report.Findings = append(report.Findings, finding)
				return report, pathErr
			}
			backupPath := fmt.Sprintf("%s.corrupt.%d", swarmPath, time.Now().UnixNano())
			if err := os.Rename(swarmPath, backupPath); err != nil {
				finding.FixNote = fmt.Sprintf("Failed to back up corrupt swarm state to %s: %v", filepath.Base(backupPath), err)
				report.Findings = append(report.Findings, finding)
				return report, fmt.Errorf("backing up corrupt swarm state: %w", err)
			}
			state = NewSwarmState(projectID, 3)
			state.NextWorkerEpoch = deriveNextWorkerEpochFromTask(pt)
			if err := s.SaveSwarm(state); err != nil {
				finding.FixNote = fmt.Sprintf("Backed up corrupt swarm state to %s, but failed to synthesize recovery state: %v", filepath.Base(backupPath), err)
				report.Findings = append(report.Findings, finding)
				return report, fmt.Errorf("saving synthesized swarm state: %w", err)
			}
			finding.Fixed = true
			finding.FixNote = fmt.Sprintf("Backed up corrupt swarm state to %s and synthesized recovery SwarmState (next_worker_epoch=%d); run 'ff swarm resume' to restart", filepath.Base(backupPath), state.NextWorkerEpoch)
			report.Repaired = true
			swarmSynthesized = true
			report.Findings = append(report.Findings, finding)
		} else {
			finding := RepairFinding{
				Code:        "MISSING_SWARM_STATE",
				Severity:    SeverityWarning,
				Description: fmt.Sprintf("Swarm state is missing: %v", swarmErr),
				CanAutoFix:  true,
			}
			if dryRun {
				finding.SkippedFix = true
				finding.FixNote = "Would synthesize minimal SwarmState (run 'ff swarm resume' to restart)"
				state = NewSwarmState(projectID, 3)
			} else {
				state = NewSwarmState(projectID, 3)
				state.NextWorkerEpoch = deriveNextWorkerEpochFromTask(pt)
				if err := s.SaveSwarm(state); err != nil {
					finding.FixNote = fmt.Sprintf("Failed to synthesize swarm state: %v", err)
				} else {
					finding.Fixed = true
					finding.FixNote = "Synthesized minimal SwarmState; run 'ff swarm resume' to restart"
					report.Repaired = true
					swarmSynthesized = true
				}
			}
			report.Findings = append(report.Findings, finding)
		}
	}

	if state == nil {
		return report, nil
	}

	taskDirty := false
	stateDirty := swarmSynthesized

	// Phase 2: Cross-file consistency
	// C2-A: Orphan heartbeat files
	s.repairOrphanHeartbeatFiles(projectID, state, dryRun, report)

	// C2-B: Workers in state.Workers marked busy but with no active assignment
	if s.repairWorkersNoActiveAssignment(projectID, state, dryRun, report) {
		stateDirty = true
	}

	// C2-C: Active assignments referencing unregistered workers
	if s.repairAssignmentsUnknownWorker(state, dryRun, report) {
		stateDirty = true
	}

	// C2-D: Duplicate active assignments for the same step
	if s.repairDuplicateActiveAssignments(projectID, state, dryRun, report) {
		stateDirty = true
	}

	// Phase 3: Task <-> Swarm cross-checks
	origPt := pt.Clone()

	// C3-A: Assignments referencing non-existent step IDs
	if s.repairAssignmentsUnknownStep(pt, state, dryRun, report) {
		stateDirty = true
	}

	// C3-B: Stale active assignments where task step already transitioned
	if tDirty, sDirty := s.repairStaleActiveAssignments(projectID, pt, state, dryRun, report); tDirty || sDirty {
		if tDirty {
			taskDirty = true
		}
		if sDirty {
			stateDirty = true
		}
	}

	// C3-C: Stranded StepRunning steps without active assignment
	strandedChanged, protectedRunIDs := s.repairStrandedRunningSteps(projectID, pt, state, dryRun, report)
	if strandedChanged {
		taskDirty = true
	}

	// C3-C2: Dangling worker turn reservations without a live worker lease
	if s.repairDanglingReservations(projectID, pt, state, protectedRunIDs, dryRun, report) {
		taskDirty = true
	}

	// C3-D & C3-E: Status consistency
	if s.repairStatusConsistency(pt, state, dryRun, report) {
		taskDirty = true
		stateDirty = true
	}

	// Phase 4: Atomic persist if changes were made and not dry-run
	if !dryRun {
		now := time.Now()
		if taskDirty {
			pt.UpdatedAt = now
			if err := s.taskStore.Save(pt); err != nil {
				return report, fmt.Errorf("saving repaired task state: %w", err)
			}
		}
		if stateDirty {
			state.UpdatedAt = now
			if err := s.SaveSwarm(state); err != nil {
				if taskDirty && origPt != nil {
					if rbErr := s.taskStore.Save(origPt); rbErr != nil {
						return report, errors.Join(
							fmt.Errorf("saving repaired swarm state: %w", err),
							fmt.Errorf("rolling back repaired task state: %w", rbErr),
						)
					}
				}
				return report, fmt.Errorf("saving repaired swarm state: %w", err)
			}
		}
	}

	return report, nil
}

func deriveNextWorkerEpochFromTask(pt *task.PersistentTask) int64 {
	var maxEpoch int64
	if pt != nil {
		for _, run := range pt.Runs {
			if run.WorkerEpoch > maxEpoch {
				maxEpoch = run.WorkerEpoch
			}
		}
		for _, step := range pt.Steps {
			if step.WorkerEpoch > maxEpoch {
				maxEpoch = step.WorkerEpoch
			}
		}
	}
	return maxEpoch + 1
}

func (s *Store) loadSwarmForRepair(projectID string) (*SwarmState, error) {
	path, err := s.SwarmPath(projectID)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("%w: %s", ErrProjectNotFound, projectID)
		}
		return nil, err
	}
	if len(data) == 0 {
		return nil, errors.New("empty swarm state file")
	}
	var state SwarmState
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, fmt.Errorf("decoding swarm state: %w", err)
	}
	if state.Workers == nil {
		state.Workers = make(map[string]WorkerRecord)
	}
	return &state, nil
}

// DefaultTempFileAgeThreshold defines the minimum age for a temporary file to be considered stale and eligible for cleanup.
const DefaultTempFileAgeThreshold = 30 * time.Second

func (s *Store) repairCleanupTmpFiles(projectID string, dryRun bool, report *RepairReport) {
	dir := s.taskStore.Dir()
	patterns := []string{
		filepath.Join(dir, projectID+".swarm.tmp-*"),
		filepath.Join(dir, projectID+".json.tmp-*"),
		filepath.Join(dir, projectID+".*.hb.tmp-*"),
		filepath.Join(dir, projectID+".swarm.archive.tmp-*"),
	}

	for _, pattern := range patterns {
		matches, err := filepath.Glob(pattern)
		if err != nil {
			continue
		}
		for _, match := range matches {
			info, statErr := os.Stat(match)
			if statErr != nil {
				continue
			}
			age := time.Since(info.ModTime())
			if age < DefaultTempFileAgeThreshold || age < 0 {
				// Fresh temporary file or clock stepped backward into future: preserve it
				continue
			}

			base := filepath.Base(match)
			finding := RepairFinding{
				Code:        "STALE_TMP_FILE",
				Severity:    SeverityInfo,
				Description: fmt.Sprintf("Stale temporary file found: %s", base),
				CanAutoFix:  true,
			}
			if dryRun {
				finding.SkippedFix = true
				finding.FixNote = "Would remove stale temporary file"
			} else {
				if err := os.Remove(match); err == nil {
					finding.Fixed = true
					finding.FixNote = "Removed stale temporary file"
					report.TmpFilesRemoved = append(report.TmpFilesRemoved, base)
					report.Repaired = true
				} else {
					finding.FixNote = fmt.Sprintf("Failed to remove temporary file: %v", err)
				}
			}
			report.Findings = append(report.Findings, finding)
		}
	}
}

func (s *Store) repairOrphanHeartbeatFiles(projectID string, state *SwarmState, dryRun bool, report *RepairReport) {
	pattern := filepath.Join(s.taskStore.Dir(), projectID+".*.hb")
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return
	}

	prefix := projectID + "."
	suffix := ".hb"
	for _, hbPath := range matches {
		name := filepath.Base(hbPath)
		if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, suffix) {
			continue
		}
		wID := strings.TrimSuffix(strings.TrimPrefix(name, prefix), suffix)
		if !task.ValidID(wID) {
			finding := RepairFinding{
				Code:        "INVALID_HB_FILE",
				Severity:    SeverityWarning,
				Description: fmt.Sprintf("Invalid worker id in heartbeat file: %s", name),
				CanAutoFix:  true,
			}
			if dryRun {
				finding.SkippedFix = true
				finding.FixNote = "Would remove invalid heartbeat file"
			} else {
				if err := os.Remove(hbPath); err == nil {
					finding.Fixed = true
					finding.FixNote = "Removed invalid heartbeat file"
					report.Repaired = true
				} else {
					finding.FixNote = fmt.Sprintf("Failed to remove invalid heartbeat file: %v", err)
				}
			}
			report.Findings = append(report.Findings, finding)
			continue
		}
		if w, exists := state.Workers[wID]; !exists {
			finding := RepairFinding{
				Code:        "ORPHAN_HB_FILE",
				Severity:    SeverityInfo,
				Description: fmt.Sprintf("Heartbeat file exists for unregistered worker %s", wID),
				CanAutoFix:  true,
			}
			if dryRun {
				finding.SkippedFix = true
				finding.FixNote = "Would remove orphan heartbeat file"
			} else {
				if err := os.Remove(hbPath); err == nil {
					finding.Fixed = true
					finding.FixNote = "Removed orphan heartbeat file"
					report.Repaired = true
				} else {
					finding.FixNote = fmt.Sprintf("Failed to remove orphan heartbeat file: %v", err)
				}
			}
			report.Findings = append(report.Findings, finding)
		} else if w.Status != WorkerBusy {
			hasActive := false
			for _, asgn := range state.Assignments {
				if asgn.WorkerID == wID && asgn.Status == AssignmentActive {
					hasActive = true
					break
				}
			}
			if !hasActive {
				finding := RepairFinding{
					Code:        "STALE_HB_FILE",
					Severity:    SeverityInfo,
					Description: fmt.Sprintf("Stale heartbeat file exists for non-busy worker %s (%s) with no active assignment", wID, w.Status),
					CanAutoFix:  true,
				}
				if dryRun {
					finding.SkippedFix = true
					finding.FixNote = "Would remove stale heartbeat file"
				} else {
					if err := os.Remove(hbPath); err == nil {
						finding.Fixed = true
						finding.FixNote = "Removed stale heartbeat file"
						report.Repaired = true
					} else {
						finding.FixNote = fmt.Sprintf("Failed to remove stale heartbeat file: %v", err)
					}
				}
				report.Findings = append(report.Findings, finding)
			}
		}
	}
}

func (s *Store) repairWorkersNoActiveAssignment(projectID string, state *SwarmState, dryRun bool, report *RepairReport) bool {
	changed := false
	for wID, w := range state.Workers {
		if w.Status != WorkerBusy {
			continue
		}

		hasActive := false
		for _, asgn := range state.Assignments {
			if asgn.WorkerID == wID && asgn.Status == AssignmentActive {
				hasActive = true
				break
			}
		}

		if !hasActive {
			// Probe worker lease: only confirmed absence permits marking worker failed.
			liveWorker := false
			if w.CurrentStepID != "" {
				leaseState, probeErr := s.probeWorkerLease(projectID, w.CurrentStepID, "repair-probe")
				if leaseState != workerLeaseAbsent {
					liveWorker = true
				}
				if leaseState == workerLeaseAmbiguous {
					report.Findings = append(report.Findings, RepairFinding{
						Code:        "WORKER_LEASE_PROBE_ERROR",
						Severity:    SeverityWarning,
						Description: fmt.Sprintf("Failed to probe worker lease for worker %s step %s: %v", wID, w.CurrentStepID, probeErr),
						CanAutoFix:  false,
						FixNote:     "Ambiguous worker lease probe; left untouched to avoid disrupting a potentially live worker",
					})
				}
			}

			if !liveWorker {
				finding := RepairFinding{
					Code:        "WORKER_NO_ACTIVE_ASSIGNMENT",
					Severity:    SeverityWarning,
					Description: fmt.Sprintf("Worker %s is busy with step %s but has no active assignment record", wID, w.CurrentStepID),
					CanAutoFix:  true,
				}
				if dryRun {
					finding.SkippedFix = true
					finding.FixNote = "Would mark worker failed and clear step assignment"
				} else {
					w.Status = WorkerFailed
					w.CurrentStepID = ""
					w.CurrentAssignmentID = ""
					state.Workers[wID] = w
					finding.Fixed = true
					finding.FixNote = "Marked worker failed and cleared current step"
					changed = true
					report.Repaired = true
				}
				report.Findings = append(report.Findings, finding)
			}
		}
	}
	return changed
}

func (s *Store) repairAssignmentsUnknownWorker(state *SwarmState, dryRun bool, report *RepairReport) bool {
	changed := false
	now := time.Now()
	for i := range state.Assignments {
		asgn := &state.Assignments[i]
		if asgn.Status != AssignmentActive {
			continue
		}
		if _, exists := state.Workers[asgn.WorkerID]; !exists {
			finding := RepairFinding{
				Code:        "ASSIGNMENT_UNKNOWN_WORKER",
				Severity:    SeverityWarning,
				Description: fmt.Sprintf("Active assignment %s references unknown worker %s", asgn.AssignmentID, asgn.WorkerID),
				CanAutoFix:  true,
			}
			if dryRun {
				finding.SkippedFix = true
				finding.FixNote = "Would mark assignment abandoned"
			} else {
				asgn.Status = AssignmentAbandoned
				asgn.CompletedAt = now
				asgn.Error = "worker not registered; repaired"
				finding.Fixed = true
				finding.FixNote = "Marked assignment abandoned"
				changed = true
				report.Repaired = true
			}
			report.Findings = append(report.Findings, finding)
		}
	}
	return changed
}

func (s *Store) repairDuplicateActiveAssignments(projectID string, state *SwarmState, dryRun bool, report *RepairReport) bool {
	changed := false
	now := time.Now()

	// Map stepID -> slice of indices
	stepToIndices := make(map[string][]int)
	for i := range state.Assignments {
		asgn := &state.Assignments[i]
		if asgn.Status == AssignmentActive {
			stepToIndices[asgn.StepID] = append(stepToIndices[asgn.StepID], i)
		}
	}

	for stepID, indices := range stepToIndices {
		if len(indices) <= 1 {
			continue
		}

		finding := RepairFinding{
			Code:        "DUPLICATE_ACTIVE_ASSIGNMENT",
			Severity:    SeverityCritical,
			Description: fmt.Sprintf("Step %s has %d duplicate active assignments", stepID, len(indices)),
			CanAutoFix:  true,
		}

		// Probe the step worker lease once using shared probe semantics.
		liveIndex := -1
		leaseState, diag, probeErr := s.probeWorkerLeaseWithDiag(projectID, stepID, "repair-probe")
		if leaseState == workerLeaseAmbiguous {
			report.Findings = append(report.Findings, RepairFinding{
				Code:        "WORKER_LEASE_PROBE_ERROR",
				Severity:    SeverityWarning,
				Description: fmt.Sprintf("Failed to probe worker lease for step %s (duplicate assignments): %v", stepID, probeErr),
				CanAutoFix:  false,
				FixNote:     "Ambiguous worker lease probe; duplicate active assignments left untouched",
			})
			continue
		}
		if leaseState == workerLeaseHeld {
			match, identified := false, false
			for _, idx := range indices {
				if m, id := leaseDiagMatchesAssignment(diag, state.Assignments[idx]); id {
					identified = true
					if m {
						match = true
						liveIndex = idx
						break
					}
				}
			}
			if !identified || !match {
				// The lease diagnostic either lacks identity fields or names a
				// holder that is not among these duplicates (different assignment,
				// instance, run or epoch), so the live holder's record cannot be
				// attributed safely. Guessing a winner here could abandon the live
				// worker's own record, so leave the duplicates alone and report it
				// instead of repairing blindly.
				report.Findings = append(report.Findings, RepairFinding{
					Code:        "DUPLICATE_ACTIVE_ASSIGNMENT_UNATTRIBUTED_LEASE",
					Severity:    SeverityWarning,
					Description: fmt.Sprintf("Step %s has %d duplicate active assignments but the live worker lease (assignment %q, instance %q, run %q, epoch %d) cannot be attributed to any of them", stepID, len(indices), diag.AssignmentID, diag.WorkerInstanceID, diag.RunID, diag.WorkerEpoch),
					CanAutoFix:  false,
					FixNote:     "Live lease holder is not uniquely attributed among the duplicate records; duplicates left untouched",
				})
				continue
			}
		}

		// Fallback 1: check state.Workers to see if any assigned worker is currently active on this step.
		// A busy record naming this step is not enough on its own: the worker may have
		// re-claimed the same step under a newer assignment, in which case the record
		// does not own any of these duplicates and must not be used to pick a winner.
		// Requiring positive ownership keeps the selection consistent with the clearing
		// rule applied to abandoned duplicates below.
		if liveIndex == -1 {
			for _, idx := range indices {
				wID := state.Assignments[idx].WorkerID
				w, ok := state.Workers[wID]
				if ok && w.Status == WorkerBusy && workerRecordOwnsAssignment(w, state.Assignments[idx]) {
					liveIndex = idx
					break
				}
			}
		}
		// Fallback 2: select assignment with freshest heartbeat / latest started time
		if liveIndex == -1 {
			bestTime := time.Time{}
			for _, idx := range indices {
				asgn := state.Assignments[idx]
				candidateTime := asgn.StartedAt
				if w, ok := state.Workers[asgn.WorkerID]; ok && w.LastHeartbeat.After(candidateTime) {
					candidateTime = w.LastHeartbeat
				}
				if liveIndex == -1 || candidateTime.After(bestTime) {
					bestTime = candidateTime
					liveIndex = idx
				}
			}
		}

		if dryRun {
			finding.SkippedFix = true
			finding.FixNote = fmt.Sprintf("Would keep assignment %s and abandon %d duplicates",
				state.Assignments[liveIndex].AssignmentID, len(indices)-1)
		} else {
			for _, idx := range indices {
				if idx == liveIndex {
					continue
				}
				asgn := &state.Assignments[idx]
				asgn.Status = AssignmentAbandoned
				asgn.CompletedAt = now
				asgn.Error = "duplicate assignment abandoned during repair"

				if w, ok := state.Workers[asgn.WorkerID]; ok {
					// Only clear the worker record that this duplicate actually owns.
					// Matching on CurrentStepID alone would also wipe a live worker that
					// re-claimed the same step under a newer assignment, so the record
					// must positively identify this assignment id (or, for legacy
					// records that persisted none, the same step plus instance/epoch).
					if workerRecordOwnsAssignment(w, *asgn) {
						w.CurrentStepID = ""
						w.CurrentAssignmentID = ""
						w.Status = WorkerFailed
						state.Workers[asgn.WorkerID] = w
						hbPath := filepath.Join(s.taskStore.Dir(), fmt.Sprintf("%s.%s.hb", projectID, asgn.WorkerID))
						_ = os.Remove(hbPath)
					}
				}
			}
			finding.Fixed = true
			finding.FixNote = fmt.Sprintf("Kept assignment %s and abandoned %d duplicates",
				state.Assignments[liveIndex].AssignmentID, len(indices)-1)
			changed = true
			report.Repaired = true
		}
		report.Findings = append(report.Findings, finding)
	}
	return changed
}

func (s *Store) repairAssignmentsUnknownStep(pt *task.PersistentTask, state *SwarmState, dryRun bool, report *RepairReport) bool {
	changed := false
	now := time.Now()
	for i := range state.Assignments {
		asgn := &state.Assignments[i]
		if pt.FindStep(asgn.StepID) == nil {
			finding := RepairFinding{
				Code:        "ASSIGNMENT_UNKNOWN_STEP",
				Severity:    SeverityWarning,
				Description: fmt.Sprintf("Assignment %s references step %s not present in task DAG", asgn.AssignmentID, asgn.StepID),
				CanAutoFix:  true,
			}
			if asgn.Status == AssignmentActive {
				if dryRun {
					finding.SkippedFix = true
					finding.FixNote = "Would abandon assignment referencing non-existent step"
				} else {
					asgn.Status = AssignmentAbandoned
					asgn.CompletedAt = now
					asgn.Error = "step not found in task plan; repaired"
					finding.Fixed = true
					finding.FixNote = "Marked assignment abandoned"
					changed = true
					report.Repaired = true
				}
			} else {
				finding.FixNote = "Historical record retained for audit trail"
			}
			report.Findings = append(report.Findings, finding)
		}
	}
	return changed
}

func (s *Store) repairStaleActiveAssignments(projectID string, pt *task.PersistentTask, state *SwarmState, dryRun bool, report *RepairReport) (taskDirty bool, stateDirty bool) {
	now := time.Now()
	isPausedProject := (state.Status == SwarmPaused || pt.Status == task.TaskPaused)
	isCancelledProject := (state.Status == SwarmCancelled || pt.Status == task.TaskCancelled)

	for i := range state.Assignments {
		asgn := &state.Assignments[i]
		if asgn.Status != AssignmentActive {
			continue
		}

		step := pt.FindStep(asgn.StepID)
		if step == nil {
			continue
		}

		leaseState, leaseDiag, probeErr := s.probeWorkerLeaseWithDiag(projectID, asgn.StepID, "repair-probe")
		leaseSupersededByOther := false
		if leaseState == workerLeaseHeld {
			// A held lease protects this assignment only when the lease actually
			// belongs to it. When the diagnostic positively attributes the lease to
			// a different assignment, run, worker instance or epoch, this record has
			// been superseded and must still be settled; treating any held lease as
			// "this assignment is live" would strand superseded records forever.
			// An unattributable lease is treated as possibly ours and left alone.
			match, identified := leaseDiagMatchesAssignment(leaseDiag, *asgn)
			if !identified || match {
				continue
			}
			leaseSupersededByOther = true
		}
		if leaseState == workerLeaseAmbiguous {
			report.Findings = append(report.Findings, RepairFinding{
				Code:        "WORKER_LEASE_PROBE_ERROR",
				Severity:    SeverityWarning,
				Description: fmt.Sprintf("Failed to probe worker lease for step %s (assignment %s): %v", asgn.StepID, asgn.AssignmentID, probeErr),
				CanAutoFix:  false,
				FixNote:     "Ambiguous worker lease probe; left untouched to avoid settling a potentially live worker",
			})
			continue
		}

		// The step-running reclaim path is only safe when no worker holds the
		// lease. When the lease is held by a different assignment this record is
		// superseded, so it must not drive the step's transition; it falls
		// through to the status-reconciliation path below, which settles the
		// record without touching the live attempt's step.
		if step.Status == task.StepRunning && !leaseSupersededByOther {
			matchesRunningStep := (step.AssignedWorker == "" || step.AssignedWorker == asgn.WorkerID) &&
				(step.ActiveAssignmentID == "" || step.ActiveAssignmentID == asgn.AssignmentID)
			finding := RepairFinding{
				Code:        "ABANDONED_ACTIVE_ASSIGNMENT",
				Severity:    SeverityCritical,
				Description: fmt.Sprintf("Assignment %s for worker %s on running step %s has no live worker lease", asgn.AssignmentID, asgn.WorkerID, asgn.StepID),
				CanAutoFix:  true,
			}
			if dryRun {
				finding.SkippedFix = true
				finding.FixNote = "Would reclaim abandoned active assignment and settle its run"
			} else {
				isCancelled := isCancelledProject || asgn.Cause == CauseOperatorCancel
				isPaused := isPausedProject || asgn.Cause == CauseOperatorPause
				asgn.CompletedAt = now
				var nextWorkerStatus WorkerStatus
				if isCancelled {
					asgn.Status = AssignmentCancelled
					asgn.Outcome = StepOutcomeCancelled
					asgn.Cause = CauseOperatorCancel
					asgn.Error = fmt.Sprintf("worker %s assignment cancelled during repair", asgn.WorkerID)
					nextWorkerStatus = WorkerStopped
				} else if isPaused {
					asgn.Status = AssignmentPaused
					asgn.Outcome = StepOutcomePaused
					asgn.Cause = CauseOperatorPause
					asgn.Error = fmt.Sprintf("worker %s assignment paused during repair", asgn.WorkerID)
					nextWorkerStatus = WorkerStopped
				} else {
					asgn.Status = AssignmentAbandoned
					asgn.Outcome = StepOutcomeAbandoned
					asgn.Cause = CauseWorkerAbandoned
					asgn.Error = fmt.Sprintf("worker %s abandoned assignment (lease not held during repair)", asgn.WorkerID)
					nextWorkerStatus = WorkerFailed
				}

				exitCode := task.ExitTerminal
				if isPaused {
					exitCode = task.ExitPaused
				}
				if asgn.RunID != "" && pt.SettleAbandonedRun(asgn.RunID, asgn.Error, exitCode, now) {
					taskDirty = true
				}
				if matchesRunningStep {
					if step.AssignedRun != "" && step.AssignedRun != asgn.RunID {
						if pt.SettleAbandonedRun(step.AssignedRun, asgn.Error, exitCode, now) {
							taskDirty = true
						}
					}
					if isCancelled {
						step.Status = task.StepCancelled
					} else if isPaused {
						step.Status = task.StepReady
						if step.RetryCount > 0 {
							step.RetryCount--
						}
					} else if step.RetryCount < step.MaxRetries {
						step.Status = task.StepReady
					} else {
						step.Status = task.StepBlocked
						step.Error = "max retries exceeded after abandoned worker assignment"
					}
					step.AssignedWorker = ""
					step.WorkerInstanceID = ""
					step.WorkerEpoch = 0
					step.ActiveAssignmentID = ""
					step.AssignedRun = ""
					clearAttemptEvidence(step, now, fmt.Sprintf("abandoned assignment repaired (%s)", asgn.Cause))
					taskDirty = true
				}

				if w, ok := state.Workers[asgn.WorkerID]; ok {
					if workerRecordOwnsAssignment(w, *asgn) {
						w.Status = nextWorkerStatus
						w.CurrentStepID = ""
						w.CurrentAssignmentID = ""
						state.Workers[asgn.WorkerID] = w
						hbPath := filepath.Join(s.taskStore.Dir(), fmt.Sprintf("%s.%s.hb", projectID, asgn.WorkerID))
						_ = os.Remove(hbPath)
					}
				}
				state.EvidenceGeneration++
				stateDirty = true
				finding.Fixed = true
				finding.FixNote = fmt.Sprintf("Reclaimed abandoned assignment (%s) and settled step %s", asgn.Status, step.ID)
				report.Repaired = true
			}
			report.Findings = append(report.Findings, finding)
			continue
		}

		code := "STALE_ACTIVE_ASSIGNMENT"
		description := fmt.Sprintf("Assignment %s for worker %s on step %s is active while task step status is %s", asgn.AssignmentID, asgn.WorkerID, asgn.StepID, step.Status)
		if leaseSupersededByOther {
			code = "SUPERSEDED_ACTIVE_ASSIGNMENT"
			description = fmt.Sprintf("Assignment %s for worker %s on step %s is superseded by the live worker lease (assignment %q, instance %q, epoch %d)", asgn.AssignmentID, asgn.WorkerID, asgn.StepID, leaseDiag.AssignmentID, leaseDiag.WorkerInstanceID, leaseDiag.WorkerEpoch)
		}
		finding := RepairFinding{
			Code:        code,
			Severity:    SeverityWarning,
			Description: description,
			CanAutoFix:  true,
		}

		if dryRun {
			finding.SkippedFix = true
			finding.FixNote = fmt.Sprintf("Would reconcile stale active assignment to match step status %s", step.Status)
		} else {
			asgn.CompletedAt = now
			switch {
			case leaseSupersededByOther:
				asgn.Status = AssignmentAbandoned
				asgn.Outcome = StepOutcomeAbandoned
				asgn.Cause = CauseWorkerAbandoned
				asgn.Error = fmt.Sprintf("worker %s assignment superseded by live worker lease (assignment %q, instance %q, epoch %d)", asgn.WorkerID, leaseDiag.AssignmentID, leaseDiag.WorkerInstanceID, leaseDiag.WorkerEpoch)
			case step.Status == task.StepComplete || step.Status == task.StepDone:
				asgn.Status = AssignmentCompleted
				asgn.Outcome = StepOutcomeCompleted
				asgn.Cause = CauseCompleted
			case step.Status == task.StepCancelled || isCancelledProject:
				asgn.Status = AssignmentCancelled
				asgn.Outcome = StepOutcomeCancelled
				asgn.Cause = CauseOperatorCancel
				asgn.Error = "reconciled stale active assignment: cancelled"
			case step.Status == task.StepReady && isPausedProject:
				asgn.Status = AssignmentPaused
				asgn.Outcome = StepOutcomePaused
				asgn.Cause = CauseOperatorPause
				asgn.Error = "reconciled stale active assignment: paused"
			case step.Status == task.StepFailed || step.Status == task.StepBlocked:
				asgn.Status = AssignmentFailed
				asgn.Outcome = StepOutcomeFailed
				asgn.Cause = CauseRuntimeError
				asgn.Error = fmt.Sprintf("reconciled stale active assignment: step status %s", step.Status)
			default:
				asgn.Status = AssignmentAbandoned
				asgn.Outcome = StepOutcomeFailed
				asgn.Cause = CauseRuntimeError
				asgn.Error = fmt.Sprintf("reconciled stale active assignment: step status %s", step.Status)
			}

			if w, ok := state.Workers[asgn.WorkerID]; ok {
				if workerRecordOwnsAssignment(w, *asgn) {
					w.CurrentStepID = ""
					w.CurrentAssignmentID = ""
					switch asgn.Status {
					case AssignmentCompleted, AssignmentPaused:
						w.Status = WorkerIdle
					case AssignmentCancelled:
						w.Status = WorkerStopped
					default:
						w.Status = WorkerFailed
					}
					state.Workers[asgn.WorkerID] = w
					hbPath := filepath.Join(s.taskStore.Dir(), fmt.Sprintf("%s.%s.hb", projectID, asgn.WorkerID))
					_ = os.Remove(hbPath)
				}
			}

			if asgn.RunID != "" && (leaseSupersededByOther || (step.Status != task.StepComplete && step.Status != task.StepDone)) {
				if pt.SettleAbandonedRun(asgn.RunID, asgn.Error, task.ExitTerminal, now) {
					taskDirty = true
				}
			}

			finding.Fixed = true
			finding.FixNote = fmt.Sprintf("Reconciled stale active assignment to %s", asgn.Status)
			stateDirty = true
			report.Repaired = true
		}
		report.Findings = append(report.Findings, finding)
	}
	return taskDirty, stateDirty
}

func (s *Store) repairStrandedRunningSteps(projectID string, pt *task.PersistentTask, state *SwarmState, dryRun bool, report *RepairReport) (bool, map[string]struct{}) {
	changed := false
	protectedRunIDs := make(map[string]struct{})
	isPausedProject := (state.Status == SwarmPaused || pt.Status == task.TaskPaused)
	isCancelledProject := (state.Status == SwarmCancelled || pt.Status == task.TaskCancelled)
	for i := range pt.Steps {
		step := &pt.Steps[i]
		if step.Status != task.StepRunning {
			continue
		}

		hasActiveAsgn := false
		for _, asgn := range state.Assignments {
			if asgn.StepID == step.ID && asgn.Status == AssignmentActive {
				hasActiveAsgn = true
				break
			}
		}

		if !hasActiveAsgn {
			leaseState, probeErr := s.probeWorkerLease(projectID, step.ID, "repair-probe")
			switch leaseState {
			case workerLeaseAbsent:
				// No worker holds the lease -> truly stranded

				finding := RepairFinding{
					Code:        "STRANDED_RUNNING_STEP",
					Severity:    SeverityCritical,
					Description: fmt.Sprintf("Step %s is StepRunning but has no active assignment and no live worker lease", step.ID),
					CanAutoFix:  true,
				}

				if dryRun {
					finding.SkippedFix = true
					if isCancelledProject {
						finding.FixNote = "Would mark step StepCancelled (project cancelled)"
					} else if isPausedProject {
						finding.FixNote = "Would reset step to StepReady without consuming retry (project paused)"
					} else if step.RetryCount < step.MaxRetries {
						finding.FixNote = fmt.Sprintf("Would reset step to StepReady (retry count %d/%d)", step.RetryCount, step.MaxRetries)
					} else {
						finding.FixNote = "Would block step (max retries reached)"
					}
				} else {
					strandedRunID := step.AssignedRun
					step.AssignedWorker = ""
					step.WorkerInstanceID = ""
					step.WorkerEpoch = 0
					step.ActiveAssignmentID = ""
					step.AssignedRun = ""
					clearAttemptEvidence(step, time.Now(), "stranded running step repaired; attempt evidence invalidated")
					if strandedRunID != "" {
						exitCode := task.ExitTerminal
						if isPausedProject {
							exitCode = task.ExitPaused
						}
						pt.SettleAbandonedRun(strandedRunID, "stranded running step repaired", exitCode, time.Now())
					}

					if isCancelledProject {
						step.Status = task.StepCancelled
						finding.FixNote = "Marked step StepCancelled (project cancelled)"
					} else if isPausedProject {
						step.Status = task.StepReady
						if step.RetryCount > 0 {
							step.RetryCount--
						}
						finding.FixNote = "Reset step to StepReady without consuming retry (project paused)"
					} else if step.RetryCount < step.MaxRetries {
						step.Status = task.StepReady
						finding.FixNote = fmt.Sprintf("Reset step to StepReady (retry count %d/%d)", step.RetryCount, step.MaxRetries)
					} else {
						step.Status = task.StepBlocked
						step.Error = "max retries exceeded during repair"
						finding.FixNote = "Marked step StepBlocked (max retries exceeded)"
					}
					finding.Fixed = true
					changed = true
					report.Repaired = true
				}
				report.Findings = append(report.Findings, finding)
			case workerLeaseHeld:
				// Worker process is alive but missing assignment record
				protectStepRunIDs(step, pt, protectedRunIDs)
				report.Findings = append(report.Findings, RepairFinding{
					Code:        "RUNNING_STEP_MISSING_ASSIGNMENT",
					Severity:    SeverityWarning,
					Description: fmt.Sprintf("Step %s is running under active worker lease but lacks assignment record", step.ID),
					CanAutoFix:  false,
					FixNote:     "Worker lease is held; left untouched to prevent interrupting live execution",
				})
			case workerLeaseAmbiguous:
				// Ambiguous probe error: fail safely and protect the run reservation
				protectStepRunIDs(step, pt, protectedRunIDs)
				report.Findings = append(report.Findings, RepairFinding{
					Code:        "WORKER_LEASE_PROBE_ERROR",
					Severity:    SeverityWarning,
					Description: fmt.Sprintf("Failed to probe worker lease for stranded step %s: %v", step.ID, probeErr),
					CanAutoFix:  false,
					FixNote:     "Ambiguous worker lease probe; left untouched to avoid settling a potentially live worker",
				})
			}
		}
	}
	return changed, protectedRunIDs
}

func (s *Store) repairDanglingReservations(projectID string, pt *task.PersistentTask, state *SwarmState, protectedRunIDs map[string]struct{}, dryRun bool, report *RepairReport) bool {
	activeRunIDs := make(map[string]struct{}, len(protectedRunIDs))
	for runID := range protectedRunIDs {
		if runID != "" {
			activeRunIDs[runID] = struct{}{}
		}
	}
	for _, asgn := range state.Assignments {
		if asgn.Status == AssignmentActive && asgn.RunID != "" && !isSupersededAssignment(asgn, pt) {
			leaseState, probeErr := s.probeWorkerLease(projectID, asgn.StepID, "repair-probe")
			if leaseState != workerLeaseAbsent {
				activeRunIDs[asgn.RunID] = struct{}{}
			}
			if leaseState == workerLeaseAmbiguous {
				report.Findings = append(report.Findings, RepairFinding{
					Code:        "WORKER_LEASE_PROBE_ERROR",
					Severity:    SeverityWarning,
					Description: fmt.Sprintf("Failed to probe worker lease for step %s (assignment %s): %v", asgn.StepID, asgn.AssignmentID, probeErr),
					CanAutoFix:  false,
					FixNote:     "Ambiguous worker lease probe; left untouched to avoid settling a potentially live worker",
				})
			}
		}
	}
	for i := range pt.Steps {
		step := &pt.Steps[i]
		if step.Status != task.StepRunning {
			continue
		}
		if step.AssignedRun != "" {
			if _, already := activeRunIDs[step.AssignedRun]; already {
				continue
			}
		}
		leaseState, probeErr := s.probeWorkerLease(projectID, step.ID, "repair-probe")
		if leaseState != workerLeaseAbsent {
			protectStepRunIDs(step, pt, activeRunIDs)
		}
		if leaseState == workerLeaseAmbiguous {
			report.Findings = append(report.Findings, RepairFinding{
				Code:        "WORKER_LEASE_PROBE_ERROR",
				Severity:    SeverityWarning,
				Description: fmt.Sprintf("Failed to probe worker lease for running step %s: %v", step.ID, probeErr),
				CanAutoFix:  false,
				FixNote:     "Ambiguous worker lease probe; left untouched to avoid settling a potentially live worker",
			})
		}
	}

	seen := make(map[string]struct{})
	var danglingRunIDs []string
	for runID := range pt.ActiveReservations {
		if runID == "" {
			continue
		}
		if _, active := activeRunIDs[runID]; !active {
			if _, ok := seen[runID]; !ok {
				seen[runID] = struct{}{}
				danglingRunIDs = append(danglingRunIDs, runID)
			}
		}
	}
	if pt.ActiveReservation != nil && pt.ActiveReservation.RunID != "" {
		runID := pt.ActiveReservation.RunID
		if _, active := activeRunIDs[runID]; !active {
			if _, ok := seen[runID]; !ok {
				seen[runID] = struct{}{}
				danglingRunIDs = append(danglingRunIDs, runID)
			}
		}
	}
	sort.Strings(danglingRunIDs)

	taskDirty := false
	for _, runID := range danglingRunIDs {
		finding := RepairFinding{
			Code:        "DANGLING_TURN_RESERVATION",
			Severity:    SeverityWarning,
			Description: fmt.Sprintf("Task has dangling turn reservation for run %s with no active swarm assignment", runID),
			CanAutoFix:  true,
		}
		if dryRun {
			finding.SkippedFix = true
			finding.FixNote = fmt.Sprintf("Would reconcile dangling turn reservation for run %s", runID)
		} else {
			if pt.SettleAbandonedRun(runID, "dangling worker turn reservation repaired", task.ExitTerminal, time.Now()) {
				taskDirty = true
			}
			finding.Fixed = true
			finding.FixNote = fmt.Sprintf("Reconciled dangling turn reservation for run %s", runID)
			report.Repaired = true
		}
		report.Findings = append(report.Findings, finding)
	}
	return taskDirty
}

func (s *Store) repairStatusConsistency(pt *task.PersistentTask, state *SwarmState, dryRun bool, report *RepairReport) bool {
	changed := false

	// Status mismatch: Cancelled (checked before completion so cancelled tasks/swarms are not marked complete)
	if pt.Status == task.TaskCancelled && state.Status != SwarmCancelled {
		finding := RepairFinding{
			Code:        "STATUS_MISMATCH_CANCELLED",
			Severity:    SeverityWarning,
			Description: fmt.Sprintf("Task is cancelled (%s) but swarm status is %s", pt.Status, state.Status),
			CanAutoFix:  true,
		}
		if dryRun {
			finding.SkippedFix = true
			finding.FixNote = "Would update swarm status to SwarmCancelled"
		} else {
			state.Status = SwarmCancelled
			finding.Fixed = true
			finding.FixNote = "Set swarm status to cancelled"
			changed = true
			report.Repaired = true
		}
		report.Findings = append(report.Findings, finding)
	} else if state.Status == SwarmCancelled && pt.Status != task.TaskCancelled {
		finding := RepairFinding{
			Code:        "STATUS_MISMATCH_CANCELLED",
			Severity:    SeverityWarning,
			Description: fmt.Sprintf("Swarm is cancelled (%s) but task status is %s", state.Status, pt.Status),
			CanAutoFix:  true,
		}
		if dryRun {
			finding.SkippedFix = true
			finding.FixNote = "Would update task status to TaskCancelled"
		} else {
			pt.Status = task.TaskCancelled
			finding.Fixed = true
			finding.FixNote = "Set task status to cancelled"
			changed = true
			report.Repaired = true
		}
		report.Findings = append(report.Findings, finding)
	}

	// Check if all steps are terminal
	dagComplete, _ := task.IsDAGComplete(pt.Steps)

	// If DAG complete but swarm running: update to complete
	if dagComplete && len(pt.Steps) > 0 && state.Status == SwarmRunning && pt.Status != task.TaskCancelled && pt.Status != task.TaskPaused && pt.Status != task.TaskBlocked {
		finding := RepairFinding{
			Code:        "SWARM_STATUS_STALE",
			Severity:    SeverityWarning,
			Description: "All DAG steps are terminal but swarm state is still marked running",
			CanAutoFix:  true,
		}
		if dryRun {
			finding.SkippedFix = true
			finding.FixNote = "Would update swarm and task status to complete"
		} else {
			state.Status = SwarmComplete
			pt.Status = task.TaskComplete
			finding.Fixed = true
			finding.FixNote = "Updated swarm and task status to complete"
			changed = true
			report.Repaired = true
		}
		report.Findings = append(report.Findings, finding)
	}

	return changed
}

// FormatHumanReport renders a RepairReport into clean CLI text.
func FormatHumanReport(report *RepairReport) string {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("Swarm Repair Report: %s\n", report.ProjectID))
	if report.DryRun {
		sb.WriteString("Mode: dry-run (inspection only, no changes applied)\n")
	} else {
		sb.WriteString("Mode: live (remediation applied)\n")
	}
	sb.WriteString(strings.Repeat("─", 60) + "\n")

	if len(report.Findings) == 0 {
		sb.WriteString("No anomalies or corruption detected. State is clean.\n")
		return sb.String()
	}

	criticalCount := 0
	warningCount := 0
	infoCount := 0
	for _, f := range report.Findings {
		switch f.Severity {
		case SeverityCritical:
			criticalCount++
		case SeverityWarning:
			warningCount++
		case SeverityInfo:
			infoCount++
		}
	}

	sb.WriteString(fmt.Sprintf("Findings: %d (%d critical, %d warning, %d info)\n\n",
		len(report.Findings), criticalCount, warningCount, infoCount))

	for _, f := range report.Findings {
		sb.WriteString(fmt.Sprintf("[%s] %s\n", strings.ToUpper(string(f.Severity)), f.Code))
		sb.WriteString(fmt.Sprintf("  Description: %s\n", f.Description))
		if f.Fixed {
			sb.WriteString("  Status:      Remediated\n")
		} else if f.SkippedFix {
			sb.WriteString("  Status:      Pending (dry-run)\n")
		} else {
			sb.WriteString("  Status:      Manual action required\n")
		}
		if f.FixNote != "" {
			sb.WriteString(fmt.Sprintf("  Note:        %s\n", f.FixNote))
		}
		sb.WriteString("\n")
	}

	if len(report.TmpFilesRemoved) > 0 {
		sb.WriteString(fmt.Sprintf("Stale temp files removed: %s\n", strings.Join(report.TmpFilesRemoved, ", ")))
	}

	sb.WriteString(strings.Repeat("─", 60) + "\n")
	if report.Repaired {
		sb.WriteString("Result: Remediation successful. Run 'ff swarm resume <project-id>' to continue.\n")
	} else if report.DryRun && (criticalCount > 0 || warningCount > 0) {
		sb.WriteString("Result: Anomalies detected. Run 'ff swarm repair <project-id>' without --dry-run to apply fixes.\n")
	} else {
		sb.WriteString("Result: Inspection complete.\n")
	}

	return sb.String()
}
