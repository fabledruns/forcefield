package task_test

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"forcefield/internal/task"
)

// 1. Cumulative monotonicity and inconclusive neutrality
func TestStepProgress_MonotonicityAndNeutrality(t *testing.T) {
	step := task.PlanStep{
		ID:     "step-1",
		Title:  "Test Monotonicity",
		Intent: task.IntentImplementation,
		Status: task.StepRunning,
		Progress: &task.StepProgress{
			History: task.NewStepEvaluationHistory(),
		},
	}

	ev := task.TurnEvidence{}
	now := time.Now()

	// Inconclusive does not increment streaks or cumulative stalls
	_, err := step.RecordAssessment("assess-1", task.ProgressAssessment{
		Verdict: task.VerdictInconclusive,
		Reason:  "neutral",
	}, ev, now)
	if err != nil {
		t.Fatalf("RecordAssessment failed: %v", err)
	}
	if step.Progress.StallStreak != 0 || step.Progress.CumulativeStalls != 0 {
		t.Fatalf("inconclusive mutated counters: streak=%d, cum=%d", step.Progress.StallStreak, step.Progress.CumulativeStalls)
	}

	// Stalled increments both
	_, err = step.RecordAssessment("assess-2", task.ProgressAssessment{
		Verdict: task.VerdictStalled,
		Reason:  "stalled turn",
	}, ev, now.Add(time.Second))
	if err != nil {
		t.Fatalf("RecordAssessment failed: %v", err)
	}
	if step.Progress.StallStreak != 1 || step.Progress.CumulativeStalls != 1 {
		t.Fatalf("stalled turn did not increment: streak=%d, cum=%d", step.Progress.StallStreak, step.Progress.CumulativeStalls)
	}

	// Oscillating increments both
	_, err = step.RecordAssessment("assess-3", task.ProgressAssessment{
		Verdict: task.VerdictOscillating,
		Reason:  "oscillating turn",
	}, ev, now.Add(2*time.Second))
	if err != nil {
		t.Fatalf("RecordAssessment failed: %v", err)
	}
	if step.Progress.StallStreak != 2 || step.Progress.CumulativeStalls != 2 {
		t.Fatalf("oscillating turn did not increment: streak=%d, cum=%d", step.Progress.StallStreak, step.Progress.CumulativeStalls)
	}

	// Progress resets StallStreak to 0, but CumulativeStalls is monotonic and preserved!
	_, err = step.RecordAssessment("assess-4", task.ProgressAssessment{
		Verdict: task.VerdictProgress,
		Reason:  "progress achieved",
	}, ev, now.Add(3*time.Second))
	if err != nil {
		t.Fatalf("RecordAssessment failed: %v", err)
	}
	if step.Progress.StallStreak != 0 {
		t.Errorf("progress did not reset stall streak, got %d", step.Progress.StallStreak)
	}
	if step.Progress.CumulativeStalls != 2 {
		t.Errorf("progress reset cumulative stalls, got %d, want 2 (monotonic)", step.Progress.CumulativeStalls)
	}

	// Terminal step does not increment streaks or cumulative stalls
	step.Status = task.StepComplete
	_, err = step.RecordAssessment("assess-5", task.ProgressAssessment{
		Verdict: task.VerdictStalled,
		Reason:  "turn on terminal step",
	}, ev, now.Add(4*time.Second))
	if err != nil {
		t.Fatalf("RecordAssessment failed: %v", err)
	}
	if step.Progress.StallStreak != 0 || step.Progress.CumulativeStalls != 2 {
		t.Errorf("terminal step mutated counters: streak=%d, cum=%d", step.Progress.StallStreak, step.Progress.CumulativeStalls)
	}
}

// 2. Negative cumulative stalls with no audit records
func TestStepProgress_ValidateWatermarks_NegativeCumulative(t *testing.T) {
	p := &task.StepProgress{
		CumulativeStalls: -1,
		RearmAudits:      nil,
	}

	err := p.ValidateWatermarks()
	if err == nil {
		t.Fatal("expected error for negative cumulative stalls, got nil")
	}
	if !errors.Is(err, task.ErrCorruptWatermark) {
		t.Errorf("expected ErrCorruptWatermark, got: %v", err)
	}

	_, sErr := p.StallsSinceLastGrant()
	if sErr == nil {
		t.Fatal("expected StallsSinceLastGrant to fail on negative cumulative stalls")
	}
}

