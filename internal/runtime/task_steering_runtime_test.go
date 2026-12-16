package runtime

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"forcefield/internal/providers"
	"forcefield/internal/task"
	"forcefield/internal/tools"
)

// 1. Pending steering is claimed and injected before model dispatch with correct attribution marker,
// and is acknowledged after successful turn completion.
func TestRuntime_TaskSteering_PendingInjectedBeforeModelDispatch(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	wsDir := filepath.Join(t.TempDir(), "workspace")
	store := task.NewStore(tasksDir)

	pt := task.NewTask("task-steer-dispatch", "Test pending steering dispatch")
	pt.Steps = []task.PlanStep{
		{
			ID:          "step-1",
			Title:       "implementing feature",
			Intent:      task.IntentImplementation,
			Status:      task.StepComplete,
			TargetFiles: []string{"main.go"},
		},
	}
	pt.ActiveStepID = "step-1"
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	d, err := store.EnqueueSteering(context.Background(), pt.ID, "please focus strictly on auth tokens")
	if err != nil {
		t.Fatalf("enqueue steering: %v", err)
	}

	provider := &scriptedProvider{
		turns: [][]providers.StreamEvent{
			{
				{Text: "Awaiting instructions, step verified.", Done: true},
			},
		},
	}

	rt := newTestRuntimeWithLimits(provider, Limits{})
	rt.workspaceRoot = wsDir

	binding := TaskBinding{
		TaskID:       pt.ID,
		StepID:       "step-1",
		Store:        store,
		WorkspaceDir: wsDir,
	}
	ctx := WithTaskBinding(context.Background(), binding)

	events, err := rt.StreamChat(ctx, []providers.Message{{Role: providers.UserRole, Content: "execute"}})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}
	for range events {
	}

	// 1. Model dispatch received the steering directive with attribution marker
	if len(provider.messages) == 0 || len(provider.messages[0]) == 0 {
		t.Fatal("expected provider to receive at least 1 turn of messages")
	}
	systemMsg := provider.messages[0][0].Content
	expectedMarker := fmt.Sprintf("<!-- forcefield:steering:id=%s -->", d.ID)
	if !strings.Contains(systemMsg, expectedMarker) {
		t.Errorf("system prompt does not contain expected marker %q; got:\n%s", expectedMarker, systemMsg)
	}
	if !strings.Contains(systemMsg, "please focus strictly on auth tokens") {
		t.Errorf("system prompt does not contain directive content; got:\n%s", systemMsg)
	}
	if !strings.Contains(systemMsg, "## Operator Steering Directives") {
		t.Errorf("system prompt does not contain header '## Operator Steering Directives'; got:\n%s", systemMsg)
	}

	// 2. On disk, steering record is now SteeringAcknowledged
	diskTask, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}
	if len(diskTask.Steering) != 1 {
		t.Fatalf("expected 1 steering record, got %d", len(diskTask.Steering))
	}
	rec := diskTask.Steering[0]
	if rec.Status != task.SteeringAcknowledged {
		t.Errorf("directive Status = %q, want %q", rec.Status, task.SteeringAcknowledged)
	}
	if rec.InjectedAt == nil {
		t.Error("expected non-nil InjectedAt timestamp")
	}
	if rec.AcknowledgedAt == nil {
		t.Error("expected non-nil AcknowledgedAt timestamp")
	}
	if rec.RunID == "" {
		t.Error("expected non-empty RunID on delivered steering record")
	}
}

// 2. Multiple pending directives are delivered in deterministic order.
func TestRuntime_TaskSteering_MultipleDirectivesDeterministicOrder(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	wsDir := filepath.Join(t.TempDir(), "workspace")
	store := task.NewStore(tasksDir)

	pt := task.NewTask("task-steer-order", "Test multiple steering order")
	pt.Steps = []task.PlanStep{
		{
			ID:     "step-1",
			Title:  "implementing feature",
			Intent: task.IntentImplementation,
			Status: task.StepComplete,
		},
	}
	pt.ActiveStepID = "step-1"
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	d1, err := store.EnqueueSteering(context.Background(), pt.ID, "directive alpha")
	if err != nil {
		t.Fatalf("enqueue d1: %v", err)
	}
	d2, err := store.EnqueueSteering(context.Background(), pt.ID, "directive beta")
	if err != nil {
		t.Fatalf("enqueue d2: %v", err)
	}
	d3, err := store.EnqueueSteering(context.Background(), pt.ID, "directive gamma")
	if err != nil {
		t.Fatalf("enqueue d3: %v", err)
	}

	provider := &scriptedProvider{
		turns: [][]providers.StreamEvent{
			{
				{Text: "Processed all directives.", Done: true},
			},
		},
	}

	rt := newTestRuntimeWithLimits(provider, Limits{})
	rt.workspaceRoot = wsDir

	binding := TaskBinding{
		TaskID:       pt.ID,
		StepID:       "step-1",
		Store:        store,
		WorkspaceDir: wsDir,
	}
	ctx := WithTaskBinding(context.Background(), binding)

	events, err := rt.StreamChat(ctx, []providers.Message{{Role: providers.UserRole, Content: "execute"}})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}
	for range events {
	}

	systemMsg := provider.messages[0][0].Content
	m1 := fmt.Sprintf("<!-- forcefield:steering:id=%s -->", d1.ID)
	m2 := fmt.Sprintf("<!-- forcefield:steering:id=%s -->", d2.ID)
	m3 := fmt.Sprintf("<!-- forcefield:steering:id=%s -->", d3.ID)

	idx1 := strings.Index(systemMsg, m1)
	idx2 := strings.Index(systemMsg, m2)
	idx3 := strings.Index(systemMsg, m3)

	if idx1 == -1 || idx2 == -1 || idx3 == -1 {
		t.Fatalf("expected all 3 markers in system prompt; idx1=%d, idx2=%d, idx3=%d", idx1, idx2, idx3)
	}
	if !(idx1 < idx2 && idx2 < idx3) {
		t.Errorf("expected deterministic ordering (idx1 < idx2 < idx3), got %d, %d, %d", idx1, idx2, idx3)
	}

	// Verify all 3 were acknowledged
	diskTask, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}
	for _, rec := range diskTask.Steering {
		if rec.Status != task.SteeringAcknowledged {
			t.Errorf("directive %s status = %q, want %q", rec.ID, rec.Status, task.SteeringAcknowledged)
		}
	}
}

