package runtime

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"forcefield/internal/providers"
	"forcefield/internal/task"
	"forcefield/internal/tools"
)

func TestWithoutTaskBindingClearsBindingPreservesBudgeter(t *testing.T) {
	if got := WithoutTaskBinding(nil); got != nil {
		t.Fatalf("WithoutTaskBinding(nil) = %v, want nil", got)
	}

	budgeter := newFakeTurnBudgeter()
	binding := TaskBinding{TaskID: "parent-task", StepID: "step-1"}
	ctx := WithTurnBudgeter(WithTaskBinding(context.Background(), binding), budgeter)

	if _, ok := TaskBindingFrom(ctx); !ok {
		t.Fatal("expected parent context to carry TaskBinding")
	}

	childCtx := WithoutTaskBinding(ctx)
	if _, ok := TaskBindingFrom(childCtx); ok {
		t.Fatal("expected WithoutTaskBinding to clear TaskBinding")
	}
	gotBudgeter, ok := TurnBudgeterFrom(childCtx)
	if !ok || gotBudgeter != budgeter {
		t.Fatalf("expected TurnBudgeter to be preserved, got ok=%v budgeter=%v", ok, gotBudgeter)
	}
}

type ctxInspectProvider struct {
	inner       providers.ModelProvider
	onStreamCtx func(call int, ctx context.Context)

	mu    sync.Mutex
	calls int
}

func (p *ctxInspectProvider) Name() string { return "ctx-inspect" }

func (p *ctxInspectProvider) StreamChat(ctx context.Context, messages []providers.Message, toolDefs []tools.Definition) (<-chan providers.StreamEvent, error) {
	p.mu.Lock()
	p.calls++
	call := p.calls
	p.mu.Unlock()
	if p.onStreamCtx != nil {
		p.onStreamCtx(call, ctx)
	}
	return p.inner.StreamChat(ctx, messages, toolDefs)
}

func TestRunChildDoesNotInheritParentTaskBinding(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	wsDir := t.TempDir()
	store := task.NewStore(tasksDir)

	pt := task.NewTask("parent-delegation", "delegate without leaking lease")
	pt.Steps = []task.PlanStep{{
		ID:     "step-1",
		Title:  "delegate step",
		Status: task.StepRunning,
	}}
	if err := store.Save(pt); err != nil {
		t.Fatalf("save task: %v", err)
	}
	lease, err := store.AcquireExecutionLease(context.Background(), pt.ID, "parent-run", task.LockOptions{})
	if err != nil {
		t.Fatalf("acquire lease: %v", err)
	}
	defer func() { _ = lease.Release() }()

	type observed struct {
		hasBinding  bool
		hasBudgeter bool
	}
	var mu sync.Mutex
	seen := make(map[int]observed)

	provider := &ctxInspectProvider{
		inner: &scriptedProvider{turns: orchestrationTurns("child work")},
		onStreamCtx: func(call int, ctx context.Context) {
			_, hasBinding := TaskBindingFrom(ctx)
			_, hasBudgeter := TurnBudgeterFrom(ctx)
			mu.Lock()
			seen[call] = observed{hasBinding: hasBinding, hasBudgeter: hasBudgeter}
			mu.Unlock()
		},
	}

	r := newOrchestrationTestRuntime(t, provider)
	r.workspaceRoot = wsDir

	budgeter := newFakeTurnBudgeter()
	parentCtx := WithTurnBudgeter(WithTaskBinding(context.Background(), TaskBinding{
		TaskID:       pt.ID,
		StepID:       "step-1",
		RunID:        "parent-run",
		Store:        store,
		WorkspaceDir: wsDir,
		Lease:        lease,
	}), budgeter)

	events, err := r.StreamChat(parentCtx, []providers.Message{{Role: providers.UserRole, Content: "delegate"}})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}
	collectEvents(events)

	mu.Lock()
	parentObs := seen[1]
	childObs := seen[2]
	totalCalls := len(seen)
	mu.Unlock()

	if totalCalls < 3 {
		t.Fatalf("expected at least 3 provider calls (parent, child tool, child answer), got %d", totalCalls)
	}
	if !parentObs.hasBinding {
		t.Error("expected parent turn to carry TaskBinding")
	}
	if !parentObs.hasBudgeter {
		t.Error("expected parent turn to carry TurnBudgeter")
	}
	if childObs.hasBinding {
		t.Error("expected delegated child turn NOT to inherit parent TaskBinding")
	}
	if !childObs.hasBudgeter {
		t.Error("expected delegated child turn to keep shared TurnBudgeter")
	}
}

func TestNonBudgeterReconcileTurnUsageErrorSurfaced(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	wsDir := t.TempDir()
	store := task.NewStore(tasksDir)

	pt := task.NewTask("reconcile-err", "surface reconcile error in non-budgeter branch")
	pt.Steps = []task.PlanStep{{
		ID:     "step-1",
		Title:  "single step",
		Status: task.StepRunning,
	}}
	pt.ActiveStepID = "step-1"
	if err := store.Save(pt); err != nil {
		t.Fatalf("save task: %v", err)
	}
	taskFilePath := filepath.Join(tasksDir, pt.ID+".json")

	provider := &ctxInspectProvider{
		inner: &scriptedProvider{
			turns: [][]providers.StreamEvent{
				{
					{Text: "done"},
					{Done: true, Usage: &providers.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15}},
				},
			},
		},
		onStreamCtx: func(call int, _ context.Context) {
			if call == 1 {
				// Corrupt the task file mid-turn so ReconcileTurnUsage fails.
				_ = os.WriteFile(taskFilePath, []byte("{corrupt"), 0644)
			}
		},
	}

	rt := newTestRuntimeWithLimits(provider, Limits{})
	rt.workspaceRoot = wsDir

	ctx := WithTaskBinding(context.Background(), TaskBinding{
		TaskID:       pt.ID,
		StepID:       "step-1",
		Store:        store,
		WorkspaceDir: wsDir,
	})

	events, err := rt.StreamChat(ctx, []providers.Message{{Role: providers.UserRole, Content: "hello"}})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}
	_, _, errEvent := collectEvents(events)
	if errEvent == nil || errEvent.Err == nil {
		t.Fatalf("expected EventError from ReconcileTurnUsage failure, got %+v", errEvent)
	}
	if !strings.Contains(errEvent.Err.Error(), "reconciling turn usage") {
		t.Fatalf("expected reconciling turn usage error, got: %v", errEvent.Err)
	}
}
