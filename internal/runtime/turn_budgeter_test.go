package runtime

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"forcefield/internal/providers"
	"forcefield/internal/task"
	"forcefield/internal/tools"
)

type recordedReservation struct {
	TurnIndex int
	Err       error
}

type recordedReconcile struct {
	TurnIndex        int
	PromptTokens     int64
	CompletionTokens int64
	Duration         time.Duration
	Ambiguous        bool
	CtxErr           error
}

type fakeTurnBudgeter struct {
	mu           sync.Mutex
	nextTurn     int
	reserveErrAt map[int]error
	reservations []recordedReservation
	reconciles   []recordedReconcile
	checkCtxErr  bool
}

func newFakeTurnBudgeter() *fakeTurnBudgeter {
	return &fakeTurnBudgeter{
		reserveErrAt: make(map[int]error),
	}
}

func (f *fakeTurnBudgeter) ReserveTurn(ctx context.Context) (TurnReservation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := ctx.Err(); err != nil {
		f.reservations = append(f.reservations, recordedReservation{Err: err})
		return TurnReservation{}, err
	}
	f.nextTurn++
	turn := f.nextTurn
	if err, ok := f.reserveErrAt[turn]; ok {
		f.reservations = append(f.reservations, recordedReservation{TurnIndex: turn, Err: err})
		return TurnReservation{}, err
	}
	f.reservations = append(f.reservations, recordedReservation{TurnIndex: turn})
	return TurnReservation{TurnIndex: turn}, nil
}

func (f *fakeTurnBudgeter) ReconcileUsage(ctx context.Context, turnIndex int, promptTokens, completionTokens int64, duration time.Duration, ambiguous bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	rec := recordedReconcile{
		TurnIndex:        turnIndex,
		PromptTokens:     promptTokens,
		CompletionTokens: completionTokens,
		Duration:         duration,
		Ambiguous:        ambiguous,
		CtxErr:           ctx.Err(),
	}
	f.reconciles = append(f.reconciles, rec)
	if f.checkCtxErr && ctx.Err() != nil {
		return ctx.Err()
	}
	return nil
}

func (f *fakeTurnBudgeter) snapshot() ([]recordedReservation, []recordedReconcile) {
	f.mu.Lock()
	defer f.mu.Unlock()
	res := make([]recordedReservation, len(f.reservations))
	copy(res, f.reservations)
	rec := make([]recordedReconcile, len(f.reconciles))
	copy(rec, f.reconciles)
	return res, rec
}

func TestTurnBudgeter_MultiTurnReservesAndReconcilesSequentially(t *testing.T) {
	wsDir := t.TempDir()
	provider := &scriptedProvider{
		turns: [][]providers.StreamEvent{
			{
				{ToolCalls: []providers.ToolCall{{ID: "c1", Name: "read_file", Arguments: map[string]any{"path": "a.go"}}}},
				{Done: true, Usage: &providers.Usage{PromptTokens: 11, CompletionTokens: 7, TotalTokens: 18}},
			},
			{
				{ToolCalls: []providers.ToolCall{{ID: "c2", Name: "read_file", Arguments: map[string]any{"path": "b.go"}}}},
				{Done: true, Usage: &providers.Usage{PromptTokens: 23, CompletionTokens: 13, TotalTokens: 36}},
			},
			{
				{Text: "done"},
				{Done: true, Usage: &providers.Usage{PromptTokens: 31, CompletionTokens: 19, TotalTokens: 50}},
			},
		},
	}

	rt := newTestRuntimeWithLimits(provider, Limits{}, mockReadFileTool{workspaceDir: wsDir})
	rt.workspaceRoot = wsDir

	budgeter := newFakeTurnBudgeter()
	ctx := WithTurnBudgeter(context.Background(), budgeter)

	events, err := rt.StreamChat(ctx, []providers.Message{{Role: providers.UserRole, Content: "multi-turn"}})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}

	var doneEvent *Event
	for ev := range events {
		if ev.Type == EventDone {
			cp := ev
			doneEvent = &cp
		}
		if ev.Type == EventError {
			t.Fatalf("unexpected EventError: %v", ev.Err)
		}
		if ev.Type == EventBlocked {
			t.Fatalf("unexpected EventBlocked: %v", ev.Err)
		}
	}
	if doneEvent == nil {
		t.Fatal("expected EventDone")
	}

	reservations, reconciles := budgeter.snapshot()
	if len(reservations) != 3 {
		t.Fatalf("reservations count = %d, want 3", len(reservations))
	}
	if len(reconciles) != 3 {
		t.Fatalf("reconciles count = %d, want 3", len(reconciles))
	}

	wantUsage := []struct {
		turn       int
		prompt     int64
		completion int64
	}{
		{1, 11, 7},
		{2, 23, 13},
		{3, 31, 19},
	}
	for i, w := range wantUsage {
		if reservations[i].TurnIndex != w.turn || reservations[i].Err != nil {
			t.Errorf("reservation[%d] = %+v, want turn=%d err=nil", i, reservations[i], w.turn)
		}
		got := reconciles[i]
		if got.TurnIndex != w.turn || got.PromptTokens != w.prompt || got.CompletionTokens != w.completion || got.Ambiguous {
			t.Errorf("reconcile[%d] = %+v, want turn=%d prompt=%d comp=%d ambiguous=false",
				i, got, w.turn, w.prompt, w.completion)
		}
	}
}

