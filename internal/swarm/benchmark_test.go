package swarm

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"forcefield/internal/task"
)

func buildBenchmarkSwarmState(n int) *SwarmState {
	state := NewSwarmState("bench-proj", 8)
	now := time.Now()
	for i := 0; i < n; i++ {
		stepID := fmt.Sprintf("step-%d", i)
		workerID := fmt.Sprintf("worker-%d", i%8)
		asgn := AssignmentRecord{
			AssignmentID: fmt.Sprintf("asgn-%d", i),
			StepID:       stepID,
			WorkerID:     workerID,
			AgentType:    "coding",
			Status:       AssignmentCompleted,
			StartedAt:    now.Add(-10 * time.Minute),
			CompletedAt:  now,
		}
		state.Assignments = append(state.Assignments, asgn)
	}
	for i := 0; i < 8; i++ {
		wID := fmt.Sprintf("worker-%d", i)
		state.Workers[wID] = WorkerRecord{
			WorkerID:      wID,
			AgentType:     "coding",
			Status:        WorkerIdle,
			LastHeartbeat: now,
		}
	}
	return state
}

func BenchmarkSaveSwarm_Steps(b *testing.B) {
	for _, n := range []int{10, 50, 100, 500, 1000, 5000, 10000} {
		b.Run(fmt.Sprintf("steps=%d", n), func(b *testing.B) {
			dir := b.TempDir()
			store := NewStore(task.NewStore(dir))
			state := buildBenchmarkSwarmState(n)
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if err := store.SaveSwarm(state); err != nil {
					b.Fatalf("SaveSwarm: %v", err)
				}
			}
			b.ReportAllocs()
		})
	}
}

func BenchmarkArchiveAssignments(b *testing.B) {
	for _, n := range []int{500, 1000, 5000, 10000} {
		b.Run(fmt.Sprintf("assignments=%d", n), func(b *testing.B) {
			dir := b.TempDir()
			taskStore := task.NewStore(dir)
			store := NewStore(taskStore)
			projectID := fmt.Sprintf("bench-archive-%d", n)

			pt := task.NewTaskWithID(projectID, "Bench Archive", "Test")
			state := buildBenchmarkSwarmState(n)
			state.ProjectID = projectID
			ctx := context.Background()
			if err := store.CreateProject(ctx, pt, state); err != nil {
				b.Fatalf("create project: %v", err)
			}

			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				// Re-seed if needed
				_, err := store.ArchiveAssignments(ctx, projectID, 100)
				if err != nil {
					b.Fatalf("ArchiveAssignments: %v", err)
				}
			}
			b.ReportAllocs()
		})
	}
}

func BenchmarkLoadSwarm_HBFiles(b *testing.B) {
	for _, w := range []int{3, 8, 20} {
		b.Run(fmt.Sprintf("workers=%d", w), func(b *testing.B) {
			dir := b.TempDir()
			store := NewStore(task.NewStore(dir))
			state := NewSwarmState("bench-hb", w)
			now := time.Now()
			for i := 0; i < w; i++ {
				wID := fmt.Sprintf("worker-%d", i)
				state.Workers[wID] = WorkerRecord{
					WorkerID:      wID,
					AgentType:     "coding",
					Status:        WorkerBusy,
					LastHeartbeat: now.Add(-time.Minute),
				}
				hbPath := filepath.Join(dir, fmt.Sprintf("bench-hb.%s.hb", wID))
				_ = os.WriteFile(hbPath, []byte(now.Format(time.RFC3339Nano)), 0600)
			}
			if err := store.SaveSwarm(state); err != nil {
				b.Fatalf("SaveSwarm: %v", err)
			}
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				_, err := store.LoadSwarm("bench-hb")
				if err != nil {
					b.Fatalf("LoadSwarm: %v", err)
				}
			}
			b.ReportAllocs()
		})
	}
}

func BenchmarkHeartbeat_Atomic(b *testing.B) {
	dir := b.TempDir()
	store := NewStore(task.NewStore(dir))
	projectID := "bench-atomic-hb"
	workerID := "worker-1"
	ctx := context.Background()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := store.Heartbeat(ctx, projectID, workerID); err != nil {
			b.Fatalf("Heartbeat: %v", err)
		}
	}
	b.ReportAllocs()
}

