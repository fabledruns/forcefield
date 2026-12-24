package swarm

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"forcefield/internal/task"
)

// TestPhase15A1_DuplicateRepairPreservesLiveWorkerRecord covers audit finding 1.
//
// Two AssignmentActive records share the same WorkerID on one step, which is the
// exact shape the audit described: the worker re-claimed the step under a newer
// assignment without the older record being settled. Abandoning the stale
// duplicate must not clear or fail the WorkerRecord that the live assignment
// owns, and must not delete the live worker's heartbeat file.
func TestPhase15A1_DuplicateRepairPreservesLiveWorkerRecord(t *testing.T) {
	ctx := context.Background()
	swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
	defer cleanup()

	projectID := "proj-15a1-dup-same-worker"
	pt := task.NewTaskWithID(projectID, "15A1 Dup Same Worker", "Live worker record survives duplicate repair")
	pt.Steps = []task.PlanStep{
		{ID: "step-1", Title: "Step 1", Intent: task.IntentResearch, Status: task.StepRunning, AssignedAgent: "research", MaxRetries: 2},
	}
	sw := NewSwarmState(projectID, 2)
	if err := swarmStore.CreateProject(ctx, pt, sw); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	lock, err := taskStore.AcquireLock(ctx, projectID, task.LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("AcquireLock: %v", err)
	}
	state, err := swarmStore.LoadSwarm(projectID)
	if err != nil {
		_ = lock.Release()
		t.Fatalf("LoadSwarm: %v", err)
	}

	// Both duplicate records belong to worker-1 on step-1: asgn-old is stale,
	// asgn-live is the assignment the worker currently owns.
	state.Assignments = []AssignmentRecord{
		{
			AssignmentID:     "asgn-old",
			StepID:           "step-1",
			WorkerID:         "worker-1",
			WorkerInstanceID: "winst-1",
			WorkerEpoch:      3,
			RunID:            "wrun-old",
			Status:           AssignmentActive,
			StartedAt:        time.Now().Add(-2 * time.Minute),
		},
		{
			AssignmentID:     "asgn-live",
			StepID:           "step-1",
			WorkerID:         "worker-1",
			WorkerInstanceID: "winst-1",
			WorkerEpoch:      4,
			RunID:            "wrun-live",
			Status:           AssignmentActive,
			StartedAt:        time.Now().Add(-10 * time.Second),
		},
	}
	state.Workers["worker-1"] = WorkerRecord{
		WorkerID:            "worker-1",
		Status:              WorkerBusy,
		CurrentStepID:       "step-1",
		CurrentAssignmentID: "asgn-live",
		WorkerInstanceID:    "winst-1",
		WorkerEpoch:         4,
		AssignedAt:          time.Now().Add(-10 * time.Second),
		LastHeartbeat:       time.Now(),
	}
	if err := swarmStore.SaveSwarm(state); err != nil {
		_ = lock.Release()
		t.Fatalf("SaveSwarm: %v", err)
	}
	_ = lock.Release()

	// The live assignment holds the real Tier 3 worker lease, so repair can
	// attribute the lease to asgn-live rather than guessing.
	lease, err := taskStore.AcquireWorkerLease(ctx, projectID, "step-1", "worker-1", task.LockOptions{
		Timeout:          0,
		RunID:            "wrun-live",
		WorkerInstanceID: "winst-1",
		AssignmentID:     "asgn-live",
		WorkerEpoch:      4,
	})
	if err != nil {
		t.Fatalf("AcquireWorkerLease: %v", err)
	}
	defer func() { _ = lease.Release() }()

	// Seed the live worker's heartbeat file so deletion is observable.
	hbPath := filepath.Join(taskStore.Dir(), projectID+".worker-1.hb")
	if err := os.WriteFile(hbPath, []byte("live"), 0o600); err != nil {
		t.Fatalf("seed heartbeat file: %v", err)
	}

	report, err := swarmStore.RepairSwarm(ctx, projectID, false)
	if err != nil {
		t.Fatalf("RepairSwarm: %v", err)
	}
	if !report.Repaired {
		t.Fatalf("expected Repaired=true, got %+v", report)
	}

	reloaded, err := swarmStore.LoadSwarm(projectID)
	if err != nil {
		t.Fatalf("LoadSwarm after repair: %v", err)
	}
	for _, a := range reloaded.Assignments {
		switch a.AssignmentID {
		case "asgn-live":
			if a.Status != AssignmentActive {
				t.Fatalf("live assignment asgn-live abandoned: %+v", a)
			}
		case "asgn-old":
			if a.Status != AssignmentAbandoned {
				t.Fatalf("stale duplicate asgn-old not abandoned: %+v", a)
			}
		}
	}

	liveWorker, ok := reloaded.Workers["worker-1"]
	if !ok {
		t.Fatal("live worker record worker-1 disappeared during duplicate repair")
	}
	if liveWorker.Status != WorkerBusy {
		t.Fatalf("live worker status = %s, want %s (record was cleared by the duplicate it does not own)", liveWorker.Status, WorkerBusy)
	}
	if liveWorker.CurrentStepID != "step-1" {
		t.Fatalf("live worker CurrentStepID = %q, want %q", liveWorker.CurrentStepID, "step-1")
	}
	if liveWorker.CurrentAssignmentID != "asgn-live" {
		t.Fatalf("live worker CurrentAssignmentID = %q, want %q", liveWorker.CurrentAssignmentID, "asgn-live")
	}
	if _, statErr := os.Stat(hbPath); statErr != nil {
		t.Fatalf("live worker heartbeat file removed during duplicate repair: %v", statErr)
	}
}