func TestTurnBudgeter_BudgetExhaustedOnTurn2BlocksProviderCall(t *testing.T) {
	wsDir := t.TempDir()
	provider := &scriptedProvider{
		turns: [][]providers.StreamEvent{
			{
				{ToolCalls: []providers.ToolCall{{ID: "c1", Name: "read_file", Arguments: map[string]any{"path": "a.go"}}}},
				{Done: true, Usage: &providers.Usage{PromptTokens: 40, CompletionTokens: 10, TotalTokens: 50}},
			},
			{
				{Text: "should never run"},
				{Done: true, Usage: &providers.Usage{PromptTokens: 5, CompletionTokens: 5, TotalTokens: 10}},
			},
		},
	}

	rt := newTestRuntimeWithLimits(provider, Limits{}, mockReadFileTool{workspaceDir: wsDir})
	rt.workspaceRoot = wsDir

	budgeter := newFakeTurnBudgeter()
	budgeter.reserveErrAt[2] = task.ErrBudgetExhausted
	ctx := WithTurnBudgeter(context.Background(), budgeter)

	events, err := rt.StreamChat(ctx, []providers.Message{{Role: providers.UserRole, Content: "budget-stop"}})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}

	var blocked *Event
	for ev := range events {
		if ev.Type == EventBlocked {
			cp := ev
			blocked = &cp
		}
	}
	if blocked == nil {
		t.Fatal("expected EventBlocked when ReserveTurn returns ErrBudgetExhausted")
	}
	if blocked.Status != task.StatusBlocked {
		t.Errorf("blocked status = %v, want %v", blocked.Status, task.StatusBlocked)
	}
	if blocked.Err == nil || !strings.Contains(blocked.Err.Error(), task.ErrBudgetExhausted.Error()) {
		t.Errorf("blocked err = %v, want substring %q", blocked.Err, task.ErrBudgetExhausted.Error())
	}

	provider.mu.Lock()
	calls := provider.calls
	provider.mu.Unlock()
	if calls != 1 {
		t.Errorf("provider calls = %d, want 1", calls)
	}

	reservations, reconciles := budgeter.snapshot()
	if len(reservations) != 2 {
		t.Fatalf("reservations count = %d, want 2", len(reservations))
	}
	if len(reconciles) != 1 {
		t.Fatalf("reconciles count = %d, want 1 (turn 2 was never dispatched)", len(reconciles))
	}
	if reconciles[0].TurnIndex != 1 {
		t.Errorf("reconciles[0].TurnIndex = %d, want 1", reconciles[0].TurnIndex)
	}
}

