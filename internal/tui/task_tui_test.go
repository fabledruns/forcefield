package tui

import (
	"context"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"forcefield/internal/task"
)

func setupTestTaskStore(t *testing.T) (*task.Store, func()) {
	t.Helper()
	dir := t.TempDir()
	store := task.NewStore(dir)
	oldResolver := taskStoreResolver
	taskStoreResolver = func() *task.Store { return store }
	cleanup := func() {
		taskStoreResolver = oldResolver
	}
	return store, cleanup
}

func TestMidStreamInput_TaskBound(t *testing.T) {
	store, cleanup := setupTestTaskStore(t)
	defer cleanup()

	ctx := context.Background()
	tsk := task.NewTask("Add Auth", "Implement user authentication")
	if err := store.Save(tsk); err != nil {
		t.Fatalf("store.Save: %v", err)
	}

	m := newSubmitTestModel(t)
	m.session.TaskID = tsk.ID
	m.waiting = true // simulate in-flight model/tool execution

	origMessages := len(m.session.Messages)

	// User types mid-stream plain text guidance
	m.input.SetValue("Please write unit tests before finishing")

	// Press Enter
	updatedModel, _ := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updatedModel.(model)

	// Invariants verification:
	// 1. Input box cleared
	if val := m.input.Value(); val != "" {
		t.Errorf("expected input to be reset, got: %q", val)
	}

	// 2. Session conversation history NOT mutated (not a new turn)
	if len(m.session.Messages) != origMessages {
		t.Errorf("session messages mutated: expected %d, got %d", origMessages, len(m.session.Messages))
	}

	// 3. Directive enqueued into task's durable steering queue under Tier 1 lock
	pending, err := store.GetPendingSteering(ctx, tsk.ID)
	if err != nil {
		t.Fatalf("store.GetPendingSteering: %v", err)
	}
	if len(pending) != 1 {
		t.Fatalf("expected 1 pending steering record, got %d", len(pending))
	}
	if pending[0].Directive != "Please write unit tests before finishing" {
		t.Errorf("unexpected directive content: %q", pending[0].Directive)
	}
	if pending[0].Status != task.SteeringPending {
		t.Errorf("expected status SteeringPending, got: %s", pending[0].Status)
	}

	// 4. Confirmation rendered in transcript
	foundConfirm := false
	for _, entry := range m.entries {
		if strings.Contains(entry.Content, "Steering directive enqueued") &&
			strings.Contains(entry.Content, "Please write unit tests before finishing") {
			foundConfirm = true
			break
		}
	}
	if !foundConfirm {
		t.Errorf("transcript missing steering confirmation entry; entries: %+v", m.entries)
	}
}

func TestMidStreamInput_NonTaskSession(t *testing.T) {
	_, cleanup := setupTestTaskStore(t)
	defer cleanup()

	m := newSubmitTestModel(t)
	m.session.TaskID = "" // normal unbound session
	m.waiting = true      // in-flight response

	origMessages := len(m.session.Messages)

	m.input.SetValue("Mid-stream message in normal session")
	updatedModel, _ := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updatedModel.(model)

	// Plain text should be ignored while in-flight (existing behavior)
	if len(m.session.Messages) != origMessages {
		t.Errorf("non-task session messages mutated while waiting: %d vs %d", len(m.session.Messages), origMessages)
	}
}

func TestMidStreamCommand_Steer(t *testing.T) {
	store, cleanup := setupTestTaskStore(t)
	defer cleanup()

	ctx := context.Background()
	tsk := task.NewTask("Bugfix", "Fix critical deadlock")
	if err := store.Save(tsk); err != nil {
		t.Fatalf("store.Save: %v", err)
	}

	m := newSubmitTestModel(t)
	m.session.TaskID = tsk.ID
	m.waiting = true // mid-stream

	m.input.SetValue("/steer inspect lock order in mutex_mgr.go")
	updatedModel, _ := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updatedModel.(model)

	if val := m.input.Value(); val != "" {
		t.Errorf("expected input to be reset, got: %q", val)
	}

	pending, err := store.GetPendingSteering(ctx, tsk.ID)
	if err != nil {
		t.Fatalf("store.GetPendingSteering: %v", err)
	}
	if len(pending) != 1 {
		t.Fatalf("expected 1 pending steering record, got %d", len(pending))
	}
	if pending[0].Directive != "inspect lock order in mutex_mgr.go" {
		t.Errorf("unexpected directive: %q", pending[0].Directive)
	}
}