// TestPhase15A1_DuplicateRepairFallbackSelectionUsesOwnership covers the specific
// defect reported as audit finding 1: with no worker lease held, duplicate repair
// falls back to selecting a survivor from WorkerRecords. Keying that selection on
// CurrentStepID alone lets a busy record that belongs to a *different* assignment
// on the same step pick the losing duplicate, after which the owner check clears
// the live worker's record anyway. Selection must require positive ownership.
func TestPhase15A1_DuplicateRepairFallbackSelectionUsesOwnership(t *testing.T) {
	ctx := context.Background()
	swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
	defer cleanup()

	projectID := "proj-15a1-dup-fallback"
	pt := task.NewTaskWithID(projectID, "15A1 Dup Fallback", "Fallback selection requires ownership")
	pt.Steps = []task.PlanStep{
		{ID: "step-1", Title: "Step 1", Intent: task.IntentResearch, Status: task.StepRunning, AssignedAgent: "research", MaxRetries: 2},
	}
	sw := NewSwarmState(projectID, 2)
	if err := swarmStore.CreateProject(ctx, pt, sw); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	lock, err := taskStore.AcquireLock(ctx, projectID, task.LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("AcquireLock: %v", err)
	}
	state, err := swarmStore.LoadSwarm(projectID)
	if err != nil {
		_ = lock.Release()
		t.Fatalf("LoadSwarm: %v", err)
	}
	// Two active duplicates for worker-1 on step-1: asgn-old is the abandoned
	// attempt, asgn-live is the attempt the worker record actually owns. The
	// stale record is newer by StartedAt so the freshest-time fallback would pick
	// the wrong one if ownership were not consulted.
	state.Workers["worker-1"] = WorkerRecord{
		WorkerID:            "worker-1",
		Status:              WorkerBusy,
		CurrentStepID:       "step-1",
		CurrentAssignmentID: "asgn-live",
		WorkerEpoch:         4,
		LastHeartbeat:       time.Now(),
	}
	state.Assignments = []AssignmentRecord{
		{AssignmentID: "asgn-old", StepID: "step-1", WorkerID: "worker-1", WorkerEpoch: 3, RunID: "wrun-old", Status: AssignmentActive, StartedAt: time.Now()},
		{AssignmentID: "asgn-live", StepID: "step-1", WorkerID: "worker-1", WorkerEpoch: 4, RunID: "wrun-live", Status: AssignmentActive, StartedAt: time.Now().Add(-time.Minute)},
	}
	if err := swarmStore.SaveSwarm(state); err != nil {
		_ = lock.Release()
		t.Fatalf("SaveSwarm: %v", err)
	}
	_ = lock.Release()

	// Exercise the duplicate stage in isolation. RepairSwarm runs later stages
	// too, and with no lease held the stale stage would legitimately reclaim
	// both records, hiding which duplicate the selection logic chose.
	stage, err := swarmStore.LoadSwarm(projectID)
	if err != nil {
		t.Fatalf("LoadSwarm for stage: %v", err)
	}
	report := &RepairReport{}
	if !swarmStore.repairDuplicateActiveAssignments(projectID, stage, false, report) {
		t.Fatalf("repairDuplicateActiveAssignments reported no change on duplicate state: %+v", report.Findings)
	}

	byID := make(map[string]AssignmentRecord, len(stage.Assignments))
	for _, a := range stage.Assignments {
		byID[a.AssignmentID] = a
	}
	if got := byID["asgn-live"].Status; got != AssignmentActive {
		t.Fatalf("asgn-live (owned by worker-1) status = %s, want %s; the stage kept the wrong duplicate (report=%+v)", got, AssignmentActive, report.Findings)
	}
	if got := byID["asgn-old"].Status; got != AssignmentAbandoned {
		t.Fatalf("asgn-old status = %s, want %s", got, AssignmentAbandoned)
	}

	w := stage.Workers["worker-1"]
	if w.Status != WorkerBusy {
		t.Fatalf("live worker-1 status = %s, want %s; its record was cleared by a duplicate it does not own", w.Status, WorkerBusy)
	}
	if w.CurrentAssignmentID != "asgn-live" || w.CurrentStepID != "step-1" {
		t.Fatalf("live worker-1 record mutated: %+v", w)
	}
}

// TestPhase15A1_DuplicateRepairUnattributedLeaseLeavesDuplicatesAlone covers the
// fail-safe branch of duplicate repair: when the live lease names a holder that
// matches none of the duplicate records, repair must not guess a winner.
func TestPhase15A1_DuplicateRepairUnattributedLeaseLeavesDuplicatesAlone(t *testing.T) {
	ctx := context.Background()
	swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
	defer cleanup()

	projectID := "proj-15a1-dup-unattributed"
	pt := task.NewTaskWithID(projectID, "15A1 Dup Unattributed", "Unattributed lease leaves duplicates intact")
	pt.Steps = []task.PlanStep{
		{ID: "step-1", Title: "Step 1", Intent: task.IntentResearch, Status: task.StepRunning, AssignedAgent: "research", MaxRetries: 2},
	}
	sw := NewSwarmState(projectID, 2)
	if err := swarmStore.CreateProject(ctx, pt, sw); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	lock, err := taskStore.AcquireLock(ctx, projectID, task.LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("AcquireLock: %v", err)
	}
	state, err := swarmStore.LoadSwarm(projectID)
	if err != nil {
		_ = lock.Release()
		t.Fatalf("LoadSwarm: %v", err)
	}
	state.Workers["worker-a"] = WorkerRecord{WorkerID: "worker-a", Status: WorkerBusy, CurrentStepID: "step-1", CurrentAssignmentID: "asgn-a", WorkerEpoch: 1, LastHeartbeat: time.Now()}
	state.Workers["worker-b"] = WorkerRecord{WorkerID: "worker-b", Status: WorkerBusy, CurrentStepID: "step-1", CurrentAssignmentID: "asgn-b", WorkerEpoch: 2, LastHeartbeat: time.Now()}
	state.Assignments = []AssignmentRecord{
		{AssignmentID: "asgn-a", StepID: "step-1", WorkerID: "worker-a", WorkerEpoch: 1, RunID: "wrun-a", Status: AssignmentActive, StartedAt: time.Now().Add(-time.Minute)},
		{AssignmentID: "asgn-b", StepID: "step-1", WorkerID: "worker-b", WorkerEpoch: 2, RunID: "wrun-b", Status: AssignmentActive, StartedAt: time.Now()},
	}
	if err := swarmStore.SaveSwarm(state); err != nil {
		_ = lock.Release()
		t.Fatalf("SaveSwarm: %v", err)
	}
	_ = lock.Release()

	// The live lease names an attempt that is not among the duplicate records.
	lease, err := taskStore.AcquireWorkerLease(ctx, projectID, "step-1", "worker-c", task.LockOptions{
		Timeout:          0,
		RunID:            "wrun-c",
		WorkerInstanceID: "winst-c",
		AssignmentID:     "asgn-c",
		WorkerEpoch:      9,
	})
	if err != nil {
		t.Fatalf("AcquireWorkerLease: %v", err)
	}
	defer func() { _ = lease.Release() }()

	// RepairSwarm applies stages in order. The duplicate stage must decline to pick
	// a winner here, but the later stale/superseded stage is still allowed to
	// settle each record the live lease positively disqualifies. What must never
	// happen is a duplicate-stage guess, which stamps a specific error string.
	report, err := swarmStore.RepairSwarm(ctx, projectID, false)
	if err != nil {
		t.Fatalf("RepairSwarm: %v", err)
	}
	sawUnattributed := false
	for _, f := range report.Findings {
		switch f.Code {
		case "DUPLICATE_ACTIVE_ASSIGNMENT_UNATTRIBUTED_LEASE":
			sawUnattributed = true
		case "DUPLICATE_ACTIVE_ASSIGNMENT":
			if f.Fixed {
				t.Fatalf("duplicate stage guessed a winner for an unattributed live lease: %+v", f)
			}
		}
	}
	if !sawUnattributed {
		t.Fatalf("expected DUPLICATE_ACTIVE_ASSIGNMENT_UNATTRIBUTED_LEASE finding, got %+v", report.Findings)
	}

	reloaded, err := swarmStore.LoadSwarm(projectID)
	if err != nil {
		t.Fatalf("LoadSwarm after repair: %v", err)
	}
	for _, a := range reloaded.Assignments {
		if a.Error == "duplicate assignment abandoned during repair" {
			t.Fatalf("assignment %s was settled by a duplicate-stage guess: %+v", a.AssignmentID, a)
		}
	}
}