func TestTurnBudgeter_UnknownTokenUsageBlocksDistinctly(t *testing.T) {
	wsDir := t.TempDir()
	provider := &scriptedProvider{
		turns: [][]providers.StreamEvent{
			{
				{Text: "must not dispatch"},
				{Done: true, Usage: &providers.Usage{PromptTokens: 1, CompletionTokens: 1, TotalTokens: 2}},
			},
		},
	}

	rt := newTestRuntimeWithLimits(provider, Limits{}, mockReadFileTool{workspaceDir: wsDir})
	rt.workspaceRoot = wsDir

	budgeter := newFakeTurnBudgeter()
	budgeter.reserveErrAt[1] = task.ErrUnknownTokenUsageUnderBudget
	ctx := WithTurnBudgeter(context.Background(), budgeter)

	events, err := rt.StreamChat(ctx, []providers.Message{{Role: providers.UserRole, Content: "unknown-tokens"}})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}

	var blocked *Event
	for ev := range events {
		if ev.Type == EventBlocked {
			cp := ev
			blocked = &cp
		}
	}
	if blocked == nil {
		t.Fatal("expected EventBlocked when ReserveTurn returns ErrUnknownTokenUsageUnderBudget")
	}
	if blocked.Status != task.StatusBlocked {
		t.Errorf("blocked status = %v, want %v", blocked.Status, task.StatusBlocked)
	}
	if blocked.Err == nil || !strings.Contains(blocked.Err.Error(), task.ErrUnknownTokenUsageUnderBudget.Error()) {
		t.Errorf("blocked err = %v, want substring %q", blocked.Err, task.ErrUnknownTokenUsageUnderBudget.Error())
	}
	if blocked.Err.Error() == task.ErrBudgetExhausted.Error() {
		t.Errorf("blocked err %q should be distinct from generic budget exhaustion %q", blocked.Err.Error(), task.ErrBudgetExhausted.Error())
	}

	provider.mu.Lock()
	calls := provider.calls
	provider.mu.Unlock()
	if calls != 0 {
		t.Errorf("provider calls = %d, want 0", calls)
	}

	_, reconciles := budgeter.snapshot()
	if len(reconciles) != 0 {
		t.Errorf("reconciles count = %d, want 0", len(reconciles))
	}
}

type erroringProvider struct {
	err   error
	calls atomic.Int32
	block bool
}

func (p *erroringProvider) StreamChat(ctx context.Context, _ []providers.Message, _ []tools.Definition) (<-chan providers.StreamEvent, error) {
	p.calls.Add(1)
	if p.block {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return nil, p.err
}

func TestTurnBudgeter_ErroredTurnReconcilesAmbiguous(t *testing.T) {
	providerErr := errors.New("upstream 502 bad gateway")
	provider := &erroringProvider{err: providerErr}
	rt := newTestRuntimeWithLimits(provider, Limits{})

	budgeter := newFakeTurnBudgeter()
	ctx := WithTurnBudgeter(context.Background(), budgeter)

	events, err := rt.StreamChat(ctx, []providers.Message{{Role: providers.UserRole, Content: "err-turn"}})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}

	var errEvent *Event
	for ev := range events {
		if ev.Type == EventError {
			cp := ev
			errEvent = &cp
		}
	}
	if errEvent == nil {
		t.Fatal("expected EventError")
	}

	_, reconciles := budgeter.snapshot()
	if len(reconciles) != 1 {
		t.Fatalf("reconciles count = %d, want 1", len(reconciles))
	}
	got := reconciles[0]
	if got.TurnIndex != 1 {
		t.Errorf("turnIndex = %d, want 1", got.TurnIndex)
	}
	if !got.Ambiguous {
		t.Errorf("ambiguous = false, want true")
	}
	if got.PromptTokens != 0 || got.CompletionTokens != 0 {
		t.Errorf("tokens = (%d, %d), want (0, 0)", got.PromptTokens, got.CompletionTokens)
	}
}

