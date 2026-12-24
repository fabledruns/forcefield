package task_test

import (
	"errors"
	"testing"

	"forcefield/internal/task"
)

func TestValidateDAG_EmptyPlan(t *testing.T) {
	err := task.ValidateDAG(nil)
	if err != nil {
		t.Fatalf("expected nil error for nil plan, got: %v", err)
	}

	err = task.ValidateDAG([]task.PlanStep{})
	if err != nil {
		t.Fatalf("expected nil error for empty plan, got: %v", err)
	}
}

func TestValidateDAG_InvalidStepIDs(t *testing.T) {
	// Empty ID
	steps := []task.PlanStep{
		{ID: "  ", Title: "Blank ID"},
	}
	err := task.ValidateDAG(steps)
	if !errors.Is(err, task.ErrDAGInvalidStep) {
		t.Fatalf("expected ErrDAGInvalidStep for blank ID, got: %v", err)
	}

	// Duplicate ID
	steps = []task.PlanStep{
		{ID: "step-1", Title: "First"},
		{ID: "step-1", Title: "Duplicate"},
	}
	err = task.ValidateDAG(steps)
	if !errors.Is(err, task.ErrDAGInvalidStep) {
		t.Fatalf("expected ErrDAGInvalidStep for duplicate ID, got: %v", err)
	}
}

func TestValidateDAG_MissingDependency(t *testing.T) {
	steps := []task.PlanStep{
		{ID: "step-1", Title: "First", Dependencies: []string{"step-nonexistent"}},
	}
	err := task.ValidateDAG(steps)
	if !errors.Is(err, task.ErrDAGMissingDependency) {
		t.Fatalf("expected ErrDAGMissingDependency, got: %v", err)
	}
}

func TestValidateDAG_SelfDependency(t *testing.T) {
	steps := []task.PlanStep{
		{ID: "step-1", Title: "Self", Dependencies: []string{"step-1"}},
	}
	err := task.ValidateDAG(steps)
	if !errors.Is(err, task.ErrDAGSelfDependency) {
		t.Fatalf("expected ErrDAGSelfDependency, got: %v", err)
	}
}

func TestValidateDAG_Cycles(t *testing.T) {
	// 2-step cycle: A <-> B
	steps2 := []task.PlanStep{
		{ID: "step-a", Title: "A", Dependencies: []string{"step-b"}},
		{ID: "step-b", Title: "B", Dependencies: []string{"step-a"}},
	}
	err := task.ValidateDAG(steps2)
	if !errors.Is(err, task.ErrDAGCycle) {
		t.Fatalf("expected ErrDAGCycle for 2-step cycle, got: %v", err)
	}

	// 3-step cycle: A -> B -> C -> A
	steps3 := []task.PlanStep{
		{ID: "step-a", Title: "A", Dependencies: []string{"step-c"}},
		{ID: "step-b", Title: "B", Dependencies: []string{"step-a"}},
		{ID: "step-c", Title: "C", Dependencies: []string{"step-b"}},
	}
	err = task.ValidateDAG(steps3)
	if !errors.Is(err, task.ErrDAGCycle) {
		t.Fatalf("expected ErrDAGCycle for 3-step cycle, got: %v", err)
	}

	// Cycle inside a larger valid DAG: A -> B -> C -> D, where D -> B
	stepsLarger := []task.PlanStep{
		{ID: "step-root", Title: "Root"},
		{ID: "step-b", Title: "B", Dependencies: []string{"step-root", "step-d"}},
		{ID: "step-c", Title: "C", Dependencies: []string{"step-b"}},
		{ID: "step-d", Title: "D", Dependencies: []string{"step-c"}},
	}
	err = task.ValidateDAG(stepsLarger)
	if !errors.Is(err, task.ErrDAGCycle) {
		t.Fatalf("expected ErrDAGCycle for nested cycle, got: %v", err)
	}
}

func TestValidateDAG_ValidTopologies(t *testing.T) {
	// Diamond DAG: root -> (left, right) -> join
	diamond := []task.PlanStep{
		{ID: "root", Title: "Root"},
		{ID: "left", Title: "Left", Dependencies: []string{"root"}},
		{ID: "right", Title: "Right", Dependencies: []string{"root"}},
		{ID: "join", Title: "Join", Dependencies: []string{"left", "right"}},
	}
	if err := task.ValidateDAG(diamond); err != nil {
		t.Fatalf("expected valid diamond DAG, got: %v", err)
	}

	// Disconnected components
	disconnected := []task.PlanStep{
		{ID: "g1-a", Title: "Group 1 A"},
		{ID: "g1-b", Title: "Group 1 B", Dependencies: []string{"g1-a"}},
		{ID: "g2-a", Title: "Group 2 A"},
		{ID: "g2-b", Title: "Group 2 B", Dependencies: []string{"g2-a"}},
	}
	if err := task.ValidateDAG(disconnected); err != nil {
		t.Fatalf("expected valid disconnected DAG, got: %v", err)
	}
}

