package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"forcefield/internal/config"
	"forcefield/internal/process"
	"forcefield/internal/recovery"
	"forcefield/internal/runtime"
	"forcefield/internal/signals"
	"forcefield/internal/swarm"
	"forcefield/internal/task"
	"forcefield/internal/worker"
)

// swarmStoreResolver returns the swarm store backed by taskStoreResolver.
// Package variable so tests can inject an isolated store in a temp directory.
var swarmStoreResolver = func() (*swarm.Store, error) {
	taskStore, err := taskStoreResolver()
	if err != nil {
		return nil, err
	}
	return swarm.NewStore(taskStore), nil
}

// swarmWorkspaceResolver returns the workspace directory for the swarm.
var swarmWorkspaceResolver = func() string {
	wsRoot, _ := runtime.ResolveWorkspace(nil)
	if wsRoot == "" {
		wsRoot, _ = os.Getwd()
	}
	return wsRoot
}

// swarmRuntimeFactory constructs a Runtime for a worker agent.
var swarmRuntimeFactory swarm.RuntimeFactory = defaultRuntimeFactory

func defaultRuntimeFactory(agentType string) (*runtime.Runtime, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	if agentType != "" {
		cfg.Agent.Name = agentType
	}
	return runtime.NewFromConfig(cfg)
}

var (
	swarmCreateTitle       string
	swarmCreateID          string
	swarmCreateConcurrency int
	swarmCreateAgent       string
	swarmCreateVerify      string
	swarmCreateMaxTurns    int

	swarmCreateHeartbeatTimeout  time.Duration
	swarmCreateHeartbeatInterval time.Duration

	swarmRunMaxTurns          int
	swarmRunHeartbeatTimeout  time.Duration
	swarmRunHeartbeatInterval time.Duration
	swarmRunSubprocess        bool

	swarmResumeMaxTurns          int
	swarmResumeHeartbeatTimeout  time.Duration
	swarmResumeHeartbeatInterval time.Duration
	swarmResumeSubprocess        bool

	swarmRepairDryRun   bool
	swarmIntegrationRun bool
)

var swarmCmd = &cobra.Command{
	Use:   "swarm",
	Short: "Orchestrate multi-agent swarm projects",
	Long: `Orchestrate multi-agent swarm projects under the Babbage task controller.

Swarm projects decompose complex engineering objectives into multi-agent DAGs,
schedule independent steps concurrently with conflict detection, track progress,
and persist project state durably across execution sessions.`,
}