// TestPhase15A1_StaleAssignmentSupersededByAnotherWorker covers audit finding 2.
//
// A single stale AssignmentActive for worker-1 on step-1 must be settled when a
// different worker (worker-2) holds the live Tier 3 lease for that same step,
// even though there is no duplicate active record to trigger the duplicate path.
func TestPhase15A1_StaleAssignmentSupersededByAnotherWorker(t *testing.T) {
	ctx := context.Background()
	swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
	defer cleanup()

	projectID := "proj-15a1-superseded"
	pt := task.NewTaskWithID(projectID, "15A1 Superseded", "Superseded stale assignment is settled")
	pt.Steps = []task.PlanStep{
		{ID: "step-1", Title: "Step 1", Intent: task.IntentResearch, Status: task.StepReady, AssignedAgent: "research", MaxRetries: 2},
	}
	sw := NewSwarmState(projectID, 2)
	if err := swarmStore.CreateProject(ctx, pt, sw); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	lock, err := taskStore.AcquireLock(ctx, projectID, task.LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("AcquireLock: %v", err)
	}
	state, err := swarmStore.LoadSwarm(projectID)
	if err != nil {
		_ = lock.Release()
		t.Fatalf("LoadSwarm: %v", err)
	}
	state.Workers["worker-1"] = WorkerRecord{WorkerID: "worker-1", Status: WorkerBusy, CurrentStepID: "step-1", CurrentAssignmentID: "asgn-stale", WorkerEpoch: 2, LastHeartbeat: time.Now().Add(-time.Minute)}
	state.Workers["worker-2"] = WorkerRecord{WorkerID: "worker-2", Status: WorkerBusy, CurrentStepID: "step-1", CurrentAssignmentID: "asgn-live", WorkerEpoch: 5, LastHeartbeat: time.Now()}
	state.Assignments = []AssignmentRecord{
		{AssignmentID: "asgn-stale", StepID: "step-1", WorkerID: "worker-1", WorkerEpoch: 2, RunID: "wrun-stale", Status: AssignmentActive, StartedAt: time.Now().Add(-time.Minute)},
	}
	if err := swarmStore.SaveSwarm(state); err != nil {
		_ = lock.Release()
		t.Fatalf("SaveSwarm: %v", err)
	}
	_ = lock.Release()

	lease, err := taskStore.AcquireWorkerLease(ctx, projectID, "step-1", "worker-2", task.LockOptions{
		Timeout:          0,
		RunID:            "wrun-live",
		WorkerInstanceID: "winst-2",
		AssignmentID:     "asgn-live",
		WorkerEpoch:      5,
	})
	if err != nil {
		t.Fatalf("AcquireWorkerLease: %v", err)
	}
	defer func() { _ = lease.Release() }()

	report, err := swarmStore.RepairSwarm(ctx, projectID, false)
	if err != nil {
		t.Fatalf("RepairSwarm: %v", err)
	}

	sawSuperseded := false
	for _, f := range report.Findings {
		if f.Code == "SUPERSEDED_ACTIVE_ASSIGNMENT" {
			sawSuperseded = true
		}
	}
	if !sawSuperseded {
		t.Fatalf("expected SUPERSEDED_ACTIVE_ASSIGNMENT finding, got %+v", report.Findings)
	}

	reloaded, err := swarmStore.LoadSwarm(projectID)
	if err != nil {
		t.Fatalf("LoadSwarm after repair: %v", err)
	}
	if len(reloaded.Assignments) != 1 {
		t.Fatalf("assignments = %+v, want exactly the one settled record", reloaded.Assignments)
	}
	if got := reloaded.Assignments[0]; got.Status == AssignmentActive {
		t.Fatalf("superseded assignment left active: %+v", got)
	}

	// The live worker (worker-2) must be untouched by settling worker-1's record.
	live, ok := reloaded.Workers["worker-2"]
	if !ok {
		t.Fatal("live worker-2 record disappeared")
	}
	if live.Status != WorkerBusy || live.CurrentAssignmentID != "asgn-live" {
		t.Fatalf("live worker-2 record mutated by unrelated stale record: %+v", live)
	}
}

// TestPhase15A1_WorkerEpochRequiresExactEquality covers audit finding 3's epoch
// rule. A newer epoch is as disqualifying as an older one: the step records the
// attempt that is actually running, so an assignment carrying a different epoch
// has not been adopted by it.
func TestPhase15A1_WorkerEpochRequiresExactEquality(t *testing.T) {
	pt := task.NewTaskWithID("proj-15a1-epoch", "15A1 Epoch", "Epoch fencing")
	pt.Steps = []task.PlanStep{
		{
			ID:                 "step-1",
			Status:             task.StepRunning,
			AssignedWorker:     "worker-1",
			WorkerInstanceID:   "winst-1",
			WorkerEpoch:        5,
			ActiveAssignmentID: "asgn-1",
			AssignedRun:        "wrun-1",
		},
	}
	base := AssignmentRecord{
		AssignmentID:     "asgn-1",
		StepID:           "step-1",
		WorkerID:         "worker-1",
		WorkerInstanceID: "winst-1",
		WorkerEpoch:      5,
		RunID:            "wrun-1",
	}
	if isSupersededAssignment(base, pt) {
		t.Fatal("exact identity match reported as superseded")
	}
	for _, epoch := range []int64{4, 6} {
		asgn := base
		asgn.WorkerEpoch = epoch
		if !isSupersededAssignment(asgn, pt) {
			t.Fatalf("epoch %d vs step epoch 5 not reported superseded; only exact equality may count as live", epoch)
		}
	}
	// Zero means "unknown" on either side and is not comparable, so a record
	// without an epoch is still allowed to match.
	asgn := base
	asgn.WorkerEpoch = 0
	if isSupersededAssignment(asgn, pt) {
		t.Fatal("assignment with unknown epoch treated as superseded despite matching identity")
	}
}

