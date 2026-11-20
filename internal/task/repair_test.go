package task_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"forcefield/internal/task"
)

func TestEvaluateRepairStrategy_IntentSwitching(t *testing.T) {
	tk := task.NewTask("Test Task", "Objective")
	tk.Steps = []task.PlanStep{
		{
			ID:     "step-1",
			Title:  "Implement Feature",
			Intent: task.IntentImplementation,
			Status: task.StepRunning,
		},
	}

	diag := task.StepFailureDiagnosis{
		StepID:          "step-1",
		Category:        task.FailureVerification,
		RootCause:       "1 test failed: assertion failed",
		FailingTests:    1,
		FailedAssertion: "expected true got false",
	}

	decision := task.EvaluateRepairStrategy(diag, tk)
	if decision.Strategy != task.StrategySwitchToDebug {
		t.Fatalf("expected StrategySwitchToDebug, got: %s", decision.Strategy)
	}
	if decision.FailedStepID != "step-1" {
		t.Fatalf("expected FailedStepID = step-1, got: %s", decision.FailedStepID)
	}
}

func TestEvaluateRepairStrategy_DebugStepFailureInsertsStep(t *testing.T) {
	tk := task.NewTask("Test Task", "Objective")
	tk.Steps = []task.PlanStep{
		{
			ID:     "step-1",
			Title:  "Debug Feature",
			Intent: task.IntentDebugging,
			Status: task.StepRunning,
		},
	}

	diag := task.StepFailureDiagnosis{
		StepID:       "step-1",
		Category:     task.FailureVerification,
		RootCause:    "assertion failed repeatedly",
		FailingTests: 1,
	}

	decision := task.EvaluateRepairStrategy(diag, tk)
	if decision.Strategy != task.StrategyInsertStep {
		t.Fatalf("expected StrategyInsertStep when debugging fails, got: %s", decision.Strategy)
	}
}

func TestEvaluateRepairStrategy_AntiLoopProtection(t *testing.T) {
	tk := task.NewTask("Test Task", "Objective")
	tk.Steps = []task.PlanStep{
		{
			ID:     "step-1",
			Title:  "Implement",
			Intent: task.IntentImplementation,
			Status: task.StepRunning,
		},
	}

	diag := task.StepFailureDiagnosis{
		StepID:    "step-1",
		Category:  task.FailureVerification,
		RootCause: "repeated error",
	}

	fp := task.ComputeRepairFingerprint("step-1", task.StrategySwitchToDebug, "repeated error")

	// Pre-populate repair history with 3 identical decisions
	tk.RepairHistory = []task.RepairDecision{
		{Fingerprint: fp, DecidedAt: time.Now()},
		{Fingerprint: fp, DecidedAt: time.Now()},
		{Fingerprint: fp, DecidedAt: time.Now()},
	}

	decision := task.EvaluateRepairStrategy(diag, tk)
	// Should escalate to human because of loop detection
	if decision.Strategy != task.StrategyEscalateHuman {
		t.Fatalf("expected StrategyEscalateHuman after 3 identical repairs, got: %s", decision.Strategy)
	}
}

func TestApplyPlanRepair_SwitchToDebug(t *testing.T) {
	tk := task.NewTask("Test Task", "Objective")
	tk.Steps = []task.PlanStep{
		{
			ID:     "step-1",
			Title:  "Feature Implementation",
			Intent: task.IntentImplementation,
			Status: task.StepRunning,
			Progress: &task.StepProgress{
				StallStreak: 4,
			},
		},
		{
			ID:           "step-2",
			Title:        "Verify",
			Intent:       task.IntentVerification,
			Status:       task.StepPending,
			Dependencies: []string{"step-1"},
		},
	}

	decision := task.RepairDecision{
		ID:           "repair-1",
		TaskID:       tk.ID,
		FailedStepID: "step-1",
		Strategy:     task.StrategySwitchToDebug,
		Reason:       "test assertion failed",
	}

	repaired, err := task.ApplyPlanRepair(tk, decision, nil)
	if err != nil {
		t.Fatalf("unexpected repair error: %v", err)
	}

	step1, _ := task.FindStepByID(repaired.Steps, "step-1")
	if step1.Intent != task.IntentDebugging {
		t.Fatalf("expected IntentDebugging, got: %s", step1.Intent)
	}
	if step1.Status != task.StepReady {
		t.Fatalf("expected StepReady, got: %s", step1.Status)
	}
	if step1.Progress.StallStreak != 0 {
		t.Fatalf("expected reset stall streak, got: %d", step1.Progress.StallStreak)
	}

	// Verify plan history snapshot was recorded
	if len(repaired.PlanHistory) != 1 {
		t.Fatalf("expected 1 PlanRevision in history, got: %d", len(repaired.PlanHistory))
	}
	if repaired.PlanHistory[0].Steps[0].Intent != task.IntentImplementation {
		t.Fatalf("expected history to capture original IntentImplementation, got: %s", repaired.PlanHistory[0].Steps[0].Intent)
	}
}

