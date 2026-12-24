package mcp

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"time"
)

// Close on a server that ignores stdin EOF must still return bounded:
// the stdin-EOF grace expires, escalation (Terminate then Kill) reaps
// it, and shutdown never hangs on a stubborn child. Started in the
// background like the tree tests because a non-serving helper never
// reports ready.
func TestHostCloseStubbornServerBounded(t *testing.T) {
	shrinkGrace(t)
	cfg := helperServerConfig(t, map[string]string{"MCP_HELPER_IGNORE_STDIN": "1"})
	cfg.TimeoutSeconds = 60
	h, _ := newTestHost(t, map[string]ServerConfig{"s": cfg})
	ch := make(chan error, 1)
	go func() { ch <- h.Start(context.Background()) }()
	waitForCondition(t, 10*time.Second, "server spawn", func() bool {
		return snapshotOf(h, "s").Started
	})
	start := time.Now()
	_ = h.Close()
	if elapsed := time.Since(start); elapsed > 30*time.Second {
		t.Fatalf("Close took %s on a stdin-ignoring server", elapsed)
	}
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatal("Start did not abort after Close")
	}
	if ss := snapshotOf(h, "s"); !ss.Exited {
		t.Errorf("stubborn server left unreaped: %+v", ss)
	}
}

// TestHostReapsWhenDescendantHoldsStderrOpen verifies that cmd.WaitDelay is
// set on spawned MCP server processes so a descendant inheriting the stderr
// pipe cannot keep cmd.Wait() / watch() / Close() blocked past
// hostTerminateWait after the direct child exits.
func TestHostReapsWhenDescendantHoldsStderrOpen(t *testing.T) {
	shrinkGrace(t)
	cfg := helperServerConfig(t, map[string]string{"MCP_HELPER_HOLD_STDERR": "1"})
	cfg.TimeoutSeconds = 10
	h, _ := newTestHost(t, map[string]ServerConfig{"s": cfg})

	start := time.Now()
	_ = h.Start(context.Background())
	waitForCondition(t, 3*time.Second, "server reaped", func() bool {
		return snapshotOf(h, "s").Exited
	})
	if err := h.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("reap+Close took %s; expected bounded return well under grandchild 5s sleep", elapsed)
	}
}

// TestServerStderrWriter_BoundedUnderConcurrentWrites verifies that
// serverStderrWriter never allows s.stderr len or cap to exceed maxStderrBytes
// across single oversized writes, overflowing writes, and concurrent writers.
func TestServerStderrWriter_BoundedUnderConcurrentWrites(t *testing.T) {
	s := &server{}
	w := serverStderrWriter{s: s}

	// Single oversized write larger than maxStderrBytes.
	big := bytes.Repeat([]byte("A"), maxStderrBytes+5000)
	copy(big[len(big)-4:], []byte("TAIL"))
	if n, err := w.Write(big); err != nil || n != len(big) {
		t.Fatalf("Write(big) = (%d, %v), want (%d, nil)", n, err, len(big))
	}
	s.stderrMu.Lock()
	if len(s.stderr) != maxStderrBytes || cap(s.stderr) > maxStderrBytes {
		t.Fatalf("after big write: len=%d cap=%d, want len=%d cap<=%d", len(s.stderr), cap(s.stderr), maxStderrBytes, maxStderrBytes)
	}
	if !bytes.HasSuffix(s.stderr, []byte("TAIL")) {
		t.Fatalf("after big write: tail = %q, want suffix TAIL", string(s.stderr[len(s.stderr)-4:]))
	}
	s.stderrMu.Unlock()

	// Pre-sized small buffer that overflows without reaching maxStderrBytes first.
	s2 := &server{stderr: make([]byte, maxStderrBytes-100)}
	w2 := serverStderrWriter{s: s2}
	overflow := bytes.Repeat([]byte("B"), 500)
	if n, err := w2.Write(overflow); err != nil || n != len(overflow) {
		t.Fatalf("Write(overflow) = (%d, %v), want (%d, nil)", n, err, len(overflow))
	}
	s2.stderrMu.Lock()
	if len(s2.stderr) != maxStderrBytes || cap(s2.stderr) > maxStderrBytes {
		t.Fatalf("after overflow write: len=%d cap=%d, want len=%d cap<=%d", len(s2.stderr), cap(s2.stderr), maxStderrBytes, maxStderrBytes)
	}
	s2.stderrMu.Unlock()

	// Concurrent writers of mixed sizes.
	s3 := &server{}
	w3 := serverStderrWriter{s: s3}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			payload := bytes.Repeat([]byte{'0' + byte(id)}, 4096)
			for j := 0; j < 32; j++ {
				if _, err := w3.Write(payload); err != nil {
					t.Errorf("concurrent write error: %v", err)
					return
				}
			}
			oversized := bytes.Repeat([]byte{'A' + byte(id)}, maxStderrBytes+123)
			if _, err := w3.Write(oversized); err != nil {
				t.Errorf("concurrent oversized write error: %v", err)
			}
		}(i)
	}
	wg.Wait()
	s3.stderrMu.Lock()
	if len(s3.stderr) > maxStderrBytes || cap(s3.stderr) > maxStderrBytes {
		t.Fatalf("after concurrent writes: len=%d cap=%d, want both <= %d", len(s3.stderr), cap(s3.stderr), maxStderrBytes)
	}
	s3.stderrMu.Unlock()
}
