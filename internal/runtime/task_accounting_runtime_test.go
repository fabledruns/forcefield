package runtime

import (
	"context"
	"testing"
	"time"

	"forcefield/internal/providers"
	"forcefield/internal/task"
)

func TestRuntime_Accounting_AutoAcquiresAndSettlesExecutionLease(t *testing.T) {
	dir := t.TempDir()
	store := task.NewStore(dir)

	pt := task.NewTaskWithID("task-auto-lease", "Auto Lease Task", "Test Objective")
	step := task.PlanStep{
		ID:     "step-1",
		Title:  "step one",
		Intent: task.IntentVerification,
		Status: task.StepComplete, // Marked complete so run completes cleanly
	}
	pt.Steps = append(pt.Steps, step)
	pt.ActiveStepID = "step-1"
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	p := &scriptedProvider{
		turns: [][]providers.StreamEvent{
			{
				{Text: "task is finished"},
				{
					Done: true,
					Usage: &providers.Usage{
						PromptTokens:     100,
						CompletionTokens: 40,
						TotalTokens:      140,
					},
				},
			},
		},
	}
	rt := newTestRuntime(p)

	binding := TaskBinding{
		TaskID: pt.ID,
		StepID: "step-1",
		Store:  store,
	}
	ctx := WithTaskBinding(context.Background(), binding)

	events, err := rt.StreamChat(ctx, []providers.Message{{Role: providers.UserRole, Content: "go"}})
	if err != nil {
		t.Fatalf("StreamChat failed: %v", err)
	}

	for range events {
	}

	// Verify task on disk: execution lease was auto-acquired and cleanly settled
	diskTask, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}

	if diskTask.ActiveRunID != "" {
		t.Errorf("ActiveRunID = %q, want empty", diskTask.ActiveRunID)
	}
	if len(diskTask.Runs) != 1 {
		t.Fatalf("len(Runs) = %d, want 1", len(diskTask.Runs))
	}
	rec := diskTask.Runs[0]
	if rec.Outcome != task.RunCompleted {
		t.Errorf("Outcome = %q, want %q", rec.Outcome, task.RunCompleted)
	}
	if rec.ExitCode != task.ExitOK {
		t.Errorf("ExitCode = %d, want %d", rec.ExitCode, task.ExitOK)
	}
	if rec.CompletedAt.IsZero() {
		t.Error("expected non-zero CompletedAt")
	}

	// Verify lease is unlocked on disk (another process can acquire it immediately)
	leaseTest, err := store.TryAcquireExecutionLease(pt.ID, "probe-run")
	if err != nil {
		t.Fatalf("runtime leaked execution lease: %v", err)
	}
	_ = leaseTest.Release()
}

func TestRuntime_Accounting_CallerOwnedLease_NotReleased(t *testing.T) {
	dir := t.TempDir()
	store := task.NewStore(dir)

	pt := task.NewTaskWithID("task-caller-lease", "Caller Lease Task", "Test Objective")
	step := task.PlanStep{
		ID:     "step-1",
		Title:  "step one",
		Intent: task.IntentVerification,
		Status: task.StepComplete,
	}
	pt.Steps = append(pt.Steps, step)
	pt.ActiveStepID = "step-1"
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	// Caller pre-acquires lease
	callerLease, _, err := store.StartRun(context.Background(), pt.ID, "caller-run-123", task.LockOptions{Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("caller StartRun failed: %v", err)
	}
	defer callerLease.Release()

	p := &scriptedProvider{
		turns: [][]providers.StreamEvent{
			{
				{Text: "task is finished"},
				{
					Done: true,
					Usage: &providers.Usage{
						PromptTokens:     50,
						CompletionTokens: 25,
						TotalTokens:      75,
					},
				},
			},
		},
	}
	rt := newTestRuntime(p)

	binding := TaskBinding{
		TaskID: pt.ID,
		StepID: "step-1",
		Store:  store,
		Lease:  callerLease, // Passed to runtime
	}
	ctx := WithTaskBinding(context.Background(), binding)

	events, err := rt.StreamChat(ctx, []providers.Message{{Role: providers.UserRole, Content: "go"}})
	if err != nil {
		t.Fatalf("StreamChat failed: %v", err)
	}

	for range events {
	}

	// Invariant: Caller-owned lease MUST remain valid after runtime finishes!
	if !callerLease.IsValid() {
		t.Fatal("runtime prematurely released caller-owned execution lease!")
	}

	diskTask, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}
	if len(diskTask.Runs) != 1 {
		t.Fatalf("len(Runs) = %d, want 1", len(diskTask.Runs))
	}
	if diskTask.Runs[0].RunID != "caller-run-123" {
		t.Errorf("RunID = %q, want caller-run-123", diskTask.Runs[0].RunID)
	}
	if diskTask.Runs[0].Outcome != task.RunCompleted {
		t.Errorf("Outcome = %q, want %q", diskTask.Runs[0].Outcome, task.RunCompleted)
	}
}