// 3. Watermark corruption errors
func TestStepProgress_ValidateWatermarks_Errors(t *testing.T) {
	now := time.Now()

	tests := []struct {
		name    string
		prog    *task.StepProgress
		wantErr error
	}{
		{
			name: "empty grant id",
			prog: &task.StepProgress{
				CumulativeStalls: 5,
				RearmAudits: []task.StallRearmAuditRecord{
					{GrantID: "", GrantedAt: now, Operator: "alice", Reason: "ok", CumulativeStallsAtGrant: 2},
				},
			},
			wantErr: task.ErrCorruptWatermark,
		},
		{
			name: "duplicate grant id",
			prog: &task.StepProgress{
				CumulativeStalls: 5,
				RearmAudits: []task.StallRearmAuditRecord{
					{GrantID: "g-1", GrantedAt: now, Operator: "alice", Reason: "ok", CumulativeStallsAtGrant: 2},
					{GrantID: "g-1", GrantedAt: now.Add(time.Second), Operator: "bob", Reason: "ok2", CumulativeStallsAtGrant: 4},
				},
			},
			wantErr: task.ErrCorruptWatermark,
		},
		{
			name: "missing granted_at",
			prog: &task.StepProgress{
				CumulativeStalls: 5,
				RearmAudits: []task.StallRearmAuditRecord{
					{GrantID: "g-1", GrantedAt: time.Time{}, Operator: "alice", Reason: "ok", CumulativeStallsAtGrant: 2},
				},
			},
			wantErr: task.ErrCorruptWatermark,
		},
		{
			name: "missing operator",
			prog: &task.StepProgress{
				CumulativeStalls: 5,
				RearmAudits: []task.StallRearmAuditRecord{
					{GrantID: "g-1", GrantedAt: now, Operator: "   ", Reason: "ok", CumulativeStallsAtGrant: 2},
				},
			},
			wantErr: task.ErrCorruptWatermark,
		},
		{
			name: "missing reason",
			prog: &task.StepProgress{
				CumulativeStalls: 5,
				RearmAudits: []task.StallRearmAuditRecord{
					{GrantID: "g-1", GrantedAt: now, Operator: "alice", Reason: "", CumulativeStallsAtGrant: 2},
				},
			},
			wantErr: task.ErrCorruptWatermark,
		},
		{
			name: "negative watermark",
			prog: &task.StepProgress{
				CumulativeStalls: 5,
				RearmAudits: []task.StallRearmAuditRecord{
					{GrantID: "g-1", GrantedAt: now, Operator: "alice", Reason: "ok", CumulativeStallsAtGrant: -2},
				},
			},
			wantErr: task.ErrNegativeWatermark,
		},
		{
			name: "decreasing watermark",
			prog: &task.StepProgress{
				CumulativeStalls: 10,
				RearmAudits: []task.StallRearmAuditRecord{
					{GrantID: "g-1", GrantedAt: now, Operator: "alice", Reason: "ok", CumulativeStallsAtGrant: 6},
					{GrantID: "g-2", GrantedAt: now.Add(time.Second), Operator: "bob", Reason: "ok2", CumulativeStallsAtGrant: 4},
				},
			},
			wantErr: task.ErrDecreasingWatermark,
		},
		{
			name: "future watermark greater than cumulative count",
			prog: &task.StepProgress{
				CumulativeStalls: 4,
				RearmAudits: []task.StallRearmAuditRecord{
					{GrantID: "g-1", GrantedAt: now, Operator: "alice", Reason: "ok", CumulativeStallsAtGrant: 8},
				},
			},
			wantErr: task.ErrFutureWatermark,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.prog.ValidateWatermarks()
			if err == nil {
				t.Fatalf("expected error %v, got nil", tc.wantErr)
			}
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("got error %v, want %v", err, tc.wantErr)
			}
			_, sErr := tc.prog.StallsSinceLastGrant()
			if sErr == nil {
				t.Errorf("StallsSinceLastGrant expected error, got nil")
			}
		})
	}
}

