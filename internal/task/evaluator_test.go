package task_test

import (
	"strings"
	"testing"

	"forcefield/internal/task"
)

const (
	hashA = "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2"
	hashB = "b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3"
	hashC = "c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4"
	hashD = "d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5"
	hashE = "e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6"
)

// -------------------------------------------------------------------------
// Revision History & Oscillation Unit Tests
// -------------------------------------------------------------------------

func TestHistory_FirstObservationAndUnchanged(t *testing.T) {
	hist := task.NewFileRevisionHistory(4)

	// 1. First observation
	trans1, idx1 := hist.Observe("pkg/foo.go", hashA)
	if trans1 != task.TransitionFirstObservation {
		t.Fatalf("expected TransitionFirstObservation, got %v", trans1)
	}
	if idx1 != -1 {
		t.Fatalf("expected priorIndex -1, got %d", idx1)
	}

	// 2. Second observation with unchanged hash (A -> A)
	trans2, idx2 := hist.Observe("pkg/foo.go", hashA)
	if trans2 != task.TransitionUnchanged {
		t.Fatalf("expected TransitionUnchanged, got %v", trans2)
	}
	if idx2 != -1 {
		t.Fatalf("expected priorIndex -1, got %d", idx2)
	}

	// 3. Third observation with unchanged hash (A -> A -> A)
	trans3, _ := hist.Observe("pkg/foo.go", hashA)
	if trans3 != task.TransitionUnchanged {
		t.Fatalf("expected TransitionUnchanged on third observation, got %v", trans3)
	}

	// Verify history holds only 1 distinct entry
	recorded := hist.GetHistory("pkg/foo.go")
	if len(recorded) != 1 || recorded[0] != hashA {
		t.Fatalf("expected exactly [hashA], got %v", recorded)
	}
}

func TestHistory_NonOscillation_AAA(t *testing.T) {
	hist := task.NewFileRevisionHistory(5)

	for i := 0; i < 5; i++ {
		trans, _ := hist.Observe("file.go", hashA)
		if i == 0 && trans != task.TransitionFirstObservation {
			t.Fatalf("turn 0: want FirstObservation, got %v", trans)
		}
		if i > 0 && trans != task.TransitionUnchanged {
			t.Fatalf("turn %d: want TransitionUnchanged, got %v", i, trans)
		}
	}

	if len(hist.GetHistory("file.go")) != 1 {
		t.Fatalf("A -> A -> A must not accumulate redundant revisions, got %d", len(hist.GetHistory("file.go")))
	}
}

func TestHistory_OscillationDetection_ABA(t *testing.T) {
	hist := task.NewFileRevisionHistory(4)

	// Step 1: Observe A
	t1, _ := hist.Observe("service.go", hashA)
	if t1 != task.TransitionFirstObservation {
		t.Fatalf("turn 1: expected FirstObservation, got %v", t1)
	}

	// Step 2: Observe B (novel mutation)
	t2, _ := hist.Observe("service.go", hashB)
	if t2 != task.TransitionNovel {
		t.Fatalf("turn 2: expected TransitionNovel, got %v", t2)
	}

	// Step 3: Observe A (reversion to revision 0!)
	t3, idx3 := hist.Observe("service.go", hashA)
	if t3 != task.TransitionReversion {
		t.Fatalf("turn 3: expected TransitionReversion, got %v", t3)
	}
	if idx3 != 0 {
		t.Fatalf("expected prior index 0, got %d", idx3)
	}

	// Step 4: Inspect without mutating
	insp, priorIdx := hist.Inspect("service.go", hashB)
	if insp != task.TransitionReversion || priorIdx != 1 {
		t.Fatalf("expected Inspect to identify reversion to index 1, got trans=%v, idx=%d", insp, priorIdx)
	}
}

