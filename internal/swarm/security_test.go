package swarm

import (
	"context"
	"strings"
	"testing"

	"forcefield/internal/task"
)

func TestSecurity_WorkerIDValidation(t *testing.T) {
	dir := t.TempDir()
	taskStore := task.NewStore(dir)
	swarmStore := NewStore(taskStore)
	ctx := context.Background()

	projectID := "proj-sec-test"
	pt := task.NewTaskWithID(projectID, "Security Project", "Test Validation")
	pt.Steps = []task.PlanStep{
		{ID: "step-1", Title: "Step 1", Status: task.StepReady},
	}
	state := NewSwarmState(projectID, 3)
	if err := swarmStore.CreateProject(ctx, pt, state); err != nil {
		t.Fatalf("create project: %v", err)
	}

	invalidWorkerIDs := []string{
		"",
		" ",
		"   ",
		"../escaped",
		`..\escaped`,
		"../../etc/passwd",
		`..\..\Windows\System32`,
		"worker/nested",
		`worker\nested`,
		"worker:colon",
		".hidden",
		"worker..dots",
		"invalid space",
		"null\x00byte",
	}

	for _, invalidID := range invalidWorkerIDs {
		t.Run("Heartbeat_"+invalidID, func(t *testing.T) {
			err := swarmStore.Heartbeat(ctx, projectID, invalidID)
			if err == nil {
				t.Errorf("Heartbeat accepted invalid worker ID %q", invalidID)
			}
		})

		t.Run("ClaimStep_"+invalidID, func(t *testing.T) {
			_, _, _, err := swarmStore.ClaimStep(ctx, projectID, "step-1", invalidID, "coding")
			if err == nil {
				t.Errorf("ClaimStep accepted invalid worker ID %q", invalidID)
			}
		})
	}

	invalidStepIDs := []string{
		"",
		" ",
		"../escaped",
		`..\escaped`,
		"step/slash",
		`step\backslash`,
		"step:colon",
	}

	for _, invalidStep := range invalidStepIDs {
		t.Run("ClaimStep_StepID_"+invalidStep, func(t *testing.T) {
			_, _, _, err := swarmStore.ClaimStep(ctx, projectID, invalidStep, "valid-worker", "coding")
			if err == nil {
				t.Errorf("ClaimStep accepted invalid step ID %q", invalidStep)
			}
		})
	}
}

func TestSecurity_HeartbeatTraversalPrevention(t *testing.T) {
	dir := t.TempDir()
	taskStore := task.NewStore(dir)
	swarmStore := NewStore(taskStore)
	ctx := context.Background()

	maliciousWorker := "../../outside"
	err := swarmStore.Heartbeat(ctx, "valid-proj", maliciousWorker)
	if err == nil {
		t.Fatal("expected traversal worker ID to be rejected")
	}
	if !strings.Contains(err.Error(), "invalid worker id") {
		t.Errorf("expected 'invalid worker id' error, got %v", err)
	}
}