func TestMidStreamCommand_Pause(t *testing.T) {
	store, cleanup := setupTestTaskStore(t)
	defer cleanup()

	ctx := context.Background()
	tsk := task.NewTask("Long Task", "Perform long computation")
	if err := store.Save(tsk); err != nil {
		t.Fatalf("store.Save: %v", err)
	}

	// Mark running in store via execution lease
	lease, _, err := store.StartRunWithSession(ctx, tsk.ID, "run-1", "sess-1", "", task.LockOptions{Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("store.StartRunWithSession: %v", err)
	}
	defer func() { _ = lease.Release() }()

	m := newSubmitTestModel(t)
	m.session.TaskID = tsk.ID
	m.session.ID = "sess-1"
	m.waiting = true

	m.input.SetValue("/pause lunch break")
	updatedModel, _ := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updatedModel.(model)

	// Stream should be stopped
	if m.waiting {
		t.Errorf("expected m.waiting to be false after /pause")
	}

	// Task in store should be paused with ExitPaused and no duplicate records
	loaded, err := store.Load(tsk.ID)
	if err != nil {
		t.Fatalf("store.Load: %v", err)
	}
	if loaded.Status != task.TaskPaused {
		t.Errorf("expected task status TaskPaused, got: %s", loaded.Status)
	}
	if loaded.ActiveRunID != "" {
		t.Errorf("expected ActiveRunID to be cleared, got: %q", loaded.ActiveRunID)
	}
	if len(loaded.Runs) != 1 {
		t.Fatalf("expected exactly 1 run record, got %d", len(loaded.Runs))
	}
	if loaded.Runs[0].ExitCode != task.ExitPaused {
		t.Errorf("expected ExitCode ExitPaused (%d), got: %d", task.ExitPaused, loaded.Runs[0].ExitCode)
	}
	if loaded.Runs[0].Outcome != task.RunInterrupted {
		t.Errorf("expected Outcome RunInterrupted, got: %v", loaded.Runs[0].Outcome)
	}

	foundPause := false
	for _, entry := range m.entries {
		if strings.Contains(entry.Content, "Task paused: lunch break") {
			foundPause = true
			break
		}
	}
	if !foundPause {
		t.Errorf("missing pause confirmation in transcript; entries: %+v", m.entries)
	}

	// Release lease 1 to simulate runtime exit
	_ = lease.Release()

	// Verify the paused task is immediately resumable via /resume
	m.input.SetValue("/resume")
	updatedModel, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updatedModel.(model)

	// Since m is now waiting for the new turn, it successfully started the resumed turn
	if !m.waiting {
		t.Errorf("expected m.waiting to be true after /resume")
	}

	// Cancel and drain the resumed stream so its goroutine does not write to
	// t.TempDir() during cleanup (RemoveAll "directory not empty").
	if m.cancelStream != nil {
		m.cancelStream(context.Canceled)
	}
	if m.stream != nil {
		for range m.stream {
		}
	}
}

func TestMidStreamCommand_TaskInspection(t *testing.T) {
	store, cleanup := setupTestTaskStore(t)
	defer cleanup()

	tsk := task.NewTask("Inspection Target", "Check details mid-stream")
	if err := store.Save(tsk); err != nil {
		t.Fatalf("store.Save: %v", err)
	}

	m := newSubmitTestModel(t)
	m.session.TaskID = tsk.ID
	m.waiting = true // mid-stream

	m.input.SetValue("/task")
	updatedModel, _ := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updatedModel.(model)

	foundDetails := false
	for _, entry := range m.entries {
		if strings.Contains(entry.Content, "Inspection Target") &&
			strings.Contains(entry.Content, tsk.ID) {
			foundDetails = true
			break
		}
	}
	if !foundDetails {
		t.Errorf("missing task details in transcript; entries: %+v", m.entries)
	}
}

func TestResumeCommand_RejectsBlockedTask(t *testing.T) {
	store, cleanup := setupTestTaskStore(t)
	defer cleanup()

	tsk := task.NewTask("Blocked Task", "Reached stall ceiling")
	tsk.Status = task.TaskBlocked
	if err := store.Save(tsk); err != nil {
		t.Fatalf("store.Save: %v", err)
	}

	m := newSubmitTestModel(t)
	m.session.TaskID = tsk.ID
	m.waiting = false

	m.input.SetValue("/resume")
	updatedModel, _ := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updatedModel.(model)

	foundBlockedError := false
	for _, entry := range m.entries {
		if strings.Contains(entry.Content, "blocked (macro stall ceiling reached)") &&
			strings.Contains(entry.Content, "ff task rearm") {
			foundBlockedError = true
			break
		}
	}
	if !foundBlockedError {
		t.Errorf("expected blocked error notice in transcript; entries: %+v", m.entries)
	}
}

func TestResumeCommand_RejectsCancelledTask(t *testing.T) {
	store, cleanup := setupTestTaskStore(t)
	defer cleanup()

	ctx := context.Background()
	tsk := task.NewTask("Cancelled Task", "Doomed objective")
	if err := store.Save(tsk); err != nil {
		t.Fatalf("store.Save: %v", err)
	}

	if err := store.CancelTask(ctx, tsk.ID, "user cancelled"); err != nil {
		t.Fatalf("store.CancelTask: %v", err)
	}

	m := newSubmitTestModel(t)
	m.session.TaskID = tsk.ID
	m.waiting = false

	m.input.SetValue("/resume")
	updatedModel, _ := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updatedModel.(model)

	foundCancelledError := false
	for _, entry := range m.entries {
		if strings.Contains(entry.Content, "cancelled and cannot be resumed") {
			foundCancelledError = true
			break
		}
	}
	if !foundCancelledError {
		t.Errorf("expected cancelled error notice in transcript; entries: %+v", m.entries)
	}
}

func TestTaskCommand_NoBoundTask_InTUI(t *testing.T) {
	_, cleanup := setupTestTaskStore(t)
	defer cleanup()

	m := newSubmitTestModel(t)
	m.session.TaskID = ""

	m.input.SetValue("/task")
	updatedModel, _ := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updatedModel.(model)

	foundNotice := false
	for _, entry := range m.entries {
		if strings.Contains(entry.Content, "No active task bound to this session") {
			foundNotice = true
			break
		}
	}
	if !foundNotice {
		t.Errorf("expected unbound notice in transcript; entries: %+v", m.entries)
	}
}

func TestTaskCommand_List_InTUI(t *testing.T) {
	store, cleanup := setupTestTaskStore(t)
	defer cleanup()

	tsk1 := task.NewTask("Task Alpha", "Alpha objective")
	_ = store.Save(tsk1)
	tsk2 := task.NewTask("Task Beta", "Beta objective")
	_ = store.Save(tsk2)

	m := newSubmitTestModel(t)
	m.session.TaskID = tsk1.ID

	m.input.SetValue("/task list")
	updatedModel, _ := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updatedModel.(model)

	foundAlpha := false
	foundBeta := false
	for _, entry := range m.entries {
		if strings.Contains(entry.Content, "Task Alpha") && strings.Contains(entry.Content, "*") {
			foundAlpha = true
		}
		if strings.Contains(entry.Content, "Task Beta") {
			foundBeta = true
		}
	}
	if !foundAlpha || !foundBeta {
		t.Errorf("expected both tasks in transcript listing; entries: %+v", m.entries)
	}
}

func TestSteerCommand_Empty_InTUI(t *testing.T) {
	store, cleanup := setupTestTaskStore(t)
	defer cleanup()

	tsk := task.NewTask("Task", "Objective")
	_ = store.Save(tsk)

	m := newSubmitTestModel(t)
	m.session.TaskID = tsk.ID

	m.input.SetValue("/steer")
	updatedModel, _ := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updatedModel.(model)

	foundErr := false
	for _, entry := range m.entries {
		if strings.Contains(entry.Content, "usage: /steer <directive>") {
			foundErr = true
			break
		}
	}
	if !foundErr {
		t.Errorf("expected usage error in transcript; entries: %+v", m.entries)
	}
}

func TestResumeCommand_BusyErrors(t *testing.T) {
	store, cleanup := setupTestTaskStore(t)
	defer cleanup()

	tsk := task.NewTask("Running Task", "Objective")
	_ = store.Save(tsk)

	m := newSubmitTestModel(t)
	m.session.TaskID = tsk.ID
	m.waiting = true // already running

	m.input.SetValue("/resume")
	updatedModel, _ := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updatedModel.(model)

	foundErr := false
	for _, entry := range m.entries {
		if strings.Contains(entry.Content, "a run is already in progress") {
			foundErr = true
			break
		}
	}
	if !foundErr {
		t.Errorf("expected busy error in transcript; entries: %+v", m.entries)
	}
}

func TestTUI_DualCtrlC_GracefulPauseAndEmergencyAbort(t *testing.T) {
	m := newSubmitTestModel(t)
	m.waiting = true // simulate active run
	var cancelledCause error
	m.cancelStream = func(cause error) {
		cancelledCause = cause
	}

	// 1st Ctrl+C: initiates graceful pause
	updatedModel, cmd := m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	m = updatedModel.(model)
	if cmd != nil {
		t.Errorf("expected nil cmd on first Ctrl+C graceful pause, got %v", cmd)
	}
	if !m.ctrlCPausing {
		t.Errorf("expected m.ctrlCPausing to be true after first Ctrl+C")
	}
	if !task.IsPauseRequested(nil, cancelledCause) {
		t.Errorf("expected cancelledCause to be task.ErrPauseRequested, got %v", cancelledCause)
	}

	// Immediate duplicate Ctrl+C within debounce window (< 200ms) should NOT abort
	m.waiting = true // simulate stream still settling
	updatedModel, cmd = m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	m = updatedModel.(model)
	if m.quitting {
		t.Errorf("expected m.quitting to be false on immediate duplicate Ctrl+C within debounce window")
	}

	// 2nd Ctrl+C after debounce window (> 200ms): emergency escalation
	m.ctrlCTime = time.Now().Add(-300 * time.Millisecond)
	updatedModel, cmd = m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	m = updatedModel.(model)
	if !m.quitting {
		t.Errorf("expected m.quitting to be true after second Ctrl+C emergency escalation")
	}
	if cmd == nil {
		t.Errorf("expected shutdown command on emergency escalation")
	}
}