func TestApplyPlanRepair_InsertStep(t *testing.T) {
	tk := task.NewTask("Test Task", "Objective")
	tk.Steps = []task.PlanStep{
		{
			ID:     "step-1",
			Title:  "First Step",
			Status: task.StepComplete,
		},
		{
			ID:           "step-2",
			Title:        "Failed Step",
			Intent:       task.IntentDebugging,
			Status:       task.StepRunning,
			Dependencies: []string{"step-1"},
		},
		{
			ID:           "step-3",
			Title:        "Downstream Step",
			Status:       task.StepPending,
			Dependencies: []string{"step-2"},
		},
	}

	insertSteps := []task.PlanStep{
		{
			ID:     "step-fix-dep",
			Title:  "Fix Prerequisite Dependency",
			Intent: task.IntentImplementation,
		},
	}

	decision := task.RepairDecision{
		ID:           "repair-insert",
		TaskID:       tk.ID,
		FailedStepID: "step-2",
		Strategy:     task.StrategyInsertStep,
		Reason:       "missing prerequisite dependency",
	}

	repaired, err := task.ApplyPlanRepair(tk, decision, insertSteps)
	if err != nil {
		t.Fatalf("unexpected repair error: %v", err)
	}

	if len(repaired.Steps) != 4 {
		t.Fatalf("expected 4 steps after insertion, got: %d", len(repaired.Steps))
	}

	fixStep, _ := task.FindStepByID(repaired.Steps, "step-fix-dep")
	if fixStep == nil {
		t.Fatalf("inserted step-fix-dep not found")
	}
	// fixStep inherited dependencies of step-2: ["step-1"]
	if len(fixStep.Dependencies) != 1 || fixStep.Dependencies[0] != "step-1" {
		t.Fatalf("fixStep dependencies expected [step-1], got: %v", fixStep.Dependencies)
	}
	// Since step-1 is complete, fixStep should be StepReady!
	if fixStep.Status != task.StepReady {
		t.Fatalf("fixStep status expected StepReady, got: %s", fixStep.Status)
	}

	// step-2 now depends on step-fix-dep and step-1, and should be StepPending
	step2, _ := task.FindStepByID(repaired.Steps, "step-2")
	if step2.Status != task.StepPending {
		t.Fatalf("step-2 status expected StepPending, got: %s", step2.Status)
	}
	hasFixDep := false
	for _, d := range step2.Dependencies {
		if d == "step-fix-dep" {
			hasFixDep = true
		}
	}
	if !hasFixDep {
		t.Fatalf("step-2 missing dependency on step-fix-dep: %v", step2.Dependencies)
	}

	// Active step ID should point to step-fix-dep
	if repaired.ActiveStepID != "step-fix-dep" {
		t.Fatalf("expected active step step-fix-dep, got: %s", repaired.ActiveStepID)
	}
}

func TestApplyPlanRepair_InsertStep_AtomicRollbackOnCycle(t *testing.T) {
	tk := task.NewTask("Test Task", "Objective")
	tk.Steps = []task.PlanStep{
		{ID: "step-1", Title: "First", Status: task.StepComplete},
		{ID: "step-2", Title: "Second", Dependencies: []string{"step-1"}, Status: task.StepRunning},
	}

	// Deliberately introduce a cycle: inserted step depends on step-2, while step-2 will depend on it
	badInsert := []task.PlanStep{
		{ID: "step-cycle", Title: "Cyclic", Dependencies: []string{"step-2"}},
	}

	decision := task.RepairDecision{
		ID:           "repair-bad",
		FailedStepID: "step-2",
		Strategy:     task.StrategyInsertStep,
	}

	repaired, err := task.ApplyPlanRepair(tk, decision, badInsert)
	if err == nil {
		t.Fatalf("expected error from cycle, got nil")
	}
	if !errors.Is(err, task.ErrDAGCycle) {
		t.Fatalf("expected ErrDAGCycle, got: %v", err)
	}
	if repaired != nil {
		t.Fatalf("expected nil repaired task on error")
	}

	// Original task must remain completely unmodified
	if len(tk.Steps) != 2 || len(tk.PlanHistory) != 0 || len(tk.RepairHistory) != 0 {
		t.Fatalf("original task mutated despite failure: steps=%d, history=%d", len(tk.Steps), len(tk.PlanHistory))
	}
}

func TestApplyPlanRepair_WorkPreservation(t *testing.T) {
	tk := task.NewTask("Test Task", "Objective")
	now := time.Now()
	tk.Steps = []task.PlanStep{
		{
			ID:            "step-1",
			Title:         "Already Completed Work",
			Status:        task.StepComplete,
			TargetFiles:   []string{"model.go"},
			ModifiedFiles: []string{"model.go"},
			Evidence: task.StepEvidence{
				CompletedAt:       now,
				CommittedTreeHash: "abcd1234treehash",
				FileHashes:        map[string]string{"model.go": "hash123"},
			},
			Checkpoint: &task.StepCheckpoint{
				StepID:    "step-1",
				CreatedAt: now,
			},
		},
		{
			ID:           "step-2",
			Title:        "Independent Failed Step",
			Status:       task.StepRunning,
			Intent:       task.IntentImplementation,
			Dependencies: []string{}, // independent of step-1
		},
	}

	decision := task.RepairDecision{
		ID:           "repair-indep",
		TaskID:       tk.ID,
		FailedStepID: "step-2",
		Strategy:     task.StrategySwitchToDebug,
		Reason:       "debug failure",
	}

	repaired, err := task.ApplyPlanRepair(tk, decision, nil)
	if err != nil {
		t.Fatalf("unexpected repair error: %v", err)
	}

	// Verify step-1 work is completely preserved
	step1, _ := task.FindStepByID(repaired.Steps, "step-1")
	if step1.Status != task.StepComplete {
		t.Fatalf("expected step-1 status StepComplete, got: %s", step1.Status)
	}
	if step1.Evidence.CommittedTreeHash != "abcd1234treehash" {
		t.Fatalf("step-1 evidence lost: %v", step1.Evidence)
	}
	if step1.Checkpoint == nil || step1.Checkpoint.StepID != "step-1" {
		t.Fatalf("step-1 checkpoint lost: %v", step1.Checkpoint)
	}
}

