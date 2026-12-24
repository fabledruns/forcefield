package task_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"forcefield/internal/task"
)

func TestVerificationAudit_PreservationOnInvalidation(t *testing.T) {
	store, _ := newTestStore(t)
	wsDir := t.TempDir()

	fileRel := filepath.Join("pkg", "logic.go")
	fileAbs := filepath.Join(wsDir, fileRel)
	if err := os.MkdirAll(filepath.Dir(fileAbs), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fileAbs, []byte("package logic\nversion 1\n"), 0644); err != nil {
		t.Fatal(err)
	}

	pt := task.NewTask("audit-test", "test verification audit preservation")
	pt.Steps = append(pt.Steps, task.PlanStep{
		ID:          "step-verify",
		Title:       "verify logic package",
		Intent:      task.IntentVerification,
		Status:      task.StepRunning,
		TargetFiles: []string{"pkg/logic.go"},
		Evidence: task.StepEvidence{
			VerificationCmd: []string{"go test", "./pkg/..."},
		},
	})
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	// 1. Authorized verification executes and succeeds
	verifyEvidence := task.TurnEvidence{
		Verification: task.VerificationExecution{
			Executed:    true,
			Command:     "go test ./pkg/...",
			Args:        []string{"go", "test", "./pkg/..."},
			HasExitCode: true,
			ExitCode:    0,
			Output:      "=== RUN TestLogic\n--- PASS: TestLogic (0.01s)\nPASS\nok\tpkg\t0.012s\n",
		},
	}

	tCompleted := time.Date(2026, 11, 17, 10, 0, 0, 0, time.UTC)
	assessment, updated, applied, err := store.EvaluateAndRecordAssessment(
		context.Background(),
		pt.ID,
		"step-verify",
		"run-1:turn-1",
		task.IntentVerification,
		verifyEvidence,
		tCompleted,
		wsDir,
	)
	if err != nil || !applied {
		t.Fatalf("evaluation turn 1 failed: %v, applied: %v", err, applied)
	}
	if assessment.Verdict != task.VerdictProgress {
		t.Fatalf("turn 1 verdict = %v, want VerdictProgress", assessment.Verdict)
	}

	step := updated.FindStep("step-verify")
	if step.Status != task.StepComplete {
		t.Fatalf("step status = %v, want StepComplete", step.Status)
	}
	initialHash := step.Evidence.FileHashes["pkg/logic.go"]
	if initialHash == "" {
		t.Fatal("expected non-empty initial target file hash")
	}
	if step.Evidence.ExecutedCmd != "go test ./pkg/..." {
		t.Errorf("step.Evidence.ExecutedCmd = %q, want go test ./pkg/...", step.Evidence.ExecutedCmd)
	}
	if len(step.Evidence.ExecutedArgs) != 3 || step.Evidence.ExecutedArgs[0] != "go" {
		t.Errorf("step.Evidence.ExecutedArgs = %v, want [go test ./pkg/...]", step.Evidence.ExecutedArgs)
	}
	if len(step.Evidence.VerificationCmd) != 2 || step.Evidence.VerificationCmd[0] != "go test" {
		t.Errorf("step.Evidence.VerificationCmd = %v, want configured [go test ./pkg/...]", step.Evidence.VerificationCmd)
	}

	// 2. Target file changes on disk
	if err := os.WriteFile(fileAbs, []byte("package logic\nversion 2 modified!\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// 3. Next turn triggers freshness invalidation
	tInvalidated := time.Date(2026, 11, 17, 10, 5, 0, 0, time.UTC)
	_, updatedInvalid, _, err := store.EvaluateAndRecordAssessment(
		context.Background(),
		pt.ID,
		"step-verify",
		"run-1:turn-2",
		task.IntentVerification,
		task.TurnEvidence{
			FilesVisited: []string{"pkg/logic.go"},
		},
		tInvalidated,
		wsDir,
	)
	if err != nil {
		t.Fatalf("turn 2 evaluation failed: %v", err)
	}

	invalidStep := updatedInvalid.FindStep("step-verify")
	// Active verification fields must be cleared
	if invalidStep.Status != task.StepRunning {
		t.Errorf("active step status = %v, want StepRunning", invalidStep.Status)
	}
	if !invalidStep.Evidence.CompletedAt.IsZero() {
		t.Errorf("active CompletedAt must be zeroed, got %v", invalidStep.Evidence.CompletedAt)
	}
	if invalidStep.Evidence.VerificationExit != -1 {
		t.Errorf("active VerificationExit must be -1, got %d", invalidStep.Evidence.VerificationExit)
	}
	if invalidStep.Evidence.VerificationOut != "" {
		t.Errorf("active VerificationOut must be empty, got %q", invalidStep.Evidence.VerificationOut)
	}
	if invalidStep.Evidence.ExecutedCmd != "" {
		t.Errorf("active ExecutedCmd must be empty, got %q", invalidStep.Evidence.ExecutedCmd)
	}
	if len(invalidStep.Evidence.ExecutedArgs) != 0 {
		t.Errorf("active ExecutedArgs must be empty, got %v", invalidStep.Evidence.ExecutedArgs)
	}
	if len(invalidStep.Evidence.FileHashes) != 0 {
		t.Errorf("active FileHashes must be nil/empty, got %v", invalidStep.Evidence.FileHashes)
	}

	// Historical verification audit record must be preserved
	if len(invalidStep.Evidence.HistoricalVerifications) != 1 {
		t.Fatalf("len(HistoricalVerifications) = %d, want 1", len(invalidStep.Evidence.HistoricalVerifications))
	}
	record := invalidStep.Evidence.HistoricalVerifications[0]

	// Completion and Invalidation timestamps
	if !record.CompletedAt.Equal(tCompleted) {
		t.Errorf("record.CompletedAt = %v, want %v", record.CompletedAt, tCompleted)
	}
	if !record.InvalidatedAt.Equal(tInvalidated) {
		t.Errorf("record.InvalidatedAt = %v, want %v", record.InvalidatedAt, tInvalidated)
	}

	// Invalidation reason
	if !strings.Contains(record.InvalidReason, "relevant target file \"pkg/logic.go\" changed after verification") {
		t.Errorf("record.InvalidReason = %q, want mention of target file changed", record.InvalidReason)
	}

	// Exit status and output
	if record.VerificationExit != 0 {
		t.Errorf("record.VerificationExit = %d, want 0", record.VerificationExit)
	}
	if !strings.Contains(record.VerificationOut, "PASS") {
		t.Errorf("record.VerificationOut = %q, want PASS output", record.VerificationOut)
	}

	// Target file hashes
	if record.FileHashes["pkg/logic.go"] != initialHash {
		t.Errorf("record.FileHashes = %v, want hash %s", record.FileHashes, initialHash)
	}

	// Configured command vs actual executed command & arguments
	if len(record.VerificationCmd) != 2 || record.VerificationCmd[0] != "go test" {
		t.Errorf("record.VerificationCmd = %v, want [go test ./pkg/...]", record.VerificationCmd)
	}
	if record.ExecutedCmd != "go test ./pkg/..." {
		t.Errorf("record.ExecutedCmd = %q, want go test ./pkg/...", record.ExecutedCmd)
	}
	if len(record.ExecutedArgs) != 3 || record.ExecutedArgs[0] != "go" {
		t.Errorf("record.ExecutedArgs = %v, want [go test ./pkg/...]", record.ExecutedArgs)
	}

	// 4. Persistence round-trip verification: reload from disk via new store instance
	store2 := task.NewStore(store.Dir())
	reloaded, err := store2.Load(pt.ID)
	if err != nil {
		t.Fatalf("store2.Load failed: %v", err)
	}
	reloadedStep := reloaded.FindStep("step-verify")
	if len(reloadedStep.Evidence.HistoricalVerifications) != 1 {
		t.Fatalf("persisted len(HistoricalVerifications) = %d, want 1", len(reloadedStep.Evidence.HistoricalVerifications))
	}
	reloadedRecord := reloadedStep.Evidence.HistoricalVerifications[0]
	if reloadedRecord.FileHashes["pkg/logic.go"] != initialHash {
		t.Errorf("persisted hash = %s, want %s", reloadedRecord.FileHashes["pkg/logic.go"], initialHash)
	}
	if reloadedRecord.ExecutedCmd != "go test ./pkg/..." {
		t.Errorf("persisted ExecutedCmd = %q, want go test ./pkg/...", reloadedRecord.ExecutedCmd)
	}
}

func TestVerificationAudit_DeepCopyIsolation(t *testing.T) {
	store, _ := newTestStore(t)
	wsDir := t.TempDir()

	fileRel := "target.go"
	fileAbs := filepath.Join(wsDir, fileRel)
	if err := os.WriteFile(fileAbs, []byte("package main\n"), 0644); err != nil {
		t.Fatal(err)
	}

	pt := task.NewTask("deep-copy-test", "verify isolation of archived records")
	pt.Steps = append(pt.Steps, task.PlanStep{
		ID:          "s1",
		Title:       "verify",
		Intent:      task.IntentVerification,
		Status:      task.StepRunning,
		TargetFiles: []string{"target.go"},
		Evidence: task.StepEvidence{
			VerificationCmd: []string{"go", "test", "./..."},
		},
	})
	if err := store.Save(pt); err != nil {
		t.Fatal(err)
	}

	// Verify step
	now := time.Now()
	_, _, _, err := store.EvaluateAndRecordAssessment(
		context.Background(), pt.ID, "s1", "turn-1", task.IntentVerification,
		task.TurnEvidence{
			Verification: task.VerificationExecution{
				Executed:    true,
				Command:     "go test ./...",
				Args:        []string{"go", "test", "./..."},
				HasExitCode: true,
				ExitCode:    0,
				Output:      "PASS",
			},
		},
		now, wsDir,
	)
	if err != nil {
		t.Fatal(err)
	}

	// Change file on disk and invalidate
	if err := os.WriteFile(fileAbs, []byte("package main\n// changed\n"), 0644); err != nil {
		t.Fatal(err)
	}

	_, updatedInvalid, _, err := store.EvaluateAndRecordAssessment(
		context.Background(), pt.ID, "s1", "turn-2", task.IntentVerification,
		task.TurnEvidence{FilesVisited: []string{"target.go"}},
		now.Add(time.Second), wsDir,
	)
	if err != nil {
		t.Fatal(err)
	}

	step := updatedInvalid.FindStep("s1")
	if len(step.Evidence.HistoricalVerifications) != 1 {
		t.Fatalf("len = %d, want 1", len(step.Evidence.HistoricalVerifications))
	}
	originalRecord := &step.Evidence.HistoricalVerifications[0]

	// Mutate returned step structures
	originalRecord.FileHashes["target.go"] = "mutated_hash"
	originalRecord.ExecutedArgs[0] = "mutated_cmd"
	originalRecord.VerificationCmd[0] = "mutated_cfg"

	// Reload from store to ensure disk/store data was not modified
	reloaded, err := store.Load(pt.ID)
	if err != nil {
		t.Fatal(err)
	}
	reloadedRecord := reloaded.FindStep("s1").Evidence.HistoricalVerifications[0]
	if reloadedRecord.FileHashes["target.go"] == "mutated_hash" {
		t.Error("mutation leaked into store: FileHashes was not deep copied")
	}
	if reloadedRecord.ExecutedArgs[0] == "mutated_cmd" {
		t.Error("mutation leaked into store: ExecutedArgs was not deep copied")
	}
	if reloadedRecord.VerificationCmd[0] == "mutated_cfg" {
		t.Error("mutation leaked into store: VerificationCmd was not deep copied")
	}

	// Verify PersistentTask.Clone deep-copies HistoricalVerifications
	cloned := reloaded.Clone()
	clonedStep := cloned.FindStep("s1")
	clonedStep.Evidence.HistoricalVerifications[0].FileHashes["target.go"] = "cloned_mutation"
	if reloaded.FindStep("s1").Evidence.HistoricalVerifications[0].FileHashes["target.go"] == "cloned_mutation" {
		t.Error("PersistentTask.Clone did not deep copy HistoricalVerifications")
	}
}

func TestVerificationAudit_RepeatedCyclesAndFIFOEviction(t *testing.T) {
	store, _ := newTestStore(t)
	wsDir := t.TempDir()

	fileRel := "target.go"
	fileAbs := filepath.Join(wsDir, fileRel)
	if err := os.WriteFile(fileAbs, []byte("initial"), 0644); err != nil {
		t.Fatal(err)
	}

	pt := task.NewTask("retention-test", "verify MaxHistoricalVerifications FIFO eviction")
	pt.Steps = append(pt.Steps, task.PlanStep{
		ID:          "s1",
		Title:       "verify",
		Intent:      task.IntentVerification,
		Status:      task.StepRunning,
		TargetFiles: []string{"target.go"},
		Evidence: task.StepEvidence{
			VerificationCmd: []string{"go", "test", "./..."},
		},
	})
	if err := store.Save(pt); err != nil {
		t.Fatal(err)
	}

	startTime := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)

	// Perform 18 complete verify -> invalidate cycles
	// MaxHistoricalVerifications is 16, so the first 2 should be evicted in FIFO order.
	totalCycles := 18
	for i := 1; i <= totalCycles; i++ {
		// Update target file content so each cycle has a distinct content & hash
		newContent := fmt.Sprintf("content cycle %d", i)
		if err := os.WriteFile(fileAbs, []byte(newContent), 0644); err != nil {
			t.Fatal(err)
		}

		// 1. Verify
		turnVerifyID := fmt.Sprintf("run-1:turn:%d-verify", i)
		tVerify := startTime.Add(time.Duration(i*2) * time.Minute)
		_, _, applied, err := store.EvaluateAndRecordAssessment(
			context.Background(), pt.ID, "s1", turnVerifyID, task.IntentVerification,
			task.TurnEvidence{
				Verification: task.VerificationExecution{
					Executed:    true,
					Command:     "go test ./...",
					Args:        []string{"go", "test", "./..."},
					HasExitCode: true,
					ExitCode:    0,
					Output:      fmt.Sprintf("PASS cycle %d", i),
				},
			},
			tVerify, wsDir,
		)
		if err != nil || !applied {
			t.Fatalf("cycle %d verify failed: %v", i, err)
		}

		// Change file content on disk to invalidate
		if err := os.WriteFile(fileAbs, []byte(newContent+" modified"), 0644); err != nil {
			t.Fatal(err)
		}

		// 2. Invalidate
		turnInvalidID := fmt.Sprintf("run-1:turn:%d-invalid", i)
		tInvalid := tVerify.Add(time.Minute)
		_, _, _, err = store.EvaluateAndRecordAssessment(
			context.Background(), pt.ID, "s1", turnInvalidID, task.IntentVerification,
			task.TurnEvidence{FilesVisited: []string{"target.go"}},
			tInvalid, wsDir,
		)
		if err != nil {
			t.Fatalf("cycle %d invalidate failed: %v", i, err)
		}
	}

	// Reload from store and inspect historical records
	loaded, err := store.Load(pt.ID)
	if err != nil {
		t.Fatal(err)
	}
	step := loaded.FindStep("s1")

	// Must be bounded by MaxHistoricalVerifications (16)
	if len(step.Evidence.HistoricalVerifications) != task.MaxHistoricalVerifications {
		t.Fatalf("len(HistoricalVerifications) = %d, want %d",
			len(step.Evidence.HistoricalVerifications), task.MaxHistoricalVerifications)
	}

	// Verify FIFO eviction: cycles 1 and 2 must have been evicted.
	// The retained records should be cycles 3 through 18.
	for idx, record := range step.Evidence.HistoricalVerifications {
		expectedCycle := idx + 3 // 0 -> 3, ..., 15 -> 18
		if record.ExecutedCmd != "go test ./..." {
			t.Errorf("record[%d] ExecutedCmd = %q, want go test ./...", idx, record.ExecutedCmd)
		}
		expectedOut := fmt.Sprintf("PASS cycle %d", expectedCycle)
		if record.VerificationOut != expectedOut {
			t.Errorf("record[%d] VerificationOut = %q, want %q", idx, record.VerificationOut, expectedOut)
		}
	}
}

func TestVerificationAudit_JSONRoundTrip(t *testing.T) {
	record := task.VerificationAuditRecord{
		CompletedAt:      time.Date(2026, 11, 17, 10, 0, 0, 0, time.UTC),
		InvalidatedAt:    time.Date(2026, 11, 17, 10, 5, 0, 0, time.UTC),
		InvalidReason:    "target file changed",
		VerificationCmd:  []string{"go", "test", "./..."},
		ExecutedCmd:      "go test -v ./...",
		ExecutedArgs:     []string{"go", "test", "-v", "./..."},
		VerificationExit: 0,
		VerificationOut:  "PASS\n",
		FileHashes:       map[string]string{"foo.go": "abcd1234efgh"},
	}

	evidence := task.StepEvidence{
		HistoricalVerifications: []task.VerificationAuditRecord{record},
	}

	data, err := json.Marshal(evidence)
	if err != nil {
		t.Fatalf("json.Marshal failed: %v", err)
	}

	var restored task.StepEvidence
	if err := json.Unmarshal(data, &restored); err != nil {
		t.Fatalf("json.Unmarshal failed: %v", err)
	}

	if len(restored.HistoricalVerifications) != 1 {
		t.Fatalf("len = %d, want 1", len(restored.HistoricalVerifications))
	}
	r := restored.HistoricalVerifications[0]
	if !r.CompletedAt.Equal(record.CompletedAt) {
		t.Errorf("CompletedAt = %v, want %v", r.CompletedAt, record.CompletedAt)
	}
	if !r.InvalidatedAt.Equal(record.InvalidatedAt) {
		t.Errorf("InvalidatedAt = %v, want %v", r.InvalidatedAt, record.InvalidatedAt)
	}
	if r.ExecutedCmd != record.ExecutedCmd {
		t.Errorf("ExecutedCmd = %q, want %q", r.ExecutedCmd, record.ExecutedCmd)
	}
	if r.FileHashes["foo.go"] != "abcd1234efgh" {
		t.Errorf("FileHashes = %v, want abcd1234efgh", r.FileHashes)
	}
}