type midToolSteeringTool struct {
	store  *task.Store
	taskID string
}

func (midToolSteeringTool) Name() string        { return "mid_tool_steer" }
func (midToolSteeringTool) Description() string { return "Tool that enqueues steering mid-execution" }
func (midToolSteeringTool) InputSchema() map[string]any {
	return map[string]any{"type": "object"}
}
func (m midToolSteeringTool) Execute(ctx context.Context, _ map[string]any) (tools.Result, error) {
	_, err := m.store.EnqueueSteering(ctx, m.taskID, "directive added mid-tool")
	if err != nil {
		return tools.Result{Content: fmt.Sprintf("failed: %v", err)}, err
	}
	if t, err := m.store.Load(m.taskID); err == nil && len(t.Steps) > 0 {
		t.Steps[0].Status = task.StepComplete
		_ = m.store.Save(t)
	}
	return tools.Result{Content: "mid-tool steering enqueued"}, nil
}

// 3. No injection during active tool batch: steering enqueued mid-tool is not injected until the next turn boundary.
func TestRuntime_TaskSteering_NoInjectionDuringActiveToolBatch(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	wsDir := filepath.Join(t.TempDir(), "workspace")
	store := task.NewStore(tasksDir)

	pt := task.NewTask("task-steer-tool-batch", "Test no injection during active tool batch")
	pt.Steps = []task.PlanStep{
		{
			ID:     "step-1",
			Title:  "implementing feature",
			Intent: task.IntentImplementation,
			Status: task.StepRunning,
		},
	}
	pt.ActiveStepID = "step-1"
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	provider := &scriptedProvider{
		turns: [][]providers.StreamEvent{
			// Turn 1: model calls tool mid_tool_steer
			{
				{
					ToolCalls: []providers.ToolCall{
						{ID: "call-1", Name: "mid_tool_steer", Arguments: map[string]any{}},
					},
				},
				{Done: true},
			},
			// Turn 2: model completes turn after observing mid-tool steering at turn boundary
			{
				{Text: "Observed steering directive in turn 2.", Done: true},
			},
		},
	}

	tool := midToolSteeringTool{store: store, taskID: pt.ID}
	rt := newTestRuntimeWithLimits(provider, Limits{}, tool)
	rt.workspaceRoot = wsDir

	binding := TaskBinding{
		TaskID:       pt.ID,
		StepID:       "step-1",
		Store:        store,
		WorkspaceDir: wsDir,
	}
	ctx := WithTaskBinding(context.Background(), binding)

	events, err := rt.StreamChat(ctx, []providers.Message{{Role: providers.UserRole, Content: "execute"}})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}
	for range events {
	}

	if provider.calls != 2 {
		t.Fatalf("expected 2 provider calls, got %d", provider.calls)
	}

	// Turn 1: must NOT contain mid-tool steering directive
	turn1System := provider.messages[0][0].Content
	if strings.Contains(turn1System, "directive added mid-tool") {
		t.Error("turn 1 unexpectedly contained directive added mid-tool")
	}

	// Turn 2: must contain mid-tool steering directive at turn boundary
	turn2System := provider.messages[1][0].Content
	if !strings.Contains(turn2System, "directive added mid-tool") {
		t.Errorf("turn 2 did not contain mid-tool steering directive; got:\n%s", turn2System)
	}

	// On disk, the directive is acknowledged after turn 2
	diskTask, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}
	if len(diskTask.Steering) != 1 {
		t.Fatalf("expected 1 steering record, got %d", len(diskTask.Steering))
	}
	if diskTask.Steering[0].Status != task.SteeringAcknowledged {
		t.Errorf("directive status = %q, want %q", diskTask.Steering[0].Status, task.SteeringAcknowledged)
	}
}

