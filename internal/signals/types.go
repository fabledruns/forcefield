package signals

import (
	"errors"
	"io"
	"os"
	"time"
)

// SignalState represents the monotonic state of the Dual-SIGINT state machine.
type SignalState int32

const (
	// StateNormal indicates ordinary execution.
	StateNormal SignalState = iota
	// StatePausing indicates the first interrupt has arrived; graceful shutdown is active
	// with a deadline.
	StatePausing
	// StateAborting indicates the second interrupt has arrived or the grace deadline
	// has expired; emergency escalation is active.
	StateAborting
	// StateCompleted indicates execution or shutdown finished cleanly.
	StateCompleted
)

func (s SignalState) String() string {
	switch s {
	case StateNormal:
		return "normal"
	case StatePausing:
		return "pausing"
	case StateAborting:
		return "aborting"
	case StateCompleted:
		return "completed"
	default:
		return "unknown"
	}
}

var (
	// ErrGraceTimeout is reported when the graceful pause grace period expires.
	ErrGraceTimeout = errors.New("graceful shutdown grace period expired; escalating to emergency abort")
	// ErrSecondInterrupt is reported when a second interrupt signal is received during graceful pause.
	ErrSecondInterrupt = errors.New("second interrupt received; escalating to emergency abort")
	// ErrEmergencyAborted is reported when execution was forcibly terminated.
	ErrEmergencyAborted = errors.New("emergency aborted")
)

const (
	// DefaultGracePeriod is the standard maximum duration allowed for graceful shutdown (5s).
	DefaultGracePeriod = 5 * time.Second

	// DefaultDebounceWindow is the minimum interval required between distinct user interrupts
	// to avoid treating duplicate console/signal events as a deliberate second interrupt.
	DefaultDebounceWindow = 250 * time.Millisecond
)

// Option configures the Coordinator.
type Option func(*Coordinator)

// WithGracePeriod overrides the default 5-second graceful pause timeout.
func WithGracePeriod(d time.Duration) Option {
	return func(c *Coordinator) {
		if d > 0 {
			c.gracePeriod = d
		}
	}
}

// WithDebounceWindow sets the minimum interval between consecutive signals before
// escalating to a second-interrupt emergency abort.
func WithDebounceWindow(d time.Duration) Option {
	return func(c *Coordinator) {
		c.debounceWindow = d
	}
}

// WithEmergencyAction configures the action taken upon emergency escalation.
// In production, this defaults to os.Exit(code). Tests can provide an in-memory callback.
func WithEmergencyAction(action func(code int)) Option {
	return func(c *Coordinator) {
		if action != nil {
			c.emergencyAction = action
		}
	}
}

// WithStderr sets the writer for emergency escalation diagnostics.
func WithStderr(w io.Writer) Option {
	return func(c *Coordinator) {
		if w != nil {
			c.stderr = w
		}
	}
}

// WithSignalChannel allows providing a custom signal channel for tests.
func WithSignalChannel(ch chan os.Signal) Option {
	return func(c *Coordinator) {
		if ch != nil {
			c.sigChan = ch
			c.customSigChan = true
		}
	}
}