// 4. Sub-ceiling watermark corruption fails closed
func TestStepProgress_StallsSinceLastGrant_SubCeilingCorruption(t *testing.T) {
	// CumulativeStalls (3) is well below macro ceiling (10),
	// but watermark points to future (5). Must fail closed with error, NOT return 3 or -2!
	now := time.Now()
	prog := &task.StepProgress{
		CumulativeStalls: 3,
		RearmAudits: []task.StallRearmAuditRecord{
			{GrantID: "g-1", GrantedAt: now, Operator: "alice", Reason: "bad", CumulativeStallsAtGrant: 5},
		},
	}

	stalls, err := prog.StallsSinceLastGrant()
	if err == nil {
		t.Fatalf("expected error on sub-ceiling corruption, got stalls=%d", stalls)
	}
	if !errors.Is(err, task.ErrFutureWatermark) {
		t.Errorf("got error %v, want ErrFutureWatermark", err)
	}
}

// 5. Legacy zero/omitted MaxMacroStalls uses effective default (3 * MaxStallStreak or fallback 15)
func TestTaskBudget_EffectiveMaxMacroStalls_LegacyZero(t *testing.T) {
	// Fallback to 15 when neither is set
	bZero := task.TaskBudget{MaxMacroStalls: 0, MaxStallStreak: 0}
	if bZero.EffectiveMaxMacroStalls() != 15 {
		t.Errorf("MaxMacroStalls=0, MaxStallStreak=0: EffectiveMaxMacroStalls() = %d, want 15",
			bZero.EffectiveMaxMacroStalls())
	}

	// Fallback to 15 on negative values
	bNeg := task.TaskBudget{MaxMacroStalls: -10, MaxStallStreak: 0}
	if bNeg.EffectiveMaxMacroStalls() != 15 {
		t.Errorf("MaxMacroStalls=-10, MaxStallStreak=0: EffectiveMaxMacroStalls() = %d, want 15",
			bNeg.EffectiveMaxMacroStalls())
	}

	// Derives 3 * MaxStallStreak when MaxStallStreak > 0
	bStreak5 := task.TaskBudget{MaxMacroStalls: 0, MaxStallStreak: 5}
	if bStreak5.EffectiveMaxMacroStalls() != 15 {
		t.Errorf("MaxMacroStalls=0, MaxStallStreak=5: EffectiveMaxMacroStalls() = %d, want 15",
			bStreak5.EffectiveMaxMacroStalls())
	}

	bStreak4 := task.TaskBudget{MaxMacroStalls: 0, MaxStallStreak: 4}
	if bStreak4.EffectiveMaxMacroStalls() != 12 {
		t.Errorf("MaxMacroStalls=0, MaxStallStreak=4: EffectiveMaxMacroStalls() = %d, want 12 (3*4)",
			bStreak4.EffectiveMaxMacroStalls())
	}

	// Explicit MaxMacroStalls takes precedence over MaxStallStreak
	bExplicit := task.TaskBudget{MaxMacroStalls: 25, MaxStallStreak: 4}
	if bExplicit.EffectiveMaxMacroStalls() != 25 {
		t.Errorf("MaxMacroStalls=25, MaxStallStreak=4: EffectiveMaxMacroStalls() = %d, want 25",
			bExplicit.EffectiveMaxMacroStalls())
	}

	// Verify constant
	if task.DefaultMaxMacroStalls != 15 {
		t.Errorf("DefaultMaxMacroStalls = %d, want 15", task.DefaultMaxMacroStalls)
	}
}

