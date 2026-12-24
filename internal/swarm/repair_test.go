package swarm

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"forcefield/internal/task"
)

func setupRepairTestStore(t *testing.T) (*Store, string) {
	t.Helper()
	dir := t.TempDir()
	taskStore := task.NewStore(dir)
	swarmStore := NewStore(taskStore)
	return swarmStore, dir
}

func createTestProject(t *testing.T, store *Store, projectID string, steps []task.PlanStep) (*task.PersistentTask, *SwarmState) {
	t.Helper()
	pt := task.NewTaskWithID(projectID, "Test Swarm", "Test Objective")
	pt.Steps = steps
	state := NewSwarmState(projectID, 3)
	if err := store.CreateProject(context.Background(), pt, state); err != nil {
		t.Fatalf("create project: %v", err)
	}
	return pt, state
}

func TestRepairSwarm_OrchestratorRunning(t *testing.T) {
	store, _ := setupRepairTestStore(t)
	projectID := "test-repair-running"
	createTestProject(t, store, projectID, []task.PlanStep{
		{ID: "s1", Title: "Step 1", Status: task.StepReady},
	})

	// Simulate an active orchestrator holding Tier 2 execution lease
	lease, err := store.taskStore.TryAcquireExecutionLease(projectID, "orch-worker")
	if err != nil {
		t.Fatalf("acquire execution lease: %v", err)
	}
	defer lease.Release()

	// Repair must refuse to run while orchestrator is active
	report, err := store.RepairSwarm(context.Background(), projectID, false)
	if !errors.Is(err, ErrRepairRunning) {
		t.Fatalf("expected ErrRepairRunning, got err=%v report=%+v", err, report)
	}
}

func TestRepairSwarm_MissingSwarmState(t *testing.T) {
	store, dir := setupRepairTestStore(t)
	projectID := "test-missing-swarm-state"
	createTestProject(t, store, projectID, []task.PlanStep{
		{ID: "s1", Title: "Step 1", Status: task.StepReady},
	})

	// Remove .swarm.json
	swarmPath := filepath.Join(dir, projectID+".swarm.json")
	if err := os.Remove(swarmPath); err != nil {
		t.Fatalf("remove swarm file: %v", err)
	}

	// 1. Dry run should report MISSING_SWARM_STATE and not create the file
	report, err := store.RepairSwarm(context.Background(), projectID, true)
	if err != nil {
		t.Fatalf("dry run repair error: %v", err)
	}
	if len(report.Findings) == 0 {
		t.Fatal("expected findings for missing swarm state")
	}
	if report.Findings[0].Code != "MISSING_SWARM_STATE" {
		t.Errorf("expected finding code MISSING_SWARM_STATE, got %s", report.Findings[0].Code)
	}
	if !report.Findings[0].SkippedFix {
		t.Error("expected SkippedFix=true in dry run")
	}
	if _, err := os.Stat(swarmPath); !os.IsNotExist(err) {
		t.Error("swarm file should not exist after dry run")
	}

	// 2. Live repair should synthesize minimal SwarmState
	liveReport, err := store.RepairSwarm(context.Background(), projectID, false)
	if err != nil {
		t.Fatalf("live repair error: %v", err)
	}
	if !liveReport.Repaired {
		t.Error("expected Repaired=true")
	}

	// Verify state is loadable and valid
	state, err := store.LoadSwarm(projectID)
	if err != nil {
		t.Fatalf("failed to load synthesized swarm state: %v", err)
	}
	if state.ProjectID != projectID || state.Status != SwarmPending {
		t.Errorf("synthesized state mismatch: %+v", state)
	}
}

