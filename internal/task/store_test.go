package task_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"forcefield/internal/task"
)

func TestTaskStore_CreateAndLoad(t *testing.T) {
	tempDir := t.TempDir()
	store := task.NewStore(tempDir)

	taskItem := task.NewTask("Refactor Auth Engine", "Migrate authentication to token-based claims")
	taskItem.Budget.MaxRuns = 5
	taskItem.Steps = append(taskItem.Steps, task.PlanStep{
		ID:          "step-1",
		Title:       "Audit existing handlers",
		Intent:      task.IntentResearch,
		Status:      task.StepPending,
		TargetFiles: []string{"auth/handler.go"},
	})

	if err := store.Save(taskItem); err != nil {
		t.Fatalf("failed to save task: %v", err)
	}

	loaded, err := store.Load(taskItem.ID)
	if err != nil {
		t.Fatalf("failed to load task: %v", err)
	}

	if loaded.ID != taskItem.ID {
		t.Errorf("expected ID %s, got %s", taskItem.ID, loaded.ID)
	}
	if loaded.Title != taskItem.Title {
		t.Errorf("expected Title %s, got %s", taskItem.Title, loaded.Title)
	}
	if loaded.Objective != taskItem.Objective {
		t.Errorf("expected Objective %s, got %s", taskItem.Objective, loaded.Objective)
	}
	if loaded.Status != task.TaskPending {
		t.Errorf("expected Status %s, got %s", task.TaskPending, loaded.Status)
	}
	if loaded.Budget.MaxRuns != 5 {
		t.Errorf("expected MaxRuns 5, got %d", loaded.Budget.MaxRuns)
	}
	if len(loaded.Steps) != 1 {
		t.Fatalf("expected 1 step, got %d", len(loaded.Steps))
	}
	if loaded.Steps[0].ID != "step-1" {
		t.Errorf("expected step ID step-1, got %s", loaded.Steps[0].ID)
	}
}

func TestTaskStore_AtomicSave_OverwritesCleanly(t *testing.T) {
	tempDir := t.TempDir()
	store := task.NewStore(tempDir)

	taskItem := task.NewTask("Initial Task", "Initial Objective")
	if err := store.Save(taskItem); err != nil {
		t.Fatalf("initial save failed: %v", err)
	}

	// Update task
	taskItem.Status = task.TaskRunning
	taskItem.ActiveRunID = "run-001"
	taskItem.Steps = append(taskItem.Steps, task.PlanStep{
		ID:     "step-1",
		Title:  "Step 1",
		Intent: task.IntentImplementation,
		Status: task.StepRunning,
	})

	if err := store.Save(taskItem); err != nil {
		t.Fatalf("update save failed: %v", err)
	}

	loaded, err := store.Load(taskItem.ID)
	if err != nil {
		t.Fatalf("load updated task failed: %v", err)
	}

	if loaded.Status != task.TaskRunning {
		t.Errorf("expected status %s, got %s", task.TaskRunning, loaded.Status)
	}
	if loaded.ActiveRunID != "run-001" {
		t.Errorf("expected active run ID run-001, got %s", loaded.ActiveRunID)
	}
	if len(loaded.Steps) != 1 {
		t.Fatalf("expected 1 step, got %d", len(loaded.Steps))
	}
}

func TestTaskStore_CorruptedFile_DoesNotCrashAndLeavesFileIntact(t *testing.T) {
	tempDir := t.TempDir()
	store := task.NewStore(tempDir)

	taskID := "task-corrupted"
	filePath, err := store.TaskPath(taskID)
	if err != nil {
		t.Fatalf("TaskPath failed: %v", err)
	}

	garbage := []byte(`{"id": "task-corrupted", "title": "Incomplete JSON...`)
	if err := os.WriteFile(filePath, garbage, 0o600); err != nil {
		t.Fatalf("write garbage file failed: %v", err)
	}

	_, err = store.Load(taskID)
	if err == nil {
		t.Fatal("expected Load to fail on corrupted file, but succeeded")
	}
	if !errors.Is(err, task.ErrCorruptTask) {
		t.Errorf("expected ErrCorruptTask, got: %v", err)
	}

	// Invariant: Corrupted file must NEVER be overwritten, truncated, or removed
	diskData, readErr := os.ReadFile(filePath)
	if readErr != nil {
		t.Fatalf("file was removed or became unreadable: %v", readErr)
	}
	if string(diskData) != string(garbage) {
		t.Fatalf("file content was modified! got %q, expected %q", string(diskData), string(garbage))
	}
}

