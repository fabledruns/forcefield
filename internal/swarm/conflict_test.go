package swarm

import (
	"testing"

	"forcefield/internal/task"
)

func TestSwarm_TargetConflictDetection(t *testing.T) {
	cd := NewConflictDetector()

	stepA := task.PlanStep{
		ID:          "step-a",
		Intent:      task.IntentImplementation,
		TargetFiles: []string{"pkg/api/server.go", "pkg/api/handler.go"},
	}

	stepB := task.PlanStep{
		ID:          "step-b",
		Intent:      task.IntentImplementation,
		TargetFiles: []string{"pkg/api/server.go"}, // Conflicts on server.go
	}

	stepC := task.PlanStep{
		ID:          "step-c",
		Intent:      task.IntentImplementation,
		TargetFiles: []string{"pkg/auth/token.go"}, // Disjoint
	}

	if !cd.HasTargetConflict(stepA, stepB) {
		t.Error("expected conflict between stepA and stepB sharing server.go")
	}

	if cd.HasTargetConflict(stepA, stepC) {
		t.Error("stepA and stepC have disjoint targets; should not conflict")
	}

	// Hierarchical directory containment
	stepDir := task.PlanStep{
		ID:          "step-d",
		Intent:      task.IntentImplementation,
		TargetFiles: []string{"pkg/api"},
	}
	if !cd.HasTargetConflict(stepA, stepDir) {
		t.Error("expected conflict between stepA (pkg/api/server.go) and stepDir (pkg/api)")
	}
	if !cd.HasTargetConflict(stepDir, stepA) {
		t.Error("expected reverse conflict between stepDir (pkg/api) and stepA (pkg/api/server.go)")
	}

	// Root target "." conflicts with any file
	stepRoot := task.PlanStep{
		ID:          "step-root",
		Intent:      task.IntentImplementation,
		TargetFiles: []string{"."},
	}
	if !cd.HasTargetConflict(stepRoot, stepC) {
		t.Error("expected conflict between root '.' target and stepC (pkg/auth/token.go)")
	}

	// Case insensitivity
	stepCase := task.PlanStep{
		ID:          "step-case",
		Intent:      task.IntentImplementation,
		TargetFiles: []string{"PKG/AUTH/TOKEN.GO"},
	}
	if !cd.HasTargetConflict(stepC, stepCase) {
		t.Error("expected conflict between stepC and stepCase despite case differences")
	}
}

func TestSwarm_DynamicBootstrapRequiresExclusiveAccess(t *testing.T) {
	cd := NewConflictDetector()

	bootStep := task.PlanStep{
		ID:             "step-boot",
		Intent:         task.IntentImplementation,
		DynamicTargets: true,
		TargetFiles:    nil, // Undeclared target scope
	}

	declaredStep := task.PlanStep{
		ID:          "step-declared",
		Intent:      task.IntentImplementation,
		TargetFiles: []string{"foo.go"},
	}

	// An unbootstrapped dynamic step must conflict with any other declared writing step
	if !cd.HasTargetConflict(bootStep, declaredStep) {
		t.Error("dynamic bootstrap step with unknown targets must conflict with concurrent writers")
	}

	// Active targets present: dynamic step must report conflict
	activeTargets := map[string]struct{}{
		"foo.go": {},
	}
	if !cd.ConflictsWithActive(bootStep, activeTargets) {
		t.Error("dynamic bootstrap step must conflict when any active targets exist")
	}
}

func TestSwarm_FilterNonConflicting_DispatchesMaxDisjoint(t *testing.T) {
	cd := NewConflictDetector()

	steps := []task.PlanStep{
		{ID: "s1", Intent: task.IntentImplementation, TargetFiles: []string{"a.go"}},
		{ID: "s2", Intent: task.IntentImplementation, TargetFiles: []string{"a.go", "b.go"}}, // Conflicts with s1
		{ID: "s3", Intent: task.IntentImplementation, TargetFiles: []string{"c.go"}},         // Disjoint
		{ID: "s4", Intent: task.IntentImplementation, TargetFiles: []string{"d.go"}},         // Disjoint
	}

	activeTargets := map[string]struct{}{}
	selected := cd.FilterNonConflicting(steps, activeTargets, 3)

	// Must select s1, s3, s4 (skipping s2 because it conflicts with s1)
	if len(selected) != 3 {
		t.Fatalf("expected 3 non-conflicting steps selected, got %d", len(selected))
	}
	if selected[0].ID != "s1" || selected[1].ID != "s3" || selected[2].ID != "s4" {
		t.Errorf("unexpected selection order: %+v", selected)
	}
}