func TestApplyPlanRepair_SplitStep(t *testing.T) {
	tk := task.NewTask("Test Task", "Objective")
	tk.Steps = []task.PlanStep{
		{ID: "step-root", Title: "Root", Status: task.StepComplete},
		{ID: "step-big", Title: "Big Step", Dependencies: []string{"step-root"}, Status: task.StepRunning},
		{ID: "step-final", Title: "Final", Dependencies: []string{"step-big"}, Status: task.StepPending},
	}

	splitSteps := []task.PlanStep{
		{ID: "step-part-1", Title: "Part 1"},
		{ID: "step-part-2", Title: "Part 2"},
	}

	decision := task.RepairDecision{
		ID:           "repair-split",
		TaskID:       tk.ID,
		FailedStepID: "step-big",
		Strategy:     task.StrategySplitStep,
		Reason:       "step too complex",
	}

	repaired, err := task.ApplyPlanRepair(tk, decision, splitSteps)
	if err != nil {
		t.Fatalf("unexpected repair error: %v", err)
	}

	if len(repaired.Steps) != 4 {
		t.Fatalf("expected 4 steps, got: %d", len(repaired.Steps))
	}

	p1, _ := task.FindStepByID(repaired.Steps, "step-part-1")
	p2, _ := task.FindStepByID(repaired.Steps, "step-part-2")
	final, _ := task.FindStepByID(repaired.Steps, "step-final")

	if p1 == nil || p2 == nil || final == nil {
		t.Fatalf("expected all steps to exist")
	}

	// p1 inherits step-root dependency
	if len(p1.Dependencies) != 1 || p1.Dependencies[0] != "step-root" {
		t.Fatalf("p1 dependencies expected [step-root], got: %v", p1.Dependencies)
	}
	// p2 depends on p1
	if len(p2.Dependencies) != 1 || p2.Dependencies[0] != "step-part-1" {
		t.Fatalf("p2 dependencies expected [step-part-1], got: %v", p2.Dependencies)
	}
	// final depends on p2 (last sub-step)
	if len(final.Dependencies) != 1 || final.Dependencies[0] != "step-part-2" {
		t.Fatalf("final dependencies expected [step-part-2], got: %v", final.Dependencies)
	}

	// Readiness check: p1 should be ready because step-root is complete
	if p1.Status != task.StepReady {
		t.Fatalf("p1 expected StepReady, got: %s", p1.Status)
	}
	if p2.Status != task.StepPending {
		t.Fatalf("p2 expected StepPending, got: %s", p2.Status)
	}
}

// -------------------------------------------------------------------------
// Regression tests for MED-1: Replacement dependency rewiring
// -------------------------------------------------------------------------

func TestApplyPlanRepair_ReplaceStep_Single(t *testing.T) {
	tk := task.NewTask("Test Task", "Objective")
	tk.Steps = []task.PlanStep{
		{ID: "step-root", Title: "Root", Status: task.StepComplete},
		{ID: "step-failed", Title: "Failed", Dependencies: []string{"step-root"}, Status: task.StepRunning},
		{ID: "step-downstream", Title: "Downstream", Dependencies: []string{"step-failed"}, Status: task.StepPending},
	}

	replaceSteps := []task.PlanStep{
		{ID: "rep-single", Title: "Single Replacement"},
	}

	decision := task.RepairDecision{
		ID:           "repair-single",
		TaskID:       tk.ID,
		FailedStepID: "step-failed",
		Strategy:     task.StrategyReplaceStep,
		Reason:       "replace single step",
	}

	repaired, err := task.ApplyPlanRepair(tk, decision, replaceSteps)
	if err != nil {
		t.Fatalf("unexpected repair error: %v", err)
	}

	if len(repaired.Steps) != 3 {
		t.Fatalf("expected 3 steps, got: %d", len(repaired.Steps))
	}

	repSingle, _ := task.FindStepByID(repaired.Steps, "rep-single")
	if repSingle == nil {
		t.Fatalf("rep-single not found")
	}
	// Inherits step-root dependency
	if len(repSingle.Dependencies) != 1 || repSingle.Dependencies[0] != "step-root" {
		t.Fatalf("rep-single dependencies expected [step-root], got: %v", repSingle.Dependencies)
	}
	if repSingle.Status != task.StepReady {
		t.Fatalf("rep-single expected StepReady, got: %s", repSingle.Status)
	}

	downstream, _ := task.FindStepByID(repaired.Steps, "step-downstream")
	if len(downstream.Dependencies) != 1 || downstream.Dependencies[0] != "rep-single" {
		t.Fatalf("downstream dependencies expected [rep-single], got: %v", downstream.Dependencies)
	}
	if downstream.Status != task.StepPending {
		t.Fatalf("downstream expected StepPending, got: %s", downstream.Status)
	}

	// Mark rep-single complete and assert downstream becomes ready
	repSingle.Status = task.StepComplete
	updated, err := task.RecalculateStepReadiness(repaired.Steps)
	if err != nil {
		t.Fatalf("recalculating readiness: %v", err)
	}
	downstreamUpdated, _ := task.FindStepByID(updated, "step-downstream")
	if downstreamUpdated.Status != task.StepReady {
		t.Fatalf("downstream expected StepReady after rep-single complete, got: %s", downstreamUpdated.Status)
	}
}