func TestRepairSwarm_CorruptSwarmState(t *testing.T) {
	store, dir := setupRepairTestStore(t)
	projectID := "test-corrupt-swarm-state"
	createTestProject(t, store, projectID, []task.PlanStep{
		{ID: "s1", Title: "Step 1", Status: task.StepReady, WorkerEpoch: 7},
	})

	// Record a run with an even higher worker epoch on the task file.
	pt, err := store.TaskStore().Load(projectID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}
	pt.Runs = append(pt.Runs, task.TaskRunRecord{
		RunID:       "run-epoch-12",
		WorkerEpoch: 12,
		Outcome:     task.RunInterrupted,
	})
	if err := store.TaskStore().Save(pt); err != nil {
		t.Fatalf("save task with epoch: %v", err)
	}

	// Corrupt .swarm.json with invalid JSON
	swarmPath := filepath.Join(dir, projectID+".swarm.json")
	corruptContent := []byte("{invalid json truncated...")
	if err := os.WriteFile(swarmPath, corruptContent, 0o644); err != nil {
		t.Fatalf("corrupt swarm file: %v", err)
	}

	// 1. dryRun must report a critical finding and NOT modify disk.
	dryReport, err := store.RepairSwarm(context.Background(), projectID, true)
	if err != nil {
		t.Fatalf("dry-run repair error: %v", err)
	}
	if dryReport.Repaired {
		t.Error("expected dry-run Repaired=false")
	}
	foundCritical := false
	for _, f := range dryReport.Findings {
		if f.Code == "CORRUPT_SWARM_STATE" && f.Severity == SeverityCritical && f.SkippedFix {
			foundCritical = true
		}
	}
	if !foundCritical {
		t.Fatalf("expected critical skipped CORRUPT_SWARM_STATE finding in dry-run, got %+v", dryReport.Findings)
	}
	afterDry, err := os.ReadFile(swarmPath)
	if err != nil {
		t.Fatalf("read swarm file after dry-run: %v", err)
	}
	if string(afterDry) != string(corruptContent) {
		t.Fatalf("dry-run modified corrupt swarm file: got %q, want %q", string(afterDry), string(corruptContent))
	}

	// 2. Real repair must back up corrupt file and derive NextWorkerEpoch = maxEpoch + 1 (13).
	report, err := store.RepairSwarm(context.Background(), projectID, false)
	if err != nil {
		t.Fatalf("repair error: %v", err)
	}
	if !report.Repaired {
		t.Error("expected Repaired=true")
	}

	backups, err := filepath.Glob(swarmPath + ".corrupt.*")
	if err != nil {
		t.Fatalf("glob corrupt backups: %v", err)
	}
	if len(backups) != 1 {
		t.Fatalf("expected exactly 1 corrupt backup file, got %d (%v)", len(backups), backups)
	}
	backupData, err := os.ReadFile(backups[0])
	if err != nil {
		t.Fatalf("read corrupt backup: %v", err)
	}
	if string(backupData) != string(corruptContent) {
		t.Errorf("backup content = %q, want %q", string(backupData), string(corruptContent))
	}

	state, err := store.LoadSwarm(projectID)
	if err != nil {
		t.Fatalf("load repaired swarm state: %v", err)
	}
	if state.ProjectID != projectID {
		t.Errorf("expected project ID %s, got %s", projectID, state.ProjectID)
	}
	if state.NextWorkerEpoch != 13 {
		t.Errorf("expected NextWorkerEpoch=13 (derived from max epoch 12 + 1), got %d", state.NextWorkerEpoch)
	}
}

func TestSaveSwarm_RefusesToOverwriteCorruptFile(t *testing.T) {
	store, dir := setupRepairTestStore(t)
	projectID := "test-save-refuses-corrupt"
	swarmPath := filepath.Join(dir, projectID+".swarm.json")
	corruptContent := []byte(`{"version":1, "project_id": "trunc`)
	if err := os.WriteFile(swarmPath, corruptContent, 0o644); err != nil {
		t.Fatalf("write corrupt swarm file: %v", err)
	}

	state := NewSwarmState(projectID, 2)
	err := store.SaveSwarm(state)
	if err == nil {
		t.Fatal("expected SaveSwarm to refuse overwriting corrupt file, got nil")
	}
	if !strings.Contains(err.Error(), "corrupt") {
		t.Errorf("expected corruption error message, got: %v", err)
	}

	after, readErr := os.ReadFile(swarmPath)
	if readErr != nil {
		t.Fatalf("read swarm file: %v", readErr)
	}
	if string(after) != string(corruptContent) {
		t.Fatalf("SaveSwarm overwrote corrupt file: got %q, want %q", string(after), string(corruptContent))
	}
}