func TestTaskStore_ListAndListCorrupt(t *testing.T) {
	tempDir := t.TempDir()
	store := task.NewStore(tempDir)

	// Create 2 healthy tasks
	task1 := task.NewTaskWithID("task-01", "Task 1", "Obj 1")
	task2 := task.NewTaskWithID("task-02", "Task 2", "Obj 2")
	if err := store.Save(task1); err != nil {
		t.Fatalf("save task1 failed: %v", err)
	}
	if err := store.Save(task2); err != nil {
		t.Fatalf("save task2 failed: %v", err)
	}

	// Create 1 corrupted task file
	corruptPath := filepath.Join(tempDir, "task-corrupt.json")
	if err := os.WriteFile(corruptPath, []byte(`{ not valid json`), 0o600); err != nil {
		t.Fatalf("write corrupt file failed: %v", err)
	}

	// Create 1 temporary file that should be ignored during listing
	tmpPath := filepath.Join(tempDir, "task-03.json.tmp-12345")
	if err := os.WriteFile(tmpPath, []byte(`{}`), 0o600); err != nil {
		t.Fatalf("write tmp file failed: %v", err)
	}

	tasks, corruptList, err := store.ListCorrupt()
	if err != nil {
		t.Fatalf("ListCorrupt failed: %v", err)
	}

	if len(tasks) != 2 {
		t.Errorf("expected 2 healthy tasks, got %d", len(tasks))
	}
	if len(corruptList) != 1 {
		t.Errorf("expected 1 corrupt file, got %d", len(corruptList))
	}
	if len(corruptList) > 0 && corruptList[0].Path != corruptPath {
		t.Errorf("expected corrupt path %s, got %s", corruptPath, corruptList[0].Path)
	}

	// Plain List() should return healthy tasks without error
	plainTasks, err := store.List()
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(plainTasks) != 2 {
		t.Errorf("expected 2 tasks from List(), got %d", len(plainTasks))
	}
}

func TestTaskStore_UnsupportedVersion(t *testing.T) {
	tempDir := t.TempDir()
	store := task.NewStore(tempDir)

	taskID := "task-future"
	filePath, _ := store.TaskPath(taskID)

	futureJSON := []byte(`{
		"version": 999,
		"id": "task-future",
		"title": "Future Task",
		"objective": "From the future",
		"status": "pending"
	}`)
	if err := os.WriteFile(filePath, futureJSON, 0o600); err != nil {
		t.Fatalf("write future file failed: %v", err)
	}

	// Load must reject unsupported future version
	_, err := store.Load(taskID)
	if err == nil {
		t.Fatal("expected Load to fail on future version, but succeeded")
	}
	if !errors.Is(err, task.ErrUnsupportedVersion) {
		t.Errorf("expected ErrUnsupportedVersion, got: %v", err)
	}

	// Save must refuse to overwrite an unsupported future version on disk
	localTask := task.NewTaskWithID(taskID, "Attempt Overwrite", "Attempt Objective")
	err = store.Save(localTask)
	if err == nil {
		t.Fatal("expected Save to refuse overwriting future version, but succeeded")
	}
	if !errors.Is(err, task.ErrUnsupportedVersion) {
		t.Errorf("expected ErrUnsupportedVersion on save refusal, got: %v", err)
	}
}

