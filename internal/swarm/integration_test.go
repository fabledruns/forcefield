package swarm

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"forcefield/internal/providers"
	"forcefield/internal/recovery"
	"forcefield/internal/runtime"
	"forcefield/internal/task"
	"forcefield/internal/tools"
)

type mockScriptedTool struct {
	name    string
	content string
}

func (m mockScriptedTool) Name() string        { return m.name }
func (m mockScriptedTool) Description() string { return m.name }
func (m mockScriptedTool) InputSchema() map[string]any {
	return map[string]any{"type": "object"}
}
func (m mockScriptedTool) Execute(_ context.Context, _ map[string]any) (tools.Result, error) {
	return tools.Result{Content: m.content, Tool: m.name, IsError: false}, nil
}

type mockScriptedProvider struct {
	events []providers.StreamEvent
}

func (p *mockScriptedProvider) StreamChat(_ context.Context, _ []providers.Message, _ []tools.Definition) (<-chan providers.StreamEvent, error) {
	ch := make(chan providers.StreamEvent, len(p.events)+1)
	for _, ev := range p.events {
		ch <- ev
	}
	ch <- providers.StreamEvent{Done: true}
	close(ch)
	return ch, nil
}

func TestSwarm_EndToEndOrchestration(t *testing.T) {
	wsDir := filepath.Join(t.TempDir(), "workspace")
	if err := os.MkdirAll(wsDir, 0755); err != nil {
		t.Fatal(err)
	}

	swarmStore, _, cleanup := setupTestSwarmStore(t)
	defer cleanup()

	// Provider returns completion response
	makeProvider := func(text string) providers.ModelProvider {
		return &mockScriptedProvider{
			events: []providers.StreamEvent{
				{Text: text},
			},
		}
	}

	// Runtime factory returns configured runtimes
	runtimeFactory := func(agentType string) (*runtime.Runtime, error) {
		p := makeProvider(agentType + " finished assigned work cleanly")
		rt := runtime.NewTestRuntime(p, mockScriptedTool{name: "read_file", content: "ok"})
		return rt, nil
	}

	cfg := DefaultConfig()
	cfg.MaxConcurrency = 2
	orch := NewOrchestrator(swarmStore, wsDir, runtimeFactory, cfg)

	// Step 1: Research
	// Step 2: Implementation (depends on step-1)
	// Step 3: Verification (depends on step-2)
	steps := []task.PlanStep{
		{
			ID:            "step-1",
			Title:         "System Architecture Research",
			Intent:        task.IntentResearch,
			Status:        task.StepReady,
			AssignedAgent: "research",
			MaxRetries:    2,
		},
		{
			ID:            "step-2",
			Title:         "Backend Implementation",
			Intent:        task.IntentImplementation,
			Status:        task.StepPending,
			Dependencies:  []string{"step-1"},
			AssignedAgent: "coding",
			TargetFiles:   []string{"main.go"},
			MaxRetries:    2,
		},
		{
			ID:            "step-3",
			Title:         "Integration Verification",
			Intent:        task.IntentVerification,
			Status:        task.StepPending,
			Dependencies:  []string{"step-2"},
			AssignedAgent: "devops",
			MaxRetries:    2,
		},
	}

	pt, sw, err := orch.CreateProject(context.Background(), "swarm-proj-e2e", "Build Microservice", "Build a microservice", steps)
	if err != nil {
		t.Fatalf("CreateProject failed: %v", err)
	}

	if pt.Status != task.TaskPending || sw.Status != SwarmPending {
		t.Errorf("initial status: task=%v, swarm=%v", pt.Status, sw.Status)
	}

	// Run Orchestrator with timeout context
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	exitCode, err := orch.Run(ctx, pt.ID)
	if err != nil {
		t.Fatalf("orch.Run failed: %v", err)
	}
	if exitCode != recovery.ExitOK {
		t.Fatalf("expected exit code ExitOK (0), got %d", exitCode)
	}

	// Verify terminal states
	finalTask, err := swarmStore.taskStore.Load(pt.ID)
	if err != nil {
		t.Fatalf("load final task: %v", err)
	}
	if finalTask.Status != task.TaskComplete {
		t.Errorf("final task status = %v, want TaskComplete", finalTask.Status)
	}

	finalSwarm, err := swarmStore.LoadSwarm(pt.ID)
	if err != nil {
		t.Fatalf("load final swarm: %v", err)
	}
	if finalSwarm.Status != SwarmComplete {
		t.Errorf("final swarm status = %v, want SwarmComplete", finalSwarm.Status)
	}

	// Verify all steps completed in DAG order
	for _, s := range finalTask.Steps {
		if s.Status != task.StepComplete {
			t.Errorf("step %s status = %v, want StepComplete", s.ID, s.Status)
		}
	}

	// Verify assignments ledger
	if len(finalSwarm.Assignments) != 3 {
		t.Errorf("expected 3 completed assignments, got %d", len(finalSwarm.Assignments))
	}
	for _, asgn := range finalSwarm.Assignments {
		if asgn.Status != AssignmentCompleted {
			t.Errorf("assignment %s status = %v, want completed", asgn.AssignmentID, asgn.Status)
		}
	}
}