func TestHistory_Eviction(t *testing.T) {
	// Bounded capacity of 3
	hist := task.NewFileRevisionHistory(3)

	hist.Observe("mod.go", hashA) // [A]
	hist.Observe("mod.go", hashB) // [A, B]
	hist.Observe("mod.go", hashC) // [A, B, C]
	if len(hist.GetHistory("mod.go")) != 3 {
		t.Fatalf("expected 3 entries, got %d", len(hist.GetHistory("mod.go")))
	}

	// Fourth novel hash: evicts oldest (hashA)
	hist.Observe("mod.go", hashD) // [B, C, D]
	recorded := hist.GetHistory("mod.go")
	if len(recorded) != 3 {
		t.Fatalf("expected bounded length 3, got %d", len(recorded))
	}
	if recorded[0] != hashB || recorded[1] != hashC || recorded[2] != hashD {
		t.Fatalf("expected [B, C, D], got %v", recorded)
	}

	// Now re-observe hashA. Since hashA was evicted from the active window,
	// it should be classified as TransitionNovel, NOT Reversion!
	transA, _ := hist.Observe("mod.go", hashA)
	if transA != task.TransitionNovel {
		t.Fatalf("expected evicted hash to be treated as Novel, got %v", transA)
	}

	// But re-observing hashC (which is still in window [C, D, A]) must be Reversion!
	transC, priorIdx := hist.Observe("mod.go", hashC)
	if transC != task.TransitionReversion {
		t.Fatalf("expected hashC in active window to be Reversion, got %v", transC)
	}
	if priorIdx != 0 {
		t.Fatalf("expected prior index 0 in [C, D, A], got %d", priorIdx)
	}
}

func TestHistory_InvalidHashes(t *testing.T) {
	hist := task.NewFileRevisionHistory(4)

	// Blank or empty path
	t1, _ := hist.Observe("", hashA)
	if t1 != task.TransitionInvalid {
		t.Fatalf("expected TransitionInvalid for empty path, got %v", t1)
	}

	// Dot path
	t2, _ := hist.Observe(".", hashA)
	if t2 != task.TransitionInvalid {
		t.Fatalf("expected TransitionInvalid for dot path, got %v", t2)
	}

	// Empty hash
	t3, _ := hist.Observe("file.go", "")
	if t3 != task.TransitionInvalid {
		t.Fatalf("expected TransitionInvalid for empty hash, got %v", t3)
	}

	// Too short hash
	t4, _ := hist.Observe("file.go", "abc")
	if t4 != task.TransitionInvalid {
		t.Fatalf("expected TransitionInvalid for short hash, got %v", t4)
	}

	// Non-hex hash
	t5, _ := hist.Observe("file.go", "not-a-hex-string-at-all-clearly-invalid-chars!!")
	if t5 != task.TransitionInvalid {
		t.Fatalf("expected TransitionInvalid for non-hex hash, got %v", t5)
	}

	// Verify invalid observations NEVER mutate revision history
	if h := hist.GetHistory("file.go"); len(h) != 0 {
		t.Fatalf("invalid observations must not mutate history, got %v", h)
	}
	if _, ok := hist.LatestHash("file.go"); ok {
		t.Fatal("LatestHash must be false when only invalid observations were made")
	}
}

func TestHistory_HashCaseCanonicalization(t *testing.T) {
	hist := task.NewFileRevisionHistory(4)
	upperA := strings.ToUpper(hashA)
	upperB := strings.ToUpper(hashB)

	// 1. Observe lowercase hash
	t1, _ := hist.Observe("file.go", hashA)
	if t1 != task.TransitionFirstObservation {
		t.Fatalf("turn 1: expected FirstObservation, got %v", t1)
	}

	// 2. Observe uppercase representation of the exact same hash -> MUST be TransitionUnchanged!
	t2, idx2 := hist.Observe("file.go", upperA)
	if t2 != task.TransitionUnchanged {
		t.Fatalf("turn 2: expected TransitionUnchanged for uppercase hash, got %v", t2)
	}
	if idx2 != -1 {
		t.Fatalf("expected priorIndex -1, got %d", idx2)
	}

	// 3. Inspect with uppercase hash
	insp, _ := hist.Inspect("file.go", upperA)
	if insp != task.TransitionUnchanged {
		t.Fatalf("inspect: expected TransitionUnchanged for uppercase hash, got %v", insp)
	}

	// 4. Stored history must be in lowercase canonical form and single entry
	h := hist.GetHistory("file.go")
	if len(h) != 1 || h[0] != hashA {
		t.Fatalf("expected history [hashA] in canonical lowercase, got %v", h)
	}

	// 5. Observe uppercase novel hash
	t3, _ := hist.Observe("file.go", upperB)
	if t3 != task.TransitionNovel {
		t.Fatalf("turn 3: expected TransitionNovel, got %v", t3)
	}

	// 6. Revert to uppercase hashA -> MUST be TransitionReversion!
	t4, idx4 := hist.Observe("file.go", upperA)
	if t4 != task.TransitionReversion {
		t.Fatalf("turn 4: expected TransitionReversion, got %v", t4)
	}
	if idx4 != 0 {
		t.Fatalf("expected reversion to index 0, got %d", idx4)
	}
}