var swarmCreateCmd = &cobra.Command{
	Use:   "create <objective>",
	Short: "Initialize and persist a new multi-agent swarm project",
	Long: `Decompose an objective into an executable dependency DAG, configure specialized
agent assignments (coding, research, devops), and persist project state.`,
	Args: cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		objective := strings.TrimSpace(strings.Join(args, " "))
		if objective == "" {
			return errors.New("project objective cannot be empty")
		}

		title := strings.TrimSpace(swarmCreateTitle)
		if title == "" {
			title = objective
		}

		projectID := strings.TrimSpace(swarmCreateID)
		if projectID != "" && !task.ValidID(projectID) {
			return fmt.Errorf("%w: %q", task.ErrInvalidTaskID, projectID)
		}

		if swarmCreateConcurrency < 0 {
			return fmt.Errorf("invalid --concurrency %d: must be >= 0", swarmCreateConcurrency)
		}
		concurrency := swarmCreateConcurrency
		if concurrency == 0 {
			concurrency = 3
		}

		agent := strings.TrimSpace(swarmCreateAgent)
		if agent == "" {
			agent = "coding"
		}

		cfg := swarm.DefaultConfig()
		cfg.MaxConcurrency = concurrency
		cfg.DefaultAgent = agent
		if swarmCreateMaxTurns < 0 {
			return fmt.Errorf("invalid --max-turns %d: must be >= 0", swarmCreateMaxTurns)
		}
		if swarmCreateMaxTurns > 0 {
			cfg.MaxTurnsPerStep = swarmCreateMaxTurns
		}
		if swarmCreateHeartbeatTimeout < 0 {
			return fmt.Errorf("invalid --heartbeat-timeout %s: must be >= 0", swarmCreateHeartbeatTimeout)
		}
		if swarmCreateHeartbeatTimeout > 0 {
			cfg.HeartbeatTimeout = swarmCreateHeartbeatTimeout
		}
		if swarmCreateHeartbeatInterval < 0 {
			return fmt.Errorf("invalid --heartbeat-interval %s: must be >= 0", swarmCreateHeartbeatInterval)
		}
		if swarmCreateHeartbeatInterval > 0 {
			cfg.HeartbeatInterval = swarmCreateHeartbeatInterval
		}
		if err := cfg.Validate(); err != nil {
			return fmt.Errorf("invalid swarm configuration: %w", err)
		}

		wsRoot := swarmWorkspaceResolver()
		store, err := swarmStoreResolver()
		if err != nil {
			return err
		}

		orch := swarm.NewOrchestrator(store, wsRoot, swarmRuntimeFactory, cfg)

		var verifyCmd []string
		if strings.TrimSpace(swarmCreateVerify) != "" {
			verifyCmd = strings.Fields(swarmCreateVerify)
		}

		steps, err := orch.Decompose(title, objective, verifyCmd)
		if err != nil {
			return fmt.Errorf("decomposing objective: %w", err)
		}

		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()

		pt, state, err := orch.CreateProject(ctx, projectID, title, objective, steps)
		if err != nil {
			return fmt.Errorf("creating swarm project: %w", err)
		}

		taskPath, _ := store.TaskStore().TaskPath(pt.ID)
		swarmPath, _ := store.SwarmPath(pt.ID)
		w := cmd.OutOrStdout()

		fmt.Fprintf(w, "Swarm project created successfully:\n")
		fmt.Fprintf(w, "  Project ID:     %s\n", pt.ID)
		fmt.Fprintf(w, "  Title:          %s\n", pt.Title)
		fmt.Fprintf(w, "  Status:         %s (swarm: %s)\n", pt.Status, state.Status)
		fmt.Fprintf(w, "  Concurrency:    %d max concurrent workers\n", state.MaxConcurrency)
		fmt.Fprintf(w, "  Default Agent:  %s\n", cfg.DefaultAgent)
		fmt.Fprintf(w, "  Task File:      %s\n", taskPath)
		fmt.Fprintf(w, "  Swarm File:     %s\n", swarmPath)
		fmt.Fprintf(w, "\nDecomposed Plan Steps (%d):\n", len(pt.Steps))
		for i, s := range pt.Steps {
			depStr := "none"
			if len(s.Dependencies) > 0 {
				depStr = strings.Join(s.Dependencies, ", ")
			}
			fmt.Fprintf(w, "  [%d] %s (%s, agent: %s, deps: [%s])\n", i+1, s.ID, s.Intent, s.AssignedAgent, depStr)
			fmt.Fprintf(w, "      Title: %s\n", s.Title)
		}
		fmt.Fprintf(w, "\nNext steps:\n")
		fmt.Fprintf(w, "  Execute swarm project:    ff swarm run %s\n", pt.ID)
		fmt.Fprintf(w, "  Inspect swarm status:     ff swarm status %s\n", pt.ID)
		return nil
	},
}