func TestApplyPlanRepair_ReplaceStep_SequentialChain(t *testing.T) {
	tk := task.NewTask("Test Task", "Objective")
	tk.Steps = []task.PlanStep{
		{ID: "step-root", Title: "Root", Status: task.StepComplete},
		{ID: "step-failed", Title: "Failed", Dependencies: []string{"step-root"}, Status: task.StepRunning},
		{ID: "step-downstream", Title: "Downstream", Dependencies: []string{"step-failed"}, Status: task.StepPending},
	}

	replaceSteps := []task.PlanStep{
		{ID: "rep-1", Title: "Chain Part 1"},
		{ID: "rep-2", Title: "Chain Part 2", Dependencies: []string{"rep-1"}},
	}

	decision := task.RepairDecision{
		ID:           "repair-chain",
		TaskID:       tk.ID,
		FailedStepID: "step-failed",
		Strategy:     task.StrategyReplaceStep,
		Reason:       "replace with chain",
	}

	repaired, err := task.ApplyPlanRepair(tk, decision, replaceSteps)
	if err != nil {
		t.Fatalf("unexpected repair error: %v", err)
	}

	// Downstream should be rewired to depend only on rep-2 (the terminal leaf)
	downstream, _ := task.FindStepByID(repaired.Steps, "step-downstream")
	if len(downstream.Dependencies) != 1 || downstream.Dependencies[0] != "rep-2" {
		t.Fatalf("downstream dependencies expected [rep-2], got: %v", downstream.Dependencies)
	}

	rep1, _ := task.FindStepByID(repaired.Steps, "rep-1")
	rep2, _ := task.FindStepByID(repaired.Steps, "rep-2")
	if rep1.Status != task.StepReady {
		t.Fatalf("rep-1 expected StepReady, got: %s", rep1.Status)
	}
	if rep2.Status != task.StepPending {
		t.Fatalf("rep-2 expected StepPending, got: %s", rep2.Status)
	}
	if downstream.Status != task.StepPending {
		t.Fatalf("downstream expected StepPending, got: %s", downstream.Status)
	}

	// Complete rep-1: rep-2 becomes ready, downstream remains pending
	rep1.Status = task.StepComplete
	updated, err := task.RecalculateStepReadiness(repaired.Steps)
	if err != nil {
		t.Fatalf("recalculating readiness: %v", err)
	}
	rep2Updated, _ := task.FindStepByID(updated, "rep-2")
	if rep2Updated.Status != task.StepReady {
		t.Fatalf("rep-2 expected StepReady, got: %s", rep2Updated.Status)
	}
	downstreamUpdated, _ := task.FindStepByID(updated, "step-downstream")
	if downstreamUpdated.Status != task.StepPending {
		t.Fatalf("downstream must still be StepPending while rep-2 incomplete, got: %s", downstreamUpdated.Status)
	}

	// Complete rep-2: downstream becomes ready
	rep2Updated.Status = task.StepComplete
	updated2, err := task.RecalculateStepReadiness(updated)
	if err != nil {
		t.Fatalf("recalculating readiness: %v", err)
	}
	downstreamFinal, _ := task.FindStepByID(updated2, "step-downstream")
	if downstreamFinal.Status != task.StepReady {
		t.Fatalf("downstream expected StepReady after rep-2 complete, got: %s", downstreamFinal.Status)
	}
}

func TestApplyPlanRepair_ReplaceStep_ParallelBranchesAndDownstreamGating(t *testing.T) {
	tk := task.NewTask("Test Task", "Objective")
	tk.Steps = []task.PlanStep{
		{ID: "step-root", Title: "Root", Status: task.StepComplete},
		{ID: "step-failed", Title: "Failed", Dependencies: []string{"step-root"}, Status: task.StepRunning},
		{ID: "step-downstream", Title: "Downstream", Dependencies: []string{"step-failed"}, Status: task.StepPending},
	}

	// Two parallel replacement branches replacing step-failed
	replaceSteps := []task.PlanStep{
		{ID: "rep-A", Title: "Branch A"},
		{ID: "rep-B", Title: "Branch B"},
	}

	decision := task.RepairDecision{
		ID:           "repair-parallel",
		TaskID:       tk.ID,
		FailedStepID: "step-failed",
		Strategy:     task.StrategyReplaceStep,
		Reason:       "replace with parallel branches",
	}

	repaired, err := task.ApplyPlanRepair(tk, decision, replaceSteps)
	if err != nil {
		t.Fatalf("unexpected repair error: %v", err)
	}

	repA, _ := task.FindStepByID(repaired.Steps, "rep-A")
	repB, _ := task.FindStepByID(repaired.Steps, "rep-B")
	downstream, _ := task.FindStepByID(repaired.Steps, "step-downstream")

	// Both branches inherit step-root and become ready
	if repA.Status != task.StepReady || repB.Status != task.StepReady {
		t.Fatalf("expected rep-A and rep-B to be StepReady, got rep-A=%s rep-B=%s", repA.Status, repB.Status)
	}

	// Downstream MUST depend on BOTH terminal leaves (rep-A AND rep-B)
	if len(downstream.Dependencies) != 2 {
		t.Fatalf("expected downstream to have 2 dependencies, got: %v", downstream.Dependencies)
	}
	hasA, hasB := false, false
	for _, dep := range downstream.Dependencies {
		if dep == "rep-A" {
			hasA = true
		}
		if dep == "rep-B" {
			hasB = true
		}
	}
	if !hasA || !hasB {
		t.Fatalf("downstream dependencies must contain both [rep-A, rep-B], got: %v", downstream.Dependencies)
	}
	if downstream.Status != task.StepPending {
		t.Fatalf("downstream expected StepPending, got: %s", downstream.Status)
	}

	// Gating verification 1: Complete rep-A only
	repA.Status = task.StepComplete
	updated, err := task.RecalculateStepReadiness(repaired.Steps)
	if err != nil {
		t.Fatalf("recalculating readiness: %v", err)
	}
	downstreamMid, _ := task.FindStepByID(updated, "step-downstream")
	if downstreamMid.Status != task.StepPending {
		t.Fatalf("downstream MUST remain StepPending when only rep-A is complete! got: %s", downstreamMid.Status)
	}

	// Gating verification 2: Complete rep-B
	repBMid, _ := task.FindStepByID(updated, "rep-B")
	repBMid.Status = task.StepComplete
	updatedFinal, err := task.RecalculateStepReadiness(updated)
	if err != nil {
		t.Fatalf("recalculating readiness: %v", err)
	}
	downstreamFinal, _ := task.FindStepByID(updatedFinal, "step-downstream")
	if downstreamFinal.Status != task.StepReady {
		t.Fatalf("downstream MUST become StepReady once both branches complete! got: %s", downstreamFinal.Status)
	}
}