func TestTurnBudgeter_CancelledTurnReconcilesAmbiguousWithoutCancelledCtx(t *testing.T) {
	provider := &erroringProvider{block: true}
	rt := newTestRuntimeWithLimits(provider, Limits{})

	budgeter := newFakeTurnBudgeter()
	budgeter.checkCtxErr = true
	baseCtx, cancel := context.WithCancel(context.Background())
	ctx := WithTurnBudgeter(baseCtx, budgeter)

	events, err := rt.StreamChat(ctx, []providers.Message{{Role: providers.UserRole, Content: "cancel-turn"}})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for provider.calls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if provider.calls.Load() == 0 {
		cancel()
		t.Fatal("provider was never called before timeout")
	}
	cancel()

	for range events {
	}

	_, reconciles := budgeter.snapshot()
	if len(reconciles) != 1 {
		t.Fatalf("reconciles count = %d, want 1", len(reconciles))
	}
	got := reconciles[0]
	if got.TurnIndex != 1 {
		t.Errorf("turnIndex = %d, want 1", got.TurnIndex)
	}
	if !got.Ambiguous {
		t.Errorf("ambiguous = false, want true")
	}
	if got.CtxErr != nil {
		t.Errorf("ReconcileUsage received cancelled ctx (%v); runtime must pass non-cancelled context so reconciliation succeeds on cancellation", got.CtxErr)
	}
}

func TestTurnBudgeter_StallDetectionBlocksWithoutTurn4(t *testing.T) {
	wsDir := t.TempDir()
	makeTurn := func(callID string) []providers.StreamEvent {
		return []providers.StreamEvent{
			{ToolCalls: []providers.ToolCall{{ID: callID, Name: "read_file", Arguments: map[string]any{"path": "same.go"}}}},
			{Done: true, Usage: &providers.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15}},
		}
	}
	provider := &scriptedProvider{
		turns: [][]providers.StreamEvent{
			makeTurn("call-1"),
			makeTurn("call-2"),
			makeTurn("call-3"),
			{
				{Text: "turn 4 must not run"},
				{Done: true, Usage: &providers.Usage{PromptTokens: 1, CompletionTokens: 1, TotalTokens: 2}},
			},
		},
	}

	rt := newTestRuntimeWithLimits(provider, Limits{}, mockReadFileTool{workspaceDir: wsDir})
	rt.workspaceRoot = wsDir

	budgeter := newFakeTurnBudgeter()
	ctx := WithTurnBudgeter(context.Background(), budgeter)

	events, err := rt.StreamChat(ctx, []providers.Message{{Role: providers.UserRole, Content: "stall-test"}})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}

	var blocked *Event
	for ev := range events {
		if ev.Type == EventBlocked {
			cp := ev
			blocked = &cp
		}
	}
	if blocked == nil {
		t.Fatal("expected EventBlocked from loopDetector with TurnBudgeter")
	}
	if blocked.Status != task.StatusBlocked {
		t.Errorf("blocked status = %v, want %v", blocked.Status, task.StatusBlocked)
	}
	if blocked.Err == nil || !strings.Contains(blocked.Err.Error(), "repeated tool execution detected") {
		t.Errorf("blocked err = %v, want repeated tool execution message", blocked.Err)
	}

	provider.mu.Lock()
	calls := provider.calls
	provider.mu.Unlock()
	if calls != 3 {
		t.Errorf("provider calls = %d, want 3 (turn 4 must not run)", calls)
	}

	reservations, reconciles := budgeter.snapshot()
	if len(reservations) != 3 {
		t.Errorf("reservations count = %d, want 3", len(reservations))
	}
	if len(reconciles) != 3 {
		t.Errorf("reconciles count = %d, want 3", len(reconciles))
	}
}