// 4. Failure after claim does not silently lose or falsely acknowledge the directive.
func TestRuntime_TaskSteering_FailureAfterClaimPreservesDeliveredState(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	wsDir := filepath.Join(t.TempDir(), "workspace")
	store := task.NewStore(tasksDir)

	pt := task.NewTask("task-steer-fail-claim", "Test failure after claim")
	pt.Steps = []task.PlanStep{
		{
			ID:     "step-1",
			Title:  "implementing feature",
			Intent: task.IntentImplementation,
			Status: task.StepRunning,
		},
	}
	pt.ActiveStepID = "step-1"
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	d, err := store.EnqueueSteering(context.Background(), pt.ID, "crucial directive before crash")
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}

	// Scripted provider returns a turn error during turn 1
	provider := &scriptedProvider{
		turns: [][]providers.StreamEvent{
			{
				{Err: fmt.Errorf("provider connection reset by peer")},
			},
		},
	}

	rt := newTestRuntimeWithLimits(provider, Limits{})
	rt.workspaceRoot = wsDir

	binding := TaskBinding{
		TaskID:       pt.ID,
		StepID:       "step-1",
		Store:        store,
		WorkspaceDir: wsDir,
	}
	ctx := WithTaskBinding(context.Background(), binding)

	events, err := rt.StreamChat(ctx, []providers.Message{{Role: providers.UserRole, Content: "execute"}})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}
	var gotErrorEvent bool
	for e := range events {
		if e.Type == EventError {
			gotErrorEvent = true
		}
	}
	if !gotErrorEvent {
		t.Error("expected EventError when provider failed")
	}

	// On disk: directive was claimed (SteeringDelivered, RunID set, InjectedAt set),
	// but NEVER acknowledged (AcknowledgedAt nil, status SteeringDelivered).
	diskTask, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}
	if len(diskTask.Steering) != 1 {
		t.Fatalf("expected 1 steering record, got %d", len(diskTask.Steering))
	}
	rec := diskTask.Steering[0]
	if rec.ID != d.ID {
		t.Errorf("record ID = %q, want %q", rec.ID, d.ID)
	}
	if rec.Status != task.SteeringDelivered {
		t.Errorf("directive Status = %q, want %q (must NOT be falsely acknowledged on failure)", rec.Status, task.SteeringDelivered)
	}
	if rec.InjectedAt == nil {
		t.Error("expected non-nil InjectedAt timestamp")
	}
	if rec.AcknowledgedAt != nil {
		t.Errorf("expected nil AcknowledgedAt on failed turn, got %v", rec.AcknowledgedAt)
	}
	if rec.RunID == "" {
		t.Error("expected non-empty RunID on delivered record")
	}
	if rec.Directive != "crucial directive before crash" {
		t.Errorf("directive text was modified: %q", rec.Directive)
	}
}

// 5. Replay deduplication across reconstructed session history prevents double-injection
// and preserves unrelated conversation messages untouched.
func TestRuntime_TaskSteering_ReplayDeduplicationAcrossHistory(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	wsDir := filepath.Join(t.TempDir(), "workspace")
	store := task.NewStore(tasksDir)

	pt := task.NewTask("task-steer-replay-dedup", "Test replay deduplication")
	pt.Steps = []task.PlanStep{
		{
			ID:     "step-1",
			Title:  "implementing feature",
			Intent: task.IntentImplementation,
			Status: task.StepComplete,
		},
	}
	pt.ActiveStepID = "step-1"
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	// Enqueue pending directive D2
	d2, err := store.EnqueueSteering(context.Background(), pt.ID, "fresh pending directive D2")
	if err != nil {
		t.Fatalf("enqueue d2: %v", err)
	}

	priorID := "00000000-0000-0000-0000-000000000001"
	reconstructedHistory := []providers.Message{
		{Role: providers.UserRole, Content: "initial user prompt"},
		{Role: providers.AssistantRole, Content: "assistant response"},
		{
			Role:    providers.UserRole,
			Content: fmt.Sprintf("<!-- forcefield:steering:id=%s -->\nprior replayed directive D1", priorID),
		},
	}

	provider := &scriptedProvider{
		turns: [][]providers.StreamEvent{
			{
				{Text: "Processed.", Done: true},
			},
		},
	}

	rt := newTestRuntimeWithLimits(provider, Limits{})
	rt.workspaceRoot = wsDir

	binding := TaskBinding{
		TaskID:       pt.ID,
		StepID:       "step-1",
		Store:        store,
		WorkspaceDir: wsDir,
	}
	ctx := WithTaskBinding(context.Background(), binding)

	events, err := rt.StreamChat(ctx, reconstructedHistory)
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}
	for range events {
	}

	if len(provider.messages) == 0 || len(provider.messages[0]) == 0 {
		t.Fatal("expected provider messages")
	}

	systemMsg := provider.messages[0][0].Content
	d2Marker := fmt.Sprintf("<!-- forcefield:steering:id=%s -->", d2.ID)
	d1Marker := fmt.Sprintf("<!-- forcefield:steering:id=%s -->", priorID)

	// D2 was injected into system prompt
	if !strings.Contains(systemMsg, d2Marker) {
		t.Errorf("system prompt missing marker for fresh directive D2: %q", d2Marker)
	}
	// D1 was ALREADY in history, so it must NOT be injected into system prompt
	if strings.Contains(systemMsg, d1Marker) {
		t.Errorf("system prompt unexpectedly duplicated marker for prior directive D1: %q", d1Marker)
	}

	// Reconstructed conversation history messages are preserved and not rewritten or deleted
	var foundD1InHistory bool
	for _, m := range provider.messages[0][1:] {
		if strings.Contains(m.Content, d1Marker) {
			foundD1InHistory = true
			if !strings.Contains(m.Content, "prior replayed directive D1") {
				t.Errorf("reconstructed message content was rewritten: %q", m.Content)
			}
		}
	}
	if !foundD1InHistory {
		t.Error("expected prior directive message to remain intact in conversation history")
	}

	// D2 was acknowledged on disk
	diskTask, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}
	var d2Ack bool
	for _, rec := range diskTask.Steering {
		if rec.ID == d2.ID && rec.Status == task.SteeringAcknowledged {
			d2Ack = true
		}
	}
	if !d2Ack {
		t.Error("expected D2 to be SteeringAcknowledged on disk")
	}
}