// TestPhase15A1_ProtectStepRunIDsFencesWorkerEpoch covers audit finding 3's
// protectStepRunIDs gap: an open TaskRunRecord from a previous attempt must not
// keep a turn reservation alive for the current attempt.
func TestPhase15A1_ProtectStepRunIDsFencesWorkerEpoch(t *testing.T) {
	now := time.Now()
	newTask := func() (*task.PersistentTask, *task.PlanStep) {
		pt := task.NewTaskWithID("proj-15a1-protect", "15A1 Protect", "Run record fencing")
		pt.Steps = []task.PlanStep{
			{
				ID:                 "step-1",
				Status:             task.StepRunning,
				AssignedWorker:     "worker-1",
				WorkerInstanceID:   "winst-1",
				WorkerEpoch:        7,
				ActiveAssignmentID: "asgn-1",
				// AssignedRun deliberately empty: this is the fallback path.
			},
		}
		pt.Runs = []task.TaskRunRecord{
			{
				RunID:            "wrun-stale",
				WorkerID:         "worker-1",
				WorkerInstanceID: "winst-1",
				WorkerEpoch:      6,
				AssignmentID:     "asgn-1",
				StartStepID:      "step-1",
				StartedAt:        now.Add(-time.Minute),
			},
			{
				RunID:            "wrun-live",
				WorkerID:         "worker-1",
				WorkerInstanceID: "winst-1",
				WorkerEpoch:      7,
				AssignmentID:     "asgn-1",
				StartStepID:      "step-1",
				StartedAt:        now,
			},
			{
				// A *newer* epoch than the step's. Exact-equality fencing must reject
				// this too: the record belongs to a different attempt, so it cannot
				// hold a reservation on behalf of the attempt the step is on. A rule
				// that only drops older epochs (<) would wrongly protect it.
				RunID:            "wrun-newer",
				WorkerID:         "worker-1",
				WorkerInstanceID: "winst-1",
				WorkerEpoch:      8,
				AssignmentID:     "asgn-1",
				StartStepID:      "step-1",
				StartedAt:        now.Add(time.Minute),
			},
		}
		return pt, &pt.Steps[0]
	}

	pt, step := newTask()
	active := make(map[string]struct{})
	protectStepRunIDs(step, pt, active)

	if _, ok := active["wrun-stale"]; ok {
		t.Fatal("stale run record from epoch 6 protected while step is on epoch 7")
	}
	if _, ok := active["wrun-live"]; !ok {
		t.Fatal("live run record from epoch 7 not protected")
	}
	if _, ok := active["wrun-newer"]; ok {
		t.Fatal("run record from a newer epoch 8 protected while step is on epoch 7; epoch fencing must require exact equality")
	}
}

// TestPhase15A1_ProtectStepRunIDsStaleRecordSettled proves the epoch fence has a
// real effect end to end: a reservation whose only backing TaskRunRecord belongs
// to an older epoch is settled rather than left dangling.
func TestPhase15A1_ProtectStepRunIDsStaleRecordSettled(t *testing.T) {
	ctx := context.Background()
	swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
	defer cleanup()

	projectID := "proj-15a1-stale-run"
	pt := task.NewTaskWithID(projectID, "15A1 Stale Run", "Stale run record does not protect reservation")
	pt.Budget.MaxTokens = 1000
	pt.Steps = []task.PlanStep{
		{ID: "step-1", Title: "Step 1", Intent: task.IntentResearch, Status: task.StepReady, AssignedAgent: "research", MaxRetries: 2},
	}
	sw := NewSwarmState(projectID, 2)
	if err := swarmStore.CreateProject(ctx, pt, sw); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	lease, _, _, err := swarmStore.ClaimStep(ctx, projectID, "step-1", "worker-1", "research")
	if err != nil {
		t.Fatalf("ClaimStep: %v", err)
	}
	runID := lease.RunID()
	if _, err := taskStore.StartWorkerRun(ctx, lease, "sess-15a1", "step-1"); err != nil {
		t.Fatalf("StartWorkerRun: %v", err)
	}
	if res, err := taskStore.ReserveNextTurnIteration(ctx, lease); err != nil || res.Status != task.ReservationCreated {
		t.Fatalf("ReserveNextTurnIteration: (%+v, %v)", res, err)
	}

	// Simulate split-brain: swarm loses the active assignment, the run record is
	// stamped with an older epoch than the step, and step.AssignedRun is cleared
	// so only the run-record fallback can identify the reservation.
	lock, err := taskStore.AcquireLock(ctx, projectID, task.LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("AcquireLock: %v", err)
	}
	state, err := swarmStore.LoadSwarm(projectID)
	if err != nil {
		_ = lock.Release()
		t.Fatalf("LoadSwarm: %v", err)
	}
	state.Assignments = nil
	if err := swarmStore.SaveSwarm(state); err != nil {
		_ = lock.Release()
		t.Fatalf("SaveSwarm: %v", err)
	}
	loaded, err := taskStore.Load(projectID)
	if err != nil {
		_ = lock.Release()
		t.Fatalf("Load: %v", err)
	}
	step := loaded.FindStep("step-1")
	step.AssignedRun = ""
	step.WorkerEpoch = 99 // step has moved on; the open run record still says the old epoch
	for i := range loaded.Runs {
		if loaded.Runs[i].RunID == runID {
			loaded.Runs[i].WorkerEpoch = 50
		}
	}
	if err := taskStore.Save(loaded); err != nil {
		_ = lock.Release()
		t.Fatalf("Save: %v", err)
	}
	_ = lock.Release()
	// Keep the lease held during RepairSwarm so repair takes the live-lease
	// path and protectStepRunIDs actually decides whether the reservation
	// survives based on WorkerEpoch matching.
	defer func() { _ = lease.Release() }()

	if _, err := swarmStore.RepairSwarm(ctx, projectID, false); err != nil {
		t.Fatalf("RepairSwarm: %v", err)
	}

	settled, err := taskStore.Load(projectID)
	if err != nil {
		t.Fatalf("Load after repair: %v", err)
	}
	if _, ok := settled.ActiveReservations[runID]; ok {
		t.Fatalf("ActiveReservations[%s] survived repair even though its run record is from a stale epoch", runID)
	}
	var closed bool
	for _, r := range settled.Runs {
		if r.RunID == runID && !r.CompletedAt.IsZero() {
			closed = true
		}
	}
	if !closed {
		t.Fatalf("TaskRunRecord %s not settled after stale-epoch repair", runID)
	}
}