func TestTaskStore_Migration_V0ToV1(t *testing.T) {
	tempDir := t.TempDir()
	store := task.NewStore(tempDir)

	taskID := "task-legacy"
	filePath, _ := store.TaskPath(taskID)

	// v0 record without version or with version: 0
	legacyJSON := []byte(`{
		"id": "task-legacy",
		"title": "Legacy Task",
		"objective": "Legacy Objective",
		"status": "pending"
	}`)
	if err := os.WriteFile(filePath, legacyJSON, 0o600); err != nil {
		t.Fatalf("write legacy file failed: %v", err)
	}

	loaded, err := store.Load(taskID)
	if err != nil {
		t.Fatalf("failed to load legacy task: %v", err)
	}

	if loaded.Version != task.CurrentSchemaVersion {
		t.Errorf("expected version migrated to %d, got %d", task.CurrentSchemaVersion, loaded.Version)
	}
	if loaded.Budget.MaxRuns == 0 {
		t.Errorf("expected default budget populated, got MaxRuns 0")
	}
	if loaded.Steps == nil {
		t.Error("expected non-nil Steps slice")
	}
	if loaded.Runs == nil {
		t.Error("expected non-nil Runs slice")
	}
	if loaded.Steering == nil {
		t.Error("expected non-nil Steering slice")
	}
}

func TestTaskStore_Delete(t *testing.T) {
	tempDir := t.TempDir()
	store := task.NewStore(tempDir)

	taskItem := task.NewTask("To Be Deleted", "Objective")
	if err := store.Save(taskItem); err != nil {
		t.Fatalf("save failed: %v", err)
	}

	// Create a dummy auxiliary file in the task's directory
	blobsDir, err := store.BlobsDir(taskItem.ID)
	if err != nil {
		t.Fatalf("BlobsDir failed: %v", err)
	}
	if err := os.MkdirAll(blobsDir, 0o700); err != nil {
		t.Fatalf("mkdir blobs failed: %v", err)
	}
	_ = os.WriteFile(filepath.Join(blobsDir, "dummy"), []byte("blob"), 0o600)

	if err := store.Delete(taskItem.ID); err != nil {
		t.Fatalf("delete failed: %v", err)
	}

	_, err = store.Load(taskItem.ID)
	if err == nil {
		t.Fatal("expected Load after Delete to fail, but succeeded")
	}
	if !errors.Is(err, task.ErrTaskNotFound) {
		t.Errorf("expected ErrTaskNotFound, got: %v", err)
	}

	// Deleting again should return ErrTaskNotFound
	if err := store.Delete(taskItem.ID); !errors.Is(err, task.ErrTaskNotFound) {
		t.Errorf("expected ErrTaskNotFound on repeated delete, got: %v", err)
	}
}

func TestValidID_PathTraversal(t *testing.T) {
	cases := []struct {
		id    string
		valid bool
	}{
		{id: "valid-task-123", valid: true},
		{id: "01934f8a-5b6c-7d8e-9f0a-1b2c3d4e5f60", valid: true},
		{id: ".", valid: false},
		{id: "..", valid: false},
		{id: "...", valid: false},
		{id: "....", valid: false},
		{id: ".hidden", valid: false},
		{id: "task.", valid: false},
		{id: "foo..bar", valid: false},
		{id: "a/b", valid: false},
		{id: `a\b`, valid: false},
		{id: "a:b", valid: false},
		{id: "../escape", valid: false},
		{id: "", valid: false},
	}

	for _, tc := range cases {
		got := task.ValidID(tc.id)
		if got != tc.valid {
			t.Errorf("ValidID(%q) = %v, want %v", tc.id, got, tc.valid)
		}
	}
}