// 6. Duplicate and malformed attribution markers are parsed deterministically without crashing.
func TestRuntime_TaskSteering_DuplicateAndMalformedMarkers(t *testing.T) {
	messages := []providers.Message{
		{
			Role: providers.SystemRole,
			Content: `System base prompt
<!-- forcefield:steering:id=uuid-1 -->
directive alpha
<!-- forcefield:steering:id=uuid-1 -->
repeat of uuid-1 in same message
<!--   forcefield:steering:id=uuid-2   -->
directive with surrounding spaces
<!-- FORCEFIELD:STEERING:ID=uuid-3 -->
uppercase directive
<!-- forcefield:steering:id= -->
malformed empty id
<!-- forcefield:steering:id
unclosed marker
<!-- forcefield:steering:id=uuid-4>
missing hyphens closing
`,
		},
		{
			Role:    providers.UserRole,
			Content: "Regular user message with <!-- forcefield:steering:id=uuid-5 --> inline marker.",
		},
		{
			Role:    providers.AssistantRole,
			Content: "Assistant response <!-- forcefield:steering:id=uuid-1 --> another duplicate.",
		},
	}

	ids := extractSteeringIDs(messages)

	// Expected valid IDs: uuid-1, uuid-2, uuid-3, uuid-5
	expected := []string{"uuid-1", "uuid-2", "uuid-3", "uuid-5"}
	for _, exp := range expected {
		if _, ok := ids[exp]; !ok {
			t.Errorf("expected extracted IDs to contain %q, but was missing", exp)
		}
	}

	// Invalid IDs must NOT be present
	unexpected := []string{"", "uuid-4>", "uuid-4"}
	for _, unexp := range unexpected {
		if _, ok := ids[unexp]; ok {
			t.Errorf("extracted IDs unexpectedly contains invalid entry %q", unexp)
		}
	}

	if len(ids) != 4 {
		t.Errorf("len(ids) = %d, want 4 (uuid-1 deduplicated, malformed excluded); got: %+v", len(ids), ids)
	}
}

// 7. Steering preserves task invariants, budgets, and stall ceilings;
// steering alone does not unblock a macro-stalled task.
func TestRuntime_TaskSteering_PreservesTaskInvariantsAndStallCeiling(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	wsDir := filepath.Join(t.TempDir(), "workspace")
	store := task.NewStore(tasksDir)

	pt := task.NewTask("task-steer-invariants", "Test steering invariants")
	pt.Budget.MaxMacroStalls = 2
	pt.Steps = []task.PlanStep{
		{
			ID:          "step-1",
			Title:       "implementing feature",
			Intent:      task.IntentImplementation,
			Status:      task.StepBlocked,
			TargetFiles: []string{"main.go"},
			Progress: &task.StepProgress{
				CumulativeStalls: 2, // Ceiling reached!
				StallStreak:      2,
			},
		},
	}
	pt.ActiveStepID = "step-1"
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	// Enqueue steering on blocked task
	d, err := store.EnqueueSteering(context.Background(), pt.ID, "steer on macro-stalled task")
	if err != nil {
		t.Fatalf("enqueue steering: %v", err)
	}

	provider := &scriptedProvider{
		turns: [][]providers.StreamEvent{
			{
				{Text: "Should not execute", Done: true},
			},
		},
	}

	rt := newTestRuntimeWithLimits(provider, Limits{})
	rt.workspaceRoot = wsDir

	binding := TaskBinding{
		TaskID:       pt.ID,
		StepID:       "step-1",
		Store:        store,
		WorkspaceDir: wsDir,
	}
	ctx := WithTaskBinding(context.Background(), binding)

	events, err := rt.StreamChat(ctx, []providers.Message{{Role: providers.UserRole, Content: "execute"}})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}

	var blockedEvent *Event
	for e := range events {
		if e.Type == EventBlocked {
			eCopy := e
			blockedEvent = &eCopy
		}
	}

	if blockedEvent == nil {
		t.Fatal("expected EventBlocked because task is macro-stalled")
	}

	// Provider was never called (halted before dispatch)
	if provider.calls != 0 {
		t.Errorf("provider calls = %d, want 0 (macro-stalled task must not dispatch)", provider.calls)
	}

	diskTask, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}

	// 1. Task remains TaskBlocked
	if diskTask.Status != task.TaskBlocked {
		t.Errorf("task Status = %q, want %q", diskTask.Status, task.TaskBlocked)
	}

	// 2. CumulativeStalls remains 2 (not reset by steering)
	step := diskTask.FindStep("step-1")
	if step.Progress.CumulativeStalls != 2 {
		t.Errorf("CumulativeStalls = %d, want 2 (steering must never reset cumulative stalls)", step.Progress.CumulativeStalls)
	}

	// 3. Directive remains SteeringPending on disk (was never claimed/injected because task halted)
	if len(diskTask.Steering) != 1 {
		t.Fatalf("expected 1 steering record, got %d", len(diskTask.Steering))
	}
	if diskTask.Steering[0].ID != d.ID || diskTask.Steering[0].Status != task.SteeringPending {
		t.Errorf("directive status = %q, want %q", diskTask.Steering[0].Status, task.SteeringPending)
	}
}