func TestHistory_HostIndependentPathNormalization(t *testing.T) {
	hist := task.NewFileRevisionHistory(4)

	// Observe with Windows-style backslashes
	t1, _ := hist.Observe("dir\\sub\\file.go", hashA)
	if t1 != task.TransitionFirstObservation {
		t.Fatalf("expected FirstObservation, got %v", t1)
	}

	// All variations of equivalent paths must resolve to the identical revision history
	variants := []string{
		"dir/sub/file.go",
		"./dir/sub/file.go",
		".\\dir\\sub\\file.go",
		"dir//sub///file.go",
		"dir\\\\sub\\\\file.go",
	}

	for _, v := range variants {
		trans, _ := hist.Inspect(v, hashA)
		if trans != task.TransitionUnchanged {
			t.Fatalf("variant %q: expected TransitionUnchanged, got %v", v, trans)
		}
		recorded := hist.GetHistory(v)
		if len(recorded) != 1 || recorded[0] != hashA {
			t.Fatalf("variant %q: expected history [hashA], got %v", v, recorded)
		}
	}
}

// -------------------------------------------------------------------------
// Intent: Research Evaluation Tests
// -------------------------------------------------------------------------

func TestEvaluate_Research_NewDiscoveryProgress(t *testing.T) {
	stepHist := task.NewStepEvaluationHistory()

	ev := task.TurnEvidence{
		Discoveries: []string{"Identified interface in internal/task"},
	}

	assessment := task.EvaluateTurnProgress(task.IntentResearch, stepHist, ev)
	if assessment.Verdict != task.VerdictProgress {
		t.Fatalf("expected VerdictProgress, got %v (reason: %s)", assessment.Verdict, assessment.Reason)
	}

	// Apply turn facts into history
	stepHist.Apply(ev)

	// Turn 2: Re-reporting the exact same discovery is not new progress
	ev2 := task.TurnEvidence{
		Discoveries: []string{"Identified interface in internal/task"},
	}
	assessment2 := task.EvaluateTurnProgress(task.IntentResearch, stepHist, ev2)
	if assessment2.Verdict != task.VerdictStalled {
		t.Fatalf("expected VerdictStalled for duplicate discovery, got %v (reason: %s)", assessment2.Verdict, assessment2.Reason)
	}
}