// TestPhase15A1_ProtectStepRunIDsMatchingEpochPreserved is the positive
// counterpart to TestPhase15A1_ProtectStepRunIDsStaleRecordSettled: when the
// worker lease is held and the open TaskRunRecord carries the same WorkerEpoch
// as the step, protectStepRunIDs must keep the reservation alive.
func TestPhase15A1_ProtectStepRunIDsMatchingEpochPreserved(t *testing.T) {
	ctx := context.Background()
	swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
	defer cleanup()

	projectID := "proj-15a1-match-run"
	pt := task.NewTaskWithID(projectID, "15A1 Match Run", "Matching-epoch run record protects reservation")
	pt.Budget.MaxTokens = 1000
	pt.Steps = []task.PlanStep{
		{ID: "step-1", Title: "Step 1", Intent: task.IntentResearch, Status: task.StepReady, AssignedAgent: "research", MaxRetries: 2},
	}
	sw := NewSwarmState(projectID, 2)
	if err := swarmStore.CreateProject(ctx, pt, sw); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	lease, _, _, err := swarmStore.ClaimStep(ctx, projectID, "step-1", "worker-1", "research")
	if err != nil {
		t.Fatalf("ClaimStep: %v", err)
	}
	defer func() { _ = lease.Release() }()
	runID := lease.RunID()
	if _, err := taskStore.StartWorkerRun(ctx, lease, "sess-15a1-match", "step-1"); err != nil {
		t.Fatalf("StartWorkerRun: %v", err)
	}
	if res, err := taskStore.ReserveNextTurnIteration(ctx, lease); err != nil || res.Status != task.ReservationCreated {
		t.Fatalf("ReserveNextTurnIteration: (%+v, %v)", res, err)
	}

	// Simulate split-brain with swarm assignment removed and step.AssignedRun
	// cleared, but with the run record's epoch matching the step's epoch.
	lock, err := taskStore.AcquireLock(ctx, projectID, task.LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("AcquireLock: %v", err)
	}
	state, err := swarmStore.LoadSwarm(projectID)
	if err != nil {
		_ = lock.Release()
		t.Fatalf("LoadSwarm: %v", err)
	}
	state.Assignments = nil
	if err := swarmStore.SaveSwarm(state); err != nil {
		_ = lock.Release()
		t.Fatalf("SaveSwarm: %v", err)
	}
	loaded, err := taskStore.Load(projectID)
	if err != nil {
		_ = lock.Release()
		t.Fatalf("Load: %v", err)
	}
	step := loaded.FindStep("step-1")
	step.AssignedRun = ""
	step.WorkerEpoch = 77
	for i := range loaded.Runs {
		if loaded.Runs[i].RunID == runID {
			loaded.Runs[i].WorkerEpoch = 77
		}
	}
	if err := taskStore.Save(loaded); err != nil {
		_ = lock.Release()
		t.Fatalf("Save: %v", err)
	}
	_ = lock.Release()

	if _, err := swarmStore.RepairSwarm(ctx, projectID, false); err != nil {
		t.Fatalf("RepairSwarm: %v", err)
	}

	reloaded, err := taskStore.Load(projectID)
	if err != nil {
		t.Fatalf("Load after repair: %v", err)
	}
	if _, ok := reloaded.ActiveReservations[runID]; !ok {
		t.Fatalf("ActiveReservations[%s] was dropped despite held lease and matching WorkerEpoch", runID)
	}
}

// TestPhase15A1_RepairDryRunDoesNotMutateState covers audit finding 4's dry-run
// requirement: a dry-run over a repair that would otherwise change both files
// must leave the persistent state byte-for-byte equivalent.
func TestPhase15A1_RepairDryRunDoesNotMutateState(t *testing.T) {
	ctx := context.Background()
	swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
	defer cleanup()

	projectID := "proj-15a1-dryrun"
	pt := task.NewTaskWithID(projectID, "15A1 Dry Run", "Dry run mutates nothing")
	pt.Steps = []task.PlanStep{
		{ID: "step-1", Title: "Step 1", Intent: task.IntentResearch, Status: task.StepRunning, AssignedAgent: "research", MaxRetries: 2},
	}
	sw := NewSwarmState(projectID, 2)
	if err := swarmStore.CreateProject(ctx, pt, sw); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	lock, err := taskStore.AcquireLock(ctx, projectID, task.LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("AcquireLock: %v", err)
	}
	state, err := swarmStore.LoadSwarm(projectID)
	if err != nil {
		_ = lock.Release()
		t.Fatalf("LoadSwarm: %v", err)
	}
	// Abandoned-shaped record: active assignment on a running step with no lease.
	state.Workers["worker-1"] = WorkerRecord{WorkerID: "worker-1", Status: WorkerBusy, CurrentStepID: "step-1", CurrentAssignmentID: "asgn-1", WorkerEpoch: 1, LastHeartbeat: time.Now()}
	state.Assignments = []AssignmentRecord{
		{AssignmentID: "asgn-1", StepID: "step-1", WorkerID: "worker-1", WorkerEpoch: 1, RunID: "wrun-1", Status: AssignmentActive, StartedAt: time.Now()},
	}
	if err := swarmStore.SaveSwarm(state); err != nil {
		_ = lock.Release()
		t.Fatalf("SaveSwarm: %v", err)
	}
	loaded, err := taskStore.Load(projectID)
	if err != nil {
		_ = lock.Release()
		t.Fatalf("Load: %v", err)
	}
	loaded.Steps[0].AssignedWorker = "worker-1"
	loaded.Steps[0].ActiveAssignmentID = "asgn-1"
	loaded.Steps[0].WorkerEpoch = 1
	loaded.Steps[0].AssignedRun = "wrun-1"
	if err := taskStore.Save(loaded); err != nil {
		_ = lock.Release()
		t.Fatalf("Save: %v", err)
	}
	_ = lock.Release()

	taskPath, err := taskStore.TaskPath(projectID)
	if err != nil {
		t.Fatalf("TaskPath: %v", err)
	}
	swarmPath, err := swarmStore.SwarmPath(projectID)
	if err != nil {
		t.Fatalf("SwarmPath: %v", err)
	}
	beforeTaskBytes, err := os.ReadFile(taskPath)
	if err != nil {
		t.Fatalf("ReadFile task before dry run: %v", err)
	}
	beforeSwarmBytes, err := os.ReadFile(swarmPath)
	if err != nil {
		t.Fatalf("ReadFile swarm before dry run: %v", err)
	}

	report, err := swarmStore.RepairSwarm(ctx, projectID, true)
	if err != nil {
		t.Fatalf("RepairSwarm dry run: %v", err)
	}
	if report.Repaired {
		t.Fatalf("dry run reported Repaired=true: %+v", report)
	}
	if len(report.Findings) == 0 {
		t.Fatal("dry run found nothing to report on a state that live repair changes")
	}
	for _, f := range report.Findings {
		if f.Fixed {
			t.Fatalf("dry-run finding %s marked Fixed", f.Code)
		}
	}

	afterTaskBytes, err := os.ReadFile(taskPath)
	if err != nil {
		t.Fatalf("ReadFile task after dry run: %v", err)
	}
	afterSwarmBytes, err := os.ReadFile(swarmPath)
	if err != nil {
		t.Fatalf("ReadFile swarm after dry run: %v", err)
	}
	if !bytes.Equal(beforeTaskBytes, afterTaskBytes) {
		t.Fatalf("dry run modified %s bytes", filepath.Base(taskPath))
	}
	if !bytes.Equal(beforeSwarmBytes, afterSwarmBytes) {
		t.Fatalf("dry run modified %s bytes", filepath.Base(swarmPath))
	}

	afterTask, err := taskStore.Load(projectID)
	if err != nil {
		t.Fatalf("Load after dry run: %v", err)
	}
	afterSwarm, err := swarmStore.LoadSwarm(projectID)
	if err != nil {
		t.Fatalf("LoadSwarm after dry run: %v", err)
	}

	afterStep := afterTask.FindStep("step-1")
	if afterStep.Status != task.StepRunning {
		t.Fatalf("dry run mutated step status to %s", afterStep.Status)
	}
	if afterStep.AssignedWorker != "worker-1" || afterStep.ActiveAssignmentID != "asgn-1" || afterStep.AssignedRun != "wrun-1" || afterStep.WorkerEpoch != 1 {
		t.Fatalf("dry run mutated step assignment state: %+v", afterStep)
	}
	if len(afterSwarm.Assignments) != 1 || afterSwarm.Assignments[0].Status != AssignmentActive {
		t.Fatalf("dry run mutated assignments: %+v", afterSwarm.Assignments)
	}
	if w := afterSwarm.Workers["worker-1"]; w.Status != WorkerBusy || w.CurrentAssignmentID != "asgn-1" {
		t.Fatalf("dry run mutated worker record: %+v", w)
	}

	// Live repair on the same state must still find and fix it, proving the dry
	// run was not simply blind to the finding.
	live, err := swarmStore.RepairSwarm(ctx, projectID, false)
	if err != nil {
		t.Fatalf("RepairSwarm live: %v", err)
	}
	if !live.Repaired {
		t.Fatalf("live repair did not repair the state the dry run reported: %+v", live)
	}
}

