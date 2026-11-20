package swarm

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"forcefield/internal/providers"
	"forcefield/internal/recovery"
	"forcefield/internal/runtime"
	"forcefield/internal/task"
)

func TestSwarm_ParallelExecutionOfDisjointSteps(t *testing.T) {
	wsDir := filepath.Join(t.TempDir(), "workspace")
	if err := os.MkdirAll(wsDir, 0755); err != nil {
		t.Fatal(err)
	}

	swarmStore, _, cleanup := setupTestSwarmStore(t)
	defer cleanup()

	var activeCount int64
	var maxActiveObserved int64

	runtimeFactory := func(agentType string) (*runtime.Runtime, error) {
		current := atomic.AddInt64(&activeCount, 1)
		defer atomic.AddInt64(&activeCount, -1)

		for {
			observed := atomic.LoadInt64(&maxActiveObserved)
			if current <= observed || atomic.CompareAndSwapInt64(&maxActiveObserved, observed, current) {
				break
			}
		}

		time.Sleep(50 * time.Millisecond) // Simulate work

		p := &mockScriptedProvider{
			events: []providers.StreamEvent{
				{Text: "done"},
			},
		}
		return runtime.NewTestRuntime(p), nil
	}

	cfg := DefaultConfig()
	cfg.MaxConcurrency = 3
	orch := NewOrchestrator(swarmStore, wsDir, runtimeFactory, cfg)

	// Step 1 and Step 2 are both ready and have disjoint targets -> run in parallel!
	// Step 3 depends on Step 1 and Step 2.
	steps := []task.PlanStep{
		{
			ID:            "step-1",
			Title:         "Build API Component",
			Intent:        task.IntentImplementation,
			Status:        task.StepReady,
			AssignedAgent: "coding",
			TargetFiles:   []string{"pkg/api/server.go"},
			MaxRetries:    2,
		},
		{
			ID:            "step-2",
			Title:         "Build Auth Component",
			Intent:        task.IntentImplementation,
			Status:        task.StepReady,
			AssignedAgent: "coding",
			TargetFiles:   []string{"pkg/auth/token.go"},
			MaxRetries:    2,
		},
		{
			ID:            "step-3",
			Title:         "Integration Verification",
			Intent:        task.IntentVerification,
			Status:        task.StepPending,
			Dependencies:  []string{"step-1", "step-2"},
			AssignedAgent: "devops",
			MaxRetries:    2,
		},
	}

	pt, _, err := orch.CreateProject(context.Background(), "swarm-parallel", "Parallel Build", "Parallel Build Objective", steps)
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	exitCode, err := orch.Run(ctx, pt.ID)
	if err != nil {
		t.Fatalf("orch.Run: %v", err)
	}
	if exitCode != recovery.ExitOK {
		t.Fatalf("exit code = %d, want ExitOK (0)", exitCode)
	}

	// Verify that at least 2 workers ran concurrently in parallel!
	observed := atomic.LoadInt64(&maxActiveObserved)
	if observed < 2 {
		t.Errorf("max active concurrent workers = %d, want >= 2", observed)
	}

	finalTask, err := swarmStore.taskStore.Load(pt.ID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}
	if finalTask.Status != task.TaskComplete {
		t.Errorf("final task status = %v, want TaskComplete", finalTask.Status)
	}
}