var swarmRunCmd = &cobra.Command{
	Use:   "run <project-id>",
	Short: "Execute a swarm project orchestrator run",
	Long: `Start or continue multi-agent orchestration for a swarm project.

Coordinates DAG step dispatch, worker execution, target conflict locking,
and progress evaluation until complete, paused, or blocked.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		projectID := args[0]
		store, err := swarmStoreResolver()
		if err != nil {
			return err
		}

		wsRoot := swarmWorkspaceResolver()

		cfg := swarm.DefaultConfig()
		if swarmRunMaxTurns < 0 {
			return fmt.Errorf("invalid --max-turns %d: must be >= 0", swarmRunMaxTurns)
		}
		if swarmRunMaxTurns > 0 {
			cfg.MaxTurnsPerStep = swarmRunMaxTurns
		}
		if swarmRunHeartbeatTimeout < 0 {
			return fmt.Errorf("invalid --heartbeat-timeout %s: must be >= 0", swarmRunHeartbeatTimeout)
		}
		if swarmRunHeartbeatTimeout > 0 {
			cfg.HeartbeatTimeout = swarmRunHeartbeatTimeout
		}
		if swarmRunHeartbeatInterval < 0 {
			return fmt.Errorf("invalid --heartbeat-interval %s: must be >= 0", swarmRunHeartbeatInterval)
		}
		if swarmRunHeartbeatInterval > 0 {
			cfg.HeartbeatInterval = swarmRunHeartbeatInterval
		}
		if err := cfg.Validate(); err != nil {
			return fmt.Errorf("invalid swarm configuration: %w", err)
		}

		orch := swarm.NewOrchestrator(store, wsRoot, swarmRuntimeFactory, cfg)
		if swarmRunSubprocess {
			pool := worker.NewPool(worker.PoolConfig{
				MaxWorkers: cfg.MaxConcurrency,
				LaunchConfig: worker.LaunchConfig{
					Args: []string{"worker", "--stdio", "--runtime", "--workspace", wsRoot},
					Dir:  wsRoot,
				},
			})
			defer func() { _ = pool.CloseAll(context.Background()) }()
			orch.WithSubprocessPool(pool, swarm.SubprocessWorkerConfig{
				HeartbeatInterval: cfg.HeartbeatInterval,
			})
		}

		sigCoord := signals.NewCoordinator(context.Background())
		defer func() { _ = sigCoord.Close() }()
		sigCoord.RegisterEmergencyHook(process.KillAll)
		ctx := sigCoord.Context()

		code, err := orch.Run(ctx, projectID)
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

var swarmResumeCmd = &cobra.Command{
	Use:   "resume <project-id>",
	Short: "Resume execution of a paused or yielding swarm project",
	Long:  `Resume a paused, interrupted, or yielded swarm project with a fresh orchestrator lease.`,
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		projectID := args[0]
		store, err := swarmStoreResolver()
		if err != nil {
			return err
		}

		wsRoot := swarmWorkspaceResolver()

		cfg := swarm.DefaultConfig()
		if swarmResumeMaxTurns < 0 {
			return fmt.Errorf("invalid --max-turns %d: must be >= 0", swarmResumeMaxTurns)
		}
		if swarmResumeMaxTurns > 0 {
			cfg.MaxTurnsPerStep = swarmResumeMaxTurns
		}
		if swarmResumeHeartbeatTimeout < 0 {
			return fmt.Errorf("invalid --heartbeat-timeout %s: must be >= 0", swarmResumeHeartbeatTimeout)
		}
		if swarmResumeHeartbeatTimeout > 0 {
			cfg.HeartbeatTimeout = swarmResumeHeartbeatTimeout
		}
		if swarmResumeHeartbeatInterval < 0 {
			return fmt.Errorf("invalid --heartbeat-interval %s: must be >= 0", swarmResumeHeartbeatInterval)
		}
		if swarmResumeHeartbeatInterval > 0 {
			cfg.HeartbeatInterval = swarmResumeHeartbeatInterval
		}
		if err := cfg.Validate(); err != nil {
			return fmt.Errorf("invalid swarm configuration: %w", err)
		}

		orch := swarm.NewOrchestrator(store, wsRoot, swarmRuntimeFactory, cfg)
		if swarmResumeSubprocess {
			pool := worker.NewPool(worker.PoolConfig{
				MaxWorkers: cfg.MaxConcurrency,
				LaunchConfig: worker.LaunchConfig{
					Args: []string{"worker", "--stdio", "--runtime", "--workspace", wsRoot},
					Dir:  wsRoot,
				},
			})
			defer func() { _ = pool.CloseAll(context.Background()) }()
			orch.WithSubprocessPool(pool, swarm.SubprocessWorkerConfig{
				HeartbeatInterval: cfg.HeartbeatInterval,
			})
		}

		sigCoord := signals.NewCoordinator(context.Background())
		defer func() { _ = sigCoord.Close() }()
		sigCoord.RegisterEmergencyHook(process.KillAll)
		ctx := sigCoord.Context()

		code, err := orch.Resume(ctx, projectID)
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

var swarmStatusCmd = &cobra.Command{
	Use:   "status [project-id]",
	Short: "Show status and diagnostics for a swarm project, or list all projects",
	Long: `Inspect persistent swarm project state, DAG progress, registered workers,
assignments, and verification status. If no ID is provided, lists all projects.`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		store, err := swarmStoreResolver()
		if err != nil {
			return err
		}

		if len(args) == 0 {
			projects, err := store.ListProjects()
			if err != nil {
				return fmt.Errorf("listing swarm projects: %w", err)
			}
			printSwarmProjectList(cmd.OutOrStdout(), store, projects)
			return nil
		}

		projectID := args[0]
		pt, err := store.TaskStore().Load(projectID)
		if err != nil {
			return fmt.Errorf("loading project task %s: %w", projectID, err)
		}
		state, err := store.LoadSwarm(projectID)
		if err != nil {
			return fmt.Errorf("loading swarm state %s: %w", projectID, err)
		}

		printSwarmStatusDetails(cmd.OutOrStdout(), store, pt, state)
		return nil
	},
}

var swarmWorkersCmd = &cobra.Command{
	Use:   "workers <project-id>",
	Short: "List registered workers and heartbeat health for a swarm project",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		projectID := args[0]
		store, err := swarmStoreResolver()
		if err != nil {
			return err
		}

		state, err := store.LoadSwarm(projectID)
		if err != nil {
			return fmt.Errorf("loading swarm state %s: %w", projectID, err)
		}

		printSwarmWorkers(cmd.OutOrStdout(), state)
		return nil
	},
}

var swarmPauseCmd = &cobra.Command{
	Use:   "pause <project-id> [reason]",
	Short: "Pause an active or running swarm project",
	Args:  cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		projectID := args[0]
		reason := "paused by operator via CLI"
		if len(args) > 1 {
			reason = strings.TrimSpace(strings.Join(args[1:], " "))
		}

		store, err := swarmStoreResolver()
		if err != nil {
			return err
		}

		wsRoot := swarmWorkspaceResolver()
		orch := swarm.NewOrchestrator(store, wsRoot, swarmRuntimeFactory, swarm.DefaultConfig())
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()

		if err := orch.Pause(ctx, projectID, reason); err != nil {
			return fmt.Errorf("pausing swarm project %s: %w", projectID, err)
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Swarm project %s paused: %s\n", projectID, reason)
		return nil
	},
}

var swarmCancelCmd = &cobra.Command{
	Use:   "cancel <project-id> [reason]",
	Short: "Permanently cancel a swarm project",
	Args:  cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		projectID := args[0]
		reason := "cancelled by operator via CLI"
		if len(args) > 1 {
			reason = strings.TrimSpace(strings.Join(args[1:], " "))
		}

		store, err := swarmStoreResolver()
		if err != nil {
			return err
		}

		wsRoot := swarmWorkspaceResolver()
		orch := swarm.NewOrchestrator(store, wsRoot, swarmRuntimeFactory, swarm.DefaultConfig())
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()

		if err := orch.Cancel(ctx, projectID, reason); err != nil {
			return fmt.Errorf("cancelling swarm project %s: %w", projectID, err)
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Swarm project %s cancelled: %s\n", projectID, reason)
		return nil
	},
}

var swarmIntegrationCmd = &cobra.Command{
	Use:   "integration <project-id>",
	Short: "Inspect or execute integration verification checks for a swarm project",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		projectID := args[0]
		store, err := swarmStoreResolver()
		if err != nil {
			return err
		}

		wsRoot := swarmWorkspaceResolver()
		orch := swarm.NewOrchestrator(store, wsRoot, swarmRuntimeFactory, swarm.DefaultConfig())
		w := cmd.OutOrStdout()

		if swarmIntegrationRun {
			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer stop()

			fmt.Fprintf(w, "Running integration check for %s...\n", projectID)
			rec, err := orch.RunIntegration(ctx, projectID)
			if err != nil {
				return fmt.Errorf("running integration check: %w", err)
			}
			passStr := "FAIL"
			if rec.Passed {
				passStr = "PASS"
			}
			fmt.Fprintf(w, "Integration Check Result: %s (exit code %d)\n", passStr, rec.ExitCode)
			fmt.Fprintf(w, "Command: %s\n", strings.Join(rec.Command, " "))
			if rec.Output != "" {
				fmt.Fprintf(w, "Output:\n%s\n", rec.Output)
			}
			return nil
		}

		state, err := store.LoadSwarm(projectID)
		if err != nil {
			return fmt.Errorf("loading swarm state %s: %w", projectID, err)
		}

		if len(state.Integration) == 0 {
			fmt.Fprintf(w, "No integration checks recorded yet for project %s.\n", projectID)
			fmt.Fprintf(w, "Run 'ff swarm integration %s --run' to execute integration check.\n", projectID)
			return nil
		}

		fmt.Fprintf(w, "Integration Checks for %s (%d records):\n", projectID, len(state.Integration))
		tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "STEP ID\tCOMMAND\tPASSED\tEXIT\tVERIFIED AT")
		for _, check := range state.Integration {
			cmdStr := strings.Join(check.Command, " ")
			passStr := "NO"
			if check.Passed {
				passStr = "YES"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\n",
				check.StepID,
				cmdStr,
				passStr,
				check.ExitCode,
				check.VerifiedAt.Format("2006-01-02 15:04:05"),
			)
		}
		_ = tw.Flush()
		return nil
	},
}

var swarmRepairCmd = &cobra.Command{
	Use:   "repair <project-id>",
	Short: "Inspect and repair inconsistent swarm state",
	Long: `Diagnose and optionally repair persistent state corruption in a swarm project.

Safe to run on a stopped project. Refuses to run while an orchestrator is active.
Use --dry-run to inspect detected anomalies without applying modifications.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		dryRun, _ := cmd.Flags().GetBool("dry-run")
		defer func() {
			_ = cmd.Flags().Set("dry-run", "false")
			swarmRepairDryRun = false
		}()

		store, err := swarmStoreResolver()
		if err != nil {
			return err
		}
		projectID := args[0]
		report, err := store.RepairSwarm(cmd.Context(), projectID, dryRun)
		if err != nil {
			if errors.Is(err, swarm.ErrRepairRunning) {
				return fmt.Errorf("project %s: orchestrator is currently active; stop it before repairing", projectID)
			}
			return fmt.Errorf("repair project %s: %w", projectID, err)
		}
		fmt.Fprint(cmd.OutOrStdout(), swarm.FormatHumanReport(report))
		return nil
	},
}