func TestRuntime_Accounting_ReservesTurnAndReconcilesTokens(t *testing.T) {
	dir := t.TempDir()
	store := task.NewStore(dir)

	pt := task.NewTaskWithID("task-tokens-reconcile", "Tokens Reconcile Task", "Test Objective")
	step := task.PlanStep{
		ID:     "step-1",
		Title:  "step one",
		Intent: task.IntentVerification,
		Status: task.StepComplete,
	}
	pt.Steps = append(pt.Steps, step)
	pt.ActiveStepID = "step-1"
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	p := &scriptedProvider{
		turns: [][]providers.StreamEvent{
			{
				{Text: "result text"},
				{
					Done: true,
					Usage: &providers.Usage{
						PromptTokens:     250,
						CompletionTokens: 150,
						TotalTokens:      400,
					},
				},
			},
		},
	}
	rt := newTestRuntime(p)

	binding := TaskBinding{
		TaskID: pt.ID,
		StepID: "step-1",
		Store:  store,
	}
	ctx := WithTaskBinding(context.Background(), binding)

	events, err := rt.StreamChat(ctx, []providers.Message{{Role: providers.UserRole, Content: "go"}})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}
	for range events {
	}

	diskTask, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}

	if diskTask.Usage.TotalIterations != 1 {
		t.Errorf("TotalIterations = %d, want 1", diskTask.Usage.TotalIterations)
	}
	if diskTask.Usage.PromptTokens != 250 {
		t.Errorf("PromptTokens = %d, want 250", diskTask.Usage.PromptTokens)
	}
	if diskTask.Usage.CompletionTokens != 150 {
		t.Errorf("CompletionTokens = %d, want 150", diskTask.Usage.CompletionTokens)
	}
	if diskTask.Usage.TotalTokens != 400 {
		t.Errorf("TotalTokens = %d, want 400", diskTask.Usage.TotalTokens)
	}
	if len(diskTask.Runs) != 1 {
		t.Fatalf("len(Runs) = %d, want 1", len(diskTask.Runs))
	}
	if diskTask.Runs[0].TokensUsed != 400 {
		t.Errorf("run.TokensUsed = %d, want 400", diskTask.Runs[0].TokensUsed)
	}
	if diskTask.Runs[0].TurnsUsed != 1 {
		t.Errorf("run.TurnsUsed = %d, want 1", diskTask.Runs[0].TurnsUsed)
	}
	if diskTask.Runs[0].LastReconciledTurn != 1 {
		t.Errorf("run.LastReconciledTurn = %d, want 1", diskTask.Runs[0].LastReconciledTurn)
	}
	if diskTask.ActiveReservation != nil {
		t.Error("expected ActiveReservation to be nil after reconciliation")
	}
}