func TestTaskStore_InvalidID(t *testing.T) {
	tempDir := t.TempDir()
	store := task.NewStore(tempDir)

	invalidIDs := []string{
		"",
		"../escape",
		"foo/bar",
		`foo\bar`,
		".",
		"..",
		"very-long-id-" + string(make([]byte, 200)),
	}

	for _, id := range invalidIDs {
		t.Run("invalid_id_"+id, func(t *testing.T) {
			_, err := store.Load(id)
			if err == nil {
				t.Errorf("expected Load to fail for ID %q, but succeeded", id)
			}
			if !errors.Is(err, task.ErrInvalidTaskID) {
				t.Errorf("expected ErrInvalidTaskID for ID %q, got: %v", id, err)
			}

			invalidTask := &task.PersistentTask{
				Version:   task.CurrentSchemaVersion,
				ID:        id,
				Title:     "Title",
				Objective: "Objective",
				Status:    task.TaskPending,
			}
			err = store.Save(invalidTask)
			if err == nil {
				t.Errorf("expected Save to fail for ID %q, but succeeded", id)
			}
			if !errors.Is(err, task.ErrInvalidTaskID) {
				t.Errorf("expected ErrInvalidTaskID on Save for ID %q, got: %v", id, err)
			}
		})
	}
}

func TestTaskStore_Probe(t *testing.T) {
	tempDir := t.TempDir()
	store := task.NewStore(tempDir)

	if err := store.Probe(); err != nil {
		t.Fatalf("Probe failed on writable directory: %v", err)
	}
}

func TestTaskStore_ConcurrentSaves(t *testing.T) {
	tempDir := t.TempDir()
	store := task.NewStore(tempDir)

	const workers = 10
	var wg sync.WaitGroup
	errCh := make(chan error, workers)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			id := "concurrent-task-" + string(rune('a'+idx))
			taskItem := task.NewTaskWithID(id, "Concurrent Task", "Objective")
			if err := store.Save(taskItem); err != nil {
				errCh <- err
				return
			}
			loaded, err := store.Load(id)
			if err != nil {
				errCh <- err
				return
			}
			if loaded.ID != id {
				errCh <- errors.New("loaded ID mismatch")
			}
		}(i)
	}

	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Errorf("concurrent save error: %v", err)
	}

	list, err := store.List()
	if err != nil {
		t.Fatalf("List after concurrent saves failed: %v", err)
	}
	if len(list) != workers {
		t.Errorf("expected %d tasks, got %d", workers, len(list))
	}
}

func TestPersistentTask_Clone_Isolation(t *testing.T) {
	taskItem := task.NewTask("Original", "Objective")
	taskItem.Usage.ToolCallCounts["edit_file"] = 5
	taskItem.Steps = append(taskItem.Steps, task.PlanStep{
		ID:          "step-1",
		Title:       "Step 1",
		TargetFiles: []string{"file1.go"},
		Evidence: task.StepEvidence{
			Discoveries: []string{"disc1"},
		},
	})
	now := time.Now()
	taskItem.Steering = append(taskItem.Steering, task.SteeringRecord{
		ID:         "st-1",
		Directive:  "do something",
		InjectedAt: &now,
	})

	cloned := taskItem.Clone()

	// Mutate clone
	cloned.Title = "Mutated"
	cloned.Usage.ToolCallCounts["edit_file"] = 99
	cloned.Steps[0].TargetFiles[0] = "mutated.go"
	cloned.Steps[0].Evidence.Discoveries[0] = "mutated-discovery"
	*cloned.Steering[0].InjectedAt = now.Add(1 * time.Hour)

	// Verify original is intact
	if taskItem.Title != "Original" {
		t.Errorf("original title was mutated to %s", taskItem.Title)
	}
	if taskItem.Usage.ToolCallCounts["edit_file"] != 5 {
		t.Errorf("original tool count was mutated to %d", taskItem.Usage.ToolCallCounts["edit_file"])
	}
	if taskItem.Steps[0].TargetFiles[0] != "file1.go" {
		t.Errorf("original target file was mutated to %s", taskItem.Steps[0].TargetFiles[0])
	}
	if taskItem.Steps[0].Evidence.Discoveries[0] != "disc1" {
		t.Errorf("original discovery was mutated to %s", taskItem.Steps[0].Evidence.Discoveries[0])
	}
	if !taskItem.Steering[0].InjectedAt.Equal(now) {
		t.Errorf("original steering injected_at was mutated")
	}
}