func TestRepairSwarm_UnsupportedVersion(t *testing.T) {
	store, dir := setupRepairTestStore(t)
	projectID := "test-unsupported-version"
	createTestProject(t, store, projectID, []task.PlanStep{
		{ID: "s1", Title: "Step 1", Status: task.StepReady},
	})

	// Overwrite with schema version 999
	swarmPath := filepath.Join(dir, projectID+".swarm.json")
	if err := os.WriteFile(swarmPath, []byte(`{"version":999,"project_id":"test-unsupported-version"}`), 0o644); err != nil {
		t.Fatalf("write future version: %v", err)
	}

	report, err := store.RepairSwarm(context.Background(), projectID, false)
	if !errors.Is(err, ErrRepairUnsafeVersion) {
		t.Fatalf("expected ErrRepairUnsafeVersion, got err=%v report=%+v", err, report)
	}
}

func TestRepairSwarm_MissingTaskFile(t *testing.T) {
	store, dir := setupRepairTestStore(t)
	projectID := "test-missing-task-file"
	createTestProject(t, store, projectID, []task.PlanStep{
		{ID: "s1", Title: "Step 1", Status: task.StepReady},
	})

	// Remove task JSON file
	taskPath := filepath.Join(dir, projectID+".json")
	if err := os.Remove(taskPath); err != nil {
		t.Fatalf("remove task file: %v", err)
	}

	report, err := store.RepairSwarm(context.Background(), projectID, false)
	if !errors.Is(err, ErrRepairCannotLoad) {
		t.Fatalf("expected ErrRepairCannotLoad, got err=%v report=%+v", err, report)
	}
}

func TestRepairSwarm_StaleTmpFiles(t *testing.T) {
	store, dir := setupRepairTestStore(t)
	projectID := "test-stale-tmp-files"
	createTestProject(t, store, projectID, []task.PlanStep{
		{ID: "s1", Title: "Step 1", Status: task.StepReady},
	})

	now := time.Now()
	past := now.Add(-1 * time.Hour)
	future := now.Add(1 * time.Hour)

	// Create stale .swarm.tmp-* and .json.tmp-* files (mtime 1h in the past)
	staleSwarmTmp := filepath.Join(dir, projectID+".swarm.tmp-123456")
	staleTaskTmp := filepath.Join(dir, projectID+".json.tmp-789012")
	_ = os.WriteFile(staleSwarmTmp, []byte("temp swarm"), 0o644)
	_ = os.WriteFile(staleTaskTmp, []byte("temp task"), 0o644)
	_ = os.Chtimes(staleSwarmTmp, past, past)
	_ = os.Chtimes(staleTaskTmp, past, past)

	// Create fresh tmp file (mtime = now, should be PRESERVED)
	freshTmp := filepath.Join(dir, projectID+".swarm.tmp-fresh")
	_ = os.WriteFile(freshTmp, []byte("fresh swarm"), 0o644)

	// Create future tmp file (mtime = future, should be PRESERVED)
	futureTmp := filepath.Join(dir, projectID+".json.tmp-future")
	_ = os.WriteFile(futureTmp, []byte("future task"), 0o644)
	_ = os.Chtimes(futureTmp, future, future)

	// Live repair should remove only the stale files
	report, err := store.RepairSwarm(context.Background(), projectID, false)
	if err != nil {
		t.Fatalf("repair error: %v", err)
	}
	if !report.Repaired {
		t.Error("expected Repaired=true")
	}
	if len(report.TmpFilesRemoved) != 2 {
		t.Errorf("expected 2 removed tmp files, got %d (%v)", len(report.TmpFilesRemoved), report.TmpFilesRemoved)
	}
	if _, err := os.Stat(staleSwarmTmp); !os.IsNotExist(err) {
		t.Error("staleSwarmTmp still exists")
	}
	if _, err := os.Stat(staleTaskTmp); !os.IsNotExist(err) {
		t.Error("staleTaskTmp still exists")
	}
	// Fresh and future files must be preserved
	if _, err := os.Stat(freshTmp); os.IsNotExist(err) {
		t.Error("freshTmp was incorrectly deleted")
	}
	if _, err := os.Stat(futureTmp); os.IsNotExist(err) {
		t.Error("futureTmp was incorrectly deleted")
	}
}

