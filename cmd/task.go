package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"forcefield/internal/config"
	"forcefield/internal/process"
	"forcefield/internal/providers"
	"forcefield/internal/recovery"
	"forcefield/internal/runtime"
	"forcefield/internal/signals"
	"forcefield/internal/task"
)

// taskStoreResolver returns the task store for the current project.
// Package variable so tests can inject an isolated store in a temp directory.
var taskStoreResolver = func() (*task.Store, error) {
	return task.DefaultStore(), nil
}

// taskRunRunner executes a task session. Package var so tests can stub headless runs.
var taskRunRunner = runTaskSession

// taskResumeRunner resumes a task session. Package var so tests can stub resumes.
var taskResumeRunner = resumeTaskSession

var (
	taskMaxTurns      int
	taskRearmStep     string
	taskRearmReason   string
	taskRearmOperator string

	taskCreateTitle         string
	taskCreateID            string
	taskCreateMaxTurns      int
	taskCreateMaxRuns       int
	taskCreateMaxIterations int
	taskCreateIntent        string
	taskCreateTargets       []string
	taskCreateVerify        string
)

func resetTaskCreateFlags(cmd *cobra.Command) {
	taskCreateTitle = ""
	taskCreateID = ""
	taskCreateMaxTurns = 30
	taskCreateMaxRuns = 10
	taskCreateMaxIterations = 0
	taskCreateIntent = "implementation"
	taskCreateTargets = nil
	taskCreateVerify = ""
	if cmd != nil && cmd.Flags() != nil {
		_ = cmd.Flags().Set("title", "")
		_ = cmd.Flags().Set("id", "")
		_ = cmd.Flags().Set("max-turns", "30")
		_ = cmd.Flags().Set("max-runs", "10")
		_ = cmd.Flags().Set("max-iterations", "0")
		_ = cmd.Flags().Set("intent", "implementation")
		if f := cmd.Flags().Lookup("target"); f != nil {
			if sv, ok := f.Value.(pflag.SliceValue); ok {
				_ = sv.Replace(nil)
			}
		}
		_ = cmd.Flags().Set("verify", "")
	}
}

var taskCmd = &cobra.Command{
	Use:   "task",
	Short: "Manage and execute persistent tasks",
	Long: `Manage and execute persistent tasks under the Babbage task controller.

Persistent tasks maintain durable plan DAGs, multi-run budgets, anti-stall
evaluations, human steering directives, and non-destructive workspaces across runs.`,
}

