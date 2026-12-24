package worker

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"forcefield/internal/process"
)

const (
	// DefaultStderrCap is the maximum number of trailing stderr bytes retained per worker.
	DefaultStderrCap = 64 * 1024
	// DefaultShutdownGrace is the default grace window for graceful worker shutdown.
	DefaultShutdownGrace = 5 * time.Second
)

// LaunchConfig configures spawning a standalone worker subprocess.
type LaunchConfig struct {
	BinaryPath      string
	Args            []string
	Env             []string
	Dir             string
	StderrLimit     int
	ShutdownGrace   time.Duration
	ParentBootNonce string
}

// ManagedWorker owns a running worker subprocess, its typed IPC client,
// process-tree tracking release handle, and bounded stderr capture.
type ManagedWorker struct {
	Cmd    *exec.Cmd
	Client *Client

	stderr      *boundedBuffer
	release     process.ReleaseFunc
	grace       time.Duration
	waitOnce    sync.Once
	waitErr     error
	done        chan struct{}
	shutdownMu  sync.Mutex
	shuttingOut bool
}

// allowedWorkerEnvKeys lists the baseline OS and Forcefield runtime variables
// safe to pass through to worker subprocesses. Keys are stored uppercased for
// case-insensitive matching across Windows and POSIX platforms.
var allowedWorkerEnvKeys = map[string]struct{}{
	"PATH":              {},
	"HOME":              {},
	"USERPROFILE":       {},
	"APPDATA":           {},
	"LOCALAPPDATA":      {},
	"TEMP":              {},
	"TMP":               {},
	"TMPDIR":            {},
	"SYSTEMROOT":        {},
	"SYSTEMDRIVE":       {},
	"WINDIR":            {},
	"COMSPEC":           {},
	"PATHEXT":           {},
	"LANG":              {},
	"LC_ALL":            {},
	"LC_CTYPE":          {},
	"TERM":              {},
	"SSL_CERT_FILE":     {},
	"SSL_CERT_DIR":      {},
	"FORCEFIELD_CONFIG": {},
	"FORCEFIELD_DIR":    {},
	"FORCEFIELD_HOME":   {},
	"OLLAMA_HOST":       {},
	"LEMONADE_BASE_URL": {},
	"GOPATH":            {},
	"GOMODCACHE":        {},
	"GOCACHE":           {},
	"XDG_CONFIG_HOME":   {},
	"XDG_CACHE_HOME":    {},
	"XDG_DATA_HOME":     {},
}

// BuildWorkerEnv returns a filtered environment slice keeping only safe
// baseline OS and Forcefield variables from base plus any explicitly supplied
// extra KEY=VALUE entries. Arbitrary secrets (*_API_KEY, *_TOKEN, *_SECRET,
// AWS_*, GITHUB_TOKEN, etc.) are never inherited.
func BuildWorkerEnv(base []string, extra ...string) []string {
	out := make([]string, 0, len(allowedWorkerEnvKeys)+len(extra))
	for _, entry := range base {
		k, _, ok := strings.Cut(entry, "=")
		if !ok || k == "" {
			continue
		}
		if _, allowed := allowedWorkerEnvKeys[strings.ToUpper(k)]; allowed {
			out = append(out, entry)
		}
	}
	for _, entry := range extra {
		if entry != "" {
			out = append(out, entry)
		}
	}
	return out
}

// Launch spawns a worker subprocess using process.Configure -> process.Start ->
// process.Track, wires stdio pipes exclusively for typed NDJSON IPC, and starts
// bounded stderr draining.
func Launch(ctx context.Context, cfg LaunchConfig) (*ManagedWorker, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}

	binary := cfg.BinaryPath
	if binary == "" {
		exe, err := os.Executable()
		if err != nil {
			return nil, fmt.Errorf("worker launcher: resolve executable: %w", err)
		}
		binary = exe
	}
	args := cfg.Args
	if len(args) == 0 {
		args = []string{"worker", "--stdio"}
	}
	stderrLimit := cfg.StderrLimit
	if stderrLimit <= 0 {
		stderrLimit = DefaultStderrCap
	}
	grace := cfg.ShutdownGrace
	if grace <= 0 {
		grace = DefaultShutdownGrace
	}

	cmd := exec.Command(binary, args...)
	if cfg.Dir != "" {
		cmd.Dir = cfg.Dir
	}
	if cfg.Env != nil {
		cmd.Env = cfg.Env
	} else {
		cmd.Env = BuildWorkerEnv(os.Environ())
	}

	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("worker launcher: stdin pipe: %w", err)
	}
	// Use os.Pipe directly instead of cmd.StdoutPipe so cmd.Wait() does not
	// close the read end out from under Client.readLoop while final frames
	// (e.g. MsgShutdownAck) are still being drained.
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		_ = stdinPipe.Close()
		return nil, fmt.Errorf("worker launcher: stdout pipe: %w", err)
	}
	cmd.Stdout = stdoutW
	stderrBuf := newBoundedBuffer(stderrLimit)
	cmd.Stderr = stderrBuf

	process.Configure(cmd)
	if err := process.Start(cmd); err != nil {
		_ = stdinPipe.Close()
		_ = stdoutW.Close()
		_ = stdoutR.Close()
		return nil, fmt.Errorf("worker launcher: start %q: %w", binary, err)
	}
	_ = stdoutW.Close()
	release := process.Track(cmd)

	client, err := NewClient(ClientConfig{
		Reader:          stdoutR,
		Writer:          stdinPipe,
		ExpectedPID:     cmd.Process.Pid,
		ParentBootNonce: cfg.ParentBootNonce,
	})
	if err != nil {
		_ = stdinPipe.Close()
		_ = stdoutR.Close()
		_ = process.Kill(cmd)
		_ = cmd.Wait()
		release()
		return nil, fmt.Errorf("worker launcher: create client: %w", err)
	}

	mw := &ManagedWorker{
		Cmd:     cmd,
		Client:  client,
		stderr:  stderrBuf,
		release: release,
		grace:   grace,
		done:    make(chan struct{}),
	}
	go func() {
		_ = mw.Wait()
	}()
	return mw, nil
}