func TestEvaluate_Research_NovelVisitedFiles(t *testing.T) {
	stepHist := task.NewStepEvaluationHistory()

	ev := task.TurnEvidence{
		FilesVisited: []string{"internal/task/types.go", "internal/task/state.go"},
	}

	assessment := task.EvaluateTurnProgress(task.IntentResearch, stepHist, ev)
	if assessment.Verdict != task.VerdictProgress {
		t.Fatalf("expected VerdictProgress for novel visited files, got %v", assessment.Verdict)
	}
	if len(assessment.NovelVisitedFiles) != 2 {
		t.Fatalf("expected 2 novel visited files, got %d", len(assessment.NovelVisitedFiles))
	}

	// Apply
	stepHist.Apply(ev)

	// Turn 2: Visiting the same files again without discoveries is stalled
	ev2 := task.TurnEvidence{
		FilesVisited: []string{"internal/task/types.go"},
	}
	assessment2 := task.EvaluateTurnProgress(task.IntentResearch, stepHist, ev2)
	if assessment2.Verdict != task.VerdictStalled {
		t.Fatalf("expected VerdictStalled for re-reading same file, got %v (reason: %s)", assessment2.Verdict, assessment2.Reason)
	}

	// Turn 3: Visiting a new third file is progress
	ev3 := task.TurnEvidence{
		FilesVisited: []string{"internal/task/types.go", "internal/task/store.go"},
	}
	assessment3 := task.EvaluateTurnProgress(task.IntentResearch, stepHist, ev3)
	if assessment3.Verdict != task.VerdictProgress {
		t.Fatalf("expected VerdictProgress for newly visited store.go, got %v", assessment3.Verdict)
	}
	if len(assessment3.NovelVisitedFiles) != 1 || assessment3.NovelVisitedFiles[0] != "internal/task/store.go" {
		t.Fatalf("expected novel visited file store.go, got %v", assessment3.NovelVisitedFiles)
	}
}

// -------------------------------------------------------------------------
// Intent: Implementation Evaluation Tests
// -------------------------------------------------------------------------

func TestEvaluate_Implementation_NovelEditProgress(t *testing.T) {
	stepHist := task.NewStepEvaluationHistory()

	ev := task.TurnEvidence{
		FilesModified: map[string]string{
			"internal/task/evaluator.go": hashA,
		},
	}

	assessment := task.EvaluateTurnProgress(task.IntentImplementation, stepHist, ev)
	if assessment.Verdict != task.VerdictProgress {
		t.Fatalf("expected VerdictProgress, got %v (reason: %s)", assessment.Verdict, assessment.Reason)
	}

	// Apply
	stepHist.Apply(ev)

	// Turn 2: Modifying file with identical hash (A -> A) is stalled
	ev2 := task.TurnEvidence{
		FilesModified: map[string]string{
			"internal/task/evaluator.go": hashA,
		},
	}
	assessment2 := task.EvaluateTurnProgress(task.IntentImplementation, stepHist, ev2)
	if assessment2.Verdict != task.VerdictStalled {
		t.Fatalf("expected VerdictStalled for unchanged content hash, got %v (reason: %s)", assessment2.Verdict, assessment2.Reason)
	}

	// Turn 3: Modifying file with novel hash (A -> B) is progress
	ev3 := task.TurnEvidence{
		FilesModified: map[string]string{
			"internal/task/evaluator.go": hashB,
		},
	}
	assessment3 := task.EvaluateTurnProgress(task.IntentImplementation, stepHist, ev3)
	if assessment3.Verdict != task.VerdictProgress {
		t.Fatalf("expected VerdictProgress for novel hashB, got %v", assessment3.Verdict)
	}
}

func TestEvaluate_Implementation_SyntaxErrorStall(t *testing.T) {
	stepHist := task.NewStepEvaluationHistory()

	ev := task.TurnEvidence{
		FilesModified: map[string]string{
			"broken.go": hashA,
		},
		Syntax: task.SyntaxValidation{
			Checked: true,
			Valid:   false,
			Details: "broken.go:12:1: expected ';', found '}'",
		},
	}

	assessment := task.EvaluateTurnProgress(task.IntentImplementation, stepHist, ev)
	if assessment.Verdict != task.VerdictStalled {
		t.Fatalf("expected VerdictStalled for syntax failure, got %v (reason: %s)", assessment.Verdict, assessment.Reason)
	}
}