func TestPersistentTask_Validate(t *testing.T) {
	taskItem := task.NewTask("Valid Task", "Valid Objective")
	if err := taskItem.Validate(); err != nil {
		t.Fatalf("expected valid task to pass Validate(), got: %v", err)
	}

	// Missing title
	taskItem.Title = ""
	if err := taskItem.Validate(); err == nil {
		t.Error("expected error on empty title, got nil")
	}
	taskItem.Title = "Valid"

	// Missing objective
	taskItem.Objective = ""
	if err := taskItem.Validate(); err == nil {
		t.Error("expected error on empty objective, got nil")
	}
	taskItem.Objective = "Valid"

	// Duplicate step ID
	taskItem.Steps = []task.PlanStep{
		{ID: "step-dup", Title: "A", Intent: task.IntentResearch, Status: task.StepPending},
		{ID: "step-dup", Title: "B", Intent: task.IntentImplementation, Status: task.StepPending},
	}
	if err := taskItem.Validate(); err == nil {
		t.Error("expected error on duplicate step IDs, got nil")
	}
}

func TestTaskStore_InterruptedWrite_LeftoverTempFileDoesNotAffectLoadOrList(t *testing.T) {
	tempDir := t.TempDir()
	store := task.NewStore(tempDir)

	taskItem := task.NewTask("Stable Task", "Stable Objective")
	if err := store.Save(taskItem); err != nil {
		t.Fatalf("save failed: %v", err)
	}

	// Simulate an interrupted write that left a partial .tmp-* file behind
	interruptedTmpFile := filepath.Join(tempDir, taskItem.ID+".json.tmp-interrupted999")
	if err := os.WriteFile(interruptedTmpFile, []byte(`{"id": "broken...`), 0o600); err != nil {
		t.Fatalf("write interrupted tmp file failed: %v", err)
	}

	// Loading the task should load the intact canonical file without error
	loaded, err := store.Load(taskItem.ID)
	if err != nil {
		t.Fatalf("Load failed despite valid canonical file: %v", err)
	}
	if loaded.Title != "Stable Task" {
		t.Errorf("expected Title %q, got %q", "Stable Task", loaded.Title)
	}

	// Listing should list the 1 healthy task and ignore the leftover .tmp-* file
	list, corrupt, err := store.ListCorrupt()
	if err != nil {
		t.Fatalf("ListCorrupt failed: %v", err)
	}
	if len(list) != 1 {
		t.Errorf("expected 1 task in list, got %d", len(list))
	}
	if len(corrupt) != 0 {
		t.Errorf("expected 0 corrupt entries (tmp file should be ignored), got %d", len(corrupt))
	}

	// Saving again should succeed and replace cleanly despite existing orphan temp files
	taskItem.Title = "Updated Stable Task"
	if err := store.Save(taskItem); err != nil {
		t.Fatalf("subsequent save failed: %v", err)
	}
	reloaded, err := store.Load(taskItem.ID)
	if err != nil {
		t.Fatalf("reload after save failed: %v", err)
	}
	if reloaded.Title != "Updated Stable Task" {
		t.Errorf("expected updated title %q, got %q", "Updated Stable Task", reloaded.Title)
	}
}

func TestTaskStore_IncompleteRecord_RecoversGracefully(t *testing.T) {
	tempDir := t.TempDir()
	store := task.NewStore(tempDir)

	taskID := "task-sparse"
	filePath, _ := store.TaskPath(taskID)

	// Minimal record omitting optional fields (steps, runs, steering, usage, budget)
	sparseJSON := []byte(`{
		"version": 1,
		"id": "task-sparse",
		"title": "Sparse Task",
		"objective": "Sparse Objective",
		"status": "pending"
	}`)
	if err := os.WriteFile(filePath, sparseJSON, 0o600); err != nil {
		t.Fatalf("write sparse file failed: %v", err)
	}

	loaded, err := store.Load(taskID)
	if err != nil {
		t.Fatalf("failed to load sparse task: %v", err)
	}

	// Verify defaults were populated safely
	if loaded.Steps == nil {
		t.Error("expected non-nil Steps slice")
	}
	if loaded.Runs == nil {
		t.Error("expected non-nil Runs slice")
	}
	if loaded.Steering == nil {
		t.Error("expected non-nil Steering slice")
	}
	if loaded.Usage.ToolCallCounts == nil {
		t.Error("expected non-nil ToolCallCounts map")
	}
	if loaded.Budget.MaxRuns == 0 {
		t.Errorf("expected default budget populated, got 0")
	}

	// Validating the recovered task must succeed
	if err := loaded.Validate(); err != nil {
		t.Errorf("recovered sparse task failed validation: %v", err)
	}
}