// TestPhase15A1_ConcurrentRepairAndReconcileIsSerialized covers audit finding 4's
// concurrency requirement. Repair and reconciliation both perform
// read-modify-write on the same task and swarm files, so overlapping runs must be
// serialized by the project lock rather than losing one another's updates.
func TestPhase15A1_ConcurrentRepairAndReconcileIsSerialized(t *testing.T) {
	ctx := context.Background()
	swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
	defer cleanup()

	projectID := "proj-15a1-concurrent"
	pt := task.NewTaskWithID(projectID, "15A1 Concurrent", "Repair and reconcile serialize")
	pt.Steps = []task.PlanStep{
		{ID: "step-1", Title: "Step 1", Intent: task.IntentResearch, Status: task.StepRunning, AssignedAgent: "research", MaxRetries: 2},
	}
	sw := NewSwarmState(projectID, 2)
	if err := swarmStore.CreateProject(ctx, pt, sw); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	lock, err := taskStore.AcquireLock(ctx, projectID, task.LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("AcquireLock: %v", err)
	}
	state, err := swarmStore.LoadSwarm(projectID)
	if err != nil {
		_ = lock.Release()
		t.Fatalf("LoadSwarm: %v", err)
	}
	state.Workers["worker-1"] = WorkerRecord{WorkerID: "worker-1", Status: WorkerBusy, CurrentStepID: "step-1", CurrentAssignmentID: "asgn-1", WorkerEpoch: 1, LastHeartbeat: time.Now().Add(-time.Hour)}
	state.Assignments = []AssignmentRecord{
		{AssignmentID: "asgn-1", StepID: "step-1", WorkerID: "worker-1", WorkerEpoch: 1, RunID: "wrun-1", Status: AssignmentActive, StartedAt: time.Now().Add(-time.Hour)},
	}
	if err := swarmStore.SaveSwarm(state); err != nil {
		_ = lock.Release()
		t.Fatalf("SaveSwarm: %v", err)
	}
	loaded, err := taskStore.Load(projectID)
	if err != nil {
		_ = lock.Release()
		t.Fatalf("Load: %v", err)
	}
	loaded.Steps[0].AssignedWorker = "worker-1"
	loaded.Steps[0].ActiveAssignmentID = "asgn-1"
	loaded.Steps[0].WorkerEpoch = 1
	loaded.Steps[0].AssignedRun = "wrun-1"
	if err := taskStore.Save(loaded); err != nil {
		_ = lock.Release()
		t.Fatalf("Save: %v", err)
	}
	_ = lock.Release()

	const workers = 4
	repairWorkers := 0
	done := make(chan error, workers)
	for i := 0; i < workers; i++ {
		i := i
		if i%2 == 0 {
			repairWorkers++
		}
		go func() {
			if i%2 == 0 {
				_, err := swarmStore.RepairSwarm(ctx, projectID, false)
				done <- err
				return
			}
			_, err := swarmStore.ReconcileAbandoned(ctx, projectID, 0)
			done <- err
		}()
	}
	fenced := 0
	for i := 0; i < workers; i++ {
		err := <-done
		switch {
		case err == nil:
		case errors.Is(err, ErrRepairRunning):
			// Tier 2 execution lease: a second repair refused to start while one
			// was in flight. That is the fence doing its job, not a lost update.
			fenced++
		default:
			t.Fatalf("concurrent repair/reconcile error: %v", err)
		}
	}
	if fenced == repairWorkers {
		t.Fatalf("all %d repair operations were fenced; nothing exercised the repair path", repairWorkers)
	}

	// Every operation must leave a self-consistent state: the assignment settled,
	// the step not still running under it, and the files still readable.
	final, err := taskStore.Load(projectID)
	if err != nil {
		t.Fatalf("Load after concurrent operations: %v", err)
	}
	finalSwarm, err := swarmStore.LoadSwarm(projectID)
	if err != nil {
		t.Fatalf("LoadSwarm after concurrent operations: %v", err)
	}
	if len(finalSwarm.Assignments) != 1 {
		t.Fatalf("assignments = %d, want 1 (lost update): %+v", len(finalSwarm.Assignments), finalSwarm.Assignments)
	}
	if asgn := finalSwarm.Assignments[0]; asgn.Status == AssignmentActive {
		t.Fatalf("abandoned assignment still active after repair+reconcile: %+v", asgn)
	}
	step := final.FindStep("step-1")
	if step.Status == task.StepRunning && step.ActiveAssignmentID == "asgn-1" {
		t.Fatalf("step still running under the settled assignment: %+v", step)
	}
	if w := finalSwarm.Workers["worker-1"]; w.Status == WorkerBusy && w.CurrentAssignmentID == "asgn-1" {
		t.Fatalf("worker still busy on the settled assignment: %+v", w)
	}
}