func TestEvaluate_Implementation_OscillationStall(t *testing.T) {
	stepHist := task.NewStepEvaluationHistory()

	// Turn 1: Hash A
	ev1 := task.TurnEvidence{FilesModified: map[string]string{"foo.go": hashA}}
	task.EvaluateTurnProgress(task.IntentImplementation, stepHist, ev1)
	stepHist.Apply(ev1)

	// Turn 2: Hash B
	ev2 := task.TurnEvidence{FilesModified: map[string]string{"foo.go": hashB}}
	task.EvaluateTurnProgress(task.IntentImplementation, stepHist, ev2)
	stepHist.Apply(ev2)

	// Turn 3: Revert back to Hash A (A -> B -> A) without test improvement
	ev3 := task.TurnEvidence{FilesModified: map[string]string{"foo.go": hashA}}
	assessment3 := task.EvaluateTurnProgress(task.IntentImplementation, stepHist, ev3)
	if assessment3.Verdict != task.VerdictOscillating {
		t.Fatalf("expected VerdictOscillating for A -> B -> A, got %v (reason: %s)", assessment3.Verdict, assessment3.Reason)
	}
	if len(assessment3.OscillatingFiles) != 1 || assessment3.OscillatingFiles[0] != "foo.go" {
		t.Fatalf("expected foo.go in oscillating files, got %v", assessment3.OscillatingFiles)
	}
}

// -------------------------------------------------------------------------
// Multiple Files & Mixed Reversions
// -------------------------------------------------------------------------

func TestEvaluate_MultipleFiles_NovelAndOscillating(t *testing.T) {
	stepHist := task.NewStepEvaluationHistory()

	// Seed history: f1 has [hashA, hashB]
	stepHist.Apply(task.TurnEvidence{FilesModified: map[string]string{"f1.go": hashA}})
	stepHist.Apply(task.TurnEvidence{FilesModified: map[string]string{"f1.go": hashB}})

	// Turn: f1 reverts to hashA, but f2 is a novel modification (hashC)
	ev := task.TurnEvidence{
		FilesModified: map[string]string{
			"f1.go": hashA, // reversion
			"f2.go": hashC, // novel
		},
	}

	assessment := task.EvaluateTurnProgress(task.IntentImplementation, stepHist, ev)
	// Novel modification on f2 overrides the reversion on f1
	if assessment.Verdict != task.VerdictProgress {
		t.Fatalf("expected VerdictProgress for mixed novel+reversion, got %v (reason: %s)", assessment.Verdict, assessment.Reason)
	}
	if len(assessment.NovelFiles) != 1 || assessment.NovelFiles[0] != "f2.go" {
		t.Fatalf("expected f2.go in novel files, got %v", assessment.NovelFiles)
	}
	if len(assessment.OscillatingFiles) != 1 || assessment.OscillatingFiles[0] != "f1.go" {
		t.Fatalf("expected f1.go in oscillating files, got %v", assessment.OscillatingFiles)
	}
}

func TestEvaluate_MultipleFiles_AllOscillating(t *testing.T) {
	stepHist := task.NewStepEvaluationHistory()

	stepHist.Apply(task.TurnEvidence{FilesModified: map[string]string{"f1.go": hashA, "f2.go": hashC}})
	stepHist.Apply(task.TurnEvidence{FilesModified: map[string]string{"f1.go": hashB, "f2.go": hashD}})

	// Revert both files back to original
	ev := task.TurnEvidence{
		FilesModified: map[string]string{
			"f1.go": hashA,
			"f2.go": hashC,
		},
	}

	assessment := task.EvaluateTurnProgress(task.IntentImplementation, stepHist, ev)
	if assessment.Verdict != task.VerdictOscillating {
		t.Fatalf("expected VerdictOscillating when all files revert, got %v", assessment.Verdict)
	}
	if len(assessment.OscillatingFiles) != 2 {
		t.Fatalf("expected 2 oscillating files, got %d", len(assessment.OscillatingFiles))
	}
}

// -------------------------------------------------------------------------
// Intent: Debugging Evaluation Tests
// -------------------------------------------------------------------------

func TestEvaluate_Debugging_KnownFailureReduction(t *testing.T) {
	stepHist := task.NewStepEvaluationHistory()
	stepHist.PrevFailingTests = 4
	stepHist.HasPrevFailingTests = true

	// Turn: tests ran and failing count reduced from 4 to 1
	ev := task.TurnEvidence{
		Tests: &task.TestExecutionSummary{
			RanTests:        true,
			HasFailureCount: true,
			FailingCount:    1,
		},
	}

	assessment := task.EvaluateTurnProgress(task.IntentDebugging, stepHist, ev)
	if assessment.Verdict != task.VerdictProgress {
		t.Fatalf("expected VerdictProgress for failing test reduction, got %v (reason: %s)", assessment.Verdict, assessment.Reason)
	}
}

