package swarm

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"forcefield/internal/task"
)

func TestArchive_ActiveAssignmentsNeverArchived(t *testing.T) {
	dir := t.TempDir()
	taskStore := task.NewStore(dir)
	swarmStore := NewStore(taskStore)
	ctx := context.Background()

	projectID := "proj-archive-active"
	pt := task.NewTaskWithID(projectID, "Archive Project", "Test Archival")
	pt.Steps = []task.PlanStep{
		{ID: "step-1", Title: "Step 1", Status: task.StepReady},
	}
	state := NewSwarmState(projectID, 3)

	now := time.Now()
	// Add 5 completed assignments and 2 active assignments
	for i := 1; i <= 5; i++ {
		state.Assignments = append(state.Assignments, AssignmentRecord{
			AssignmentID: fmt.Sprintf("asgn-term-%d", i),
			StepID:       "step-1",
			WorkerID:     "worker-old",
			Status:       AssignmentCompleted,
			StartedAt:    now.Add(time.Duration(i) * time.Minute),
			CompletedAt:  now.Add(time.Duration(i)*time.Minute + 30*time.Second),
		})
	}
	state.Assignments = append(state.Assignments, AssignmentRecord{
		AssignmentID: "asgn-active-1",
		StepID:       "step-1",
		WorkerID:     "worker-live-1",
		Status:       AssignmentActive,
		StartedAt:    now.Add(10 * time.Minute),
	})
	state.Assignments = append(state.Assignments, AssignmentRecord{
		AssignmentID: "asgn-active-2",
		StepID:       "step-2",
		WorkerID:     "worker-live-2",
		Status:       AssignmentActive,
		StartedAt:    now.Add(11 * time.Minute),
	})

	if err := swarmStore.CreateProject(ctx, pt, state); err != nil {
		t.Fatalf("create project: %v", err)
	}

	// Archive with maxRetained = 2 (should archive 3 of the 5 terminal assignments)
	archivedCount, err := swarmStore.ArchiveAssignments(ctx, projectID, 2)
	if err != nil {
		t.Fatalf("archive assignments: %v", err)
	}
	if archivedCount != 3 {
		t.Fatalf("expected 3 archived assignments, got %d", archivedCount)
	}

	// Reload state: must have 2 retained terminal assignments + 2 active assignments = 4 total
	reloaded, err := swarmStore.LoadSwarm(projectID)
	if err != nil {
		t.Fatalf("load swarm: %v", err)
	}
	if len(reloaded.Assignments) != 4 {
		t.Fatalf("expected 4 assignments in state, got %d", len(reloaded.Assignments))
	}

	// Verify active assignments are strictly retained
	hasActive1 := false
	hasActive2 := false
	for _, a := range reloaded.Assignments {
		if a.AssignmentID == "asgn-active-1" {
			hasActive1 = true
			if a.Status != AssignmentActive {
				t.Errorf("asgn-active-1 status mutated: %s", a.Status)
			}
		}
		if a.AssignmentID == "asgn-active-2" {
			hasActive2 = true
			if a.Status != AssignmentActive {
				t.Errorf("asgn-active-2 status mutated: %s", a.Status)
			}
		}
	}
	if !hasActive1 || !hasActive2 {
		t.Errorf("active assignments missing: has1=%v has2=%v", hasActive1, hasActive2)
	}

	// Verify archive file contains the 3 archived records
	archive, err := swarmStore.LoadArchive(projectID)
	if err != nil {
		t.Fatalf("load archive: %v", err)
	}
	if len(archive.Assignments) != 3 {
		t.Fatalf("expected 3 assignments in archive file, got %d", len(archive.Assignments))
	}
	if archive.Assignments[0].AssignmentID != "asgn-term-1" ||
		archive.Assignments[1].AssignmentID != "asgn-term-2" ||
		archive.Assignments[2].AssignmentID != "asgn-term-3" {
		t.Errorf("unexpected archived records: %+v", archive.Assignments)
	}

	// Second archival pass with maxRetained=2 should archive nothing further
	secondPass, err := swarmStore.ArchiveAssignments(ctx, projectID, 2)
	if err != nil {
		t.Fatalf("second pass: %v", err)
	}
	if secondPass != 0 {
		t.Fatalf("expected 0 archived in second pass, got %d", secondPass)
	}
}