func TestComputePlanHash_Determinism(t *testing.T) {
	steps := []task.PlanStep{
		{ID: "step-1", Title: "Init", Intent: task.IntentResearch, Status: task.StepComplete},
		{ID: "step-2", Title: "Build", Intent: task.IntentImplementation, Status: task.StepPending, Dependencies: []string{"step-1"}},
	}

	h1 := task.ComputePlanHash(steps)
	h2 := task.ComputePlanHash(steps)
	if h1 == "" || h1 != h2 {
		t.Fatalf("expected consistent hash, got %q vs %q", h1, h2)
	}

	// Modify a field -> hash must change
	stepsModified := []task.PlanStep{
		{ID: "step-1", Title: "Init", Intent: task.IntentResearch, Status: task.StepComplete},
		{ID: "step-2", Title: "Build", Intent: task.IntentImplementation, Status: task.StepReady, Dependencies: []string{"step-1"}},
	}
	h3 := task.ComputePlanHash(stepsModified)
	if h3 == h1 {
		t.Fatalf("expected different hash after status change, got identical: %q", h3)
	}
}

func TestRecalculateStepReadiness(t *testing.T) {
	steps := []task.PlanStep{
		{ID: "s1", Title: "Step 1", Status: task.StepPending},
		{ID: "s2", Title: "Step 2", Status: task.StepPending, Dependencies: []string{"s1"}},
		{ID: "s3", Title: "Step 3", Status: task.StepPending, Dependencies: []string{"s1"}},
		{ID: "s4", Title: "Step 4", Status: task.StepPending, Dependencies: []string{"s2", "s3"}},
	}

	// 1. Initial recalculation: s1 has no dependencies -> becomes StepReady
	updated, err := task.RecalculateStepReadiness(steps)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if updated[0].Status != task.StepReady {
		t.Fatalf("s1 expected StepReady, got: %s", updated[0].Status)
	}
	if updated[1].Status != task.StepPending {
		t.Fatalf("s2 expected StepPending, got: %s", updated[1].Status)
	}

	// 2. Mark s1 as StepComplete
	updated[0].Status = task.StepComplete
	updated, err = task.RecalculateStepReadiness(updated)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if updated[1].Status != task.StepReady {
		t.Fatalf("s2 expected StepReady after s1 complete, got: %s", updated[1].Status)
	}
	if updated[2].Status != task.StepReady {
		t.Fatalf("s3 expected StepReady after s1 complete, got: %s", updated[2].Status)
	}
	if updated[3].Status != task.StepPending {
		t.Fatalf("s4 expected StepPending (waiting for s2, s3), got: %s", updated[3].Status)
	}

	// 3. Mark s2 Complete, s3 Skipped -> s4 should become StepReady
	updated[1].Status = task.StepComplete
	updated[2].Status = task.StepSkipped
	updated, err = task.RecalculateStepReadiness(updated)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if updated[3].Status != task.StepReady {
		t.Fatalf("s4 expected StepReady after s2 complete and s3 skipped, got: %s", updated[3].Status)
	}

	// 4. Revert: if s2 is tainted, s4 (which was StepReady) must revert to StepPending
	updated[1].Status = task.StepTainted
	updated, err = task.RecalculateStepReadiness(updated)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if updated[3].Status != task.StepPending {
		t.Fatalf("s4 expected StepPending after s2 tainted, got: %s", updated[3].Status)
	}
}