func TestEvaluate_Debugging_KnownFailureIncrease(t *testing.T) {
	stepHist := task.NewStepEvaluationHistory()
	stepHist.PrevFailingTests = 1
	stepHist.HasPrevFailingTests = true

	// Turn: regression (failing count increased to 3)
	ev := task.TurnEvidence{
		Tests: &task.TestExecutionSummary{
			RanTests:        true,
			HasFailureCount: true,
			FailingCount:    3,
		},
	}

	assessment := task.EvaluateTurnProgress(task.IntentDebugging, stepHist, ev)
	if assessment.Verdict != task.VerdictStalled {
		t.Fatalf("expected VerdictStalled for test failure increase, got %v", assessment.Verdict)
	}
}

func TestEvaluate_Debugging_KnownFailureUnchangedNoEdits(t *testing.T) {
	stepHist := task.NewStepEvaluationHistory()
	stepHist.PrevFailingTests = 2
	stepHist.HasPrevFailingTests = true

	// Turn: re-ran tests without code edits, same 2 failing tests
	ev := task.TurnEvidence{
		Tests: &task.TestExecutionSummary{
			RanTests:        true,
			HasFailureCount: true,
			FailingCount:    2,
		},
	}

	assessment := task.EvaluateTurnProgress(task.IntentDebugging, stepHist, ev)
	if assessment.Verdict != task.VerdictStalled {
		t.Fatalf("expected VerdictStalled for re-running tests without edits, got %v", assessment.Verdict)
	}
}

func TestEvaluate_Debugging_AssertionAdvanced(t *testing.T) {
	stepHist := task.NewStepEvaluationHistory()
	stepHist.PrevFailingTests = 1
	stepHist.HasPrevFailingTests = true

	// Turn: count remains 1, but failure moved past previously failing assertion
	ev := task.TurnEvidence{
		Tests: &task.TestExecutionSummary{
			RanTests:          true,
			HasFailureCount:   true,
			FailingCount:      1,
			AssertionAdvanced: true,
		},
	}

	assessment := task.EvaluateTurnProgress(task.IntentDebugging, stepHist, ev)
	if assessment.Verdict != task.VerdictProgress {
		t.Fatalf("expected VerdictProgress for assertion advancement, got %v", assessment.Verdict)
	}
}

func TestEvaluate_Debugging_UnknownFailureCount(t *testing.T) {
	stepHist := task.NewStepEvaluationHistory()

	// 1. Unknown failure count without code edits
	ev1 := task.TurnEvidence{
		Verification: task.VerificationExecution{
			Executed:    true,
			HasExitCode: true,
			ExitCode:    1,
		},
		Tests: &task.TestExecutionSummary{
			RanTests:        true,
			HasFailureCount: false, // count unknown!
		},
	}

	assessment1 := task.EvaluateTurnProgress(task.IntentDebugging, stepHist, ev1)
	if assessment1.Verdict != task.VerdictStalled {
		t.Fatalf("expected VerdictStalled when test failed with no code changes, got %v", assessment1.Verdict)
	}

	// 2. Unknown failure count WITH novel code modifications -> Inconclusive (not aggressively stalled)
	ev2 := task.TurnEvidence{
		FilesModified: map[string]string{"fix.go": hashB},
		Verification: task.VerificationExecution{
			Executed:    true,
			HasExitCode: true,
			ExitCode:    1,
		},
		Tests: &task.TestExecutionSummary{
			RanTests:        true,
			HasFailureCount: false,
		},
	}

	assessment2 := task.EvaluateTurnProgress(task.IntentDebugging, stepHist, ev2)
	if assessment2.Verdict != task.VerdictInconclusive {
		t.Fatalf("expected VerdictInconclusive when count is unknown and code was modified, got %v", assessment2.Verdict)
	}
}