var taskCreateCmd = &cobra.Command{
	Use:   "create <objective>",
	Short: "Initialize and persist a new persistent task",
	Long: `Initialize and persist a valid Babbage persistent task without starting an execution run.

The task is created in pending state with an initial ready step (step-1) matching the
specified intent, ready for subsequent execution via 'ff task run <task-id>'.`,
	Args: cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		defer resetTaskCreateFlags(cmd)

		objective := strings.TrimSpace(strings.Join(args, " "))
		if objective == "" {
			return errors.New("task objective cannot be empty")
		}

		title := strings.TrimSpace(taskCreateTitle)
		if title == "" {
			title = objective
		}

		taskID := strings.TrimSpace(taskCreateID)
		if taskID != "" && !task.ValidID(taskID) {
			return fmt.Errorf("%w: %q", task.ErrInvalidTaskID, taskID)
		}

		var stepIntent task.StepIntent
		switch strings.ToLower(strings.TrimSpace(taskCreateIntent)) {
		case string(task.IntentResearch):
			stepIntent = task.IntentResearch
		case string(task.IntentImplementation), "":
			stepIntent = task.IntentImplementation
		case string(task.IntentDebugging):
			stepIntent = task.IntentDebugging
		case string(task.IntentVerification):
			stepIntent = task.IntentVerification
		default:
			return fmt.Errorf("invalid intent %q: must be one of research, implementation, debugging, verification", taskCreateIntent)
		}

		if taskCreateMaxTurns < 0 {
			return fmt.Errorf("invalid --max-turns (%d): must be non-negative", taskCreateMaxTurns)
		}
		if taskCreateMaxRuns < 0 {
			return fmt.Errorf("invalid --max-runs (%d): must be non-negative", taskCreateMaxRuns)
		}
		if taskCreateMaxIterations < 0 {
			return fmt.Errorf("invalid --max-iterations (%d): must be non-negative", taskCreateMaxIterations)
		}

		var t *task.PersistentTask
		if taskID != "" {
			t = task.NewTaskWithID(taskID, title, objective)
		} else {
			t = task.NewTask(title, objective)
		}

		t.Budget.MaxTurnsPerRun = taskCreateMaxTurns
		t.Budget.MaxRuns = taskCreateMaxRuns
		t.Budget.MaxIterations = taskCreateMaxIterations

		initialStep := task.PlanStep{
			ID:     "step-1",
			Title:  title,
			Intent: stepIntent,
			Status: task.StepReady,
		}
		if len(taskCreateTargets) > 0 {
			canonicalTargets, err := task.CanonicalizeTargetFiles(taskCreateTargets)
			if err != nil {
				return fmt.Errorf("invalid target file declaration: %w", err)
			}
			initialStep.TargetFiles = canonicalTargets
			initialStep.DynamicTargets = false
		} else {
			if stepIntent == task.IntentImplementation {
				initialStep.DynamicTargets = true
			}
		}

		if strings.TrimSpace(taskCreateVerify) != "" {
			initialStep.Evidence.VerificationCmd = strings.Fields(taskCreateVerify)
		} else {
			wsRoot, _ := runtime.ResolveWorkspace(nil)
			if wsRoot == "" {
				wsRoot, _ = os.Getwd()
			}
			if _, err := os.Stat(filepath.Join(wsRoot, "go.mod")); err == nil {
				initialStep.Evidence.VerificationCmd = []string{"go", "test", "./..."}
			}
		}

		t.Steps = []task.PlanStep{initialStep}
		t.ActiveStepID = "step-1"

		store, err := taskStoreResolver()
		if err != nil {
			return err
		}

		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()

		if err := store.CreateTask(ctx, t); err != nil {
			return fmt.Errorf("creating task: %w", err)
		}

		taskPath, _ := store.TaskPath(t.ID)
		w := cmd.OutOrStdout()
		iterStr := "unlimited"
		if t.Budget.MaxIterations > 0 {
			iterStr = fmt.Sprintf("%d", t.Budget.MaxIterations)
		}
		fmt.Fprintf(w, "Task created successfully:\n")
		fmt.Fprintf(w, "  ID:             %s\n", t.ID)
		fmt.Fprintf(w, "  Title:          %s\n", t.Title)
		fmt.Fprintf(w, "  Status:         %s\n", t.Status)
		fmt.Fprintf(w, "  Initial Step:   step-1 (%s, %s)\n", stepIntent, task.StepReady)
		fmt.Fprintf(w, "  Budget:         max_runs=%d, max_turns/run=%d, max_iterations=%s, max_macro_stalls=%d\n",
			t.Budget.MaxRuns, t.Budget.MaxTurnsPerRun, iterStr, t.Budget.EffectiveMaxMacroStalls())
		fmt.Fprintf(w, "  Store Path:     %s\n", taskPath)
		fmt.Fprintf(w, "\nNext steps:\n")
		fmt.Fprintf(w, "  Execute this task:    ff task run %s\n", t.ID)
		fmt.Fprintf(w, "  Inspect status:       ff task status %s\n", t.ID)
		return nil
	},
}