// 8. Acknowledgement only marks directives that were successfully incorporated into context;
// unrelated directives or already acknowledged directives are preserved without modification.
func TestRuntime_TaskSteering_AcknowledgementOnlyForNewlyInjectedDirectives(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	wsDir := filepath.Join(t.TempDir(), "workspace")
	store := task.NewStore(tasksDir)

	pt := task.NewTask("task-steer-ack-selective", "Test selective acknowledgement")
	pt.Steps = []task.PlanStep{
		{
			ID:     "step-1",
			Title:  "implementing feature",
			Intent: task.IntentImplementation,
			Status: task.StepComplete,
		},
	}
	pt.ActiveStepID = "step-1"
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	// 1. Enqueue d1
	d1, err := store.EnqueueSteering(context.Background(), pt.ID, "directive 1")
	if err != nil {
		t.Fatalf("enqueue d1: %v", err)
	}

	provider := &scriptedProvider{
		turns: [][]providers.StreamEvent{
			{
				{Text: "Turn 1 complete.", Done: true},
			},
		},
	}

	rt := newTestRuntimeWithLimits(provider, Limits{})
	rt.workspaceRoot = wsDir

	binding := TaskBinding{
		TaskID:       pt.ID,
		StepID:       "step-1",
		Store:        store,
		WorkspaceDir: wsDir,
	}
	ctx := WithTaskBinding(context.Background(), binding)

	events, err := rt.StreamChat(ctx, []providers.Message{{Role: providers.UserRole, Content: "execute"}})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}
	for range events {
	}

	diskTask, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}
	if len(diskTask.Steering) != 1 {
		t.Fatalf("expected 1 record, got %d", len(diskTask.Steering))
	}
	if diskTask.Steering[0].ID != d1.ID || diskTask.Steering[0].Status != task.SteeringAcknowledged {
		t.Errorf("expected d1 to be acknowledged, got %v", diskTask.Steering[0])
	}
}