func TestArchive_InvalidProjectID(t *testing.T) {
	dir := t.TempDir()
	taskStore := task.NewStore(dir)
	swarmStore := NewStore(taskStore)
	ctx := context.Background()

	_, err := swarmStore.ArchiveAssignments(ctx, "../invalid", 10)
	if err == nil {
		t.Error("expected error on invalid project ID")
	}

	_, err = swarmStore.LoadArchive("../invalid")
	if err == nil {
		t.Error("expected error on invalid project ID")
	}
}

func TestArchive_IdempotencyAndAppend(t *testing.T) {
	dir := t.TempDir()
	taskStore := task.NewStore(dir)
	swarmStore := NewStore(taskStore)
	ctx := context.Background()

	projectID := "proj-append"
	pt := task.NewTaskWithID(projectID, "Append Project", "Test Append")
	state := NewSwarmState(projectID, 3)
	if err := swarmStore.CreateProject(ctx, pt, state); err != nil {
		t.Fatalf("create project: %v", err)
	}

	// Batch 1: Add 5 terminal assignments, archive with maxRetained=1 -> 4 archived
	for i := 1; i <= 5; i++ {
		state.Assignments = append(state.Assignments, AssignmentRecord{
			AssignmentID: fmt.Sprintf("batch1-%d", i),
			StepID:       "s1",
			WorkerID:     "w1",
			Status:       AssignmentCompleted,
			StartedAt:    time.Now(),
		})
	}
	_ = swarmStore.SaveSwarm(state)

	n1, err := swarmStore.ArchiveAssignments(ctx, projectID, 1)
	if err != nil || n1 != 4 {
		t.Fatalf("batch 1 archive: n=%d err=%v", n1, err)
	}

	// Batch 2: Add 3 more terminal assignments, archive with maxRetained=1 -> 3 archived
	state, _ = swarmStore.LoadSwarm(projectID)
	for i := 1; i <= 3; i++ {
		state.Assignments = append(state.Assignments, AssignmentRecord{
			AssignmentID: fmt.Sprintf("batch2-%d", i),
			StepID:       "s1",
			WorkerID:     "w1",
			Status:       AssignmentCompleted,
			StartedAt:    time.Now(),
		})
	}
	_ = swarmStore.SaveSwarm(state)

	n2, err := swarmStore.ArchiveAssignments(ctx, projectID, 1)
	if err != nil || n2 != 3 {
		t.Fatalf("batch 2 archive: n=%d err=%v", n2, err)
	}

	// Verify archive file now has 4 + 3 = 7 assignments
	archive, err := swarmStore.LoadArchive(projectID)
	if err != nil {
		t.Fatalf("load archive: %v", err)
	}
	if len(archive.Assignments) != 7 {
		t.Fatalf("expected 7 assignments in archive, got %d", len(archive.Assignments))
	}
}