func TestApplyPlanRepair_ReplaceStep_MultiLevelMultipleLeaves(t *testing.T) {
	tk := task.NewTask("Test Task", "Objective")
	tk.Steps = []task.PlanStep{
		{ID: "step-root", Title: "Root", Status: task.StepComplete},
		{ID: "step-failed", Title: "Failed", Dependencies: []string{"step-root"}, Status: task.StepRunning},
		{ID: "step-downstream", Title: "Downstream", Dependencies: []string{"step-failed"}, Status: task.StepPending},
	}

	// Replacement subgraph:
	// rep-root (inherits step-root)
	//   ├── rep-branch1-mid -> rep-branch1-leaf (terminal leaf 1)
	//   └── rep-branch2-leaf (terminal leaf 2)
	replaceSteps := []task.PlanStep{
		{ID: "rep-root", Title: "Sub Root"},
		{ID: "rep-branch1-mid", Title: "Branch 1 Mid", Dependencies: []string{"rep-root"}},
		{ID: "rep-branch1-leaf", Title: "Branch 1 Leaf", Dependencies: []string{"rep-branch1-mid"}},
		{ID: "rep-branch2-leaf", Title: "Branch 2 Leaf", Dependencies: []string{"rep-root"}},
	}

	decision := task.RepairDecision{
		ID:           "repair-multilevel",
		TaskID:       tk.ID,
		FailedStepID: "step-failed",
		Strategy:     task.StrategyReplaceStep,
		Reason:       "replace with multi-level multiple leaves",
	}

	repaired, err := task.ApplyPlanRepair(tk, decision, replaceSteps)
	if err != nil {
		t.Fatalf("unexpected repair error: %v", err)
	}

	downstream, _ := task.FindStepByID(repaired.Steps, "step-downstream")
	// Downstream must depend on exactly the 2 terminal leaves: rep-branch1-leaf and rep-branch2-leaf
	if len(downstream.Dependencies) != 2 {
		t.Fatalf("expected downstream to have 2 dependencies, got: %v", downstream.Dependencies)
	}
	hasLeaf1, hasLeaf2 := false, false
	for _, dep := range downstream.Dependencies {
		if dep == "rep-branch1-leaf" {
			hasLeaf1 = true
		}
		if dep == "rep-branch2-leaf" {
			hasLeaf2 = true
		}
	}
	if !hasLeaf1 || !hasLeaf2 {
		t.Fatalf("downstream dependencies expected [rep-branch1-leaf, rep-branch2-leaf], got: %v", downstream.Dependencies)
	}

	// Gating: complete branch1 leaf path, ensure downstream waits for branch2 leaf
	stepSubRoot, _ := task.FindStepByID(repaired.Steps, "rep-root")
	stepSubRoot.Status = task.StepComplete
	u1, _ := task.RecalculateStepReadiness(repaired.Steps)

	stepB1Mid, _ := task.FindStepByID(u1, "rep-branch1-mid")
	stepB1Mid.Status = task.StepComplete
	u2, _ := task.RecalculateStepReadiness(u1)

	stepB1Leaf, _ := task.FindStepByID(u2, "rep-branch1-leaf")
	stepB1Leaf.Status = task.StepComplete
	u3, _ := task.RecalculateStepReadiness(u2)

	downstreamU3, _ := task.FindStepByID(u3, "step-downstream")
	if downstreamU3.Status != task.StepPending {
		t.Fatalf("downstream must still be StepPending while branch2 leaf incomplete, got: %s", downstreamU3.Status)
	}

	stepB2Leaf, _ := task.FindStepByID(u3, "rep-branch2-leaf")
	stepB2Leaf.Status = task.StepComplete
	u4, _ := task.RecalculateStepReadiness(u3)

	downstreamFinal, _ := task.FindStepByID(u4, "step-downstream")
	if downstreamFinal.Status != task.StepReady {
		t.Fatalf("downstream must be StepReady after all terminal leaves complete, got: %s", downstreamFinal.Status)
	}
}

