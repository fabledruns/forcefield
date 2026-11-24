package swarm

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"forcefield/internal/task"
)

func TestSwarmConfig_Validate_Default(t *testing.T) {
	cfg := DefaultConfig()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("DefaultConfig should be valid: %v", err)
	}
}

func TestSwarmConfig_Validate_Bounds(t *testing.T) {
	tests := []struct {
		name    string
		modify  func(*SwarmConfig)
		wantErr bool
	}{
		{
			name: "zero concurrency",
			modify: func(c *SwarmConfig) {
				c.MaxConcurrency = 0
			},
			wantErr: true,
		},
		{
			name: "concurrency too high",
			modify: func(c *SwarmConfig) {
				c.MaxConcurrency = 33
			},
			wantErr: true,
		},
		{
			name: "interval too low",
			modify: func(c *SwarmConfig) {
				c.HeartbeatInterval = 500 * time.Millisecond
			},
			wantErr: true,
		},
		{
			name: "interval too high",
			modify: func(c *SwarmConfig) {
				c.HeartbeatInterval = 65 * time.Second
			},
			wantErr: true,
		},
		{
			name: "timeout too low for interval",
			modify: func(c *SwarmConfig) {
				c.HeartbeatInterval = 5 * time.Second
				c.HeartbeatTimeout = 20 * time.Second // < 5 * 5s = 25s
			},
			wantErr: true,
		},
		{
			name: "timeout below 15s floor",
			modify: func(c *SwarmConfig) {
				c.HeartbeatInterval = 1 * time.Second
				c.HeartbeatTimeout = 10 * time.Second // < 15s
			},
			wantErr: true,
		},
		{
			name: "timeout over 24h",
			modify: func(c *SwarmConfig) {
				c.HeartbeatTimeout = 25 * time.Hour
			},
			wantErr: true,
		},
		{
			name: "valid custom configuration",
			modify: func(c *SwarmConfig) {
				c.MaxConcurrency = 8
				c.HeartbeatInterval = 3 * time.Second
				c.HeartbeatTimeout = 30 * time.Second
			},
			wantErr: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultConfig()
			tc.modify(&cfg)
			err := cfg.Validate()
			if (err != nil) != tc.wantErr {
				t.Errorf("Validate() error = %v, wantErr = %v", err, tc.wantErr)
			}
		})
	}
}

func TestHeartbeat_AtomicWrite(t *testing.T) {
	dir := t.TempDir()
	taskStore := setupRepairTestStoreDirect(t, dir)
	store := NewStore(taskStore)

	projectID := "test-hb-atomic"
	workerID := "worker-1"

	// Write heartbeat
	if err := store.Heartbeat(context.Background(), projectID, workerID); err != nil {
		t.Fatalf("Heartbeat failed: %v", err)
	}

	// Verify no stray .tmp-* files remain
	tmpMatches, err := filepathGlob(dir, projectID+".*.hb.tmp-*")
	if err != nil {
		t.Fatalf("glob temp hb: %v", err)
	}
	if len(tmpMatches) != 0 {
		t.Errorf("expected 0 leftover temp heartbeat files, found: %v", tmpMatches)
	}

	// Load swarm should successfully pick up the heartbeat
	state := NewSwarmState(projectID, 2)
	state.Workers[workerID] = WorkerRecord{
		WorkerID:      workerID,
		LastHeartbeat: time.Now().Add(-10 * time.Minute),
	}
	if err := store.SaveSwarm(state); err != nil {
		t.Fatalf("save swarm: %v", err)
	}

	loadedState, err := store.LoadSwarm(projectID)
	if err != nil {
		t.Fatalf("load swarm: %v", err)
	}

	w := loadedState.Workers[workerID]
	if time.Since(w.LastHeartbeat) > 5*time.Second {
		t.Errorf("expected fresh heartbeat merged into worker, got age: %v", time.Since(w.LastHeartbeat))
	}
}

func setupRepairTestStoreDirect(t *testing.T, dir string) *task.Store {
	t.Helper()
	return task.NewStore(dir)
}

func filepathGlob(dir, pattern string) ([]string, error) {
	return filepath.Glob(filepath.Join(dir, pattern))
}