// 6. Nil StepProgress defensive initialization
func TestStore_RearmStepProgress_NilProgressInitialization(t *testing.T) {
	dir := t.TempDir()
	store := task.NewStore(dir)

	pt := task.NewTaskWithID("task-nil-prog", "Test Task", "Objective")
	pt.Steps = append(pt.Steps, task.PlanStep{
		ID:       "step-1",
		Title:    "Initial Step",
		Intent:   task.IntentImplementation,
		Status:   task.StepReady,
		Progress: nil, // explicitly nil
	})
	if err := store.Save(pt); err != nil {
		t.Fatalf("save failed: %v", err)
	}

	rearmed, err := store.RearmTaskStep(context.Background(), pt.ID, "step-1", "operator-1", "initial grant")
	if err != nil {
		t.Fatalf("RearmTaskStep failed: %v", err)
	}

	step := rearmed.FindStep("step-1")
	if step == nil || step.Progress == nil {
		t.Fatal("expected step.Progress to be initialized")
	}
	if step.Progress.CumulativeStalls != 0 {
		t.Errorf("CumulativeStalls = %d, want 0", step.Progress.CumulativeStalls)
	}
	if len(step.Progress.RearmAudits) != 1 {
		t.Fatalf("expected 1 audit record, got %d", len(step.Progress.RearmAudits))
	}
	if step.Progress.RearmAudits[0].GrantID == "" {
		t.Errorf("expected non-empty GrantID")
	}
	if step.Progress.RearmAudits[0].CumulativeStallsAtGrant != 0 {
		t.Errorf("CumulativeStallsAtGrant = %d, want 0", step.Progress.RearmAudits[0].CumulativeStallsAtGrant)
	}
}

// 7. Terminal task rejection without persisted mutation
func TestStore_RearmStepProgress_RejectsTerminalTask(t *testing.T) {
	terminalStates := []task.TaskStatus{task.TaskComplete, task.TaskFailed, task.TaskCancelled}

	for _, status := range terminalStates {
		t.Run(string(status), func(t *testing.T) {
			dir := t.TempDir()
			store := task.NewStore(dir)

			pt := task.NewTaskWithID("task-term-"+string(status), "Terminal Task", "Goal")
			pt.Status = status
			pt.Steps = append(pt.Steps, task.PlanStep{
				ID:     "step-1",
				Title:  "Step 1",
				Intent: task.IntentImplementation,
				Status: task.StepRunning,
				Progress: &task.StepProgress{
					StallStreak:      5,
					CumulativeStalls: 10,
				},
			})
			if err := store.Save(pt); err != nil {
				t.Fatalf("save failed: %v", err)
			}

			path, _ := store.TaskPath(pt.ID)
			beforeBytes, _ := os.ReadFile(path)

			_, err := store.RearmTaskStep(context.Background(), pt.ID, "step-1", "admin", "illegal rearm")
			if !errors.Is(err, task.ErrTerminalTask) {
				t.Fatalf("expected ErrTerminalTask, got: %v", err)
			}

			afterBytes, _ := os.ReadFile(path)
			if string(beforeBytes) != string(afterBytes) {
				t.Fatal("persisted task was modified despite terminal task state rejection")
			}
		})
	}
}

// 8. Terminal step rejection without persisted mutation
func TestStore_RearmStepProgress_RejectsTerminalStep(t *testing.T) {
	terminalStepStates := []task.StepStatus{task.StepComplete, task.StepDone, task.StepFailed, task.StepSkipped}

	for _, stepStatus := range terminalStepStates {
		t.Run(string(stepStatus), func(t *testing.T) {
			dir := t.TempDir()
			store := task.NewStore(dir)

			pt := task.NewTaskWithID("task-step-term-"+string(stepStatus), "Task", "Goal")
			pt.Status = task.TaskBlocked
			pt.Steps = append(pt.Steps, task.PlanStep{
				ID:     "step-term",
				Title:  "Terminal Step",
				Intent: task.IntentImplementation,
				Status: stepStatus,
				Progress: &task.StepProgress{
					StallStreak:      5,
					CumulativeStalls: 10,
				},
			})
			if err := store.Save(pt); err != nil {
				t.Fatalf("save failed: %v", err)
			}

			path, _ := store.TaskPath(pt.ID)
			beforeBytes, _ := os.ReadFile(path)

			_, err := store.RearmTaskStep(context.Background(), pt.ID, "step-term", "admin", "rearm terminal step")
			if err == nil {
				t.Fatal("expected error rearming terminal step, got nil")
			}

			afterBytes, _ := os.ReadFile(path)
			if string(beforeBytes) != string(afterBytes) {
				t.Fatal("persisted task was modified despite terminal step rejection")
			}
		})
	}
}

