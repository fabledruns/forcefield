package worker

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

var (
	// ErrPoolClosed indicates the worker pool has been closed and accepts no new acquisitions.
	ErrPoolClosed = errors.New("worker pool: closed")
	// ErrPoolFull indicates the worker pool is already at MaxWorkers capacity.
	ErrPoolFull = errors.New("worker pool: capacity reached")
	// ErrWorkerKeyExists indicates a worker is already registered under the requested key.
	ErrWorkerKeyExists = errors.New("worker pool: key already active")
)

// PoolConfig configures the on-demand spawn-per-assignment worker pool.
type PoolConfig struct {
	MaxWorkers    int
	PingInterval  time.Duration
	ShutdownGrace time.Duration
	LaunchConfig  LaunchConfig
	Launcher      func(ctx context.Context, cfg LaunchConfig) (*ManagedWorker, error)
}

type poolSlot struct {
	mw      *ManagedWorker
	retired bool
	done    chan struct{}
}

// Pool manages active ManagedWorker subprocesses keyed by assignment/slot key.
// Because v1 RunStdio permanently binds fencing on hello, workers are spawned
// per assignment and retired on release/error/cancel to guarantee isolation.
type Pool struct {
	cfg      PoolConfig
	launcher func(ctx context.Context, cfg LaunchConfig) (*ManagedWorker, error)

	mu          sync.Mutex
	closed      bool
	closeCtx    context.Context
	closeCancel context.CancelFunc
	active      map[string]*poolSlot
	spawnWG     sync.WaitGroup
}

// NewPool creates a new on-demand Pool.
func NewPool(cfg PoolConfig) *Pool {
	if cfg.MaxWorkers <= 0 {
		cfg.MaxWorkers = 4
	}
	if cfg.PingInterval <= 0 {
		cfg.PingInterval = 5 * time.Second
	}
	if cfg.ShutdownGrace <= 0 {
		cfg.ShutdownGrace = DefaultShutdownGrace
	}
	if cfg.LaunchConfig.ShutdownGrace <= 0 {
		cfg.LaunchConfig.ShutdownGrace = cfg.ShutdownGrace
	}
	launcher := cfg.Launcher
	if launcher == nil {
		launcher = Launch
	}
	return &Pool{
		cfg:      cfg,
		launcher: launcher,
		active:   make(map[string]*poolSlot),
	}
}

// Acquire launches a new isolated worker for key, completes the hello/ready
// handshake using fencing and hello, and registers it in the pool.
func (p *Pool) Acquire(ctx context.Context, key string, fencing FencingHeader, hello HelloPayload) (*ManagedWorker, error) {
	if key == "" {
		return nil, errors.New("worker pool: key is required")
	}

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, ErrPoolClosed
	}
	if _, exists := p.active[key]; exists {
		p.mu.Unlock()
		return nil, fmt.Errorf("%w: %s", ErrWorkerKeyExists, key)
	}
	if len(p.active) >= p.cfg.MaxWorkers {
		p.mu.Unlock()
		return nil, fmt.Errorf("%w (%d)", ErrPoolFull, p.cfg.MaxWorkers)
	}
	// Reserve the slot before launching so concurrent Acquire calls respect MaxWorkers
	// and Retire can wait on slot.done if called while Acquire is still in flight.
	slot := &poolSlot{done: make(chan struct{})}
	p.active[key] = slot
	p.spawnWG.Add(1)
	p.mu.Unlock()
	defer p.spawnWG.Done()

	var slotClosed bool
	closeSlotDone := func() {
		if !slotClosed {
			slotClosed = true
			close(slot.done)
		}
	}
	releaseReservation := func() {
		p.mu.Lock()
		if p.active[key] == slot {
			delete(p.active, key)
		}
		closeSlotDone()
		p.mu.Unlock()
	}

	mw, err := p.launcher(ctx, p.cfg.LaunchConfig)
	if err != nil {
		releaseReservation()
		return nil, err
	}

	if _, _, err := mw.Client.Handshake(ctx, fencing, hello); err != nil {
		shutCtx, cancel := p.shutdownContext()
		_ = mw.Shutdown(shutCtx, "handshake failed")
		cancel()
		releaseReservation()
		return nil, fmt.Errorf("worker pool: handshake %s: %w", key, err)
	}

	p.mu.Lock()
	if p.closed {
		if p.active[key] == slot {
			delete(p.active, key)
		}
		cCtx := p.closeCtx
		p.mu.Unlock()
		shutCtx, cancel := boundedContext(cCtx, p.cfg.ShutdownGrace)
		_ = mw.Shutdown(shutCtx, "pool closed")
		cancel()
		p.mu.Lock()
		closeSlotDone()
		p.mu.Unlock()
		return nil, ErrPoolClosed
	}
	if slot.retired || p.active[key] != slot {
		if p.active[key] == slot {
			delete(p.active, key)
		}
		p.mu.Unlock()
		shutCtx, cancel := context.WithTimeout(context.Background(), p.cfg.ShutdownGrace)
		_ = mw.Shutdown(shutCtx, "retired during acquire")
		cancel()
		p.mu.Lock()
		closeSlotDone()
		p.mu.Unlock()
		return nil, fmt.Errorf("worker pool: key %q retired during acquire", key)
	}
	slot.mw = mw
	p.mu.Unlock()

	return mw, nil
}