func TestPropagateTaint(t *testing.T) {
	// Topology:
	// A -> B -> C -> D
	// E -> F (unrelated)
	steps := []task.PlanStep{
		{ID: "A", Title: "A", Status: task.StepComplete},
		{ID: "B", Title: "B", Status: task.StepComplete, Dependencies: []string{"A"}},
		{ID: "C", Title: "C", Status: task.StepComplete, Dependencies: []string{"B"}},
		{ID: "D", Title: "D", Status: task.StepReady, Dependencies: []string{"C"}},
		{ID: "E", Title: "E", Status: task.StepComplete},
		{ID: "F", Title: "F", Status: task.StepComplete, Dependencies: []string{"E"}},
	}

	updated, taintedIDs := task.PropagateTaint(steps, "A", "target file modified")

	// B and C were complete -> must be tainted
	expectedTainted := []string{"B", "C"}
	if len(taintedIDs) != len(expectedTainted) {
		t.Fatalf("expected tainted IDs %v, got: %v", expectedTainted, taintedIDs)
	}
	for i, id := range expectedTainted {
		if taintedIDs[i] != id {
			t.Errorf("expected tainted [%d]=%s, got %s", i, id, taintedIDs[i])
		}
	}

	stepMap := make(map[string]task.PlanStep)
	for _, s := range updated {
		stepMap[s.ID] = s
	}

	if stepMap["B"].Status != task.StepTainted || stepMap["B"].TaintReason != "target file modified" {
		t.Errorf("step B status/reason incorrect: status=%s, reason=%s", stepMap["B"].Status, stepMap["B"].TaintReason)
	}
	if stepMap["C"].Status != task.StepTainted || stepMap["C"].TaintReason != "target file modified" {
		t.Errorf("step C status/reason incorrect: status=%s, reason=%s", stepMap["C"].Status, stepMap["C"].TaintReason)
	}
	// D was StepReady -> should revert to StepPending
	if stepMap["D"].Status != task.StepPending {
		t.Errorf("step D expected StepPending, got: %s", stepMap["D"].Status)
	}
	// E and F must remain untouched
	if stepMap["E"].Status != task.StepComplete || stepMap["F"].Status != task.StepComplete {
		t.Errorf("unrelated steps E/F mutated: E=%s, F=%s", stepMap["E"].Status, stepMap["F"].Status)
	}
}

func TestIsDAGComplete(t *testing.T) {
	// Empty steps
	complete, inc := task.IsDAGComplete(nil)
	if complete || inc != nil {
		t.Fatalf("expected false, nil for empty plan, got: %v, %v", complete, inc)
	}

	// Mixed statuses
	steps := []task.PlanStep{
		{ID: "s1", Status: task.StepComplete},
		{ID: "s2", Status: task.StepPending},
		{ID: "s3", Status: task.StepTainted},
	}
	complete, inc = task.IsDAGComplete(steps)
	if complete {
		t.Fatalf("expected incomplete DAG")
	}
	if len(inc) != 2 || inc[0] != "s2" || inc[1] != "s3" {
		t.Fatalf("expected incomplete IDs [s2, s3], got: %v", inc)
	}

	// All complete / skipped
	stepsAllDone := []task.PlanStep{
		{ID: "s1", Status: task.StepComplete},
		{ID: "s2", Status: task.StepSkipped},
	}
	complete, inc = task.IsDAGComplete(stepsAllDone)
	if !complete || len(inc) != 0 {
		t.Fatalf("expected complete DAG, got: %v, %v", complete, inc)
	}
}

func TestFindNextReadyStep(t *testing.T) {
	steps := []task.PlanStep{
		{ID: "s1", Status: task.StepComplete},
		{ID: "s2", Status: task.StepPending},
		{ID: "s3", Status: task.StepReady},
		{ID: "s4", Status: task.StepReady},
	}

	ready := task.FindNextReadyStep(steps)
	if ready == nil || ready.ID != "s3" {
		t.Fatalf("expected s3 to be first ready step, got: %v", ready)
	}

	noneReady := []task.PlanStep{
		{ID: "s1", Status: task.StepComplete},
		{ID: "s2", Status: task.StepPending},
	}
	if ready := task.FindNextReadyStep(noneReady); ready != nil {
		t.Fatalf("expected nil ready step, got: %v", ready)
	}
}

func TestGetDownstreamStepIDs(t *testing.T) {
	steps := []task.PlanStep{
		{ID: "s1", Title: "1"},
		{ID: "s2", Title: "2", Dependencies: []string{"s1"}},
		{ID: "s3", Title: "3", Dependencies: []string{"s1"}},
		{ID: "s4", Title: "4", Dependencies: []string{"s2", "s3"}},
		{ID: "s5", Title: "5"}, // isolated
	}

	downstream := task.GetDownstreamStepIDs(steps, "s1")
	expected := []string{"s2", "s3", "s4"}
	if len(downstream) != len(expected) {
		t.Fatalf("expected %v, got %v", expected, downstream)
	}
	for i := range expected {
		if downstream[i] != expected[i] {
			t.Errorf("[%d] expected %s, got %s", i, expected[i], downstream[i])
		}
	}

	downstreamS2 := task.GetDownstreamStepIDs(steps, "s2")
	if len(downstreamS2) != 1 || downstreamS2[0] != "s4" {
		t.Fatalf("expected [s4], got: %v", downstreamS2)
	}

	downstreamIsolated := task.GetDownstreamStepIDs(steps, "s5")
	if len(downstreamIsolated) != 0 {
		t.Fatalf("expected empty downstream for s5, got: %v", downstreamIsolated)
	}
}