// 9. Unique Grant IDs and append-only persistence/reload
func TestStore_RearmStepProgress_UniqueGrantIDsAndAppendOnly(t *testing.T) {
	dir := t.TempDir()
	store := task.NewStore(dir)

	taskID := "task-unique-grants"
	pt := task.NewTaskWithID(taskID, "Multi Grant Task", "Goal")
	pt.Status = task.TaskBlocked
	pt.Steps = append(pt.Steps, task.PlanStep{
		ID:     "step-1",
		Title:  "Step",
		Intent: task.IntentImplementation,
		Status: task.StepBlocked,
		Progress: &task.StepProgress{
			StallStreak:      5,
			CumulativeStalls: 10,
		},
	})
	if err := store.Save(pt); err != nil {
		t.Fatalf("save failed: %v", err)
	}

	// Grant 1
	t1, err1 := store.RearmTaskStep(context.Background(), taskID, "step-1", "operator-1", "grant one")
	if err1 != nil {
		t.Fatalf("grant 1 failed: %v", err1)
	}
	if t1.Status != task.TaskPaused {
		t.Errorf("task status after grant 1 = %s, want %s", t1.Status, task.TaskPaused)
	}
	if t1.FindStep("step-1").Status != task.StepRunning {
		t.Errorf("step status after grant 1 = %s, want %s", t1.FindStep("step-1").Status, task.StepRunning)
	}

	// Grant 2
	_, err2 := store.RearmTaskStep(context.Background(), taskID, "step-1", "operator-2", "grant two")
	if err2 != nil {
		t.Fatalf("grant 2 failed: %v", err2)
	}

	// Grant 3
	_, err3 := store.RearmTaskStep(context.Background(), taskID, "step-1", "operator-3", "grant three")
	if err3 != nil {
		t.Fatalf("grant 3 failed: %v", err3)
	}

	// Reload from disk
	reloaded, err := store.Load(taskID)
	if err != nil {
		t.Fatalf("reload failed: %v", err)
	}
	step := reloaded.FindStep("step-1")
	if len(step.Progress.RearmAudits) != 3 {
		t.Fatalf("expected 3 rearm audits, got %d", len(step.Progress.RearmAudits))
	}

	seenIDs := make(map[string]bool)
	for i, audit := range step.Progress.RearmAudits {
		if audit.GrantID == "" {
			t.Errorf("audit [%d] has empty GrantID", i)
		}
		if seenIDs[audit.GrantID] {
			t.Errorf("duplicate GrantID %q at index %d", audit.GrantID, i)
		}
		seenIDs[audit.GrantID] = true
	}

	// Confirm append order and field integrity
	if step.Progress.RearmAudits[0].Operator != "operator-1" || step.Progress.RearmAudits[0].Reason != "grant one" {
		t.Errorf("audit 0 corrupted: %+v", step.Progress.RearmAudits[0])
	}
	if step.Progress.RearmAudits[1].Operator != "operator-2" || step.Progress.RearmAudits[1].Reason != "grant two" {
		t.Errorf("audit 1 corrupted: %+v", step.Progress.RearmAudits[1])
	}
	if step.Progress.RearmAudits[2].Operator != "operator-3" || step.Progress.RearmAudits[2].Reason != "grant three" {
		t.Errorf("audit 2 corrupted: %+v", step.Progress.RearmAudits[2])
	}
}