// Get returns the active worker registered under key, if any.
func (p *Pool) Get(key string) (*ManagedWorker, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	slot := p.active[key]
	if slot == nil || slot.mw == nil {
		return nil, false
	}
	return slot.mw, true
}

// Ping checks liveness of the worker registered under key.
func (p *Pool) Ping(ctx context.Context, key string) error {
	mw, ok := p.Get(key)
	if !ok {
		return fmt.Errorf("worker pool: %s not active", key)
	}
	_, err := mw.Client.Ping(ctx, time.Now().Unix())
	return err
}

// Retire removes key from the pool and shuts down its worker process cleanly.
// If an Acquire for key is currently in flight, Retire marks the reservation
// retired and waits for Acquire to finish shutting down (or ctx cancellation).
func (p *Pool) Retire(ctx context.Context, key, reason string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	p.mu.Lock()
	slot, exists := p.active[key]
	if !exists || slot == nil {
		p.mu.Unlock()
		return nil
	}
	delete(p.active, key)
	if slot.mw == nil {
		slot.retired = true
		done := slot.done
		p.mu.Unlock()
		select {
		case <-done:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	mw := slot.mw
	p.mu.Unlock()
	return mw.Shutdown(ctx, reason)
}

// ActiveCount returns the number of currently active or reserved worker slots.
func (p *Pool) ActiveCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.active)
}

func (p *Pool) shutdownContext() (context.Context, context.CancelFunc) {
	p.mu.Lock()
	base := p.closeCtx
	p.mu.Unlock()
	return boundedContext(base, p.cfg.ShutdownGrace)
}

func boundedContext(base context.Context, maxDuration time.Duration) (context.Context, context.CancelFunc) {
	if base == nil {
		return context.WithTimeout(context.Background(), maxDuration)
	}
	if dl, ok := base.Deadline(); ok && time.Until(dl) <= maxDuration {
		return context.WithCancel(base)
	}
	return context.WithTimeout(base, maxDuration)
}

// CloseAll marks the pool closed and shuts down all active workers concurrently,
// respecting ctx's deadline (capped at ShutdownGrace) for both active workers
// and any in-flight Acquire spawns.
func (p *Pool) CloseAll(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	shutCtx, cancel := boundedContext(ctx, p.cfg.ShutdownGrace)
	defer cancel()

	p.mu.Lock()
	p.closed = true
	if p.closeCtx == nil {
		p.closeCtx = shutCtx
		p.closeCancel = cancel
	}
	workers := make([]*ManagedWorker, 0, len(p.active))
	for k, slot := range p.active {
		if slot != nil {
			if slot.mw != nil {
				workers = append(workers, slot.mw)
			} else {
				slot.retired = true
			}
		}
		delete(p.active, k)
	}
	p.mu.Unlock()

	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		errs []error
	)
	for _, mw := range workers {
		wg.Add(1)
		go func(m *ManagedWorker) {
			defer wg.Done()
			if err := m.Shutdown(shutCtx, "pool close"); err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
			}
		}(mw)
	}

	done := make(chan struct{})
	go func() {
		wg.Wait()
		p.spawnWG.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-ctx.Done():
		mu.Lock()
		errs = append(errs, ctx.Err())
		mu.Unlock()
	}
	return errors.Join(errs...)
}