func TestTaskStore_CreateTask_Success(t *testing.T) {
	tempDir := t.TempDir()
	store := task.NewStore(tempDir)
	ctx := context.Background()

	taskItem := task.NewTaskWithID("task-create-01", "Create Engine", "Test CreateTask persistence")
	taskItem.Budget.MaxRuns = 8
	taskItem.Steps = []task.PlanStep{
		{
			ID:     "step-1",
			Title:  taskItem.Title,
			Intent: task.IntentImplementation,
			Status: task.StepReady,
		},
	}
	taskItem.ActiveStepID = "step-1"

	if err := store.CreateTask(ctx, taskItem); err != nil {
		t.Fatalf("CreateTask failed: %v", err)
	}

	taskPath, err := store.TaskPath(taskItem.ID)
	if err != nil {
		t.Fatalf("TaskPath failed: %v", err)
	}
	if _, err := os.Stat(taskPath); err != nil {
		t.Fatalf("task file not found on disk: %v", err)
	}

	loaded, err := store.Load(taskItem.ID)
	if err != nil {
		t.Fatalf("failed to load created task: %v", err)
	}
	if loaded.ID != "task-create-01" {
		t.Errorf("expected ID task-create-01, got %s", loaded.ID)
	}
	if loaded.Title != "Create Engine" {
		t.Errorf("expected Title %q, got %q", "Create Engine", loaded.Title)
	}
	if loaded.Status != task.TaskPending {
		t.Errorf("expected Status pending, got %s", loaded.Status)
	}
	if loaded.Budget.MaxRuns != 8 {
		t.Errorf("expected MaxRuns 8, got %d", loaded.Budget.MaxRuns)
	}
	if len(loaded.Steps) != 1 || loaded.Steps[0].ID != "step-1" {
		t.Fatalf("expected 1 step with ID step-1, got %+v", loaded.Steps)
	}
	if loaded.ActiveStepID != "step-1" {
		t.Errorf("expected ActiveStepID step-1, got %s", loaded.ActiveStepID)
	}
}

func TestTaskStore_CreateTask_NilTask(t *testing.T) {
	store := task.NewStore(t.TempDir())
	err := store.CreateTask(context.Background(), nil)
	if err == nil {
		t.Fatal("expected error creating nil task, got nil")
	}
	if err.Error() != "cannot create nil task" {
		t.Errorf("expected 'cannot create nil task', got %v", err)
	}
}

func TestTaskStore_CreateTask_InvalidTask(t *testing.T) {
	store := task.NewStore(t.TempDir())
	ctx := context.Background()

	// Invalid ID
	t1 := task.NewTaskWithID("../invalid/id", "Bad ID", "Objective")
	if err := store.CreateTask(ctx, t1); err == nil {
		t.Fatal("expected error for invalid task ID, got nil")
	} else if !errors.Is(err, task.ErrInvalidTaskID) {
		t.Errorf("expected ErrInvalidTaskID, got %v", err)
	}

	// Invalid Task Content (empty Title)
	t2 := task.NewTaskWithID("task-no-title", "", "Objective")
	if err := store.CreateTask(ctx, t2); err == nil {
		t.Fatal("expected error for empty task title, got nil")
	}

	// Invalid Task Content (empty Objective)
	t3 := task.NewTaskWithID("task-no-obj", "Title", "")
	if err := store.CreateTask(ctx, t3); err == nil {
		t.Fatal("expected error for empty task objective, got nil")
	}
}