// 10. Fresh execution lease acquisition and active-run exclusion
func TestStore_RearmTaskStep_ExecutionLeaseAcquisitionAndExclusion(t *testing.T) {
	dir := t.TempDir()
	store := task.NewStore(dir)

	taskID := "task-lease-excl"
	pt := task.NewTaskWithID(taskID, "Lease Exclusion", "Goal")
	pt.Steps = append(pt.Steps, task.PlanStep{
		ID:     "step-1",
		Title:  "Step",
		Intent: task.IntentImplementation,
		Status: task.StepRunning,
	})
	if err := store.Save(pt); err != nil {
		t.Fatalf("save failed: %v", err)
	}

	// Active runner acquires exclusive Tier 2 lease
	activeLease, _, err := store.StartRun(context.Background(), taskID, "run-active", task.LockOptions{Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("StartRun failed: %v", err)
	}

	// Out-of-band administrative RearmTaskStep must be excluded because active run holds lease
	ctxShort, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, rearmErr := store.RearmTaskStep(ctxShort, taskID, "step-1", "admin", "concurrent rearm")
	if rearmErr == nil {
		activeLease.Release()
		t.Fatal("expected RearmTaskStep to fail while active run holds execution lease")
	}

	// Release active run lease
	if err := activeLease.Release(); err != nil {
		t.Fatalf("release active lease failed: %v", err)
	}

	// Now administrative RearmTaskStep must succeed
	rearmed, err := store.RearmTaskStep(context.Background(), taskID, "step-1", "admin", "post-run rearm")
	if err != nil {
		t.Fatalf("RearmTaskStep after release failed: %v", err)
	}
	if len(rearmed.FindStep("step-1").Progress.RearmAudits) != 1 {
		t.Errorf("expected 1 audit record, got %d", len(rearmed.FindStep("step-1").Progress.RearmAudits))
	}
}

// 11. Historical run preservation
func TestStore_RearmStepProgress_HistoricalRunPreservation(t *testing.T) {
	dir := t.TempDir()
	store := task.NewStore(dir)

	taskID := "task-history-preserv"
	pt := task.NewTaskWithID(taskID, "History Preservation", "Goal")
	pt.Status = task.TaskBlocked
	pt.Usage.TotalIterations = 42
	pt.Usage.TotalTokens = 12345
	pt.Runs = []task.TaskRunRecord{
		{
			RunID:       "run-1",
			Outcome:     task.RunNeedsHuman,
			ExitCode:    task.ExitNeedsHuman,
			TurnsUsed:   10,
			Summary:     "step step-1 macro-stall ceiling reached: 10 stalls >= max 10",
			CompletedAt: time.Now().Add(-10 * time.Minute),
		},
	}
	pt.Steps = append(pt.Steps, task.PlanStep{
		ID:     "step-1",
		Title:  "Step",
		Intent: task.IntentImplementation,
		Status: task.StepBlocked,
		Progress: &task.StepProgress{
			CumulativeStalls: 10,
			StallStreak:      5,
		},
	})
	if err := store.Save(pt); err != nil {
		t.Fatalf("save failed: %v", err)
	}

	rearmed, err := store.RearmTaskStep(context.Background(), taskID, "step-1", "supervisor", "clear ceiling")
	if err != nil {
		t.Fatalf("RearmTaskStep failed: %v", err)
	}

	// Historical run record is untouched
	if len(rearmed.Runs) != 1 {
		t.Fatalf("expected 1 run record, got %d", len(rearmed.Runs))
	}
	run := rearmed.Runs[0]
	if run.RunID != "run-1" || run.Outcome != task.RunNeedsHuman || run.ExitCode != task.ExitNeedsHuman {
		t.Errorf("historical run modified: %+v", run)
	}
	if run.Summary != "step step-1 macro-stall ceiling reached: 10 stalls >= max 10" {
		t.Errorf("historical run summary modified: %q", run.Summary)
	}

	// Usage metrics are untouched
	if rearmed.Usage.TotalIterations != 42 || rearmed.Usage.TotalTokens != 12345 {
		t.Errorf("usage metrics modified: %+v", rearmed.Usage)
	}

	// Task status transitioned to TaskPaused
	if rearmed.Status != task.TaskPaused {
		t.Errorf("task status = %s, want %s", rearmed.Status, task.TaskPaused)
	}
}
