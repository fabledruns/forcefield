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

// Pool manages active ManagedWorker subprocesses keyed by assignment/slot key.
// Because v1 RunStdio permanently binds fencing on hello, workers are spawned
// per assignment and retired on release/error/cancel to guarantee isolation.
type Pool struct {
	cfg      PoolConfig
	launcher func(ctx context.Context, cfg LaunchConfig) (*ManagedWorker, error)

	mu      sync.Mutex
	closed  bool
	active  map[string]*ManagedWorker
	spawnWG sync.WaitGroup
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
		active:   make(map[string]*ManagedWorker),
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
	// Reserve the slot before launching so concurrent Acquire calls respect MaxWorkers.
	p.active[key] = nil
	p.spawnWG.Add(1)
	p.mu.Unlock()
	defer p.spawnWG.Done()

	releaseReservation := func() {
		p.mu.Lock()
		if p.active[key] == nil {
			delete(p.active, key)
		}
		p.mu.Unlock()
	}

	mw, err := p.launcher(ctx, p.cfg.LaunchConfig)
	if err != nil {
		releaseReservation()
		return nil, err
	}

	if _, _, err := mw.Client.Handshake(ctx, fencing, hello); err != nil {
		shutCtx, cancel := context.WithTimeout(context.Background(), p.cfg.ShutdownGrace)
		_ = mw.Shutdown(shutCtx, "handshake failed")
		cancel()
		releaseReservation()
		return nil, fmt.Errorf("worker pool: handshake %s: %w", key, err)
	}

	p.mu.Lock()
	if p.closed {
		delete(p.active, key)
		p.mu.Unlock()
		shutCtx, cancel := context.WithTimeout(context.Background(), p.cfg.ShutdownGrace)
		_ = mw.Shutdown(shutCtx, "pool closed")
		cancel()
		return nil, ErrPoolClosed
	}
	if _, stillReserved := p.active[key]; !stillReserved {
		p.mu.Unlock()
		shutCtx, cancel := context.WithTimeout(context.Background(), p.cfg.ShutdownGrace)
		_ = mw.Shutdown(shutCtx, "retired during acquire")
		cancel()
		return nil, fmt.Errorf("worker pool: key %q retired during acquire", key)
	}
	p.active[key] = mw
	p.mu.Unlock()

	return mw, nil
}

// Get returns the active worker registered under key, if any.
func (p *Pool) Get(key string) (*ManagedWorker, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	mw := p.active[key]
	return mw, mw != nil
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
func (p *Pool) Retire(ctx context.Context, key, reason string) error {
	p.mu.Lock()
	mw, exists := p.active[key]
	if exists {
		delete(p.active, key)
	}
	p.mu.Unlock()
	if !exists || mw == nil {
		return nil
	}
	return mw.Shutdown(ctx, reason)
}

// ActiveCount returns the number of currently active or reserved worker slots.
func (p *Pool) ActiveCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.active)
}

// CloseAll marks the pool closed and shuts down all active workers concurrently.
func (p *Pool) CloseAll(ctx context.Context) error {
	p.mu.Lock()
	p.closed = true
	workers := make([]*ManagedWorker, 0, len(p.active))
	for k, mw := range p.active {
		if mw != nil {
			workers = append(workers, mw)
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
			if err := m.Shutdown(ctx, "pool close"); err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
			}
		}(mw)
	}
	wg.Wait()
	p.spawnWG.Wait()
	return errors.Join(errs...)
}