func TestTaskStore_CreateTask_DuplicateID(t *testing.T) {
	tempDir := t.TempDir()
	store := task.NewStore(tempDir)
	ctx := context.Background()

	taskID := "task-dup-check"
	t1 := task.NewTaskWithID(taskID, "First Creation", "Original objective")
	t1.Budget.MaxRuns = 5

	if err := store.CreateTask(ctx, t1); err != nil {
		t.Fatalf("first CreateTask failed: %v", err)
	}

	// Second creation attempt with same ID
	t2 := task.NewTaskWithID(taskID, "Second Creation", "Conflicting objective")
	t2.Budget.MaxRuns = 20

	err := store.CreateTask(ctx, t2)
	if err == nil {
		t.Fatal("expected duplicate CreateTask to fail, got nil")
	}
	if !errors.Is(err, task.ErrTaskExists) {
		t.Fatalf("expected ErrTaskExists, got: %v", err)
	}

	// Verify original file was preserved without modification
	loaded, err := store.Load(taskID)
	if err != nil {
		t.Fatalf("failed to load task after duplicate attempt: %v", err)
	}
	if loaded.Title != "First Creation" {
		t.Errorf("original task was mutated: Title = %q, want %q", loaded.Title, "First Creation")
	}
	if loaded.Objective != "Original objective" {
		t.Errorf("original task was mutated: Objective = %q, want %q", loaded.Objective, "Original objective")
	}
	if loaded.Budget.MaxRuns != 5 {
		t.Errorf("original task budget was mutated: MaxRuns = %d, want 5", loaded.Budget.MaxRuns)
	}
}

func TestTaskStore_CreateTask_LockContentionAndConcurrency(t *testing.T) {
	tempDir := t.TempDir()
	store := task.NewStore(tempDir)
	ctx := context.Background()
	taskID := "task-concurrent-barrier"

	const concurrency = 10
	var wg sync.WaitGroup
	errs := make(chan error, concurrency)
	barrier := make(chan struct{})

	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-barrier
			item := task.NewTaskWithID(taskID, fmt.Sprintf("Candidate %d", idx), fmt.Sprintf("Objective %d", idx))
			item.Steps = []task.PlanStep{
				{
					ID:     "step-1",
					Title:  item.Title,
					Intent: task.IntentImplementation,
					Status: task.StepReady,
				},
			}
			item.ActiveStepID = "step-1"
			errs <- store.CreateTask(ctx, item)
		}(i)
	}

	close(barrier)
	wg.Wait()
	close(errs)

	successCount := 0
	collisionCount := 0
	for err := range errs {
		if err == nil {
			successCount++
		} else if errors.Is(err, task.ErrTaskExists) {
			collisionCount++
		} else {
			t.Fatalf("unexpected error during concurrent create: %v", err)
		}
	}

	if successCount != 1 {
		t.Fatalf("expected exactly 1 successful creation, got %d", successCount)
	}
	if collisionCount != concurrency-1 {
		t.Fatalf("expected exactly %d collisions with ErrTaskExists, got %d", concurrency-1, collisionCount)
	}

	// Verify loaded record on disk is valid and uncorrupted
	loaded, err := store.Load(taskID)
	if err != nil {
		t.Fatalf("failed to load task after concurrent creates: %v", err)
	}
	if loaded.ID != taskID {
		t.Errorf("expected ID %s, got %s", taskID, loaded.ID)
	}
	if err := loaded.Validate(); err != nil {
		t.Errorf("persisted task failed validation: %v", err)
	}
}