func BenchmarkClaimRelease_Sequential(b *testing.B) {
	dir := b.TempDir()
	taskStore := task.NewStore(dir)
	store := NewStore(taskStore)
	projectID := "bench-claim-seq"

	pt := task.NewTaskWithID(projectID, "Bench", "Bench")
	pt.Steps = []task.PlanStep{
		{ID: "step-1", Title: "Step 1", Status: task.StepReady, MaxRetries: 1000000},
	}
	state := NewSwarmState(projectID, 2)
	_ = store.CreateProject(context.Background(), pt, state)

	ctx := context.Background()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		lease, _, _, err := store.ClaimStep(ctx, projectID, "step-1", "worker-1", "coding")
		if err != nil {
			b.Fatalf("ClaimStep: %v", err)
		}
		_, _, err = store.ReleaseStep(ctx, lease, task.StepReady, "")
		if err != nil {
			b.Fatalf("ReleaseStep: %v", err)
		}
	}
	b.ReportAllocs()
}

func BenchmarkReleaseStepsBatch_32Steps(b *testing.B) {
	ctx := context.Background()
	const numSteps = 32

	for i := 0; i < b.N; i++ {
		b.StopTimer()
		dir := b.TempDir()
		store := NewStore(task.NewStore(dir))
		projectID := fmt.Sprintf("bench-rel-batch-%d", i)

		pt := task.NewTaskWithID(projectID, "Bench Batch Release", "Bench")
		steps := make([]task.PlanStep, numSteps)
		claimReqs := make([]StepClaimRequest, numSteps)
		for s := 0; s < numSteps; s++ {
			sID := fmt.Sprintf("step-%02d", s)
			wID := fmt.Sprintf("worker-%02d", s)
			steps[s] = task.PlanStep{
				ID:            sID,
				Title:         fmt.Sprintf("Step %d", s),
				Status:        task.StepReady,
				AssignedAgent: "coding",
				MaxRetries:    1000000,
			}
			claimReqs[s] = StepClaimRequest{
				StepID:    sID,
				WorkerID:  wID,
				AgentType: "coding",
			}
		}
		pt.Steps = steps
		_ = store.CreateProject(ctx, pt, NewSwarmState(projectID, numSteps))

		summary, err := store.ClaimStepsBatch(ctx, projectID, claimReqs)
		if err != nil || summary.ClaimedCount != numSteps {
			b.Fatalf("ClaimStepsBatch: %v", err)
		}

		releaseReqs := make([]StepReleaseRequest, numSteps)
		for s, res := range summary.Results {
			releaseReqs[s] = StepReleaseRequest{
				Lease:     res.Lease,
				Outcome:   task.StepComplete,
				ErrReason: "",
			}
		}

		b.StartTimer()
		relSummary, err := store.ReleaseStepsBatch(ctx, projectID, releaseReqs)
		b.StopTimer()

		if err != nil || relSummary.ReleasedCount != numSteps {
			b.Fatalf("ReleaseStepsBatch: %v", err)
		}
	}
	b.ReportAllocs()
}

func BenchmarkReleaseStep_Sequential_32Steps(b *testing.B) {
	ctx := context.Background()
	const numSteps = 32

	for i := 0; i < b.N; i++ {
		b.StopTimer()
		dir := b.TempDir()
		store := NewStore(task.NewStore(dir))
		projectID := fmt.Sprintf("bench-rel-seq-%d", i)

		pt := task.NewTaskWithID(projectID, "Bench Seq Release", "Bench")
		steps := make([]task.PlanStep, numSteps)
		claimReqs := make([]StepClaimRequest, numSteps)
		for s := 0; s < numSteps; s++ {
			sID := fmt.Sprintf("step-%02d", s)
			wID := fmt.Sprintf("worker-%02d", s)
			steps[s] = task.PlanStep{
				ID:            sID,
				Title:         fmt.Sprintf("Step %d", s),
				Status:        task.StepReady,
				AssignedAgent: "coding",
				MaxRetries:    1000000,
			}
			claimReqs[s] = StepClaimRequest{
				StepID:    sID,
				WorkerID:  wID,
				AgentType: "coding",
			}
		}
		pt.Steps = steps
		_ = store.CreateProject(ctx, pt, NewSwarmState(projectID, numSteps))

		summary, err := store.ClaimStepsBatch(ctx, projectID, claimReqs)
		if err != nil || summary.ClaimedCount != numSteps {
			b.Fatalf("ClaimStepsBatch: %v", err)
		}

		b.StartTimer()
		for _, res := range summary.Results {
			_, _, err := store.ReleaseStep(ctx, res.Lease, task.StepComplete, "")
			if err != nil {
				b.Fatalf("ReleaseStep: %v", err)
			}
		}
		b.StopTimer()
	}
	b.ReportAllocs()
}
