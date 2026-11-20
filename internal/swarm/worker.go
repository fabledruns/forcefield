package swarm

import (
	"context"
	"fmt"
	"strings"
	"time"

	"forcefield/internal/providers"
	"forcefield/internal/runtime"
	"forcefield/internal/task"
)

// RuntimeFactory creates an isolated, configured runtime instance for a worker.
type RuntimeFactory func(agentType string) (*runtime.Runtime, error)

// Worker executes an assigned plan step on behalf of the swarm.
type Worker struct {
	WorkerID       string
	AgentType      string
	Store          *Store
	WorkspaceDir   string
	RuntimeFactory RuntimeFactory
	Config         SwarmConfig
}

// NewWorker initializes an isolated Worker instance.
func NewWorker(
	workerID string,
	agentType string,
	store *Store,
	wsDir string,
	factory RuntimeFactory,
	cfg SwarmConfig,
) *Worker {
	if agentType == "" {
		agentType = cfg.DefaultAgent
	}
	if agentType == "" {
		agentType = "coding"
	}
	return &Worker{
		WorkerID:       workerID,
		AgentType:      agentType,
		Store:          store,
		WorkspaceDir:   wsDir,
		RuntimeFactory: factory,
		Config:         cfg,
	}
}

// BuildStepPrompt constructs a structured prompt injecting step objectives, target boundaries,
// and upstream dependency discoveries for cross-agent context handoff.
func (w *Worker) BuildStepPrompt(pt *task.PersistentTask, step *task.PlanStep) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Swarm Worker Task Assignment: %s (Step %s)\n\n", step.Title, step.ID)
	fmt.Fprintf(&b, "**Objective:** %s\n", pt.Objective)
	fmt.Fprintf(&b, "**Intent:** %s\n", step.Intent)
	if step.Description != "" {
		fmt.Fprintf(&b, "**Description:** %s\n", step.Description)
	}

	if len(step.TargetFiles) > 0 {
		fmt.Fprintf(&b, "\n**Declared Target Files:**\n")
		for _, f := range step.TargetFiles {
			fmt.Fprintf(&b, "- `%s`\n", f)
		}
	} else if step.DynamicTargets {
		fmt.Fprintf(&b, "\n**Target Scope:** Dynamic target bootstrap mode enabled. Explore repository minimally and declare/modify targets.\n")
	}

	if len(step.Evidence.VerificationCmd) > 0 {
		fmt.Fprintf(&b, "\n**Authorized Verification Command:** `%s`\n", strings.Join(step.Evidence.VerificationCmd, " "))
	}

	// Cross-Agent Result Handoff: inject upstream discoveries and artifact baselines
	hasUpstream := false
	for _, depID := range step.Dependencies {
		dep := pt.FindStep(depID)
		if dep == nil {
			continue
		}
		if !hasUpstream {
			fmt.Fprintf(&b, "\n### Upstream Prerequisite Discoveries & Evidence:\n")
			hasUpstream = true
		}
		fmt.Fprintf(&b, "- **Prerequisite %s (%s):**\n", dep.ID, dep.Title)
		if len(dep.Evidence.Discoveries) > 0 {
			for _, disc := range dep.Evidence.Discoveries {
				fmt.Fprintf(&b, "  - Discovery: %s\n", disc)
			}
		}
		if len(dep.Evidence.FileHashes) > 0 {
			for fPath := range dep.Evidence.FileHashes {
				fmt.Fprintf(&b, "  - Verified Artifact: `%s`\n", fPath)
			}
		}
	}

	fmt.Fprintf(&b, "\nExecute this assigned unit of work thoroughly, verify your changes, and conclude when complete.\n")
	return b.String()
}

