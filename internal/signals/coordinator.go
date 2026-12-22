package signals

import (
	"context"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"forcefield/internal/task"
)

// Coordinator orchestrates the cross-platform Dual-SIGINT interruption state machine.
// It manages graceful pause on the first interrupt and emergency escalation on a second
// interrupt or grace deadline expiry.
type Coordinator struct {
	mu             sync.Mutex
	state          int32 // atomic SignalState
	parentCtx      context.Context
	ctx            context.Context
	cancel         context.CancelCauseFunc
	gracePeriod    time.Duration
	debounceWindow time.Duration
	firstSigTime   time.Time
	graceTimer     *time.Timer
	sigChan        chan os.Signal
	customSigChan  bool

	nextHookID     uint64
	gracefulHooks  []hookEntry
	emergencyHooks []hookEntry

	emergencyAction func(code int)
	stderr          io.Writer

	platformCleanup func()
	closed          bool
	doneCh          chan struct{}
}

// NewCoordinator initializes a new Dual-SIGINT coordinator with the given options.
func NewCoordinator(parent context.Context, opts ...Option) *Coordinator {
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancelCause(parent)

	c := &Coordinator{
		parentCtx:       parent,
		ctx:             ctx,
		cancel:          cancel,
		gracePeriod:     DefaultGracePeriod,
		debounceWindow:  DefaultDebounceWindow,
		sigChan:         make(chan os.Signal, 4),
		emergencyAction: func(code int) { os.Exit(code) },
		stderr:          os.Stderr,
		doneCh:          make(chan struct{}),
	}

	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}

	c.platformCleanup = initPlatform(c)
	return c
}

// Context returns the root execution context managed by the coordinator.
// On first interrupt, this context is cancelled with cause task.ErrPauseRequested.
func (c *Coordinator) Context() context.Context {
	return c.ctx
}

// State returns the current SignalState.
func (c *Coordinator) State() SignalState {
	return SignalState(atomic.LoadInt32(&c.state))
}

type hookEntry struct {
	id uint64
	fn func()
}

// RegisterGracefulHook registers a callback executed when the first interrupt arrives.
// It returns an idempotent function that unregisters the hook.
func (c *Coordinator) RegisterGracefulHook(fn func()) func() {
	if fn == nil {
		return func() {}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nextHookID++
	id := c.nextHookID
	c.gracefulHooks = append(c.gracefulHooks, hookEntry{id: id, fn: fn})

	var once sync.Once
	return func() {
		once.Do(func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			for i, h := range c.gracefulHooks {
				if h.id == id {
					c.gracefulHooks = append(c.gracefulHooks[:i], c.gracefulHooks[i+1:]...)
					break
				}
			}
		})
	}
}

// RegisterEmergencyHook registers a callback executed when emergency escalation triggers
// (second interrupt or grace timeout). Callbacks execute synchronously before process exit.
// It returns an idempotent function that unregisters the hook.
func (c *Coordinator) RegisterEmergencyHook(fn func()) func() {
	if fn == nil {
		return func() {}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nextHookID++
	id := c.nextHookID
	c.emergencyHooks = append(c.emergencyHooks, hookEntry{id: id, fn: fn})

	var once sync.Once
	return func() {
		once.Do(func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			for i, h := range c.emergencyHooks {
				if h.id == id {
					c.emergencyHooks = append(c.emergencyHooks[:i], c.emergencyHooks[i+1:]...)
					break
				}
			}
		})
	}
}

// Trigger processes an incoming interrupt signal through the Dual-SIGINT state machine.
// Returns the resulting SignalState.
func (c *Coordinator) Trigger(sig os.Signal) SignalState {
	c.mu.Lock()

	currentState := SignalState(atomic.LoadInt32(&c.state))
	switch currentState {
	case StateNormal:
		// Transition 1: Normal -> Pausing (First Interrupt)
		atomic.StoreInt32(&c.state, int32(StatePausing))
		c.firstSigTime = time.Now()

		// Cancel context with cause task.ErrPauseRequested
		c.cancel(task.ErrPauseRequested)

		// Arm grace period timer
		c.graceTimer = time.AfterFunc(c.gracePeriod, c.onGraceTimeout)

		// Execute graceful callbacks
		for _, h := range c.gracefulHooks {
			if h.fn != nil {
				go h.fn()
			}
		}
		c.mu.Unlock()
		return StatePausing

	case StatePausing:
		// Debounce check: if duplicate signal arrived within debounceWindow, ignore it
		if c.debounceWindow > 0 && time.Since(c.firstSigTime) < c.debounceWindow {
			c.mu.Unlock()
			return StatePausing
		}

		// Transition 2: Pausing -> Aborting (Second Interrupt)
		if c.graceTimer != nil {
			c.graceTimer.Stop()
			c.graceTimer = nil
		}
		atomic.StoreInt32(&c.state, int32(StateAborting))

		c.escalateEmergencyLocked(task.ExitTerminal, "second interrupt received; forcing immediate shutdown")
		return StateAborting

	case StateAborting, StateCompleted:
		// Terminal states: ignore subsequent signals
		c.mu.Unlock()
		return currentState
	}

	c.mu.Unlock()
	return currentState
}

// onGraceTimeout is called when the 5.0-second grace timer expires.
func (c *Coordinator) onGraceTimeout() {
	c.mu.Lock()

	if SignalState(atomic.LoadInt32(&c.state)) == StatePausing {
		atomic.StoreInt32(&c.state, int32(StateAborting))
		c.escalateEmergencyLocked(task.ExitTerminal, "graceful shutdown grace period expired; forcing immediate shutdown")
		return
	}
	c.mu.Unlock()
}

// escalateEmergencyLocked snapshots emergency escalation state under c.mu,
// releases c.mu, and invokes hooks, stderr output, and emergencyAction without
// holding the mutex. Callers must hold c.mu and must not unlock it after return.
func (c *Coordinator) escalateEmergencyLocked(exitCode int, reason string) {
	hooks := make([]hookEntry, len(c.emergencyHooks))
	copy(hooks, c.emergencyHooks)
	stderr := c.stderr
	action := c.emergencyAction
	c.mu.Unlock()

	// Execute emergency hooks in reverse order of registration
	for i := len(hooks) - 1; i >= 0; i-- {
		if fn := hooks[i].fn; fn != nil {
			fn()
		}
	}

	// Output minimal diagnostic
	if stderr != nil {
		fmt.Fprintf(stderr, "\nEmergency escalation: %s.\n", reason)
	}

	// Invoke emergency action (os.Exit in production, mock in tests)
	if action != nil {
		action(exitCode)
	}
}

// Close terminates signal listening and releases coordinator resources cleanly.
// If the coordinator is still in StateNormal or StatePausing, it transitions to StateCompleted.
func (c *Coordinator) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.closed {
		return nil
	}
	c.closed = true

	if c.graceTimer != nil {
		c.graceTimer.Stop()
		c.graceTimer = nil
	}

	curr := SignalState(atomic.LoadInt32(&c.state))
	if curr == StateNormal || curr == StatePausing {
		atomic.StoreInt32(&c.state, int32(StateCompleted))
	}

	if c.platformCleanup != nil {
		c.platformCleanup()
		c.platformCleanup = nil
	}

	if c.cancel != nil {
		c.cancel(nil)
	}

	close(c.doneCh)
	return nil
}