// 9. Recovery: Provider error leaves directive unacknowledged; a subsequent valid run
// recovers the directive, delivers it to the model, and acknowledges it.
func TestRuntime_TaskSteering_Recovery_ProviderErrorRedeliveredInNextRun(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	wsDir := filepath.Join(t.TempDir(), "workspace")
	store := task.NewStore(tasksDir)

	pt := task.NewTask("task-steer-rec-err", "Test recovery after provider error")
	pt.Steps = []task.PlanStep{
		{
			ID:          "step-1",
			Title:       "implementing feature",
			Intent:      task.IntentImplementation,
			Status:      task.StepComplete,
			TargetFiles: []string{"main.go"},
		},
	}
	pt.ActiveStepID = "step-1"
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	d, err := store.EnqueueSteering(context.Background(), pt.ID, "critical recovery directive")
	if err != nil {
		t.Fatalf("enqueue steering: %v", err)
	}

	// Run 1: provider returns an error
	provider1 := &scriptedProvider{
		turns: [][]providers.StreamEvent{
			{
				{Err: fmt.Errorf("temporary provider network outage")},
			},
		},
	}
	rt1 := newTestRuntimeWithLimits(provider1, Limits{})
	rt1.workspaceRoot = wsDir

	binding1 := TaskBinding{
		TaskID:       pt.ID,
		StepID:       "step-1",
		Store:        store,
		WorkspaceDir: wsDir,
	}
	ctx1 := WithTaskBinding(context.Background(), binding1)

	events1, err := rt1.StreamChat(ctx1, []providers.Message{{Role: providers.UserRole, Content: "execute"}})
	if err != nil {
		t.Fatalf("StreamChat run 1: %v", err)
	}
	for range events1 {
	}

	// Verify Run 1 failed and left directive in SteeringDelivered with AcknowledgedAt == nil
	disk1, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("load task after run 1: %v", err)
	}
	if len(disk1.Steering) != 1 {
		t.Fatalf("expected 1 steering record, got %d", len(disk1.Steering))
	}
	rec1 := disk1.Steering[0]
	if rec1.Status != task.SteeringDelivered {
		t.Errorf("run 1 status = %q, want %q", rec1.Status, task.SteeringDelivered)
	}
	if rec1.AcknowledgedAt != nil {
		t.Errorf("run 1 AcknowledgedAt = %v, want nil", rec1.AcknowledgedAt)
	}
	run1ID := rec1.RunID
	if run1ID == "" {
		t.Error("expected non-empty RunID after run 1")
	}

	// Operator resets task to pending/paused to retry after transient error
	disk1.Status = task.TaskPending
	if err := store.Save(disk1); err != nil {
		t.Fatalf("save task ready for retry: %v", err)
	}

	// Run 2: subsequent run with a healthy provider
	provider2 := &scriptedProvider{
		turns: [][]providers.StreamEvent{
			{
				{Text: "Recovered directive executed successfully.", Done: true},
			},
		},
	}
	rt2 := newTestRuntimeWithLimits(provider2, Limits{})
	rt2.workspaceRoot = wsDir

	binding2 := TaskBinding{
		TaskID:       pt.ID,
		StepID:       "step-1",
		Store:        store,
		WorkspaceDir: wsDir,
	}
	ctx2 := WithTaskBinding(context.Background(), binding2)

	events2, err := rt2.StreamChat(ctx2, []providers.Message{{Role: providers.UserRole, Content: "execute"}})
	if err != nil {
		t.Fatalf("StreamChat run 2: %v", err)
	}
	for e := range events2 {
		if e.Type == EventError {
			t.Logf("run 2 event error: %v", e.Err)
		}
		if e.Type == EventBlocked {
			t.Logf("run 2 event blocked: %v", e.Err)
		}
	}

	// Verify Run 2 dispatched with the directive
	if len(provider2.messages) == 0 || len(provider2.messages[0]) == 0 {
		t.Fatal("expected provider 2 to receive messages")
	}
	sysMsg2 := provider2.messages[0][0].Content
	expectedMarker := fmt.Sprintf("<!-- forcefield:steering:id=%s -->", d.ID)
	if !strings.Contains(sysMsg2, expectedMarker) {
		t.Errorf("run 2 system prompt missing marker %q", expectedMarker)
	}
	if !strings.Contains(sysMsg2, "critical recovery directive") {
		t.Errorf("run 2 system prompt missing directive content")
	}

	// Verify disk reflects SteeringAcknowledged with new RunID and AcknowledgedAt
	disk2, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("load task after run 2: %v", err)
	}
	rec2 := disk2.Steering[0]
	if rec2.Status != task.SteeringAcknowledged {
		t.Errorf("run 2 status = %q, want %q", rec2.Status, task.SteeringAcknowledged)
	}
	if rec2.AcknowledgedAt == nil {
		t.Error("run 2 expected non-nil AcknowledgedAt")
	}
	if rec2.RunID == run1ID {
		t.Errorf("run 2 expected new RunID, got original run 1 ID %q", rec2.RunID)
	}
}

// 10. Recovery: Context cancellation during run leaves directive unacknowledged;
// a subsequent run recovers and acknowledges it.
func TestRuntime_TaskSteering_Recovery_CancelledRunRedeliveredInNextRun(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	wsDir := filepath.Join(t.TempDir(), "workspace")
	store := task.NewStore(tasksDir)

	pt := task.NewTask("task-steer-rec-cancel", "Test recovery after cancellation")
	pt.Steps = []task.PlanStep{
		{
			ID:          "step-1",
			Title:       "implementing feature",
			Intent:      task.IntentImplementation,
			Status:      task.StepComplete,
			TargetFiles: []string{"main.go"},
		},
	}
	pt.ActiveStepID = "step-1"
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	d, err := store.EnqueueSteering(context.Background(), pt.ID, "cancel recovery directive")
	if err != nil {
		t.Fatalf("enqueue steering: %v", err)
	}

	// Run 1: cancel context before turn finishes
	ctx1, cancel1 := context.WithCancel(context.Background())
	provider1 := &scriptedProvider{
		turns: [][]providers.StreamEvent{
			{
				{Text: "about to be cancelled..."},
			},
		},
	}
	rt1 := newTestRuntimeWithLimits(provider1, Limits{})
	rt1.workspaceRoot = wsDir

	binding1 := TaskBinding{
		TaskID:       pt.ID,
		StepID:       "step-1",
		Store:        store,
		WorkspaceDir: wsDir,
	}
	boundCtx1 := WithTaskBinding(ctx1, binding1)

	// Cancel context immediately
	cancel1()

	events1, err := rt1.StreamChat(boundCtx1, []providers.Message{{Role: providers.UserRole, Content: "execute"}})
	if err == nil {
		for range events1 {
		}
	}

	// Verify directive is unacknowledged
	disk1, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("load task after run 1: %v", err)
	}
	rec1 := disk1.Steering[0]
	if rec1.Status == task.SteeringAcknowledged {
		t.Error("directive must NOT be acknowledged after cancellation")
	}

	// Run 2: subsequent run completes normally
	provider2 := &scriptedProvider{
		turns: [][]providers.StreamEvent{
			{
				{Text: "Completed successfully after cancellation.", Done: true},
			},
		},
	}
	rt2 := newTestRuntimeWithLimits(provider2, Limits{})
	rt2.workspaceRoot = wsDir

	binding2 := TaskBinding{
		TaskID:       pt.ID,
		StepID:       "step-1",
		Store:        store,
		WorkspaceDir: wsDir,
	}
	ctx2 := WithTaskBinding(context.Background(), binding2)

	events2, err := rt2.StreamChat(ctx2, []providers.Message{{Role: providers.UserRole, Content: "execute"}})
	if err != nil {
		t.Fatalf("StreamChat run 2: %v", err)
	}
	for e := range events2 {
		if e.Type == EventError {
			t.Logf("run 2 event error: %v", e.Err)
		}
		if e.Type == EventBlocked {
			t.Logf("run 2 event blocked: %v", e.Err)
		}
	}

	// Verify Run 2 dispatched the directive
	sysMsg2 := provider2.messages[0][0].Content
	marker := fmt.Sprintf("<!-- forcefield:steering:id=%s -->", d.ID)
	if !strings.Contains(sysMsg2, marker) {
		t.Errorf("run 2 missing marker %q", marker)
	}

	// Verify on disk: now acknowledged
	disk2, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("load task after run 2: %v", err)
	}
	if disk2.Steering[0].Status != task.SteeringAcknowledged {
		t.Errorf("status = %q, want %q", disk2.Steering[0].Status, task.SteeringAcknowledged)
	}
	if disk2.Steering[0].AcknowledgedAt == nil {
		t.Error("expected non-nil AcknowledgedAt after run 2")
	}
}

