package runtime

import (
	"context"
	"time"

	"forcefield/internal/task"
)

// TaskBinding connects a runtime execution run to a persistent task and DAG step.
type TaskBinding struct {
	TaskID           string
	StepID           string
	SessionID        string
	RunID            string
	AssignmentID     string
	WorkerInstanceID string
	WorkerEpoch      int64
	Store            *task.Store
	WorkspaceDir     string
	Lease            *task.ExecutionLease
	WorkerLease      *task.WorkerLease
}

// ResolveStore returns the configured store or falls back to task.DefaultStore().
func (b TaskBinding) ResolveStore() *task.Store {
	if b.Store != nil {
		return b.Store
	}
	return task.DefaultStore()
}

type taskBindingKey struct{}

// WithTaskBinding attaches a TaskBinding to the context.
func WithTaskBinding(ctx context.Context, binding TaskBinding) context.Context {
	return context.WithValue(ctx, taskBindingKey{}, binding)
}

// WithoutTaskBinding returns a derived context with any TaskBinding cleared
// so TaskBindingFrom reports false. Other context values (such as a shared
// TurnBudgeter) are preserved.
func WithoutTaskBinding(ctx context.Context) context.Context {
	if ctx == nil {
		return nil
	}
	return context.WithValue(ctx, taskBindingKey{}, nil)
}

// TaskBindingFrom extracts a TaskBinding from ctx if present.
func TaskBindingFrom(ctx context.Context) (TaskBinding, bool) {
	if ctx == nil {
		return TaskBinding{}, false
	}
	b, ok := ctx.Value(taskBindingKey{}).(TaskBinding)
	return b, ok
}

// TurnReservation identifies a reserved model turn slot.
type TurnReservation struct {
	TurnIndex int
}

// TurnBudgeter enforces per-turn reservation and usage reconciliation for
// runtimes that delegate budget authority to an external broker.
type TurnBudgeter interface {
	ReserveTurn(ctx context.Context) (TurnReservation, error)
	ReconcileUsage(ctx context.Context, turnIndex int, promptTokens, completionTokens int64, duration time.Duration, ambiguous bool) error
}

type turnBudgeterKey struct{}

// WithTurnBudgeter attaches a TurnBudgeter to the context.
func WithTurnBudgeter(ctx context.Context, b TurnBudgeter) context.Context {
	return context.WithValue(ctx, turnBudgeterKey{}, b)
}

// TurnBudgeterFrom extracts a TurnBudgeter from ctx if present.
func TurnBudgeterFrom(ctx context.Context) (TurnBudgeter, bool) {
	if ctx == nil {
		return nil, false
	}
	b, ok := ctx.Value(turnBudgeterKey{}).(TurnBudgeter)
	return b, ok && b != nil
}