func TestEvaluate_Debugging_InvestigationWithoutTests(t *testing.T) {
	stepHist := task.NewStepEvaluationHistory()

	// In debugging, reading a novel diagnostic log/file is legitimate investigation
	ev := task.TurnEvidence{
		FilesVisited: []string{"testdata/crash.log"},
		Discoveries:  []string{"Null pointer at line 42"},
	}

	assessment := task.EvaluateTurnProgress(task.IntentDebugging, stepHist, ev)
	if assessment.Verdict != task.VerdictProgress {
		t.Fatalf("expected VerdictProgress for diagnostic investigation, got %v", assessment.Verdict)
	}
}

// -------------------------------------------------------------------------
// Intent: Verification Evaluation Tests
// -------------------------------------------------------------------------

func TestEvaluate_Verification_SuccessExitZero(t *testing.T) {
	stepHist := task.NewStepEvaluationHistory()

	ev := task.TurnEvidence{
		Verification: task.VerificationExecution{
			Executed:    true,
			Command:     "go test ./...",
			HasExitCode: true,
			ExitCode:    0,
		},
	}

	assessment := task.EvaluateTurnProgress(task.IntentVerification, stepHist, ev)
	if assessment.Verdict != task.VerdictProgress {
		t.Fatalf("expected VerdictProgress for exit 0, got %v", assessment.Verdict)
	}
}

func TestEvaluate_Verification_FailureNonZeroExit(t *testing.T) {
	stepHist := task.NewStepEvaluationHistory()

	ev := task.TurnEvidence{
		Verification: task.VerificationExecution{
			Executed:    true,
			Command:     "go test ./...",
			HasExitCode: true,
			ExitCode:    1,
		},
	}

	assessment := task.EvaluateTurnProgress(task.IntentVerification, stepHist, ev)
	if assessment.Verdict != task.VerdictStalled {
		t.Fatalf("expected VerdictStalled for exit 1, got %v", assessment.Verdict)
	}
}

func TestEvaluate_Verification_UnknownExitCode(t *testing.T) {
	stepHist := task.NewStepEvaluationHistory()

	// Verification executed, but killed/timed out before exit code was produced
	ev := task.TurnEvidence{
		Verification: task.VerificationExecution{
			Executed:    true,
			Command:     "go test ./...",
			HasExitCode: false, // unknown exit code!
		},
	}

	assessment := task.EvaluateTurnProgress(task.IntentVerification, stepHist, ev)
	if assessment.Verdict != task.VerdictInconclusive {
		t.Fatalf("expected VerdictInconclusive when exit code is unknown, got %v", assessment.Verdict)
	}
}

func TestEvaluate_Verification_NoCommandExecuted(t *testing.T) {
	stepHist := task.NewStepEvaluationHistory()

	// No verification command was executed in a verification step
	ev := task.TurnEvidence{
		Discoveries: []string{"Looks good to me"},
	}

	assessment := task.EvaluateTurnProgress(task.IntentVerification, stepHist, ev)
	if assessment.Verdict != task.VerdictStalled {
		t.Fatalf("expected VerdictStalled when no verification command executed, got %v", assessment.Verdict)
	}
}

// -------------------------------------------------------------------------
// Genuine Progress Overriding Superficial Oscillation
// -------------------------------------------------------------------------

func TestEvaluate_OscillationOverriddenByTestImprovement(t *testing.T) {
	stepHist := task.NewStepEvaluationHistory()
	stepHist.PrevFailingTests = 5
	stepHist.HasPrevFailingTests = true

	// Seed history: calc.go has [hashA, hashB]
	stepHist.Apply(task.TurnEvidence{FilesModified: map[string]string{"calc.go": hashA}})
	stepHist.Apply(task.TurnEvidence{FilesModified: map[string]string{"calc.go": hashB}})

	// Turn: calc.go reverts from hashB back to hashA, BUT test failures drop from 5 to 2!
	ev := task.TurnEvidence{
		FilesModified: map[string]string{
			"calc.go": hashA, // reversion candidate
		},
		Tests: &task.TestExecutionSummary{
			RanTests:        true,
			HasFailureCount: true,
			FailingCount:    2,
		},
	}

	assessment := task.EvaluateTurnProgress(task.IntentDebugging, stepHist, ev)
	if assessment.Verdict != task.VerdictProgress {
		t.Fatalf("expected VerdictProgress because test reduction overrides file reversion, got %v (reason: %s)", assessment.Verdict, assessment.Reason)
	}
	if !assessment.HasVerifiedAdvance {
		t.Fatal("expected HasVerifiedAdvance to be true")
	}
	if len(assessment.OscillatingFiles) != 1 || assessment.OscillatingFiles[0] != "calc.go" {
		t.Fatalf("expected calc.go to remain listed in OscillatingFiles, got %v", assessment.OscillatingFiles)
	}
}