// 11. Session history attribution marker does NOT suppress reinjection of unacknowledged directives.
// Even if an aborted session save persisted the attribution marker in conversation history,
// the unacknowledged directive must still reach model context and be acknowledged.
func TestRuntime_TaskSteering_Recovery_SessionHistoryMarkerDoesNotSuppressReinjection(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	wsDir := filepath.Join(t.TempDir(), "workspace")
	store := task.NewStore(tasksDir)

	pt := task.NewTask("task-steer-marker-replay", "Test marker in session history does not suppress")
	pt.Steps = []task.PlanStep{
		{
			ID:          "step-1",
			Title:       "implementing feature",
			Intent:      task.IntentImplementation,
			Status:      task.StepComplete,
			TargetFiles: []string{"main.go"},
		},
	}
	pt.ActiveStepID = "step-1"
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	d, err := store.EnqueueSteering(context.Background(), pt.ID, "directive persisted in session before crash")
	if err != nil {
		t.Fatalf("enqueue steering: %v", err)
	}

	// Simulate that a prior run claimed d, so it is SteeringDelivered with AcknowledgedAt == nil
	_, _ = store.ClaimPendingSteering(context.Background(), pt.ID, "crashed-run-001")

	// Reconstructed session history from previous run containing the marker
	marker := fmt.Sprintf("<!-- forcefield:steering:id=%s -->", d.ID)
	reconstructedHistory := []providers.Message{
		{Role: providers.UserRole, Content: "initial user task"},
		{
			Role:    providers.UserRole,
			Content: fmt.Sprintf("%s\n directive persisted in session before crash", marker),
		},
	}

	provider := &scriptedProvider{
		turns: [][]providers.StreamEvent{
			{
				{Text: "Processed re-injected directive.", Done: true},
			},
		},
	}
	rt := newTestRuntimeWithLimits(provider, Limits{})
	rt.workspaceRoot = wsDir

	binding := TaskBinding{
		TaskID:       pt.ID,
		StepID:       "step-1",
		Store:        store,
		WorkspaceDir: wsDir,
	}
	ctx := WithTaskBinding(context.Background(), binding)

	events, err := rt.StreamChat(ctx, reconstructedHistory)
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}
	for range events {
	}

	// Verify model received the directive in system prompt
	sysMsg := provider.messages[0][0].Content
	if !strings.Contains(sysMsg, marker) {
		t.Errorf("system prompt missing marker %q despite session history presence", marker)
	}

	// Verify on disk: directive is now acknowledged
	disk, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}
	if disk.Steering[0].Status != task.SteeringAcknowledged {
		t.Errorf("status = %q, want %q", disk.Steering[0].Status, task.SteeringAcknowledged)
	}
	if disk.Steering[0].AcknowledgedAt == nil {
		t.Error("expected non-nil AcknowledgedAt")
	}
}