func TestTaskStore_CreateTask_DirectoryCreationAndPermissions(t *testing.T) {
	tempDir := t.TempDir()
	nestedStoreDir := filepath.Join(tempDir, "deeply", "nested", "tasks")
	store := task.NewStore(nestedStoreDir)
	ctx := context.Background()

	taskItem := task.NewTaskWithID("task-perm-01", "Perm Title", "Perm Objective")
	taskItem.Steps = []task.PlanStep{
		{
			ID:     "step-1",
			Title:  taskItem.Title,
			Intent: task.IntentResearch,
			Status: task.StepReady,
		},
	}
	taskItem.ActiveStepID = "step-1"

	if err := store.CreateTask(ctx, taskItem); err != nil {
		t.Fatalf("CreateTask in non-existent directory failed: %v", err)
	}

	dirInfo, err := os.Stat(nestedStoreDir)
	if err != nil {
		t.Fatalf("failed to stat nested store dir: %v", err)
	}
	if !dirInfo.IsDir() {
		t.Fatalf("expected %s to be directory", nestedStoreDir)
	}

	taskPath, _ := store.TaskPath(taskItem.ID)
	fileInfo, err := os.Stat(taskPath)
	if err != nil {
		t.Fatalf("failed to stat task file: %v", err)
	}
	if fileInfo.IsDir() {
		t.Fatalf("expected %s to be regular file", taskPath)
	}
}

func TestTaskStore_Save_RefusesCorruptExistingFile(t *testing.T) {
	tempDir := t.TempDir()
	store := task.NewStore(tempDir)

	taskID := "task-corrupt-save"
	filePath, err := store.TaskPath(taskID)
	if err != nil {
		t.Fatalf("TaskPath failed: %v", err)
	}

	garbage := []byte(`{"id": "task-corrupt-save", "broken`)
	if err := os.WriteFile(filePath, garbage, 0o600); err != nil {
		t.Fatalf("write garbage failed: %v", err)
	}

	fresh := task.NewTaskWithID(taskID, "Overwrite Attempt", "Should fail closed")
	err = store.Save(fresh)
	if !errors.Is(err, task.ErrCorruptTask) {
		t.Fatalf("expected ErrCorruptTask when overwriting corrupt file, got: %v", err)
	}

	diskData, err := os.ReadFile(filePath)
	if err != nil {
		t.Fatalf("read back failed: %v", err)
	}
	if string(diskData) != string(garbage) {
		t.Fatalf("corrupt file was modified: got %q, want %q", string(diskData), string(garbage))
	}
}

func TestTaskStore_ReconcileTurnUsage_Validation(t *testing.T) {
	tempDir := t.TempDir()
	store := task.NewStore(tempDir)
	ctx := context.Background()

	taskID := "task-reconcile-val"
	pt := task.NewTaskWithID(taskID, "Reconcile Val", "Test")
	if err := store.Save(pt); err != nil {
		t.Fatalf("save failed: %v", err)
	}

	lease, err := store.AcquireExecutionLease(ctx, taskID, "run-1", task.LockOptions{Timeout: time.Second})
	if err != nil {
		t.Fatalf("acquire lease failed: %v", err)
	}
	defer lease.Release()

	pt.Runs = append(pt.Runs, task.TaskRunRecord{
		RunID:         "run-1",
		StartedAt:     time.Now(),
		TurnsReserved: 2,
	})
	pt.ActiveReservation = &task.TurnReservation{
		RunID:     "run-1",
		TurnIndex: 2,
	}
	if err := store.Save(pt); err != nil {
		t.Fatalf("save with reservation failed: %v", err)
	}

	if _, err := store.ReconcileTurnUsage(ctx, lease, 0, 10, 5, time.Millisecond, false); err == nil {
		t.Fatal("expected error for turnIndex 0")
	}
	if _, err := store.ReconcileTurnUsage(ctx, lease, -1, 10, 5, time.Millisecond, false); err == nil {
		t.Fatal("expected error for negative turnIndex")
	}
	if _, err := store.ReconcileTurnUsage(ctx, lease, 1, 10, 5, time.Millisecond, false); err == nil {
		t.Fatal("expected error for mismatched reservation turnIndex")
	}
	if _, err := store.ReconcileTurnUsage(ctx, lease, 2, 10, 5, time.Millisecond, false); err != nil {
		t.Fatalf("expected matching turnIndex 2 to succeed, got: %v", err)
	}
}