var taskRunCmd = &cobra.Command{
	Use:   "run <task-id> [prompt]",
	Short: "Execute a task-backed run",
	Long: `Start or continue a bounded agent run bound to a persistent task.

The run executes with a fresh execution lease and enforces step intent, turn budgets,
and anti-stall progress evaluation.`,
	Args: cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		taskID := args[0]
		prompt := ""
		if len(args) > 1 {
			prompt = strings.TrimSpace(strings.Join(args[1:], " "))
		}
		sigCoord := signals.NewCoordinator(context.Background())
		defer func() { _ = sigCoord.Close() }()
		sigCoord.RegisterEmergencyHook(process.KillAll)
		ctx := sigCoord.Context()

		code, err := taskRunRunner(ctx, taskID, prompt, taskMaxTurns)
		if err != nil {
			if code == 1 {
				return err
			}
			fmt.Fprintln(os.Stderr, err.Error())
			osExit(code)
			return nil
		}
		if code == recovery.ExitPaused {
			osExit(recovery.ExitPaused)
			return nil
		}
		return nil
	},
}

var taskResumeCmd = &cobra.Command{
	Use:   "resume <task-id>",
	Short: "Resume execution of a paused or yielding task",
	Long: `Resume a paused, interrupted, or yielded task with a fresh execution lease.

Resumes from the most recent session history of the task while preserving DAG progress,
step evidence, and pending steering directives.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		taskID := args[0]
		sigCoord := signals.NewCoordinator(context.Background())
		defer func() { _ = sigCoord.Close() }()
		sigCoord.RegisterEmergencyHook(process.KillAll)
		ctx := sigCoord.Context()

		code, err := taskResumeRunner(ctx, taskID, taskMaxTurns)
		if err != nil {
			if code == 1 {
				return err
			}
			fmt.Fprintln(os.Stderr, err.Error())
			osExit(code)
			return nil
		}
		if code == recovery.ExitPaused {
			osExit(recovery.ExitPaused)
			return nil
		}
		return nil
	},
}

var taskStatusCmd = &cobra.Command{
	Use:   "status [task-id]",
	Short: "Show status and diagnostics for a task, or list all tasks",
	Long: `Inspect persistent task state, progress evaluation, budgets, steering directives,
and rearm audits. If no task ID is provided, lists all tasks in the project store.`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		store, err := taskStoreResolver()
		if err != nil {
			return err
		}
		if len(args) == 0 {
			tasks, err := store.List()
			if err != nil {
				return fmt.Errorf("listing tasks: %w", err)
			}
			printTaskList(cmd.OutOrStdout(), tasks)
			return nil
		}
		taskID := args[0]
		t, err := store.Load(taskID)
		if err != nil {
			return fmt.Errorf("loading task %s: %w", taskID, err)
		}
		printTaskDetails(cmd.OutOrStdout(), store, t)
		return nil
	},
}

var taskPauseCmd = &cobra.Command{
	Use:   "pause <task-id> [reason]",
	Short: "Pause an active or pending task",
	Long: `Transition a task to paused state under the Tier 1 data lock, interrupting any
dangling active run record with ExitPaused (7).`,
	Args: cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		taskID := args[0]
		reason := "paused by operator via CLI"
		if len(args) > 1 {
			reason = strings.TrimSpace(strings.Join(args[1:], " "))
		}
		store, err := taskStoreResolver()
		if err != nil {
			return err
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()

		if err := store.PauseTask(ctx, taskID, reason); err != nil {
			return fmt.Errorf("pause task %s: %w", taskID, err)
		}
		fmt.Printf("Task %s paused: %s\n", taskID, reason)
		return nil
	},
}

var taskCancelCmd = &cobra.Command{
	Use:   "cancel <task-id> [reason]",
	Short: "Permanently cancel a task",
	Long: `Transition a task to terminal TaskCancelled state. Cancelled tasks release locks
and cannot be resumed or restarted.`,
	Args: cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		taskID := args[0]
		reason := "cancelled by operator via CLI"
		if len(args) > 1 {
			reason = strings.TrimSpace(strings.Join(args[1:], " "))
		}
		store, err := taskStoreResolver()
		if err != nil {
			return err
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()

		if err := store.CancelTask(ctx, taskID, reason); err != nil {
			return fmt.Errorf("cancel task %s: %w", taskID, err)
		}
		fmt.Printf("Task %s cancelled: %s\n", taskID, reason)
		return nil
	},
}

var taskSteerCmd = &cobra.Command{
	Use:   "steer <task-id> <directive>",
	Short: "Enqueue a steering directive for an active or paused task",
	Long: `Enqueue an operator directive into the task's durable steering queue under the Tier 1
data lock. Directives are delivered at safe model turn boundaries.`,
	Args: cobra.MinimumNArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		taskID := args[0]
		directive := strings.TrimSpace(strings.Join(args[1:], " "))
		if directive == "" {
			return errors.New("directive cannot be empty")
		}
		store, err := taskStoreResolver()
		if err != nil {
			return err
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()

		rec, err := store.EnqueueSteering(ctx, taskID, directive)
		if err != nil {
			return fmt.Errorf("enqueue steering for task %s: %w", taskID, err)
		}
		fmt.Printf("Enqueued steering directive %s for task %s (status: %s)\n", rec.ID, taskID, rec.Status)
		return nil
	},
}

var taskRearmCmd = &cobra.Command{
	Use:   "rearm <task-id>",
	Short: "Grant an assisted rearm for a stalled or blocked task step",
	Long: `Append an audited operator grant to authorize bounded continuation after a macro-stall
ceiling or streak yield. Preserves monotonic cumulative stalls and resets streak counters.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		taskID := args[0]
		store, err := taskStoreResolver()
		if err != nil {
			return err
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()

		t, err := store.Load(taskID)
		if err != nil {
			return fmt.Errorf("loading task %s to rearm: %w", taskID, err)
		}

		stepID := strings.TrimSpace(taskRearmStep)
		if stepID == "" {
			if t.ActiveStepID != "" {
				stepID = t.ActiveStepID
			} else {
				for _, s := range t.Steps {
					if s.Progress != nil {
						stallsSince, _ := s.Progress.StallsSinceLastGrant()
						if stallsSince >= t.Budget.EffectiveMaxMacroStalls() {
							stepID = s.ID
							break
						}
					}
					if s.Status == task.StepBlocked || s.Status == task.StepRunning {
						stepID = s.ID
					}
				}
			}
		}
		if stepID == "" {
			return fmt.Errorf("task %s has no active step; specify --step <step-id>", taskID)
		}

		operator := strings.TrimSpace(taskRearmOperator)
		if operator == "" {
			operator = os.Getenv("USER")
			if operator == "" {
				operator = os.Getenv("USERNAME")
			}
			if operator == "" {
				operator = "operator"
			}
		}

		reason := strings.TrimSpace(taskRearmReason)
		if reason == "" {
			reason = "operator grant via CLI"
		}

		updatedTask, err := store.RearmTaskStep(ctx, taskID, stepID, operator, reason)
		if err != nil {
			return fmt.Errorf("rearm task %s step %s: %w", taskID, stepID, err)
		}

		var lastGrantID string
		var stallsAtGrant int
		if step := updatedTask.FindStep(stepID); step != nil && step.Progress != nil && len(step.Progress.RearmAudits) > 0 {
			lastAudit := step.Progress.RearmAudits[len(step.Progress.RearmAudits)-1]
			lastGrantID = lastAudit.GrantID
			stallsAtGrant = lastAudit.CumulativeStallsAtGrant
		}

		fmt.Printf("Successfully rearmed task %s step %s (grant: %s, stalls: %d, status: %s)\n",
			taskID, stepID, lastGrantID, stallsAtGrant, updatedTask.Status)
		return nil
	},
}

