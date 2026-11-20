package runtime

import (
	"context"

	"forcefield/internal/task"
)

// TaskBinding connects a runtime execution run to a persistent task and DAG step.
type TaskBinding struct {
	TaskID       string
	StepID       string
	SessionID    string
	Store        *task.Store
	WorkspaceDir string
	Lease        *task.ExecutionLease
	WorkerLease  *task.WorkerLease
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

// TaskBindingFrom extracts a TaskBinding from ctx if present.
func TaskBindingFrom(ctx context.Context) (TaskBinding, bool) {
	if ctx == nil {
		return TaskBinding{}, false
	}
	b, ok := ctx.Value(taskBindingKey{}).(TaskBinding)
	return b, ok
}