// TestPhase15A1_DuplicateRepairEmptyIdentityHeldLeaseLeavesDuplicatesAlone covers
// L1: when a worker lease is held but carries no identity fields (so neither
// matched nor identified), repairDuplicateActiveAssignments must fail safe and
// emit DUPLICATE_ACTIVE_ASSIGNMENT_UNATTRIBUTED_LEASE without falling through
// to heuristics.
func TestPhase15A1_DuplicateRepairEmptyIdentityHeldLeaseLeavesDuplicatesAlone(t *testing.T) {
	ctx := context.Background()
	swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
	defer cleanup()

	projectID := "proj-15a1-dup-empty-lease"
	pt := task.NewTaskWithID(projectID, "15A1 Dup Empty Lease", "Empty-identity held lease leaves duplicates intact")
	pt.Steps = []task.PlanStep{
		{ID: "step-1", Title: "Step 1", Intent: task.IntentResearch, Status: task.StepRunning, AssignedAgent: "research", MaxRetries: 2},
	}
	sw := NewSwarmState(projectID, 2)
	if err := swarmStore.CreateProject(ctx, pt, sw); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	lock, err := taskStore.AcquireLock(ctx, projectID, task.LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("AcquireLock: %v", err)
	}
	state, err := swarmStore.LoadSwarm(projectID)
	if err != nil {
		_ = lock.Release()
		t.Fatalf("LoadSwarm: %v", err)
	}
	state.Workers["worker-a"] = WorkerRecord{WorkerID: "worker-a", Status: WorkerBusy, CurrentStepID: "step-1", CurrentAssignmentID: "asgn-a", WorkerEpoch: 1, LastHeartbeat: time.Now()}
	state.Workers["worker-b"] = WorkerRecord{WorkerID: "worker-b", Status: WorkerBusy, CurrentStepID: "step-1", CurrentAssignmentID: "asgn-b", WorkerEpoch: 2, LastHeartbeat: time.Now()}
	state.Assignments = []AssignmentRecord{
		{AssignmentID: "asgn-a", StepID: "step-1", WorkerID: "worker-a", WorkerEpoch: 1, RunID: "wrun-a", Status: AssignmentActive, StartedAt: time.Now().Add(-time.Minute)},
		{AssignmentID: "asgn-b", StepID: "step-1", WorkerID: "worker-b", WorkerEpoch: 2, RunID: "wrun-b", Status: AssignmentActive, StartedAt: time.Now()},
	}
	if err := swarmStore.SaveSwarm(state); err != nil {
		_ = lock.Release()
		t.Fatalf("SaveSwarm: %v", err)
	}
	_ = lock.Release()

	// Hold a real Tier 3 worker lease with no identity fields populated.
	lease, err := taskStore.AcquireWorkerLease(ctx, projectID, "step-1", "worker-legacy", task.LockOptions{Timeout: 0})
	if err != nil {
		t.Fatalf("AcquireWorkerLease: %v", err)
	}
	defer func() { _ = lease.Release() }()

	report := &RepairReport{}
	changed := swarmStore.repairDuplicateActiveAssignments(projectID, state, false, report)
	if changed {
		t.Fatalf("expected no duplicate repair change for empty-identity held lease, report=%+v", report.Findings)
	}
	sawUnattributed := false
	for _, f := range report.Findings {
		if f.Code == "DUPLICATE_ACTIVE_ASSIGNMENT_UNATTRIBUTED_LEASE" {
			sawUnattributed = true
		}
	}
	if !sawUnattributed {
		t.Fatalf("expected DUPLICATE_ACTIVE_ASSIGNMENT_UNATTRIBUTED_LEASE finding, got %+v", report.Findings)
	}
	for _, a := range state.Assignments {
		if a.Status != AssignmentActive {
			t.Fatalf("assignment %s was mutated despite unattributable held lease: %+v", a.AssignmentID, a)
		}
	}
}

// TestPhase15A1_SupersededAssignmentOnCompletedStepAbandonedAndRunSettled covers
// M4: when a stale active assignment is superseded by another worker's live
// lease while the step is already StepComplete, repair must still mark the
// assignment abandoned (not completed) and settle its RunID.
func TestPhase15A1_SupersededAssignmentOnCompletedStepAbandonedAndRunSettled(t *testing.T) {
	ctx := context.Background()
	swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
	defer cleanup()

	projectID := "proj-15a1-superseded-done"
	pt := task.NewTaskWithID(projectID, "15A1 Superseded Done", "Superseded assignment on completed step is abandoned and settled")
	pt.Steps = []task.PlanStep{
		{ID: "step-1", Title: "Step 1", Intent: task.IntentResearch, Status: task.StepComplete, AssignedAgent: "research", MaxRetries: 2},
	}
	pt.Runs = []task.TaskRunRecord{
		{
			RunID:        "wrun-stale",
			WorkerID:     "worker-1",
			AssignmentID: "asgn-stale",
			WorkerEpoch:  2,
			StartStepID:  "step-1",
			StartedAt:    time.Now().Add(-time.Minute),
		},
	}
	sw := NewSwarmState(projectID, 2)
	if err := swarmStore.CreateProject(ctx, pt, sw); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	lock, err := taskStore.AcquireLock(ctx, projectID, task.LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("AcquireLock: %v", err)
	}
	state, err := swarmStore.LoadSwarm(projectID)
	if err != nil {
		_ = lock.Release()
		t.Fatalf("LoadSwarm: %v", err)
	}
	state.Workers["worker-1"] = WorkerRecord{WorkerID: "worker-1", Status: WorkerBusy, CurrentStepID: "step-1", CurrentAssignmentID: "asgn-stale", WorkerEpoch: 2, LastHeartbeat: time.Now().Add(-time.Minute)}
	state.Workers["worker-2"] = WorkerRecord{WorkerID: "worker-2", Status: WorkerBusy, CurrentStepID: "step-1", CurrentAssignmentID: "asgn-live", WorkerEpoch: 5, LastHeartbeat: time.Now()}
	state.Assignments = []AssignmentRecord{
		{AssignmentID: "asgn-stale", StepID: "step-1", WorkerID: "worker-1", WorkerEpoch: 2, RunID: "wrun-stale", Status: AssignmentActive, StartedAt: time.Now().Add(-time.Minute)},
	}
	if err := swarmStore.SaveSwarm(state); err != nil {
		_ = lock.Release()
		t.Fatalf("SaveSwarm: %v", err)
	}
	_ = lock.Release()

	lease, err := taskStore.AcquireWorkerLease(ctx, projectID, "step-1", "worker-2", task.LockOptions{
		Timeout:          0,
		RunID:            "wrun-live",
		WorkerInstanceID: "winst-2",
		AssignmentID:     "asgn-live",
		WorkerEpoch:      5,
	})
	if err != nil {
		t.Fatalf("AcquireWorkerLease: %v", err)
	}
	defer func() { _ = lease.Release() }()

	if _, err := swarmStore.RepairSwarm(ctx, projectID, false); err != nil {
		t.Fatalf("RepairSwarm: %v", err)
	}

	reloadedSwarm, err := swarmStore.LoadSwarm(projectID)
	if err != nil {
		t.Fatalf("LoadSwarm after repair: %v", err)
	}
	if len(reloadedSwarm.Assignments) != 1 {
		t.Fatalf("assignments = %+v, want 1", reloadedSwarm.Assignments)
	}
	asgn := reloadedSwarm.Assignments[0]
	if asgn.Status != AssignmentAbandoned || asgn.Outcome != StepOutcomeAbandoned || asgn.Cause != CauseWorkerAbandoned {
		t.Fatalf("superseded assignment = %+v, want abandoned/abandoned/worker_abandoned", asgn)
	}
	if !strings.Contains(asgn.Error, "superseded") {
		t.Fatalf("expected superseded error message, got %q", asgn.Error)
	}

	reloadedTask, err := taskStore.Load(projectID)
	if err != nil {
		t.Fatalf("Load task after repair: %v", err)
	}
	var settled bool
	for _, r := range reloadedTask.Runs {
		if r.RunID == "wrun-stale" && !r.CompletedAt.IsZero() {
			settled = true
		}
	}
	if !settled {
		t.Fatalf("superseded run wrun-stale was not settled: %+v", reloadedTask.Runs)
	}
}