// Execute runs the step execution loop with heartbeat maintenance and atomic settlement.
func (w *Worker) Execute(ctx context.Context, pt *task.PersistentTask, step *task.PlanStep, lease *task.WorkerLease) (*task.PlanStep, error) {
	if lease == nil || !lease.IsValid() {
		return nil, fmt.Errorf("worker %s: valid worker lease required to execute step %s", w.WorkerID, step.ID)
	}

	// 1. Start background heartbeat loop
	hbCtx, cancelHB := context.WithCancel(ctx)
	defer cancelHB()

	go func() {
		interval := w.Config.HeartbeatInterval
		if interval <= 0 {
			interval = 2 * time.Second
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		for {
			select {
			case <-hbCtx.Done():
				return
			case <-ticker.C:
				_ = w.Store.Heartbeat(context.Background(), pt.ID, w.WorkerID)
			}
		}
	}()

	// 2. Instantiate isolated runtime for this worker's specialized agent
	rt, err := w.RuntimeFactory(w.AgentType)
	if err != nil {
		_, _, _ = w.Store.ReleaseStep(context.Background(), lease, task.StepFailed, err.Error())
		return nil, fmt.Errorf("worker %s creating runtime (%s): %w", w.WorkerID, w.AgentType, err)
	}

	// 3. Prepare task binding for runtime execution
	binding := runtime.TaskBinding{
		TaskID:       pt.ID,
		StepID:       step.ID,
		Store:        w.Store.TaskStore(),
		WorkspaceDir: w.WorkspaceDir,
		WorkerLease:  lease,
	}
	stepCtx := runtime.WithTaskBinding(ctx, binding)

	// 4. Build prompt and invoke StreamChat
	prompt := w.BuildStepPrompt(pt, step)
	msgs := []providers.Message{
		{
			Role:    providers.UserRole,
			Content: prompt,
		},
	}

	events, err := rt.StreamChat(stepCtx, msgs)
	if err != nil {
		_, _, _ = w.Store.ReleaseStep(context.Background(), lease, task.StepFailed, err.Error())
		return nil, fmt.Errorf("worker %s StreamChat failed: %w", w.WorkerID, err)
	}

	// 5. Drain events and monitor for errors
	var finalErr error
	for ev := range events {
		if ev.Type == runtime.EventError && ev.Err != nil {
			finalErr = ev.Err
		}
	}

	// 6. Inspect step state on disk to determine actual outcome
	loadedTask, err := w.Store.TaskStore().Load(pt.ID)
	if err != nil {
		_, _, _ = w.Store.ReleaseStep(context.Background(), lease, task.StepFailed, err.Error())
		return nil, fmt.Errorf("worker %s loading task after run: %w", w.WorkerID, err)
	}

	loadedStep := loadedTask.FindStep(step.ID)
	if loadedStep == nil {
		_, _, _ = w.Store.ReleaseStep(context.Background(), lease, task.StepFailed, "step missing after run")
		return nil, fmt.Errorf("worker %s: step %s not found after run", w.WorkerID, step.ID)
	}

	finalStatus := loadedStep.Status
	errReason := ""
	if finalErr != nil {
		errReason = finalErr.Error()
	}

	// If step status wasn't set to StepComplete or StepBlocked by evaluator on disk,
	// ensure that any step with required verification commands cannot falsely complete.
	if finalStatus == task.StepRunning {
		if finalErr != nil {
			finalStatus = task.StepFailed
		} else if len(loadedStep.Evidence.VerificationCmd) > 0 && (loadedStep.Evidence.ExecutedCmd == "" || loadedStep.Evidence.VerificationExit != 0) {
			finalStatus = task.StepFailed
			errReason = fmt.Sprintf("step %s ended without satisfying required verification evidence", step.ID)
		} else {
			finalStatus = task.StepComplete
		}
	}

	// 7. Conclude step assignment under Tier 1 lock and release Tier 3 lease
	updatedTask, _, releaseErr := w.Store.ReleaseStep(context.Background(), lease, finalStatus, errReason)
	if releaseErr != nil {
		return nil, fmt.Errorf("worker %s releasing step: %w", w.WorkerID, releaseErr)
	}

	return updatedTask.FindStep(step.ID), nil
}