func TestTurnBudgeter_DelegatedChildContextInheritsBudgeter(t *testing.T) {
	budgeter := newFakeTurnBudgeter()
	parentCtx := WithTurnBudgeter(context.Background(), budgeter)
	// Mirrors Orchestrator.runChild deriving childCtx from parent ctx with context.WithCancel.
	childCtx, cancel := context.WithCancel(parentCtx)
	defer cancel()

	got, ok := TurnBudgeterFrom(childCtx)
	if !ok {
		t.Fatal("expected TurnBudgeterFrom(childCtx) to return ok=true")
	}
	if got != budgeter {
		t.Fatalf("inherited TurnBudgeter mismatch: got %p, want %p", got, budgeter)
	}

	rsv, err := got.ReserveTurn(childCtx)
	if err != nil {
		t.Fatalf("ReserveTurn via childCtx: %v", err)
	}
	if rsv.TurnIndex != 1 {
		t.Errorf("TurnIndex = %d, want 1", rsv.TurnIndex)
	}
	if err := got.ReconcileUsage(childCtx, rsv.TurnIndex, 5, 3, time.Millisecond, false); err != nil {
		t.Fatalf("ReconcileUsage via childCtx: %v", err)
	}
}

type nonOverlappingTurnBudgeter struct {
	mu       sync.Mutex
	active   bool
	turnSeq  int
	overlaps int
	entered  chan struct{}
}

func (n *nonOverlappingTurnBudgeter) ReserveTurn(_ context.Context) (TurnReservation, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.active {
		n.overlaps++
		return TurnReservation{}, errors.New("overlapping active reservation on shared runID")
	}
	n.active = true
	n.turnSeq++
	idx := n.turnSeq
	select {
	case n.entered <- struct{}{}:
	default:
	}
	return TurnReservation{TurnIndex: idx}, nil
}

func (n *nonOverlappingTurnBudgeter) ReconcileUsage(_ context.Context, _ int, _, _ int64, _ time.Duration, _ bool) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.active = false
	return nil
}

func TestSerializedTurnBudgeter_ConcurrentChildrenNoOverlap(t *testing.T) {
	shared := &orchestrationShared{}
	inner := &nonOverlappingTurnBudgeter{entered: make(chan struct{}, 2)}

	sb1 := &serializedTurnBudgeter{inner: inner, sem: shared.turnBudgetSem()}
	sb2 := &serializedTurnBudgeter{inner: inner, sem: shared.turnBudgetSem()}

	// Child 1 reserves a turn.
	r1, err := sb1.ReserveTurn(context.Background())
	if err != nil {
		t.Fatalf("sb1.ReserveTurn: %v", err)
	}

	// Child 2 waiting on a cancelled context returns context error cleanly.
	cancelCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := sb2.ReserveTurn(cancelCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("sb2.ReserveTurn with expiring ctx: got %v, want context.DeadlineExceeded", err)
	}

	// Child 2 waiting normally blocks until Child 1 reconciles.
	child2Done := make(chan error, 1)
	go func() {
		r2, err := sb2.ReserveTurn(context.Background())
		if err != nil {
			child2Done <- err
			return
		}
		time.Sleep(15 * time.Millisecond)
		child2Done <- sb2.ReconcileUsage(context.Background(), r2.TurnIndex, 10, 5, time.Millisecond, false)
	}()

	time.Sleep(30 * time.Millisecond)
	if err := sb1.ReconcileUsage(context.Background(), r1.TurnIndex, 8, 4, time.Millisecond, false); err != nil {
		t.Fatalf("sb1.ReconcileUsage: %v", err)
	}

	select {
	case err := <-child2Done:
		if err != nil {
			t.Fatalf("child 2 failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for child 2")
	}

	inner.mu.Lock()
	overlaps := inner.overlaps
	turns := inner.turnSeq
	inner.mu.Unlock()
	if overlaps != 0 {
		t.Fatalf("detected %d overlapping reservations, want 0", overlaps)
	}
	if turns != 2 {
		t.Fatalf("expected 2 total turns reserved, got %d", turns)
	}
}
