package process

import (
	"io"
	"os/exec"
	"sync"
	"time"
)

// ProcessEntry records an active supervised subprocess.
type ProcessEntry struct {
	Cmd     *exec.Cmd
	Release ReleaseFunc
	Stdin   io.Closer
	Done    chan struct{}
}

// Supervisor provides thread-safe tracking, cooperative termination,
// and emergency killing across all runtime subprocesses.
type Supervisor struct {
	mu      sync.Mutex
	entries map[*exec.Cmd]*ProcessEntry
}

// NewSupervisor instantiates a new process tree supervisor.
func NewSupervisor() *Supervisor {
	return &Supervisor{
		entries: make(map[*exec.Cmd]*ProcessEntry),
	}
}

var defaultSupervisor = NewSupervisor()

// DefaultSupervisor returns the global default process supervisor.
func DefaultSupervisor() *Supervisor {
	return defaultSupervisor
}

// Track registers a started process and returns an idempotent deregister func.
// When cmd.Wait() returns, the deregister func removes the process from tracking.
func (s *Supervisor) Track(cmd *exec.Cmd, release ReleaseFunc, stdin io.Closer) func() {
	if s == nil || cmd == nil {
		return func() {}
	}
	done := make(chan struct{})
	entry := &ProcessEntry{
		Cmd:     cmd,
		Release: release,
		Stdin:   stdin,
		Done:    done,
	}

	s.mu.Lock()
	s.entries[cmd] = entry
	s.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			close(done)
			s.mu.Lock()
			delete(s.entries, cmd)
			s.mu.Unlock()
			if release != nil {
				release()
			}
		})
	}
}

// TerminateAll requests cooperative exit for all active subprocesses.
// Stdin (if any) is closed first to signal EOF on stdin-driven servers, followed by Terminate.
func (s *Supervisor) TerminateAll() {
	if s == nil {
		return
	}
	s.mu.Lock()
	entries := make([]*ProcessEntry, 0, len(s.entries))
	for _, e := range s.entries {
		entries = append(entries, e)
	}
	s.mu.Unlock()

	var wg sync.WaitGroup
	for _, e := range entries {
		wg.Add(1)
		go func(entry *ProcessEntry) {
			defer wg.Done()
			if entry.Stdin != nil {
				_ = entry.Stdin.Close()
			}
			_ = Terminate(entry.Cmd)
		}(e)
	}
	wg.Wait()
}

// KillAll forcefully terminates every active subprocess immediately.
func (s *Supervisor) KillAll() {
	if s == nil {
		return
	}
	s.mu.Lock()
	entries := make([]*ProcessEntry, 0, len(s.entries))
	for _, e := range s.entries {
		entries = append(entries, e)
	}
	s.mu.Unlock()

	var wg sync.WaitGroup
	for _, e := range entries {
		wg.Add(1)
		go func(entry *ProcessEntry) {
			defer wg.Done()
			_ = Kill(entry.Cmd)
			if entry.Release != nil {
				entry.Release()
			}
		}(e)
	}
	wg.Wait()
}

// WaitAll waits for all registered subprocesses to exit up to the specified timeout.
// Returns true if all processes exited, or false if the timeout expired.
func (s *Supervisor) WaitAll(timeout time.Duration) bool {
	if s == nil {
		return true
	}
	s.mu.Lock()
	dones := make([]<-chan struct{}, 0, len(s.entries))
	for _, e := range s.entries {
		dones = append(dones, e.Done)
	}
	s.mu.Unlock()

	if len(dones) == 0 {
		return true
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	for _, done := range dones {
		select {
		case <-done:
		case <-timer.C:
			return false
		}
	}
	return true
}

// Count returns the number of active tracked processes.
func (s *Supervisor) Count() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.entries)
}

// TrackProcess registers cmd with the default supervisor.
func TrackProcess(cmd *exec.Cmd, release ReleaseFunc, stdin io.Closer) func() {
	return defaultSupervisor.Track(cmd, release, stdin)
}

// TerminateAll requests cooperative termination for all processes tracked by DefaultSupervisor.
func TerminateAll() {
	defaultSupervisor.TerminateAll()
}

// KillAll forcefully kills all processes tracked by DefaultSupervisor.
func KillAll() {
	defaultSupervisor.KillAll()
}
