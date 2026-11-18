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

	gracefulHooks  []func()
	emergencyHooks []func()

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

// RegisterGracefulHook registers a callback executed when the first interrupt arrives.
// It returns an idempotent function that unregisters the hook.
func (c *Coordinator) RegisterGracefulHook(fn func()) func() {
	if fn == nil {
		return func() {}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gracefulHooks = append(c.gracefulHooks, fn)

	var once sync.Once
	return func() {
		once.Do(func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			for i, h := range c.gracefulHooks {
				// Compare function pointers via reflection or slice index
				// Simple slice filtering:
				if &c.gracefulHooks[i] == &h {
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
	c.emergencyHooks = append(c.emergencyHooks, fn)

	var once sync.Once
	return func() {
		once.Do(func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			for i := range c.emergencyHooks {
				c.emergencyHooks = append(c.emergencyHooks[:i], c.emergencyHooks[i+1:]...)
				break
			}
		})
	}
}

// Trigger processes an incoming interrupt signal through the Dual-SIGINT state machine.
// Returns the resulting SignalState.
func (c *Coordinator) Trigger(sig os.Signal) SignalState {
	c.mu.Lock()
	defer c.mu.Unlock()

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
		for _, fn := range c.gracefulHooks {
			if fn != nil {
				go fn()
			}
		}
		return StatePausing

	case StatePausing:
		// Debounce check: if duplicate signal arrived within debounceWindow, ignore it
		if c.debounceWindow > 0 && time.Since(c.firstSigTime) < c.debounceWindow {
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
		return currentState
	}

	return currentState
}

// onGraceTimeout is called when the 5.0-second grace timer expires.
func (c *Coordinator) onGraceTimeout() {
	c.mu.Lock()
	defer c.mu.Unlock()

	if SignalState(atomic.LoadInt32(&c.state)) == StatePausing {
		atomic.StoreInt32(&c.state, int32(StateAborting))
		c.escalateEmergencyLocked(task.ExitTerminal, "graceful shutdown grace period expired; forcing immediate shutdown")
	}
}

// escalateEmergencyLocked executes emergency escalation while holding c.mu.
func (c *Coordinator) escalateEmergencyLocked(exitCode int, reason string) {
	// Execute emergency hooks in reverse order of registration
	for i := len(c.emergencyHooks) - 1; i >= 0; i-- {
		if fn := c.emergencyHooks[i]; fn != nil {
			fn()
		}
	}

	// Output minimal diagnostic
	if c.stderr != nil {
		fmt.Fprintf(c.stderr, "\nEmergency escalation: %s.\n", reason)
	}

	// Invoke emergency action (os.Exit in production, mock in tests)
	if c.emergencyAction != nil {
		c.emergencyAction(exitCode)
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

	close(c.doneCh)
	return nil
}