func runTaskSession(ctx context.Context, taskID string, prompt string, maxTurns int) (int, error) {
	store, err := taskStoreResolver()
	if err != nil {
		return 1, err
	}
	t, err := store.Load(taskID)
	if err != nil {
		return 1, fmt.Errorf("task %q not found: %w", taskID, err)
	}
	if t.Status == task.TaskCancelled {
		return recovery.ExitTerminal, fmt.Errorf("task %q is cancelled and cannot be run", taskID)
	}
	if t.Status == task.TaskComplete {
		return recovery.ExitOK, fmt.Errorf("task %q is already complete", taskID)
	}
	if t.Status == task.TaskBlocked {
		return recovery.ExitNeedsHuman, fmt.Errorf("task %q is blocked (macro stall ceiling reached); run 'ff task rearm %s' before running", taskID, taskID)
	}

	cfg, err := config.Load()
	if err != nil {
		return 1, err
	}
	if maxTurns > 0 {
		if cfg.Agent.MaxIterations <= 0 || cfg.Agent.MaxIterations > maxTurns {
			cfg.Agent.MaxIterations = maxTurns
		}
		for name, profile := range cfg.Agents {
			if profile.MaxIterations <= 0 || profile.MaxIterations > maxTurns {
				profile.MaxIterations = maxTurns
				cfg.Agents[name] = profile
			}
		}
	}

	rt, err := runtime.NewFromConfig(cfg)
	if err != nil {
		return 1, err
	}
	defer func() { _ = rt.Close() }()

	reportMCPWarnings(rt.MCPWarnings())

	if strings.TrimSpace(prompt) == "" {
		if t.Objective != "" {
			prompt = t.Objective
		} else if t.Title != "" {
			prompt = t.Title
		} else {
			prompt = "Execute next task step"
		}
	}

	msgs := []providers.Message{
		{
			Role:    providers.UserRole,
			Content: prompt,
		},
	}

	resp, status, warns, err := runHeadlessSession(ctx, rt, msgs, taskID)
	if err != nil {
		if task.IsPauseRequested(ctx, err) {
			fmt.Printf("Task %s paused by operator (run 'ff task resume %s' to continue)\n", taskID, taskID)
			return recovery.ExitPaused, nil
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return 1, fmt.Errorf("operation cancelled: %w", err)
		}
		return 1, err
	}
	reportMCPWarnings(warns)
	if resp.Content != "" {
		fmt.Println(resp.Content)
	}

	switch status {
	case runtime.StatusVerified:
		return recovery.ExitOK, nil
	case runtime.StatusBlocked:
		return recovery.ExitNeedsHuman, fmt.Errorf("task blocked during execution")
	default:
		return recovery.ExitUnverified, fmt.Errorf("task run finished unverified (status %q)", string(status))
	}
}