// PID returns the spawned worker process ID, or 0 if unavailable.
func (m *ManagedWorker) PID() int {
	if m == nil || m.Cmd == nil || m.Cmd.Process == nil {
		return 0
	}
	return m.Cmd.Process.Pid
}

// Stderr returns the captured trailing stderr diagnostics (bounded by StderrLimit).
func (m *ManagedWorker) Stderr() string {
	if m == nil || m.stderr == nil {
		return ""
	}
	return m.stderr.String()
}

// Done returns a channel closed once the child has exited, stderr has drained,
// and process.ReleaseFunc has been invoked.
func (m *ManagedWorker) Done() <-chan struct{} {
	return m.done
}

// Wait waits for the child process to exit, drains stderr, and releases process
// tracking. Safe to call multiple times concurrently.
func (m *ManagedWorker) Wait() error {
	m.waitOnce.Do(func() {
		m.waitErr = m.Cmd.Wait()
		m.release()
		close(m.done)
	})
	return m.waitErr
}

// Shutdown executes the ordered teardown sequence:
//  1. Send MsgShutdown with bounded grace timeout.
//  2. Close stdin/stdout client streams.
//  3. Wait for child exit up to the grace timeout.
//  4. On timeout or error, call process.Kill and wait for exit.
//  5. Ensure process tracking release() has executed via Wait().
func (m *ManagedWorker) Shutdown(ctx context.Context, reason string) error {
	if m == nil {
		return nil
	}
	m.shutdownMu.Lock()
	if m.shuttingOut {
		m.shutdownMu.Unlock()
		<-m.done
		return m.waitErr
	}
	m.shuttingOut = true
	m.shutdownMu.Unlock()

	if ctx == nil {
		ctx = context.Background()
	}
	graceCtx := ctx
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		graceCtx, cancel = context.WithTimeout(ctx, m.grace)
		defer cancel()
	}

	var shutdownErr error
	select {
	case <-m.done:
		_ = m.Client.Close()
		return m.waitErr
	default:
	}

	if _, err := m.Client.Shutdown(graceCtx, reason); err != nil {
		shutdownErr = err
	}
	// If Shutdown failed or graceCtx expired, kill the child and wait for it to
	// exit BEFORE closing the client streams. Otherwise Client.Close() can block
	// indefinitely in <-readDone on a hung child holding stdoutW open (notably
	// with synchronous os.Pipe() on Windows).
	if shutdownErr != nil || graceCtx.Err() != nil {
		killErr := process.Kill(m.Cmd)
		<-m.done
		_ = m.Client.Close()
		if killErr != nil {
			return fmt.Errorf("worker shutdown forced kill: %w", killErr)
		}
		if shutdownErr != nil {
			return fmt.Errorf("worker shutdown timed out (%v): killed", shutdownErr)
		}
		return fmt.Errorf("worker shutdown timed out: killed")
	}
	// Always wait for the child process to exit (killing it on grace timeout)
	// BEFORE closing client streams. Otherwise Client.Close() can block
	// indefinitely in <-readDone on a child holding stdoutW open (notably with
	// synchronous os.Pipe() on Windows).
	select {
	case <-m.done:
		_ = m.Client.Close()
		return m.waitErr
	case <-graceCtx.Done():
		killErr := process.Kill(m.Cmd)
		<-m.done
		_ = m.Client.Close()
		if killErr != nil {
			return fmt.Errorf("worker shutdown forced kill: %w", killErr)
		}
		return fmt.Errorf("worker shutdown timed out: killed")
	}
}

// boundedBuffer keeps the last cap bytes written to it, never growing unbounded
// and never blocking writers.
type boundedBuffer struct {
	mu  sync.Mutex
	cap int
	buf []byte
}

func newBoundedBuffer(cap int) *boundedBuffer {
	if cap <= 0 {
		cap = DefaultStderrCap
	}
	return &boundedBuffer{cap: cap}
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if len(p) >= b.cap {
		b.buf = append(b.buf[:0], p[len(p)-b.cap:]...)
		b.trimLeadingUTF8Continuation()
		return len(p), nil
	}
	overflow := len(b.buf) + len(p) - b.cap
	if overflow > 0 {
		copy(b.buf, b.buf[overflow:])
		b.buf = b.buf[:len(b.buf)-overflow]
		b.trimLeadingUTF8Continuation()
	}
	b.buf = append(b.buf, p...)
	return len(p), nil
}

func (b *boundedBuffer) trimLeadingUTF8Continuation() {
	start := 0
	for start < len(b.buf) && !utf8.RuneStart(b.buf[start]) {
		start++
	}
	if start > 0 {
		copy(b.buf, b.buf[start:])
		b.buf = b.buf[:len(b.buf)-start]
	}
}

func (b *boundedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}
