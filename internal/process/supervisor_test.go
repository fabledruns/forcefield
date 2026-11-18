package process

import (
	"os/exec"
	"sync"
	"testing"
	"time"
)

func TestSupervisor_TrackAndDeregister(t *testing.T) {
	sup := NewSupervisor()
	if count := sup.Count(); count != 0 {
		t.Fatalf("expected 0, got %d", count)
	}

	cmd := exec.Command("stub")
	var releaseCalled bool
	release := func() { releaseCalled = true }

	deregister := sup.Track(cmd, release, nil)
	if count := sup.Count(); count != 1 {
		t.Fatalf("expected 1, got %d", count)
	}

	deregister()
	if count := sup.Count(); count != 0 {
		t.Fatalf("expected 0 after deregister, got %d", count)
	}

	if !releaseCalled {
		t.Fatal("expected release func to be called upon deregister")
	}

	// Idempotent deregister
	deregister()
}

func TestSupervisor_WaitAll_Timeout(t *testing.T) {
	sup := NewSupervisor()
	cmd := exec.Command("stub")

	deregister := sup.Track(cmd, nil, nil)
	defer deregister()

	// Wait with small timeout should expire
	ok := sup.WaitAll(10 * time.Millisecond)
	if ok {
		t.Fatal("expected WaitAll to return false on timeout")
	}

	// Deregister process
	deregister()

	// Wait with empty supervisor returns true immediately
	if !sup.WaitAll(10 * time.Millisecond) {
		t.Fatal("expected WaitAll to return true when all processes are reaped")
	}
}

func TestSupervisor_ConcurrentTrack(t *testing.T) {
	sup := NewSupervisor()
	const n = 50
	var wg sync.WaitGroup

	deregisters := make([]func(), n)
	for i := 0; i < n; i++ {
		cmd := exec.Command("stub")
		deregisters[i] = sup.Track(cmd, nil, nil)
	}

	if count := sup.Count(); count != n {
		t.Fatalf("expected %d, got %d", n, count)
	}

	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			deregisters[idx]()
		}(i)
	}
	wg.Wait()

	if count := sup.Count(); count != 0 {
		t.Fatalf("expected 0 after all deregistered, got %d", count)
	}
}