func printSwarmProjectList(w io.Writer, store *swarm.Store, projects []*swarm.SwarmState) {
	if len(projects) == 0 {
		fmt.Fprintln(w, "No swarm projects found.")
		return
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "PROJECT ID\tSTATUS\tWORKERS\tUPDATED\tTITLE")
	for _, p := range projects {
		title := "-"
		if pt, err := store.TaskStore().Load(p.ProjectID); err == nil && pt.Title != "" {
			title = pt.Title
		}
		fmt.Fprintf(tw, "%s\t%s\t%d\t%s\t%s\n",
			p.ProjectID,
			p.Status,
			len(p.Workers),
			p.UpdatedAt.Format("2006-01-02 15:04:05"),
			title,
		)
	}
	_ = tw.Flush()
}

func printSwarmStatusDetails(w io.Writer, store *swarm.Store, pt *task.PersistentTask, state *swarm.SwarmState) {
	fmt.Fprintf(w, "Swarm Project:    %s\n", state.ProjectID)
	fmt.Fprintf(w, "  Title:          %s\n", pt.Title)
	if pt.Objective != "" && pt.Objective != pt.Title {
		fmt.Fprintf(w, "  Objective:      %s\n", pt.Objective)
	}
	fmt.Fprintf(w, "  Swarm Status:   %s\n", state.Status)
	fmt.Fprintf(w, "  Task Status:    %s\n", pt.Status)
	fmt.Fprintf(w, "  Concurrency:    %d max concurrent slots\n", state.MaxConcurrency)
	fmt.Fprintf(w, "  Active Workers: %d registered\n", len(state.Workers))
	fmt.Fprintf(w, "  Created At:     %s\n", state.CreatedAt.Format("2006-01-02 15:04:05"))
	fmt.Fprintf(w, "  Updated At:     %s\n", state.UpdatedAt.Format("2006-01-02 15:04:05"))

	if len(pt.Steps) > 0 {
		fmt.Fprintf(w, "\nPlan Steps (%d):\n", len(pt.Steps))
		for i, s := range pt.Steps {
			depStr := "none"
			if len(s.Dependencies) > 0 {
				depStr = strings.Join(s.Dependencies, ", ")
			}
			workerStr := "none"
			if s.AssignedWorker != "" {
				workerStr = s.AssignedWorker
			}
			agentStr := s.AssignedAgent
			if agentStr == "" {
				agentStr = "default"
			}
			fmt.Fprintf(w, "  [%d] %s (%s, %s)\n", i+1, s.ID, s.Intent, s.Status)
			fmt.Fprintf(w, "      Title:        %s\n", s.Title)
			fmt.Fprintf(w, "      Agent:        %s (worker: %s)\n", agentStr, workerStr)
			fmt.Fprintf(w, "      Dependencies: [%s]\n", depStr)
			if len(s.TargetFiles) > 0 {
				fmt.Fprintf(w, "      Targets:      %s\n", strings.Join(s.TargetFiles, ", "))
			} else if s.DynamicTargets {
				fmt.Fprintf(w, "      Targets:      [dynamic bootstrap]\n")
			}
			if s.RetryCount > 0 || s.MaxRetries > 0 {
				fmt.Fprintf(w, "      Retries:      %d / %d\n", s.RetryCount, s.MaxRetries)
			}
			if s.Error != "" {
				fmt.Fprintf(w, "      Error:        %s\n", s.Error)
			}
		}
	}

	if len(state.Assignments) > 0 {
		fmt.Fprintf(w, "\nExecution Assignments (%d):\n", len(state.Assignments))
		tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "  STEP\tWORKER\tAGENT\tSTATUS\tSTARTED\tERROR")
		for _, a := range state.Assignments {
			errStr := a.Error
			if errStr == "" {
				errStr = "-"
			}
			fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\t%s\t%s\n",
				a.StepID,
				a.WorkerID,
				a.AgentType,
				a.Status,
				a.StartedAt.Format("15:04:05"),
				errStr,
			)
		}
		_ = tw.Flush()
	}

	if len(state.Integration) > 0 {
		fmt.Fprintf(w, "\nIntegration Checks (%d):\n", len(state.Integration))
		tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "  STEP\tRESULT\tEXIT\tCOMMAND")
		for _, c := range state.Integration {
			res := "FAIL"
			if c.Passed {
				res = "PASS"
			}
			fmt.Fprintf(tw, "  %s\t%s\t%d\t%s\n",
				c.StepID,
				res,
				c.ExitCode,
				strings.Join(c.Command, " "),
			)
		}
		_ = tw.Flush()
	}
}