// TestPhase15A1_ReconcileAbandonedUsesWorkerRecordOwnership covers M5: both the
// matchesRunningStep and split-brain branches of ReconcileAbandoned must use
// workerRecordOwnsAssignment so legacy worker records with different/empty
// CurrentStepID or mismatched WorkerEpoch/WorkerInstanceID are not cleared.
func TestPhase15A1_ReconcileAbandonedUsesWorkerRecordOwnership(t *testing.T) {
	tests := []struct {
		name       string
		stepStatus task.StepStatus
		worker     WorkerRecord
		asgn       AssignmentRecord
	}{
		{
			name:       "running_step_legacy_empty_step",
			stepStatus: task.StepRunning,
			worker: WorkerRecord{
				WorkerID:            "worker-1",
				Status:              WorkerBusy,
				CurrentStepID:       "",
				CurrentAssignmentID: "",
				WorkerInstanceID:    "winst-new",
				WorkerEpoch:         2,
			},
			asgn: AssignmentRecord{
				AssignmentID:     "asgn-old",
				StepID:           "step-1",
				WorkerID:         "worker-1",
				WorkerInstanceID: "winst-old",
				WorkerEpoch:      1,
				RunID:            "wrun-old",
				Status:           AssignmentActive,
			},
		},
		{
			name:       "running_step_legacy_mismatched_epoch",
			stepStatus: task.StepRunning,
			worker: WorkerRecord{
				WorkerID:            "worker-1",
				Status:              WorkerBusy,
				CurrentStepID:       "step-1",
				CurrentAssignmentID: "",
				WorkerInstanceID:    "winst-1",
				WorkerEpoch:         9,
			},
			asgn: AssignmentRecord{
				AssignmentID:     "asgn-old",
				StepID:           "step-1",
				WorkerID:         "worker-1",
				WorkerInstanceID: "winst-1",
				WorkerEpoch:      4,
				RunID:            "wrun-old",
				Status:           AssignmentActive,
			},
		},
		{
			name:       "split_brain_legacy_different_step",
			stepStatus: task.StepComplete,
			worker: WorkerRecord{
				WorkerID:            "worker-1",
				Status:              WorkerBusy,
				CurrentStepID:       "step-2",
				CurrentAssignmentID: "",
				WorkerInstanceID:    "winst-1",
				WorkerEpoch:         2,
			},
			asgn: AssignmentRecord{
				AssignmentID:     "asgn-old",
				StepID:           "step-1",
				WorkerID:         "worker-1",
				WorkerInstanceID: "winst-1",
				WorkerEpoch:      2,
				RunID:            "wrun-old",
				Status:           AssignmentActive,
			},
		},
		{
			name:       "split_brain_legacy_mismatched_instance",
			stepStatus: task.StepComplete,
			worker: WorkerRecord{
				WorkerID:            "worker-1",
				Status:              WorkerBusy,
				CurrentStepID:       "step-1",
				CurrentAssignmentID: "",
				WorkerInstanceID:    "winst-new",
				WorkerEpoch:         2,
			},
			asgn: AssignmentRecord{
				AssignmentID:     "asgn-old",
				StepID:           "step-1",
				WorkerID:         "worker-1",
				WorkerInstanceID: "winst-old",
				WorkerEpoch:      2,
				RunID:            "wrun-old",
				Status:           AssignmentActive,
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
			defer cleanup()

			projectID := "proj-15a1-m5-" + tc.name
			projectID = strings.ReplaceAll(projectID, "_", "-")
			pt := task.NewTaskWithID(projectID, "15A1 M5 "+tc.name, "WorkerRecord ownership fencing in ReconcileAbandoned")
			pt.Steps = []task.PlanStep{
				{
					ID:                 "step-1",
					Title:              "Step 1",
					Intent:             task.IntentResearch,
					Status:             tc.stepStatus,
					AssignedAgent:      "research",
					AssignedWorker:     tc.asgn.WorkerID,
					ActiveAssignmentID: tc.asgn.AssignmentID,
					MaxRetries:         2,
				},
			}
			sw := NewSwarmState(projectID, 2)
			if err := swarmStore.CreateProject(ctx, pt, sw); err != nil {
				t.Fatalf("CreateProject: %v", err)
			}

			lock, err := taskStore.AcquireLock(ctx, projectID, task.LockOptions{Timeout: 5 * time.Second})
			if err != nil {
				t.Fatalf("AcquireLock: %v", err)
			}
			state, err := swarmStore.LoadSwarm(projectID)
			if err != nil {
				_ = lock.Release()
				t.Fatalf("LoadSwarm: %v", err)
			}
			tc.worker.LastHeartbeat = time.Now()
			tc.asgn.StartedAt = time.Now().Add(-time.Minute)
			state.Workers[tc.worker.WorkerID] = tc.worker
			state.Assignments = []AssignmentRecord{tc.asgn}
			if err := swarmStore.SaveSwarm(state); err != nil {
				_ = lock.Release()
				t.Fatalf("SaveSwarm: %v", err)
			}
			_ = lock.Release()

			if _, err := swarmStore.ReconcileAbandoned(ctx, projectID, 0); err != nil {
				t.Fatalf("ReconcileAbandoned: %v", err)
			}

			reloaded, err := swarmStore.LoadSwarm(projectID)
			if err != nil {
				t.Fatalf("LoadSwarm after reconcile: %v", err)
			}
			if reloaded.Assignments[0].Status == AssignmentActive {
				t.Fatalf("assignment %s left active after ReconcileAbandoned", tc.asgn.AssignmentID)
			}
			w := reloaded.Workers[tc.worker.WorkerID]
			if w.Status != WorkerBusy || w.CurrentStepID != tc.worker.CurrentStepID || w.CurrentAssignmentID != tc.worker.CurrentAssignmentID {
				t.Fatalf("non-owning worker record was cleared/mutated: got %+v, want status=%s step=%q asgn=%q",
					w, WorkerBusy, tc.worker.CurrentStepID, tc.worker.CurrentAssignmentID)
			}
		})
	}
}