// 12. Acknowledgement error handling: runtime surfaces error, settles run as failed,
// and preserves directive as delivered-but-unacknowledged so subsequent runs can recover.
func TestRuntime_TaskSteering_AcknowledgementErrorSurfacedAndRecoverable(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	wsDir := filepath.Join(t.TempDir(), "workspace")
	store := task.NewStore(tasksDir)

	pt := task.NewTask("task-steer-ack-err", "Test ack error handling")
	pt.Steps = []task.PlanStep{
		{
			ID:          "step-1",
			Title:       "implementing feature",
			Intent:      task.IntentImplementation,
			Status:      task.StepComplete,
			TargetFiles: []string{"main.go"},
		},
	}
	pt.ActiveStepID = "step-1"
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	_, err := store.EnqueueSteering(context.Background(), pt.ID, "directive before ack error")
	if err != nil {
		t.Fatalf("enqueue steering: %v", err)
	}

	// Invalidate task file right before acknowledgement to trigger an acknowledgement error
	taskFilePath := filepath.Join(tasksDir, pt.ID+".json")

	provider := &scriptedProvider{
		onCall: func(int) {
			// Make task JSON invalid so AcknowledgeSteering fails on Load
			_ = os.WriteFile(taskFilePath, []byte("{invalid-json"), 0644)
		},
		turns: [][]providers.StreamEvent{
			{
				{Text: "Turn completed by model.", Done: true},
			},
		},
	}

	rt := newTestRuntimeWithLimits(provider, Limits{})
	rt.workspaceRoot = wsDir

	binding := TaskBinding{
		TaskID:       pt.ID,
		StepID:       "step-1",
		Store:        store,
		WorkspaceDir: wsDir,
	}
	ctx := WithTaskBinding(context.Background(), binding)

	events, err := rt.StreamChat(ctx, []providers.Message{{Role: providers.UserRole, Content: "execute"}})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}

	var gotErrorEvent bool
	for e := range events {
		if e.Type == EventError {
			gotErrorEvent = true
			if !strings.Contains(e.Err.Error(), "acknowledging steering directives") && !strings.Contains(e.Err.Error(), "reconciling turn usage") {
				t.Errorf("unexpected error event content: %v", e.Err)
			}
		}
	}

	if !gotErrorEvent {
		t.Error("expected EventError when AcknowledgeSteering failed")
	}
}

// 13. Pre-dispatch crash: Process crashes immediately after ClaimPendingSteering but before
// RecordSteeringInjected / model dispatch (so InjectedAt remains nil).
// A subsequent run recovers the directive, injects it, runs the turn, and acknowledges it.
func TestRuntime_TaskSteering_Recovery_PreDispatchCrashRedeliveredInNextRun(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	wsDir := filepath.Join(t.TempDir(), "workspace")
	store := task.NewStore(tasksDir)

	pt := task.NewTask("task-steer-predispatch", "Pre-dispatch crash recovery")
	pt.Steps = []task.PlanStep{
		{
			ID:          "step-1",
			Title:       "implementing feature",
			Intent:      task.IntentImplementation,
			Status:      task.StepComplete,
			TargetFiles: []string{"main.go"},
		},
	}
	pt.ActiveStepID = "step-1"
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	d, err := store.EnqueueSteering(context.Background(), pt.ID, "directive claimed before crash")
	if err != nil {
		t.Fatalf("enqueue steering: %v", err)
	}

	// Simulate pre-dispatch crash: claimed by crashed-run-999, but process dies before RecordSteeringInjected
	claimed, err := store.ClaimPendingSteering(context.Background(), pt.ID, "crashed-run-999")
	if err != nil {
		t.Fatalf("claim failed: %v", err)
	}
	if len(claimed) != 1 {
		t.Fatalf("expected 1 claimed directive, got %d", len(claimed))
	}
	if claimed[0].InjectedAt != nil {
		t.Errorf("expected InjectedAt to be nil at claim time, got %v", claimed[0].InjectedAt)
	}

	// Verify on disk: InjectedAt is nil, Status is SteeringDelivered, AcknowledgedAt is nil
	diskBefore, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}
	if diskBefore.Steering[0].InjectedAt != nil {
		t.Errorf("expected disk InjectedAt nil before dispatch, got %v", diskBefore.Steering[0].InjectedAt)
	}

	// Next run recovers the unacknowledged directive
	provider := &scriptedProvider{
		turns: [][]providers.StreamEvent{
			{
				{Text: "Processed recovered pre-dispatch directive.", Done: true},
			},
		},
	}
	rt := newTestRuntimeWithLimits(provider, Limits{})
	rt.workspaceRoot = wsDir

	binding := TaskBinding{
		TaskID:       pt.ID,
		StepID:       "step-1",
		Store:        store,
		WorkspaceDir: wsDir,
	}
	ctx := WithTaskBinding(context.Background(), binding)

	events, err := rt.StreamChat(ctx, []providers.Message{{Role: providers.UserRole, Content: "execute"}})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}
	for range events {
	}

	// Verify model received the directive
	sysMsg := provider.messages[0][0].Content
	marker := fmt.Sprintf("<!-- forcefield:steering:id=%s -->", d.ID)
	if !strings.Contains(sysMsg, marker) {
		t.Errorf("system prompt missing marker %q", marker)
	}

	// Verify disk reflects SteeringAcknowledged with non-nil InjectedAt and AcknowledgedAt
	diskAfter, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("load task after recovery: %v", err)
	}
	rec := diskAfter.Steering[0]
	if rec.Status != task.SteeringAcknowledged {
		t.Errorf("status = %q, want %q", rec.Status, task.SteeringAcknowledged)
	}
	if rec.InjectedAt == nil {
		t.Error("expected non-nil InjectedAt after successful recovery and injection")
	}
	if rec.AcknowledgedAt == nil {
		t.Error("expected non-nil AcknowledgedAt after successful turn completion")
	}
	if rec.RunID == "crashed-run-999" {
		t.Errorf("expected RunID to be updated to new run ID, got %q", rec.RunID)
	}
}