func printSwarmWorkers(w io.Writer, state *swarm.SwarmState) {
	if len(state.Workers) == 0 {
		fmt.Fprintln(w, "No workers registered for this project.")
		return
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "WORKER ID\tAGENT\tSTATUS\tSTEP\tLAST HEARTBEAT\tHEALTH")
	now := time.Now()
	for _, worker := range state.Workers {
		stepStr := worker.CurrentStepID
		if stepStr == "" {
			stepStr = "-"
		}
		age := now.Sub(worker.LastHeartbeat)
		health := "OK"
		if age > 30*time.Second {
			health = "EXPIRED"
		} else if age > 10*time.Second {
			health = "WARN"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s ago\t%s\n",
			worker.WorkerID,
			worker.AgentType,
			worker.Status,
			stepStr,
			age.Round(time.Second),
			health,
		)
	}
	_ = tw.Flush()
}

func init() {
	swarmCreateCmd.Flags().StringVar(&swarmCreateTitle, "title", "", "short descriptive title (defaults to objective)")
	swarmCreateCmd.Flags().StringVar(&swarmCreateID, "id", "", "custom deterministic project ID (defaults to UUID v4)")
	swarmCreateCmd.Flags().IntVar(&swarmCreateConcurrency, "concurrency", 3, "maximum concurrent worker slots")
	swarmCreateCmd.Flags().StringVar(&swarmCreateAgent, "agent", "coding", "default agent specialization (coding, research, devops, cyber, docs)")
	swarmCreateCmd.Flags().StringVar(&swarmCreateVerify, "verify", "", "verification command to authorize for integration steps")
	swarmCreateCmd.Flags().IntVar(&swarmCreateMaxTurns, "max-turns", 30, "cap model turns per step run attempt")
	swarmCreateCmd.Flags().DurationVar(&swarmCreateHeartbeatTimeout, "heartbeat-timeout", 30*time.Second, "inactivity timeout before reclaiming a worker (min 15s)")
	swarmCreateCmd.Flags().DurationVar(&swarmCreateHeartbeatInterval, "heartbeat-interval", 2*time.Second, "interval between worker heartbeat flushes")

	swarmRunCmd.Flags().IntVar(&swarmRunMaxTurns, "max-turns", 0, "cap model turns per step run attempt (0 keeps default)")
	swarmRunCmd.Flags().DurationVar(&swarmRunHeartbeatTimeout, "heartbeat-timeout", 0, "override inactivity timeout before reclaiming a worker (0 uses default 30s)")
	swarmRunCmd.Flags().DurationVar(&swarmRunHeartbeatInterval, "heartbeat-interval", 0, "override interval between worker heartbeat flushes (0 uses default 2s)")
	swarmRunCmd.Flags().BoolVar(&swarmRunSubprocess, "subprocess", false, "execute swarm steps in isolated worker subprocesses")

	swarmResumeCmd.Flags().IntVar(&swarmResumeMaxTurns, "max-turns", 0, "cap model turns per step resume attempt (0 keeps default)")
	swarmResumeCmd.Flags().DurationVar(&swarmResumeHeartbeatTimeout, "heartbeat-timeout", 0, "override inactivity timeout before reclaiming a worker (0 uses default 30s)")
	swarmResumeCmd.Flags().DurationVar(&swarmResumeHeartbeatInterval, "heartbeat-interval", 0, "override interval between worker heartbeat flushes (0 uses default 2s)")
	swarmResumeCmd.Flags().BoolVar(&swarmResumeSubprocess, "subprocess", false, "execute swarm steps in isolated worker subprocesses")

	swarmRepairCmd.Flags().BoolVar(&swarmRepairDryRun, "dry-run", false, "inspect detected anomalies without applying modifications")

	swarmIntegrationCmd.Flags().BoolVar(&swarmIntegrationRun, "run", false, "execute an on-demand integration check suite")

	swarmCmd.AddCommand(swarmCreateCmd)
	swarmCmd.AddCommand(swarmRunCmd)
	swarmCmd.AddCommand(swarmResumeCmd)
	swarmCmd.AddCommand(swarmStatusCmd)
	swarmCmd.AddCommand(swarmWorkersCmd)
	swarmCmd.AddCommand(swarmPauseCmd)
	swarmCmd.AddCommand(swarmCancelCmd)
	swarmCmd.AddCommand(swarmIntegrationCmd)
	swarmCmd.AddCommand(swarmRepairCmd)

	rootCmd.AddCommand(swarmCmd)
}