// TestArchive_BoundaryB_CrashRecoveryDeduplication reproduces the exact Boundary B crash:
// interruption occurs after <projectID>.swarm.archive.json is committed to disk,
// but before <projectID>.swarm.json is updated.
func TestArchive_BoundaryB_CrashRecoveryDeduplication(t *testing.T) {
	dir := t.TempDir()
	taskStore := task.NewStore(dir)
	swarmStore := NewStore(taskStore)
	ctx := context.Background()

	projectID := "proj-boundary-b"
	pt := task.NewTaskWithID(projectID, "Boundary B Project", "Test Crash Recovery")
	state := NewSwarmState(projectID, 3)

	now := time.Now()
	// Add 10 terminal assignments
	for i := 1; i <= 10; i++ {
		state.Assignments = append(state.Assignments, AssignmentRecord{
			AssignmentID: fmt.Sprintf("asgn-term-%02d", i),
			StepID:       "step-1",
			WorkerID:     "worker-1",
			Status:       AssignmentCompleted,
			StartedAt:    now.Add(time.Duration(i) * time.Minute),
			CompletedAt:  now.Add(time.Duration(i)*time.Minute + 10*time.Second),
		})
	}
	// Add 1 active assignment
	state.Assignments = append(state.Assignments, AssignmentRecord{
		AssignmentID: "asgn-active-live",
		StepID:       "step-2",
		WorkerID:     "worker-2",
		Status:       AssignmentActive,
		StartedAt:    now.Add(15 * time.Minute),
	})
	if err := swarmStore.CreateProject(ctx, pt, state); err != nil {
		t.Fatalf("create project: %v", err)
	}

	// Simulate Boundary B crash:
	// The archive file on disk was committed with the first 5 assignments (asgn-term-01..05),
	// but the state file on disk was NOT updated before crash (still contains all 10 + 1 active).
	firstFive := append([]AssignmentRecord{}, state.Assignments[:5]...)
	archive := &SwarmArchive{
		Version:     CurrentSwarmSchemaVersion,
		ProjectID:   projectID,
		Assignments: firstFive,
		ArchivedAt:  now,
	}
	archivePath, err := swarmStore.ArchivePath(projectID)
	if err != nil {
		t.Fatalf("archive path: %v", err)
	}
	archiveBytes, _ := json.MarshalIndent(archive, "", "  ")
	if err := os.WriteFile(archivePath, archiveBytes, 0o644); err != nil {
		t.Fatalf("write pre-crash archive file: %v", err)
	}

	// Verify pre-crash state on disk:
	// Archive has 5 assignments, SwarmState still has all 11 assignments.
	diskArchive, err := swarmStore.LoadArchive(projectID)
	if err != nil || len(diskArchive.Assignments) != 5 {
		t.Fatalf("pre-crash archive should have 5 assignments, got: %d", len(diskArchive.Assignments))
	}
	diskState, err := swarmStore.LoadSwarm(projectID)
	if err != nil || len(diskState.Assignments) != 11 {
		t.Fatalf("pre-crash swarm should have 11 assignments, got: %d", len(diskState.Assignments))
	}

	// Recovery run: ArchiveAssignments is called with maxRetained=5
	reclaimed, err := swarmStore.ArchiveAssignments(ctx, projectID, 5)
	if err != nil {
		t.Fatalf("ArchiveAssignments on recovery: %v", err)
	}
	t.Logf("ArchiveAssignments returned: %d", reclaimed)

	// Post-recovery verification:
	// 1. Archive file must have EXACTLY 5 assignments (no duplicates!)
	postArchive, err := swarmStore.LoadArchive(projectID)
	if err != nil {
		t.Fatalf("load post archive: %v", err)
	}

	idCounts := make(map[string]int)
	for _, a := range postArchive.Assignments {
		idCounts[a.AssignmentID]++
	}

	for id, count := range idCounts {
		if count > 1 {
			t.Fatalf("DUPLICATION DETECTED: assignment %s appears %d times in archive file", id, count)
		}
	}

	if len(postArchive.Assignments) != 5 {
		t.Fatalf("expected exactly 5 assignments in archive, got %d", len(postArchive.Assignments))
	}

	// 2. Swarm state must contain the 5 retained terminal assignments + 1 active assignment = 6 total
	postState, err := swarmStore.LoadSwarm(projectID)
	if err != nil {
		t.Fatalf("load post swarm: %v", err)
	}

	if len(postState.Assignments) != 6 {
		t.Fatalf("expected 6 assignments in state (5 terminal + 1 active), got %d", len(postState.Assignments))
	}

	// 3. Active assignment must be strictly preserved
	hasActive := false
	for _, a := range postState.Assignments {
		if a.AssignmentID == "asgn-active-live" {
			hasActive = true
			if a.Status != AssignmentActive {
				t.Errorf("active assignment status mutated: %s", a.Status)
			}
		}
	}
	if !hasActive {
		t.Error("active assignment was lost during crash recovery")
	}

	// 4. Zero terminal assignments should overlap between archive and active state
	for _, a := range postState.Assignments {
		if a.Status != AssignmentActive && idCounts[a.AssignmentID] > 0 {
			t.Errorf("overlap detected: assignment %s exists in both active state and archive", a.AssignmentID)
		}
	}
}