func TestApplyPlanRepair_ReplaceStep_RollbackOnInvalidTopology(t *testing.T) {
	tk := task.NewTask("Test Task", "Objective")
	tk.Steps = []task.PlanStep{
		{ID: "step-1", Title: "First", Status: task.StepComplete},
		{ID: "step-2", Title: "Second", Dependencies: []string{"step-1"}, Status: task.StepRunning},
	}

	// Cyclic replacement: rep-A depends on rep-B and rep-B depends on rep-A
	badReplace := []task.PlanStep{
		{ID: "rep-A", Title: "Cyclic A", Dependencies: []string{"rep-B"}},
		{ID: "rep-B", Title: "Cyclic B", Dependencies: []string{"rep-A"}},
	}

	decision := task.RepairDecision{
		ID:           "repair-bad-replace",
		TaskID:       tk.ID,
		FailedStepID: "step-2",
		Strategy:     task.StrategyReplaceStep,
		Reason:       "cyclic replacement",
	}

	repaired, err := task.ApplyPlanRepair(tk, decision, badReplace)
	if err == nil {
		t.Fatalf("expected error from cyclic replacement, got nil")
	}
	if !errors.Is(err, task.ErrDAGCycle) {
		t.Fatalf("expected ErrDAGCycle, got: %v", err)
	}
	if repaired != nil {
		t.Fatalf("expected nil repaired task on error")
	}

	// Original task must remain completely unmodified
	if len(tk.Steps) != 2 || tk.Steps[1].ID != "step-2" || len(tk.PlanHistory) != 0 {
		t.Fatalf("original task mutated despite failure: steps=%d, history=%d", len(tk.Steps), len(tk.PlanHistory))
	}
}

// -------------------------------------------------------------------------
// Regression tests for MED-2: Alternating repair fingerprints
// -------------------------------------------------------------------------

func TestCheckRepairLoop_Consecutive(t *testing.T) {
	fp := "fingerprint-test-consecutive"

	// 2 consecutive: allowed (DefaultMaxConsecutiveRepairs = 3)
	hist2 := []task.RepairDecision{
		{Fingerprint: fp},
		{Fingerprint: fp},
	}
	if err := task.CheckRepairLoop(hist2, fp, 3); err != nil {
		t.Fatalf("expected nil for 2 consecutive repairs, got: %v", err)
	}

	// 3 consecutive: rejected
	hist3 := []task.RepairDecision{
		{Fingerprint: fp},
		{Fingerprint: fp},
		{Fingerprint: fp},
	}
	err := task.CheckRepairLoop(hist3, fp, 3)
	if err == nil {
		t.Fatalf("expected ErrRepairLoopDetected for 3 consecutive repairs, got nil")
	}
	if !errors.Is(err, task.ErrRepairLoopDetected) {
		t.Fatalf("expected ErrRepairLoopDetected, got: %v", err)
	}
}

func TestCheckRepairLoop_AlternatingAB(t *testing.T) {
	fpA := "fp-strategy-A"
	fpB := "fp-strategy-B"

	// Alternating history: [A, B, A, B]
	// Attempting A for the 3rd time (it appeared 2 times in history) -> allowed before ceiling
	hist4 := []task.RepairDecision{
		{Fingerprint: fpA},
		{Fingerprint: fpB},
		{Fingerprint: fpA},
		{Fingerprint: fpB},
	}
	if err := task.CheckRepairLoop(hist4, fpA, 3); err != nil {
		t.Fatalf("expected nil for 2 prior occurrences of A in alternating history, got: %v", err)
	}

	// Alternating history: [A, B, A, B, A]
	// A has already occurred 3 times within the recent window (length 5 <= 6)
	hist5 := []task.RepairDecision{
		{Fingerprint: fpA},
		{Fingerprint: fpB},
		{Fingerprint: fpA},
		{Fingerprint: fpB},
		{Fingerprint: fpA},
	}
	errA := task.CheckRepairLoop(hist5, fpA, 3)
	if errA == nil {
		t.Fatalf("expected ErrRepairLoopDetected for 3rd recurrence of A in alternating history, got nil")
	}
	if !errors.Is(errA, task.ErrRepairLoopDetected) {
		t.Fatalf("expected ErrRepairLoopDetected, got: %v", errA)
	}

	// B has only occurred 2 times in hist5, so candidate B is still allowed
	if err := task.CheckRepairLoop(hist5, fpB, 3); err != nil {
		t.Fatalf("expected nil for candidate B with only 2 prior occurrences, got: %v", err)
	}

	// Alternating history: [A, B, A, B, A, B]
	// Now B has also occurred 3 times within the recent window of 6
	hist6 := []task.RepairDecision{
		{Fingerprint: fpA},
		{Fingerprint: fpB},
		{Fingerprint: fpA},
		{Fingerprint: fpB},
		{Fingerprint: fpA},
		{Fingerprint: fpB},
	}
	errB := task.CheckRepairLoop(hist6, fpB, 3)
	if errB == nil {
		t.Fatalf("expected ErrRepairLoopDetected for 3rd recurrence of B in alternating history, got nil")
	}
	if !errors.Is(errB, task.ErrRepairLoopDetected) {
		t.Fatalf("expected ErrRepairLoopDetected, got: %v", errB)
	}
}

func TestCheckRepairLoop_RecurringSeparatedByUnrelated(t *testing.T) {
	fpTarget := "fp-target"

	// Target occurs at index 0, then 5 unrelated decisions, then target at index 6
	// Total history length 7.
	// Recent window of 6 decisions: [U1, U2, U3, U4, U5, target]
	// Within this window, fpTarget appears only 1 time!
	hist := []task.RepairDecision{
		{Fingerprint: fpTarget},
		{Fingerprint: "unrelated-1"},
		{Fingerprint: "unrelated-2"},
		{Fingerprint: "unrelated-3"},
		{Fingerprint: "unrelated-4"},
		{Fingerprint: "unrelated-5"},
		{Fingerprint: fpTarget},
	}

	// Evaluating fpTarget should NOT trigger loop detection because the earlier occurrence fell outside the window
	if err := task.CheckRepairLoop(hist, fpTarget, 3); err != nil {
		t.Fatalf("expected nil for recurrence separated by unrelated decisions, got: %v", err)
	}
}