func TestRepairSwarm_DuplicateAssignments_AuthoritativeHolder(t *testing.T) {
	store, _ := setupRepairTestStore(t)
	projectID := "test-dup-auth-holder"
	_, state := createTestProject(t, store, projectID, []task.PlanStep{
		{ID: "s1", Title: "Step 1", Status: task.StepRunning, AssignedWorker: "worker-B"},
	})

	now := time.Now()
	// Two active assignments: worker-A (older) is at index 0, worker-B (newer) is at index 1
	state.Assignments = []AssignmentRecord{
		{
			AssignmentID: "asgn-1",
			StepID:       "s1",
			WorkerID:     "worker-A",
			Status:       AssignmentActive,
			StartedAt:    now.Add(-2 * time.Minute),
		},
		{
			AssignmentID: "asgn-2",
			StepID:       "s1",
			WorkerID:     "worker-B",
			Status:       AssignmentActive,
			StartedAt:    now.Add(-10 * time.Second),
		},
	}
	state.Workers = map[string]WorkerRecord{
		"worker-A": {
			WorkerID:      "worker-A",
			Status:        WorkerBusy,
			CurrentStepID: "s1",
			AssignedAt:    now.Add(-2 * time.Minute),
			LastHeartbeat: now.Add(-2 * time.Minute),
		},
		"worker-B": {
			WorkerID:      "worker-B",
			Status:        WorkerBusy,
			CurrentStepID: "s1",
			AssignedAt:    now.Add(-10 * time.Second),
			LastHeartbeat: now,
		},
	}
	if err := store.SaveSwarm(state); err != nil {
		t.Fatalf("save swarm: %v", err)
	}

	// Worker-B holds the actual OS worker lease!
	leaseB, err := store.taskStore.TryAcquireWorkerLease(projectID, "s1", "worker-B")
	if err != nil {
		t.Fatalf("acquire worker-B lease: %v", err)
	}
	defer leaseB.Release()

	report, err := store.RepairSwarm(context.Background(), projectID, false)
	if err != nil {
		t.Fatalf("repair error: %v", err)
	}
	if !report.Repaired {
		t.Error("expected Repaired=true")
	}

	// Verify authoritative worker-B is kept, and worker-A is marked abandoned
	reloaded, err := store.LoadSwarm(projectID)
	if err != nil {
		t.Fatalf("load swarm: %v", err)
	}
	for _, a := range reloaded.Assignments {
		if a.AssignmentID == "asgn-2" {
			if a.Status != AssignmentActive {
				t.Errorf("expected asgn-2 (worker-B) to remain active, got %s", a.Status)
			}
		} else if a.AssignmentID == "asgn-1" {
			if a.Status != AssignmentAbandoned {
				t.Errorf("expected asgn-1 (worker-A) to be abandoned, got %s", a.Status)
			}
		}
	}
}

func TestRepairSwarm_OrphanHBFiles(t *testing.T) {
	store, dir := setupRepairTestStore(t)
	projectID := "test-orphan-hb"
	createTestProject(t, store, projectID, []task.PlanStep{
		{ID: "s1", Title: "Step 1", Status: task.StepReady},
	})

	// Create an orphan hb file for an unknown worker
	orphanHB := filepath.Join(dir, projectID+".unknown-worker-999.hb")
	_ = os.WriteFile(orphanHB, []byte(time.Now().Format(time.RFC3339Nano)), 0o600)

	report, err := store.RepairSwarm(context.Background(), projectID, false)
	if err != nil {
		t.Fatalf("repair error: %v", err)
	}
	if !report.Repaired {
		t.Error("expected Repaired=true")
	}
	if _, err := os.Stat(orphanHB); !os.IsNotExist(err) {
		t.Error("orphan hb file was not removed")
	}
	found := false
	for _, f := range report.Findings {
		if f.Code == "ORPHAN_HB_FILE" && f.Fixed {
			found = true
			break
		}
	}
	if !found {
		t.Error("expected ORPHAN_HB_FILE finding to be reported and fixed")
	}
}