// TestArchive_BoundaryA_CrashBeforeArchiveWrite tests recovery when interruption occurs
// before any archive data is committed to disk.
func TestArchive_BoundaryA_CrashBeforeArchiveWrite(t *testing.T) {
	dir := t.TempDir()
	taskStore := task.NewStore(dir)
	swarmStore := NewStore(taskStore)
	ctx := context.Background()

	projectID := "proj-boundary-a"
	pt := task.NewTaskWithID(projectID, "Boundary A", "Test")
	state := NewSwarmState(projectID, 3)

	for i := 1; i <= 6; i++ {
		state.Assignments = append(state.Assignments, AssignmentRecord{
			AssignmentID: fmt.Sprintf("asgn-a-%d", i),
			StepID:       "s1",
			WorkerID:     "w1",
			Status:       AssignmentCompleted,
			StartedAt:    time.Now().Add(time.Duration(i) * time.Minute),
		})
	}
	_ = swarmStore.CreateProject(ctx, pt, state)

	// Boundary A: No archive file exists on disk.
	archivePath, _ := swarmStore.ArchivePath(projectID)
	if _, err := os.Stat(archivePath); !os.IsNotExist(err) {
		t.Fatal("archive file should not exist yet")
	}

	// Run archival with maxRetained=2 -> should archive 4 assignments cleanly
	n, err := swarmStore.ArchiveAssignments(ctx, projectID, 2)
	if err != nil {
		t.Fatalf("ArchiveAssignments: %v", err)
	}
	if n != 4 {
		t.Fatalf("expected 4 archived, got %d", n)
	}

	archive, _ := swarmStore.LoadArchive(projectID)
	if len(archive.Assignments) != 4 {
		t.Fatalf("expected 4 in archive, got %d", len(archive.Assignments))
	}

	s, _ := swarmStore.LoadSwarm(projectID)
	if len(s.Assignments) != 2 {
		t.Fatalf("expected 2 retained in state, got %d", len(s.Assignments))
	}
}

// TestArchive_PreserveDistinctRetries verifies that distinct retry attempts on the same step
// by the same worker are preserved as separate distinct historical records.
func TestArchive_PreserveDistinctRetries(t *testing.T) {
	dir := t.TempDir()
	taskStore := task.NewStore(dir)
	swarmStore := NewStore(taskStore)
	ctx := context.Background()

	projectID := "proj-retries"
	pt := task.NewTaskWithID(projectID, "Retries", "Test")
	state := NewSwarmState(projectID, 3)

	now := time.Now()
	// Step 1 failed twice, succeeded on attempt 3
	state.Assignments = []AssignmentRecord{
		{
			AssignmentID: "asgn-step-1-attempt-1",
			StepID:       "step-1",
			WorkerID:     "worker-1",
			Status:       AssignmentFailed,
			StartedAt:    now.Add(1 * time.Minute),
			Error:        "compiler error",
		},
		{
			AssignmentID: "asgn-step-1-attempt-2",
			StepID:       "step-1",
			WorkerID:     "worker-1",
			Status:       AssignmentFailed,
			StartedAt:    now.Add(2 * time.Minute),
			Error:        "test timeout",
		},
		{
			AssignmentID: "asgn-step-1-attempt-3",
			StepID:       "step-1",
			WorkerID:     "worker-1",
			Status:       AssignmentCompleted,
			StartedAt:    now.Add(3 * time.Minute),
		},
	}
	_ = swarmStore.CreateProject(ctx, pt, state)

	// Archive with maxRetained=1 -> archives attempt 1 and attempt 2, keeps attempt 3
	n, err := swarmStore.ArchiveAssignments(ctx, projectID, 1)
	if err != nil {
		t.Fatalf("ArchiveAssignments: %v", err)
	}
	if n != 2 {
		t.Fatalf("expected 2 archived attempts, got %d", n)
	}

	archive, _ := swarmStore.LoadArchive(projectID)
	if len(archive.Assignments) != 2 {
		t.Fatalf("expected 2 distinct retry records in archive, got %d", len(archive.Assignments))
	}

	// Verify both failed attempts are preserved distinctly with their respective errors
	if archive.Assignments[0].AssignmentID != "asgn-step-1-attempt-1" ||
		archive.Assignments[0].Error != "compiler error" {
		t.Errorf("attempt 1 corrupted: %+v", archive.Assignments[0])
	}
	if archive.Assignments[1].AssignmentID != "asgn-step-1-attempt-2" ||
		archive.Assignments[1].Error != "test timeout" {
		t.Errorf("attempt 2 corrupted: %+v", archive.Assignments[1])
	}

	// Retained state has attempt 3
	s, _ := swarmStore.LoadSwarm(projectID)
	if len(s.Assignments) != 1 || s.Assignments[0].AssignmentID != "asgn-step-1-attempt-3" {
		t.Errorf("attempt 3 corrupted in state: %+v", s.Assignments)
	}
}

