package worker

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestPool_AcquireMaxWorkersRetireCloseAll(t *testing.T) {
	pool := NewPool(PoolConfig{
		MaxWorkers:    2,
		PingInterval:  100 * time.Millisecond,
		ShutdownGrace: 2 * time.Second,
		LaunchConfig:  helperLaunchConfig("normal"),
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	f1 := validFencing()
	f1.AssignmentID = "asgn-1"
	mw1, err := pool.Acquire(ctx, "slot-1", f1, HelloPayload{AgentType: "coding"})
	if err != nil {
		t.Fatalf("Acquire slot-1: %v", err)
	}
	if mw1 == nil || pool.ActiveCount() != 1 {
		t.Fatalf("unexpected pool state: active=%d", pool.ActiveCount())
	}

	f2 := validFencing()
	f2.AssignmentID = "asgn-2"
	if _, err := pool.Acquire(ctx, "slot-2", f2, HelloPayload{AgentType: "coding"}); err != nil {
		t.Fatalf("Acquire slot-2: %v", err)
	}
	if pool.ActiveCount() != 2 {
		t.Fatalf("active=%d, want 2", pool.ActiveCount())
	}

	// Exceeding MaxWorkers must fail with ErrPoolFull.
	f3 := validFencing()
	f3.AssignmentID = "asgn-3"
	if _, err := pool.Acquire(ctx, "slot-3", f3, HelloPayload{AgentType: "coding"}); !errors.Is(err, ErrPoolFull) {
		t.Fatalf("Acquire slot-3: got %v, want ErrPoolFull", err)
	}

	// Ping health check works.
	if err := pool.Ping(ctx, "slot-1"); err != nil {
		t.Fatalf("Ping slot-1: %v", err)
	}

	// Retire frees capacity.
	if err := pool.Retire(ctx, "slot-1", "done"); err != nil {
		t.Fatalf("Retire slot-1: %v", err)
	}
	if pool.ActiveCount() != 1 {
		t.Fatalf("active=%d after retire, want 1", pool.ActiveCount())
	}

	// Re-acquire succeeds in freed slot.
	if _, err := pool.Acquire(ctx, "slot-3", f3, HelloPayload{AgentType: "coding"}); err != nil {
		t.Fatalf("Acquire slot-3 after retire: %v", err)
	}

	// CloseAll shuts down all remaining workers and prevents new acquisitions.
	if err := pool.CloseAll(ctx); err != nil {
		t.Fatalf("CloseAll: %v", err)
	}
	if pool.ActiveCount() != 0 {
		t.Fatalf("active=%d after CloseAll, want 0", pool.ActiveCount())
	}
	if _, err := pool.Acquire(ctx, "slot-4", f3, HelloPayload{}); !errors.Is(err, ErrPoolClosed) {
		t.Fatalf("Acquire after CloseAll: got %v, want ErrPoolClosed", err)
	}
}