func resumeTaskSession(ctx context.Context, taskID string, maxTurns int) (int, error) {
	store, err := taskStoreResolver()
	if err != nil {
		return 1, err
	}
	t, err := store.Load(taskID)
	if err != nil {
		return 1, fmt.Errorf("task %q not found: %w", taskID, err)
	}
	if t.Status == task.TaskCancelled {
		return recovery.ExitTerminal, fmt.Errorf("task %q is cancelled and cannot be resumed", taskID)
	}
	if t.Status == task.TaskComplete {
		return recovery.ExitOK, fmt.Errorf("task %q is already complete", taskID)
	}
	if t.Status == task.TaskBlocked {
		return recovery.ExitNeedsHuman, fmt.Errorf("task %q is blocked (macro stall ceiling reached); run 'ff task rearm %s' before resuming", taskID, taskID)
	}

	var resumeSessID string
	for i := len(t.Runs) - 1; i >= 0; i-- {
		if t.Runs[i].SessionID != "" {
			resumeSessID = t.Runs[i].SessionID
			break
		}
	}

	if resumeSessID != "" {
		return resumeRunner(ctx, resumeSessID, maxTurns, taskID)
	}

	return taskRunRunner(ctx, taskID, "", maxTurns)
}

func printTaskList(w io.Writer, tasks []task.PersistentTask) {
	if len(tasks) == 0 {
		fmt.Fprintln(w, "No persistent tasks found.")
		return
	}
	tw := tabwriter.NewWriter(w, 2, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tSTATUS\tSTEPS\tRUNS\tTITLE")
	for _, t := range tasks {
		stepsSummary := fmt.Sprintf("%d steps", len(t.Steps))
		runsSummary := fmt.Sprintf("%d runs", len(t.Runs))
		title := t.Title
		if len(title) > 40 {
			title = title[:37] + "..."
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", t.ID, t.Status, stepsSummary, runsSummary, title)
	}
	_ = tw.Flush()
}

func printTaskDetails(w io.Writer, store *task.Store, t *task.PersistentTask) {
	fmt.Fprintf(w, "Task:        %s\n", t.ID)
	fmt.Fprintf(w, "Title:       %s\n", t.Title)
	if t.Objective != "" {
		fmt.Fprintf(w, "Objective:   %s\n", t.Objective)
	}
	fmt.Fprintf(w, "Status:      %s\n", t.Status)
	fmt.Fprintf(w, "Created:     %s\n", t.CreatedAt.Format(time.RFC3339))
	fmt.Fprintf(w, "Updated:     %s\n", t.UpdatedAt.Format(time.RFC3339))
	if t.ActiveRunID != "" {
		fmt.Fprintf(w, "Active Run:  %s\n", t.ActiveRunID)
	}
	if t.ActiveStepID != "" {
		fmt.Fprintf(w, "Active Step: %s\n", t.ActiveStepID)
	}

	lockStatus := "unlocked"
	if store != nil {
		if lp, err := store.RunLockPath(t.ID); err == nil {
			if _, statErr := os.Stat(lp); statErr == nil {
				lockStatus = "execution lock file present"
			}
		}
	}
	fmt.Fprintf(w, "Lock:        %s\n", lockStatus)

	fmt.Fprintf(w, "\nBudget & Usage:\n")
	iterBudget := "unlimited"
	if t.Budget.MaxIterations > 0 {
		iterBudget = fmt.Sprintf("%d", t.Budget.MaxIterations)
	}
	fmt.Fprintf(w, "  Iterations:     %d / %s\n", t.Usage.TotalIterations, iterBudget)
	runBudget := "unlimited"
	if t.Budget.MaxRuns > 0 {
		runBudget = fmt.Sprintf("%d", t.Budget.MaxRuns)
	}
	fmt.Fprintf(w, "  Runs:           %d / %s\n", t.Usage.TotalRuns, runBudget)
	fmt.Fprintf(w, "  Turns / Run:    %d max\n", t.Budget.MaxTurnsPerRun)
	fmt.Fprintf(w, "  Stall Streak:   %d max\n", t.Budget.MaxStallStreak)
	fmt.Fprintf(w, "  Macro Ceiling:  %d max\n", t.Budget.EffectiveMaxMacroStalls())
	if t.Usage.TotalTokens > 0 || t.Usage.UnknownTokens {
		tokenStr := fmt.Sprintf("%d", t.Usage.TotalTokens)
		if t.Usage.UnknownTokens {
			tokenStr += " (unmetered tokens recorded)"
		}
		fmt.Fprintf(w, "  Tokens:         %s\n", tokenStr)
	}
	if t.Usage.TotalDuration > 0 {
		fmt.Fprintf(w, "  Duration:       %s\n", t.Usage.TotalDuration.Round(time.Millisecond))
	}

	if len(t.Steps) > 0 {
		fmt.Fprintf(w, "\nSteps (%d):\n", len(t.Steps))
		for i, s := range t.Steps {
			activeMark := " "
			if s.ID == t.ActiveStepID {
				activeMark = "*"
			}
			fmt.Fprintf(w, " %s[%d] %s (%s, %s)\n", activeMark, i+1, s.ID, s.Intent, s.Status)
			fmt.Fprintf(w, "     Title: %s\n", s.Title)
			if len(s.TargetFiles) > 0 {
				fmt.Fprintf(w, "     Targets: %s\n", strings.Join(s.TargetFiles, ", "))
			} else if s.DynamicTargets {
				fmt.Fprintf(w, "     Targets: [dynamic bootstrap]\n")
			}
			if s.Progress != nil {
				stallsSince, _ := s.Progress.StallsSinceLastGrant()
				fmt.Fprintf(w, "     Progress: stalls=%d, oscillation=%d, cumulative=%d (since grant: %d)\n",
					s.Progress.StallStreak, s.Progress.OscillationStreak, s.Progress.CumulativeStalls, stallsSince)
				if s.Progress.LastVerdict != "" {
					fmt.Fprintf(w, "     Last Verdict: %s (%s)\n", s.Progress.LastVerdict, s.Progress.LastReason)
				}
				if len(s.Progress.RearmAudits) > 0 {
					fmt.Fprintf(w, "     Rearm Grants: %d grant(s)\n", len(s.Progress.RearmAudits))
				}
			}
		}
	}

	if len(t.Steering) > 0 {
		pendingCount := 0
		deliveredCount := 0
		ackedCount := 0
		for _, s := range t.Steering {
			switch s.Status {
			case task.SteeringPending:
				pendingCount++
			case task.SteeringDelivered:
				deliveredCount++
			case task.SteeringAcknowledged:
				ackedCount++
			}
		}
		fmt.Fprintf(w, "\nSteering (%d total: %d pending, %d delivered, %d acknowledged):\n",
			len(t.Steering), pendingCount, deliveredCount, ackedCount)
		for _, s := range t.Steering {
			fmt.Fprintf(w, "  • [%s] %s (%s): %s\n", s.Status, s.ID, s.IssuedAt.Format("15:04:05"), s.Directive)
		}
	}

	if t.Status == task.TaskBlocked {
		fmt.Fprintf(w, "\nBLOCKING NOTICE:\n")
		fmt.Fprintf(w, "  Task is blocked due to macro-stall ceiling.\n")
		fmt.Fprintf(w, "  Run 'ff task rearm %s' to authorize continuation.\n", t.ID)
	}
}

func init() {
	taskCreateCmd.Flags().StringVar(&taskCreateTitle, "title", "", "short descriptive title (defaults to objective)")
	taskCreateCmd.Flags().StringVar(&taskCreateID, "id", "", "custom deterministic task ID (defaults to UUID v4)")
	taskCreateCmd.Flags().IntVar(&taskCreateMaxTurns, "max-turns", 30, "cap model turns per run attempt")
	taskCreateCmd.Flags().IntVar(&taskCreateMaxRuns, "max-runs", 10, "cap total execution runs across task lifetime")
	taskCreateCmd.Flags().IntVar(&taskCreateMaxIterations, "max-iterations", 0, "cap cumulative iterations across all runs (0 = unlimited)")
	taskCreateCmd.Flags().StringVar(&taskCreateIntent, "intent", "implementation", "initial step intent (research, implementation, debugging, verification)")
	taskCreateCmd.Flags().StringSliceVar(&taskCreateTargets, "target", nil, "declared target file path (repeatable)")
	taskCreateCmd.Flags().StringVar(&taskCreateVerify, "verify", "", "verification command to authorize for step completion")

	taskRunCmd.Flags().IntVar(&taskMaxTurns, "max-turns", 0, "cap model-turn iterations for this run attempt (0 keeps default)")
	taskResumeCmd.Flags().IntVar(&taskMaxTurns, "max-turns", 0, "cap model-turn iterations for this resume attempt (0 keeps default)")

	taskRearmCmd.Flags().StringVar(&taskRearmStep, "step", "", "specific plan step to rearm (defaults to active step)")
	taskRearmCmd.Flags().StringVar(&taskRearmReason, "reason", "operator grant via CLI", "reason for the rearm grant")
	taskRearmCmd.Flags().StringVar(&taskRearmOperator, "operator", "", "operator identity (defaults to current user)")

	taskCmd.AddCommand(taskCreateCmd)
	taskCmd.AddCommand(taskRunCmd)
	taskCmd.AddCommand(taskStatusCmd)
	taskCmd.AddCommand(taskPauseCmd)
	taskCmd.AddCommand(taskResumeCmd)
	taskCmd.AddCommand(taskCancelCmd)
	taskCmd.AddCommand(taskSteerCmd)
	taskCmd.AddCommand(taskRearmCmd)

	rootCmd.AddCommand(taskCmd)
}