// TestArchive_CorruptedAndPartiallyWrittenFiles tests resilience against 0-byte files,
// corrupted JSON, and temp files left over from aborted writes.
func TestArchive_CorruptedAndPartiallyWrittenFiles(t *testing.T) {
	dir := t.TempDir()
	taskStore := task.NewStore(dir)
	swarmStore := NewStore(taskStore)
	ctx := context.Background()

	projectID := "proj-corrupt"
	pt := task.NewTaskWithID(projectID, "Corrupt", "Test")
	state := NewSwarmState(projectID, 3)
	for i := 1; i <= 5; i++ {
		state.Assignments = append(state.Assignments, AssignmentRecord{
			AssignmentID: fmt.Sprintf("asgn-c-%d", i),
			StepID:       "s1",
			WorkerID:     "w1",
			Status:       AssignmentCompleted,
			StartedAt:    time.Now(),
		})
	}
	_ = swarmStore.CreateProject(ctx, pt, state)

	archivePath, _ := swarmStore.ArchivePath(projectID)

	// Case 1: 0-byte archive file -> LoadArchive should handle as clean empty archive
	_ = os.WriteFile(archivePath, []byte(""), 0o644)
	n, err := swarmStore.ArchiveAssignments(ctx, projectID, 2)
	if err != nil {
		t.Fatalf("expected 0-byte archive to be safely handled, got err: %v", err)
	}
	if n != 3 {
		t.Errorf("expected 3 archived from 0-byte archive, got %d", n)
	}

	// Case 2: Corrupted JSON -> ArchiveAssignments must return error and NOT mutate state
	_ = os.WriteFile(archivePath, []byte("INVALID_JSON_GARBAGE"), 0o644)
	preState, _ := swarmStore.LoadSwarm(projectID)
	_, err = swarmStore.ArchiveAssignments(ctx, projectID, 1)
	if err == nil {
		t.Fatal("expected error on corrupted archive file")
	}

	// SwarmState must remain unmutated after failed archive attempt
	postState, _ := swarmStore.LoadSwarm(projectID)
	if len(postState.Assignments) != len(preState.Assignments) {
		t.Errorf("SwarmState mutated despite archive error: pre=%d, post=%d",
			len(preState.Assignments), len(postState.Assignments))
	}
}

// TestArchive_ConcurrentArchivalMutualExclusion verifies that concurrent calls
// serialize cleanly under the Tier 1 lock without torn writes.
func TestArchive_ConcurrentArchivalMutualExclusion(t *testing.T) {
	dir := t.TempDir()
	taskStore := task.NewStore(dir)
	swarmStore := NewStore(taskStore)
	ctx := context.Background()

	projectID := "proj-concurrent"
	pt := task.NewTaskWithID(projectID, "Concurrent", "Test")
	state := NewSwarmState(projectID, 3)
	for i := 1; i <= 20; i++ {
		state.Assignments = append(state.Assignments, AssignmentRecord{
			AssignmentID: fmt.Sprintf("asgn-conc-%02d", i),
			StepID:       "s1",
			WorkerID:     "w1",
			Status:       AssignmentCompleted,
			StartedAt:    time.Now().Add(time.Duration(i) * time.Minute),
		})
	}
	_ = swarmStore.CreateProject(ctx, pt, state)

	var wg sync.WaitGroup
	errs := make([]error, 5)
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, errs[idx] = swarmStore.ArchiveAssignments(ctx, projectID, 5)
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Errorf("concurrent archival [%d] failed: %v", i, err)
		}
	}

	archive, err := swarmStore.LoadArchive(projectID)
	if err != nil {
		t.Fatalf("load archive after concurrent calls: %v", err)
	}

	// Check deduplication
	seen := make(map[string]bool)
	for _, a := range archive.Assignments {
		if seen[a.AssignmentID] {
			t.Errorf("duplicate assignment %s in archive after concurrent runs", a.AssignmentID)
		}
		seen[a.AssignmentID] = true
	}
}