func TestEvaluate_OscillationOverriddenByVerificationPass(t *testing.T) {
	stepHist := task.NewStepEvaluationHistory()

	// Seed history: f.go has [hashA, hashB]
	stepHist.Apply(task.TurnEvidence{FilesModified: map[string]string{"f.go": hashA}})
	stepHist.Apply(task.TurnEvidence{FilesModified: map[string]string{"f.go": hashB}})

	// Turn in implementation: f.go reverts back to hashA, BUT verification exits 0 cleanly!
	ev := task.TurnEvidence{
		FilesModified: map[string]string{"f.go": hashA},
		Verification: task.VerificationExecution{
			Executed:    true,
			HasExitCode: true,
			ExitCode:    0,
		},
	}

	assessment := task.EvaluateTurnProgress(task.IntentImplementation, stepHist, ev)
	if assessment.Verdict != task.VerdictProgress {
		t.Fatalf("expected VerdictProgress because verification pass overrides reversion, got %v", assessment.Verdict)
	}
	if !assessment.HasVerifiedAdvance {
		t.Fatal("expected HasVerifiedAdvance to be true")
	}
}

// -------------------------------------------------------------------------
// Missing Evidence & Edge Cases
// -------------------------------------------------------------------------

func TestEvaluate_MissingEvidence_Inconclusive(t *testing.T) {
	stepHist := task.NewStepEvaluationHistory()

	// Completely empty evidence
	ev := task.TurnEvidence{}

	for _, intent := range []task.StepIntent{
		task.IntentResearch,
		task.IntentImplementation,
		task.IntentDebugging,
		task.IntentVerification,
	} {
		assessment := task.EvaluateTurnProgress(intent, stepHist, ev)
		if assessment.Verdict != task.VerdictInconclusive {
			t.Fatalf("intent %q: expected VerdictInconclusive for empty evidence, got %v", intent, assessment.Verdict)
		}
	}
}

func TestEvaluate_NilHistorySafety(t *testing.T) {
	// Must never panic when history is nil
	ev := task.TurnEvidence{
		Discoveries: []string{"Safe evaluation"},
	}

	assessment := task.EvaluateTurnProgress(task.IntentResearch, nil, ev)
	if assessment.Verdict != task.VerdictProgress {
		t.Fatalf("expected VerdictProgress with nil history, got %v", assessment.Verdict)
	}
}

func TestHistory_CloneIndependence(t *testing.T) {
	orig := task.NewStepEvaluationHistory()
	orig.Apply(task.TurnEvidence{
		FilesVisited:  []string{"a.go"},
		FilesModified: map[string]string{"b.go": hashA},
		Discoveries:   []string{"Disc 1"},
	})

	cloned := orig.Clone()

	// Mutate clone
	cloned.Apply(task.TurnEvidence{
		FilesVisited:  []string{"novel.go"},
		FilesModified: map[string]string{"b.go": hashB},
		Discoveries:   []string{"Disc 2"},
	})

	// Original must remain untouched
	if orig.VisitedFiles["novel.go"] {
		t.Fatal("orig was mutated by clone update")
	}
	if orig.KnownDiscoveries["Disc 2"] {
		t.Fatal("orig was mutated by clone update")
	}
	if h, _ := orig.Revisions.LatestHash("b.go"); h != hashA {
		t.Fatalf("orig latest hash modified: want %s, got %s", hashA, h)
	}
}