func TestCheckRepairLoop_UniqueFingerprints(t *testing.T) {
	hist := []task.RepairDecision{
		{Fingerprint: "fp-1"},
		{Fingerprint: "fp-2"},
		{Fingerprint: "fp-3"},
		{Fingerprint: "fp-4"},
		{Fingerprint: "fp-5"},
	}

	if err := task.CheckRepairLoop(hist, "fp-6", 3); err != nil {
		t.Fatalf("expected nil for unique candidate fingerprint, got: %v", err)
	}
}

func TestCheckRepairLoop_LifetimeCeiling(t *testing.T) {
	hist := make([]task.RepairDecision, task.DefaultMaxPlanRepairs)
	for i := range hist {
		hist[i] = task.RepairDecision{Fingerprint: fmt.Sprintf("fp-unique-%d", i)}
	}

	err := task.CheckRepairLoop(hist, "fp-new", 3)
	if err == nil {
		t.Fatalf("expected ErrMaxRepairsExceeded at lifetime ceiling, got nil")
	}
	if !errors.Is(err, task.ErrMaxRepairsExceeded) {
		t.Fatalf("expected ErrMaxRepairsExceeded, got: %v", err)
	}
}

func TestCheckRepairLoop_Deterministic(t *testing.T) {
	fpA := "fp-det-A"
	fpB := "fp-det-B"
	hist := []task.RepairDecision{
		{Fingerprint: fpA},
		{Fingerprint: fpB},
		{Fingerprint: fpA},
		{Fingerprint: fpB},
		{Fingerprint: fpA},
	}

	for i := 0; i < 100; i++ {
		err := task.CheckRepairLoop(hist, fpA, 3)
		if err == nil || !errors.Is(err, task.ErrRepairLoopDetected) {
			t.Fatalf("iteration %d: expected deterministic ErrRepairLoopDetected, got: %v", i, err)
		}
	}
}

func TestEvaluateRepairStrategy_AntiLoopAlternatingRecurrence(t *testing.T) {
	tk := task.NewTask("Test Task", "Objective")
	tk.Steps = []task.PlanStep{
		{
			ID:     "step-1",
			Title:  "Implement",
			Intent: task.IntentImplementation,
			Status: task.StepRunning,
		},
	}

	diag := task.StepFailureDiagnosis{
		StepID:    "step-1",
		Category:  task.FailureVerification,
		RootCause: "alternating verification failure",
	}

	fpA := task.ComputeRepairFingerprint("step-1", task.StrategySwitchToDebug, "alternating verification failure")
	fpB := "different-repair-fingerprint"

	// Pre-populate alternating history with 3 occurrences of fpA: [A, B, A, B, A]
	tk.RepairHistory = []task.RepairDecision{
		{Fingerprint: fpA, DecidedAt: time.Now()},
		{Fingerprint: fpB, DecidedAt: time.Now()},
		{Fingerprint: fpA, DecidedAt: time.Now()},
		{Fingerprint: fpB, DecidedAt: time.Now()},
		{Fingerprint: fpA, DecidedAt: time.Now()},
	}

	decision := task.EvaluateRepairStrategy(diag, tk)
	// Should escalate to human because of alternating loop detection
	if decision.Strategy != task.StrategyEscalateHuman {
		t.Fatalf("expected StrategyEscalateHuman after alternating recurrence, got: %s", decision.Strategy)
	}
	if !strings.Contains(decision.Reason, "anti-loop protection triggered") {
		t.Fatalf("expected reason to mention anti-loop protection, got: %s", decision.Reason)
	}
}

// -------------------------------------------------------------------------
// Regression tests for LOW-1: Deep clone of plan history and mutable fields
// -------------------------------------------------------------------------