func TestRuntime_Accounting_YieldsOnBudgetExhaustion(t *testing.T) {
	dir := t.TempDir()
	store := task.NewStore(dir)

	pt := task.NewTaskWithID("task-budget-yield", "Budget Yield Task", "Test Objective")
	pt.Budget.MaxIterations = 1 // Ceiling of 1 iteration
	step := task.PlanStep{
		ID:     "step-1",
		Title:  "step one",
		Intent: task.IntentImplementation,
		Status: task.StepRunning, // Not complete; will attempt multiple turns if not stopped
	}
	pt.Steps = append(pt.Steps, step)
	pt.ActiveStepID = "step-1"
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	// Turn 1 returns tool calls; turn 2 would normally be executed
	p := &scriptedProvider{
		turns: [][]providers.StreamEvent{
			{
				{
					ToolCalls: []providers.ToolCall{
						{
							ID:        "call-1",
							Name:      "echo",
							Arguments: map[string]any{"value": "hello"},
						},
					},
				},
				{
					Done: true,
					Usage: &providers.Usage{
						PromptTokens:     100,
						CompletionTokens: 50,
						TotalTokens:      150,
					},
				},
			},
			{
				{Text: "turn 2 output"},
				{Done: true},
			},
		},
	}
	rt := newTestRuntime(p)

	binding := TaskBinding{
		TaskID: pt.ID,
		StepID: "step-1",
		Store:  store,
	}
	ctx := WithTaskBinding(context.Background(), binding)

	events, err := rt.StreamChat(ctx, []providers.Message{{Role: providers.UserRole, Content: "go"}})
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
		t.Fatal("expected EventBlocked due to budget exhaustion")
	}

	diskTask, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}

	// Exactly 1 turn ran; second turn was prevented
	if diskTask.Usage.TotalIterations != 1 {
		t.Errorf("TotalIterations = %d, want 1", diskTask.Usage.TotalIterations)
	}
	if len(diskTask.Runs) != 1 {
		t.Fatalf("len(Runs) = %d, want 1", len(diskTask.Runs))
	}
	rec := diskTask.Runs[0]
	if rec.Outcome != task.RunYieldedBudget {
		t.Errorf("Outcome = %q, want %q", rec.Outcome, task.RunYieldedBudget)
	}
	if rec.ExitCode != task.ExitYieldedBudget {
		t.Errorf("ExitCode = %d, want %d (ExitYieldedBudget)", rec.ExitCode, task.ExitYieldedBudget)
	}
}

func TestRuntime_Accounting_HaltsOnUnknownTokensUnderCeiling(t *testing.T) {
	dir := t.TempDir()
	store := task.NewStore(dir)

	pt := task.NewTaskWithID("task-unknown-halt", "Unknown Halt Task", "Test Objective")
	pt.Budget.MaxTokens = 5000 // Ceiling defined
	step := task.PlanStep{
		ID:     "step-1",
		Title:  "step one",
		Intent: task.IntentImplementation,
		Status: task.StepRunning,
	}
	pt.Steps = append(pt.Steps, step)
	pt.ActiveStepID = "step-1"
	// Simulate an unmetered turn previously occurred
	pt.Usage.UnknownTokens = true
	pt.Usage.UnmeteredIterations = 1
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	p := &scriptedProvider{
		turns: [][]providers.StreamEvent{
			{
				{Text: "output"},
				{
					Done: true,
					Usage: &providers.Usage{
						PromptTokens:     100,
						CompletionTokens: 50,
						TotalTokens:      150,
					},
				},
			},
		},
	}
	rt := newTestRuntime(p)

	binding := TaskBinding{
		TaskID: pt.ID,
		StepID: "step-1",
		Store:  store,
	}
	ctx := WithTaskBinding(context.Background(), binding)

	events, err := rt.StreamChat(ctx, []providers.Message{{Role: providers.UserRole, Content: "go"}})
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
		t.Fatal("expected EventBlocked due to unknown tokens under MaxTokens ceiling")
	}

	diskTask, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}

	// Turn 0 model calls executed; blocked before turn 1 reservation
	if diskTask.Usage.TotalIterations != 0 {
		t.Errorf("TotalIterations = %d, want 0 (blocked before reservation)", diskTask.Usage.TotalIterations)
	}
	if len(diskTask.Runs) != 1 {
		t.Fatalf("len(Runs) = %d, want 1", len(diskTask.Runs))
	}
	rec := diskTask.Runs[0]
	if rec.Outcome != task.RunNeedsHuman {
		t.Errorf("Outcome = %q, want %q", rec.Outcome, task.RunNeedsHuman)
	}
	if rec.ExitCode != task.ExitNeedsHuman {
		t.Errorf("ExitCode = %d, want %d (ExitNeedsHuman)", rec.ExitCode, task.ExitNeedsHuman)
	}
}