func TestRepairSwarm_StrandedRunningStep(t *testing.T) {
	store, _ := setupRepairTestStore(t)
	projectID := "test-stranded-step"
	_, state := createTestProject(t, store, projectID, []task.PlanStep{
		{
			ID:             "s1",
			Title:          "Step 1",
			Status:         task.StepRunning,
			AssignedWorker: "crashed-worker",
			RetryCount:     1,
			MaxRetries:     3,
		},
	})

	// Ensure no active assignments in swarm state
	state.Assignments = nil
	if err := store.SaveSwarm(state); err != nil {
		t.Fatalf("save swarm: %v", err)
	}

	// Run repair
	report, err := store.RepairSwarm(context.Background(), projectID, false)
	if err != nil {
		t.Fatalf("repair error: %v", err)
	}
	if !report.Repaired {
		t.Error("expected Repaired=true")
	}
	if !report.Repaired {
		t.Error("expected Repaired=true")
	}

	// Verify step was safely reset to StepReady (never StepComplete!)
	pt, err := store.taskStore.Load(projectID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}
	s1 := pt.FindStep("s1")
	if s1.Status != task.StepReady {
		t.Errorf("expected s1 status StepReady, got %s", s1.Status)
	}
	if s1.AssignedWorker != "" {
		t.Errorf("expected empty assigned worker, got %s", s1.AssignedWorker)
	}
	if s1.Evidence.CompletedAt.IsZero() == false {
		t.Error("invariant violated: evidence.CompletedAt should be zero")
	}
}

func TestRepairSwarm_StrandedRunningStep_MaxRetriesExceeded(t *testing.T) {
	store, _ := setupRepairTestStore(t)
	projectID := "test-stranded-max-retries"
	createTestProject(t, store, projectID, []task.PlanStep{
		{
			ID:             "s1",
			Title:          "Step 1",
			Status:         task.StepRunning,
			AssignedWorker: "crashed-worker",
			RetryCount:     3,
			MaxRetries:     3,
		},
	})

	report, err := store.RepairSwarm(context.Background(), projectID, false)
	if err != nil {
		t.Fatalf("repair error: %v", err)
	}
	if !report.Repaired {
		t.Error("expected Repaired=true")
	}
	if !report.Repaired {
		t.Error("expected Repaired=true")
	}

	pt, err := store.taskStore.Load(projectID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}
	s1 := pt.FindStep("s1")
	if s1.Status != task.StepBlocked {
		t.Errorf("expected s1 status StepBlocked, got %s", s1.Status)
	}
}

func TestRepairSwarm_StaleSwarmStatus(t *testing.T) {
	store, _ := setupRepairTestStore(t)
	projectID := "test-stale-status"
	_, state := createTestProject(t, store, projectID, []task.PlanStep{
		{
			ID:     "s1",
			Title:  "Step 1",
			Status: task.StepComplete,
		},
	})

	state.Status = SwarmRunning
	if err := store.SaveSwarm(state); err != nil {
		t.Fatalf("save swarm: %v", err)
	}

	report, err := store.RepairSwarm(context.Background(), projectID, false)
	if err != nil {
		t.Fatalf("repair error: %v", err)
	}
	if !report.Repaired {
		t.Error("expected Repaired=true")
	}

	reloadedState, err := store.LoadSwarm(projectID)
	if err != nil {
		t.Fatalf("load swarm: %v", err)
	}
	if reloadedState.Status != SwarmComplete {
		t.Errorf("expected SwarmComplete, got %s", reloadedState.Status)
	}
}

func TestRepairSwarm_FormatReport(t *testing.T) {
	report := &RepairReport{
		ProjectID: "test-proj",
		DryRun:    true,
		Findings: []RepairFinding{
			{
				Code:        "STRANDED_RUNNING_STEP",
				Severity:    SeverityCritical,
				Description: "Step s1 is stranded",
				SkippedFix:  true,
				CanAutoFix:  true,
				FixNote:     "Would reset to StepReady",
			},
		},
		Repaired: false,
	}

	formatted := FormatHumanReport(report)
	if len(formatted) == 0 {
		t.Error("expected non-empty formatted report")
	}
}