func TestPersistentTask_Clone_DeepCopyIsolation(t *testing.T) {
	now := time.Now()
	orig := task.NewTask("Original", "Test deep clone")
	orig.Steps = []task.PlanStep{
		{
			ID:           "step-1",
			Title:        "Original Step 1",
			Dependencies: []string{"dep-0"},
			TargetFiles:  []string{"file1.go"},
			Evidence: task.StepEvidence{
				Discoveries: []string{"disc1"},
				FileHashes:  map[string]string{"file1.go": "hash1"},
			},
			Checkpoint: &task.StepCheckpoint{
				StepID:         "step-1",
				UntrackedFiles: []string{"untracked.txt"},
				FileHashes:     map[string]string{"file1.go": "hash1"},
			},
			Progress: &task.StepProgress{
				StallStreak:         2,
				RecentAssessmentIDs: []string{"asmt-1"},
			},
		},
	}

	// Historical revision capturing a previous plan snapshot
	orig.PlanHistory = []task.PlanRevision{
		{
			RevisionNumber: 1,
			CreatedAt:      now.Add(-10 * time.Minute),
			Trigger:        "initial plan",
			Steps: []task.PlanStep{
				{
					ID:           "hist-step-1",
					Title:        "Historical Step 1",
					Dependencies: []string{"hist-dep-0"},
					TargetFiles:  []string{"hist.go"},
					Evidence: task.StepEvidence{
						Discoveries: []string{"hist-disc"},
						FileHashes:  map[string]string{"hist.go": "histhash"},
					},
					Checkpoint: &task.StepCheckpoint{
						StepID:         "hist-step-1",
						UntrackedFiles: []string{"hist-untracked.txt"},
					},
					Progress: &task.StepProgress{
						StallStreak:         1,
						RecentAssessmentIDs: []string{"hist-asmt-1"},
					},
				},
			},
		},
	}

	orig.RepairHistory = []task.RepairDecision{
		{
			ID:           "repair-1",
			FailedStepID: "hist-step-1",
			Strategy:     task.StrategySwitchToDebug,
			Diagnosis: task.StepFailureDiagnosis{
				AffectedTargets: []string{"hist.go"},
				DownstreamSteps: []string{"step-2"},
			},
			InsertedStepIDs: []string{"ins-1"},
			ReplacedStepIDs: []string{"rep-1"},
			TaintedStepIDs:  []string{"taint-1"},
		},
	}

	orig.ActiveReservation = &task.TurnReservation{
		TurnID:    "turn-123",
		RunID:     "run-456",
		TurnIndex: 3,
	}

	orig.UnknownTokenAudits = []task.UnknownTokenAuditRecord{
		{
			Operator: "admin",
			Reason:   "reset",
		},
	}

	// Create deep clone
	cloned := orig.Clone()

	// 1. Mutate original PlanHistory step and assert clone is unaffected
	orig.PlanHistory[0].Steps[0].Title = "MUTATED ORIGINAL TITLE"
	orig.PlanHistory[0].Steps[0].Dependencies = append(orig.PlanHistory[0].Steps[0].Dependencies, "MUTATED_DEP")
	orig.PlanHistory[0].Steps[0].Evidence.FileHashes["file1.go"] = "MUTATED_HASH"
	orig.PlanHistory[0].Steps[0].Evidence.Discoveries = append(orig.PlanHistory[0].Steps[0].Evidence.Discoveries, "MUTATED_DISC")
	orig.PlanHistory[0].Steps[0].Checkpoint.UntrackedFiles = append(orig.PlanHistory[0].Steps[0].Checkpoint.UntrackedFiles, "MUTATED_UNTRACKED")
	orig.PlanHistory[0].Steps[0].Progress.RecentAssessmentIDs = append(orig.PlanHistory[0].Steps[0].Progress.RecentAssessmentIDs, "MUTATED_ASMT")

	if cloned.PlanHistory[0].Steps[0].Title == "MUTATED ORIGINAL TITLE" {
		t.Fatalf("clone PlanHistory step title was mutated by original change!")
	}
	if len(cloned.PlanHistory[0].Steps[0].Dependencies) != 1 || cloned.PlanHistory[0].Steps[0].Dependencies[0] != "hist-dep-0" {
		t.Fatalf("clone PlanHistory step dependencies mutated: %v", cloned.PlanHistory[0].Steps[0].Dependencies)
	}
	if cloned.PlanHistory[0].Steps[0].Evidence.FileHashes["file1.go"] == "MUTATED_HASH" {
		t.Fatalf("clone PlanHistory step file hash map was mutated by original change!")
	}
	if len(cloned.PlanHistory[0].Steps[0].Evidence.Discoveries) != 1 {
		t.Fatalf("clone PlanHistory discoveries slice was mutated: %v", cloned.PlanHistory[0].Steps[0].Evidence.Discoveries)
	}
	if len(cloned.PlanHistory[0].Steps[0].Checkpoint.UntrackedFiles) != 1 {
		t.Fatalf("clone PlanHistory checkpoint untracked files slice was mutated: %v", cloned.PlanHistory[0].Steps[0].Checkpoint.UntrackedFiles)
	}
	if len(cloned.PlanHistory[0].Steps[0].Progress.RecentAssessmentIDs) != 1 {
		t.Fatalf("clone PlanHistory progress assessment IDs slice was mutated: %v", cloned.PlanHistory[0].Steps[0].Progress.RecentAssessmentIDs)
	}

	// 2. Mutate clone PlanHistory step and assert original is unaffected
	cloned.PlanHistory[0].Steps[0].Title = "MUTATED CLONE TITLE"
	cloned.PlanHistory[0].Steps[0].Dependencies = append(cloned.PlanHistory[0].Steps[0].Dependencies, "CLONE_DEP")
	if orig.PlanHistory[0].Steps[0].Title == "MUTATED CLONE TITLE" {
		t.Fatalf("original PlanHistory step title was mutated by clone change!")
	}

	// 3. Mutate RepairHistory on original and assert clone is unaffected
	orig.RepairHistory[0].Diagnosis.AffectedTargets = append(orig.RepairHistory[0].Diagnosis.AffectedTargets, "MUTATED_TARGET")
	orig.RepairHistory[0].InsertedStepIDs = append(orig.RepairHistory[0].InsertedStepIDs, "MUTATED_INS")
	if len(cloned.RepairHistory[0].Diagnosis.AffectedTargets) != 1 {
		t.Fatalf("clone RepairHistory AffectedTargets mutated: %v", cloned.RepairHistory[0].Diagnosis.AffectedTargets)
	}
	if len(cloned.RepairHistory[0].InsertedStepIDs) != 1 {
		t.Fatalf("clone RepairHistory InsertedStepIDs mutated: %v", cloned.RepairHistory[0].InsertedStepIDs)
	}

	// 4. Mutate ActiveReservation on original and assert clone is unaffected
	orig.ActiveReservation.TurnID = "MUTATED_TURN"
	if cloned.ActiveReservation.TurnID == "MUTATED_TURN" {
		t.Fatalf("clone ActiveReservation was mutated by original change!")
	}

	// 5. Mutate UnknownTokenAudits on original and assert clone is unaffected
	orig.UnknownTokenAudits = append(orig.UnknownTokenAudits, task.UnknownTokenAuditRecord{Operator: "MUTATED"})
	if len(cloned.UnknownTokenAudits) != 1 {
		t.Fatalf("clone UnknownTokenAudits was mutated by original change!")
	}
}
