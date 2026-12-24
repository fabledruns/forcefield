package tui

import (
	"context"
	"fmt"

	tea "github.com/charmbracelet/bubbletea"

	"forcefield/internal/command"
	"forcefield/internal/command/builtin"
	"forcefield/internal/providers"
	"forcefield/internal/runtime"
	"forcefield/internal/session"
	"forcefield/internal/skills"
	"forcefield/internal/task"
	"time"
)

// newRegistry builds the set of slash commands available in the interactive chat.
func newRegistry() *command.Registry {
	reg := command.NewRegistry()
	reg.Register(builtin.NewExit())
	reg.Register(builtin.NewClear())
	reg.Register(builtin.NewNewSession())
	reg.Register(builtin.NewModel())
	reg.Register(builtin.NewProvider())
	reg.Register(builtin.NewAgent())
	reg.Register(builtin.NewHelp(reg))
	reg.Register(builtin.NewSessions())
	reg.Register(builtin.NewStatus())
	reg.Register(builtin.NewTools())
	reg.Register(builtin.NewEffort())
	reg.Register(builtin.NewThinking())
	reg.Register(builtin.NewSkills())
	reg.Register(builtin.NewUsage())
	reg.Register(builtin.NewContext())
	reg.Register(builtin.NewDiff())
	reg.Register(builtin.NewGit())
	reg.Register(builtin.NewCompact())
	reg.Register(builtin.NewJobs())
	reg.Register(builtin.NewCancel())
	reg.Register(builtin.NewPlan())
	reg.Register(builtin.NewBuild())
	reg.Register(builtin.NewMCP())
	reg.Register(builtin.NewTask())
	reg.Register(builtin.NewPause())
	reg.Register(builtin.NewResume())
	reg.Register(builtin.NewSteer())
	return reg
}

// The methods below satisfy command.Context, which is the only thing
// slash commands know about the session. They translate that narrow
// interface into real changes to the transcript and the runtime, so
// commands themselves never import Bubble Tea or forcefield/internal/runtime.

// Println appends a formatted system-style line to the transcript.
// Consecutive System messages that are part of the same logical event
// (e.g. initialization or a slash command that prints several lines)
// are coalesced into a single rendered System block so the transcript
// shows one "System" header per event instead of one per line. All
// content is preserved, joined with newlines.
func (m *model) Println(format string, args ...any) {
	content := fmt.Sprintf(format, args...)
	if len(m.entries) > 0 && m.entries[len(m.entries)-1].Role == roleSystem {
		prev := &m.entries[len(m.entries)-1]
		if prev.Content == "" {
			prev.Content = content
		} else if content == "" {
			prev.Content += "\n"
		} else {
			prev.Content += "\n" + content
		}
		return
	}
	m.entries = append(m.entries, chatEntry{
		Role:    roleSystem,
		Content: content,
	})
}

// Clear empties the transcript, e.g. for /clear. Any live stream is
// cancelled and its per-entry bookkeeping reset, so in-flight tool events
// can't index into the rebuilt transcript and update the wrong line.
func (m *model) Clear() {
	m.stopStream(false)
	m.entries = nil
	m.activeTools = make(map[string]int)
	m.agents = agentsState{}
	m.bumpOrchGen()
	m.orchActive = false
	// A new orchestration session re-runs the opening animation once:
	// the reset zeroes the animation state, so the session's first
	// activation latches a fresh timeline. Children never re-run it.
	m.anim = openingAnimState{}
	m.assistantBuffer = ""
	m.status = ""
	m.clearNotice()
	m.permissionPrompt = nil
}

// NewSession persists the current conversation, cancels any active turn,
// and adopts a freshly-created session. It intentionally uses session.New
// (the same session-layer constructor as the CLI) rather than manufacturing
// IDs or storage paths in the TUI.
func (m *model) NewSession() error {
	m.stopStream(true)
	if m.session != nil {
		if err := m.session.Save(); err != nil {
			return fmt.Errorf("persist current session before creating a new one: %w", err)
		}
	}

	next := session.New()
	if m.runtime != nil {
		next.Agent = m.runtime.CurrentAgent()
	}
	if err := next.Save(); err != nil {
		return fmt.Errorf("persist new session: %w", err)
	}

	m.session = next
	m.entries = nil
	m.agents = agentsState{}
	m.bumpOrchGen()
	m.orchActive = false
	// A new orchestration session re-runs the opening animation once
	// (see Clear): the reset zeroes the animation state so this
	// session's first activation latches a fresh timeline.
	m.anim = openingAnimState{}
	m.assistantBuffer = ""
	m.activeTools = make(map[string]int)
	m.permissionPrompt = nil
	m.picker = nil
	m.selectPicker = nil
	m.waiting = false
	m.status = ""
	m.clearNotice()
	m.loadingFrame = 0
	m.following = true
	m.resetInput()
	m.suggestions = nil
	m.suggestionCursor = 0
	m.refreshTranscript()
	return nil
}

// Quit marks the session to end; handleKey turns this into a tea.Quit.
func (m *model) Quit() {
	m.quitting = true
}

// Model reports the currently active model name.
func (m *model) Model() string { return m.modelName }

// Provider reports the currently active provider name.
func (m *model) Provider() string { return m.providerName }

// SetModel switches the runtime to a new model and persists the selection
// to config.yaml so it survives restarts. The header label updates once the
// in-memory switch succeeds; a persistence failure is returned instead of
// being silently ignored, while the new model stays active for this session.
func (m *model) SetModel(name string) error {
	if err := m.runtime.SetModel(name); err != nil {
		return err
	}
	m.modelName = name
	if err := m.runtime.SaveConfig(); err != nil {
		return fmt.Errorf("save model selection: %w", err)
	}
	return nil
}

// SetProvider switches the runtime to a new provider and persists the
// selection to config.yaml so it survives restarts. The header label
// updates once the in-memory switch succeeds; a persistence failure is
// returned instead of being silently ignored, while the new provider stays
// active for this session.
func (m *model) SetProvider(name string) error {
	if err := m.runtime.SetProvider(name); err != nil {
		return err
	}
	m.providerName = name
	if err := m.runtime.SaveConfig(); err != nil {
		return fmt.Errorf("save provider selection: %w", err)
	}
	return nil
}

// ReloadProvider triggers credential/configuration reloading on the active provider.
func (m *model) ReloadProvider() error {
	if m.runtime == nil {
		return nil
	}
	return m.runtime.ReloadProvider()
}

// Agent reports the currently active agent name.
func (m *model) Agent() string {
	if m.runtime == nil {
		return m.agentName
	}
	return m.runtime.CurrentAgent()
}

// agentLabel returns the header label for the active agent, preserving a
// legacy custom agent.name when one is configured.
func (m *model) agentLabel() string {
	if m.runtime == nil {
		return m.agentName
	}
	return m.runtime.AgentDisplayName()
}

// SetAgent switches the runtime to a new agent, persisting the session's
// agent and updating the header. It cancels any active stream first so
// the switch never mutates state underneath a running turn.
func (m *model) SetAgent(name string) error {
	if m.runtime == nil {
		return fmt.Errorf("runtime not available")
	}
	// Cancel active stream before mutating agent state.
	if m.waiting || m.stream != nil {
		m.stopStream(false)
	}
	if err := m.runtime.SetAgent(name); err != nil {
		return err
	}
	m.agentName = m.agentLabel()
	// Update provider/model labels if the agent hint changed them.
	m.providerName = m.runtime.CurrentProvider()
	m.modelName = m.runtime.CurrentModel()
	// Persist the agent key (not the display label, which may preserve
	// a legacy custom agent.name) so reloads resolve deterministically.
	if m.session != nil {
		m.session.Agent = m.runtime.CurrentAgent()
		_ = m.session.Save()
	}
	return nil
}

// Agents returns summaries for all known agents.
func (m *model) Agents() []command.AgentSummary {
	if m.runtime == nil {
		return nil
	}
	out := m.runtime.AgentSummaries()
	res := make([]command.AgentSummary, 0, len(out))
	for _, a := range out {
		res = append(res, command.AgentSummary{
			Name:        a.Name,
			Description: a.Description,
			Tools:       append([]string(nil), a.Tools...),
			Skills:      append([]string(nil), a.Skills...),
			AllSkills:   a.AllSkills,
		})
	}
	return res
}

// OpenSessionPicker opens the /sessions modal over sessions, which the
// caller already loaded from disk. It never reads sessions itself.
func (m *model) OpenSessionPicker(sessions []session.Session) {
	m.picker = newSessionPicker(sessions, m.session.ID)
}

// OpenProviderPicker opens the /provider modal over every configured or
// known provider, with capabilities and availability per row.
func (m *model) OpenProviderPicker() {
	m.selectPicker = newSelectPicker("Provider", providerOptions(m.providerSummaries(), m.providerName), scopeProvider)
}

// OpenModelPicker opens the /model modal for the currently active
// provider. Models come from the runtime's catalog (active model first,
// then discovered or fallback entries). When the listing is stale,
// discovery starts immediately in the background and the picker shows a
// "Fetching models…" line until it lands.
func (m *model) OpenModelPicker() {
	m.openModelPickerFor(m.providerName)
}

// openModelPickerFor opens the model picker for one provider and kicks
// off lazy discovery when needed.
func (m *model) openModelPickerFor(providerID string) {
	current := ""
	if providerID == m.providerName {
		current = m.modelName
	}

	models, state := m.runtime.ModelCatalog(providerID)
	options := modelOptions(models, current, state)

	picker := newSelectPicker("Model", options, scopeModel)
	picker.provider = providerID
	picker.fetching = state == runtime.ModelsStale
	m.selectPicker = picker

	if picker.fetching {
		m.startDiscovery(providerID, false)
	}
}

// providerSummaries asks the runtime which providers exist right now.
// It returns an empty slice rather than panicking in tests that build
// partial models without a runtime.
func (m *model) providerSummaries() []runtime.ProviderSummary {
	if m.runtime == nil {
		return nil
	}
	return m.runtime.ProviderSummaries()
}

// SessionStats describes the active conversation for /status.
func (m *model) SessionStats() command.SessionStats {
	stats := command.SessionStats{ID: m.session.ID, Messages: len(m.session.Messages), TaskID: m.session.TaskID}
	for _, msg := range m.session.Messages {
		stats.Chars += len(msg.Content)
	}
	stats.SaveError = m.session.LastSaveError
	if m.session.Plan != nil {
		stats.PlanStatus = m.session.Plan.Status
	}
	return stats
}

// TaskID returns the active persistent task identifier if bound.
func (m *model) TaskID() string {
	if m.session != nil {
		return m.session.TaskID
	}
	return ""
}

// taskStoreResolver returns the task store for the current project.
// Package var so tests can stub/redirect store access.
var taskStoreResolver = func() *task.Store {
	return task.DefaultStore()
}

// BindTask binds the active conversation session to taskID.
func (m *model) BindTask(taskID string) error {
	if m.session == nil {
		return fmt.Errorf("no active session")
	}
	m.session.TaskID = taskID
	return m.session.Save()
}

// PauseTask pauses execution of the active task with reason.
func (m *model) PauseTask(reason string) error {
	taskID := ""
	if m.session != nil {
		taskID = m.session.TaskID
	}
	if taskID == "" {
		if m.runActive() {
			m.stopStreamWithCause(task.ErrPauseRequested, true)
			return nil
		}
		return fmt.Errorf("no active task to pause")
	}
	if m.runActive() {
		m.stopStreamWithCause(task.ErrPauseRequested, true)
	}
	store := taskStoreResolver()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if reason == "" {
		reason = "paused by operator via /pause"
	}
	return store.PauseTask(ctx, taskID, reason)
}

// ResumeTask resumes execution of the active task with a fresh execution lease.
func (m *model) ResumeTask() error {
	if m.runActive() {
		return fmt.Errorf("a run is already in progress — wait for it or pause/cancel it first")
	}
	taskID := ""
	if m.session != nil {
		taskID = m.session.TaskID
	}
	if taskID == "" {
		return fmt.Errorf("no task specified and session is not bound to a task")
	}
	store := taskStoreResolver()
	t, err := store.Load(taskID)
	if err != nil {
		return fmt.Errorf("load task %s: %w", taskID, err)
	}
	if t.Status == task.TaskCancelled {
		return fmt.Errorf("task %s is cancelled and cannot be resumed", taskID)
	}
	if t.Status == task.TaskComplete {
		return fmt.Errorf("task %s is already complete", taskID)
	}
	if t.Status == task.TaskBlocked {
		return fmt.Errorf("task %s is blocked (macro stall ceiling reached); run 'ff task rearm %s' before resuming", taskID, taskID)
	}

	prompt := "Continue task execution"
	if t.ActiveStepID != "" {
		if s := t.FindStep(t.ActiveStepID); s != nil && s.Title != "" {
			prompt = fmt.Sprintf("Continue step %s: %s", s.ID, s.Title)
		}
	} else if t.Objective != "" {
		prompt = fmt.Sprintf("Continue task: %s", t.Objective)
	}

	return m.beginTurn(prompt, turnChat)
}

// SteerTask enqueues a steering directive for the active task.
func (m *model) SteerTask(directive string) (*task.SteeringRecord, error) {
	taskID := ""
	if m.session != nil {
		taskID = m.session.TaskID
	}
	if taskID == "" {
		return nil, fmt.Errorf("no active task; session is not bound to a task (use /task <id> first)")
	}
	store := taskStoreResolver()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return store.EnqueueSteering(ctx, taskID, directive)
}

// TaskDetails loads persistent task state for taskID (or active task if empty).
func (m *model) TaskDetails(taskID string) (*task.PersistentTask, error) {
	if taskID == "" {
		if m.session != nil {
			taskID = m.session.TaskID
		}
	}
	if taskID == "" {
		return nil, fmt.Errorf("no task specified and session is not bound to a task")
	}
	store := taskStoreResolver()
	return store.Load(taskID)
}

// ListTasks lists all persistent tasks in the project store.
func (m *model) ListTasks() ([]task.PersistentTask, error) {
	store := taskStoreResolver()
	return store.List()
}

// ContextInfo describes estimated context consumption for /usage and
// /context. Session size is always available; the token estimate and
// budget come from the runtime when one is attached.
func (m *model) ContextInfo() command.ContextInfo {
	info := command.ContextInfo{}
	if m.session != nil {
		info.Messages = len(m.session.Messages)
		for _, msg := range m.session.Messages {
			info.Chars += len(msg.Content)
		}
		info.Compacted = m.session.Compacted
	}
	if m.session == nil || m.runtime == nil {
		return info
	}
	rep := m.runtime.UsageInfo(m.session.ProviderMessages())
	info.EstTokens = rep.EstTokens
	info.Limit = rep.Limit
	info.Reserve = rep.Reserve
	info.MaxMessages = rep.MaxMessages
	info.Kept = rep.Kept
	info.Evicted = rep.Evicted
	info.Summarize = rep.Summarize
	return info
}

// Tools returns one line per registered tool for /tools and /status.
func (m *model) Tools() []string {
	if m.runtime == nil {
		return nil
	}
	return m.runtime.ToolSummaries()
}

// Git runs a read-only git inspection for /diff and /git.
func (m *model) Git(action, path string) (string, error) {
	if m.runtime == nil {
		return "", fmt.Errorf("runtime not available")
	}
	return m.runtime.GitInspect(context.Background(), action, path)
}

// Jobs snapshots background shell jobs for /jobs.
func (m *model) Jobs() []command.JobSnapshot {
	if m.runtime == nil {
		return nil
	}
	out := m.runtime.JobSnapshots()
	res := make([]command.JobSnapshot, 0, len(out))
	for _, s := range out {
		res = append(res, command.JobSnapshot{
			ID:       s.ID,
			Command:  s.Command,
			State:    string(s.State),
			HasExit:  s.HasExit,
			ExitCode: s.ExitCode,
		})
	}
	return res
}

// CancelRun cancels the current run for /cancel, reusing the Ctrl+C
// teardown. It reports whether a run was active.
func (m *model) CancelRun() bool {
	if !m.runActive() {
		return false
	}
	m.cancelActiveRun()
	return true
}

// StartPlan and StartBuild live in planbuild.go alongside the rest of
// the /plan and /build turn wiring.

// Skills returns the global skill catalog for /skills.
func (m *model) Skills() []skills.Skill {
	if m.runtime == nil {
		return nil
	}
	return m.runtime.Skills()
}

// LoadSkill returns the Markdown body for a skill id.
func (m *model) LoadSkill(id string) (string, error) {
	if m.runtime == nil {
		return "", fmt.Errorf("runtime not available")
	}
	return m.runtime.LoadSkill(id)
}

// MCPServers lists configured MCP servers with live or last-known
// status for /mcp. It maps runtime state onto command DTOs; the command
// layer never sees runtime internals.
func (m *model) MCPServers() []command.MCPServerInfo {
	if m.runtime == nil {
		return nil
	}
	states := m.runtime.MCPServerStates()
	out := make([]command.MCPServerInfo, 0, len(states))
	for _, s := range states {
		out = append(out, command.MCPServerInfo{
			Name:           s.Name,
			Enabled:        s.Enabled,
			Command:        s.Command,
			Args:           append([]string(nil), s.Args...),
			Cwd:            s.Cwd,
			TimeoutSeconds: s.TimeoutSeconds,
			State:          s.State,
			Tools:          append([]string(nil), s.Tools...),
			Error:          s.Error,
		})
	}
	return out
}

// MCPServer returns one configured MCP server for /mcp get.
func (m *model) MCPServer(name string) (command.MCPServerInfo, error) {
	if m.runtime == nil {
		return command.MCPServerInfo{}, fmt.Errorf("runtime not available")
	}
	for _, s := range m.MCPServers() {
		if s.Name == name {
			return s, nil
		}
	}
	return command.MCPServerInfo{}, fmt.Errorf("mcp server %q not found", name)
}

// MCPAddServer validates, stores, and persists a new MCP server for
// /mcp add. It never starts the server.
func (m *model) MCPAddServer(name, command string, args []string) error {
	if m.runtime == nil {
		return fmt.Errorf("runtime not available")
	}
	return m.runtime.MCPAddServer(name, command, args)
}

// MCPRemoveServer deletes one MCP server entry for /mcp remove.
func (m *model) MCPRemoveServer(name string) error {
	if m.runtime == nil {
		return fmt.Errorf("runtime not available")
	}
	return m.runtime.MCPRemoveServer(name)
}

// MCPSetServerEnabled flips an MCP server's enabled state for /mcp
// enable and /mcp disable.
func (m *model) MCPSetServerEnabled(name string, enabled bool) error {
	if m.runtime == nil {
		return fmt.Errorf("runtime not available")
	}
	return m.runtime.MCPSetServerEnabled(name, enabled)
}

// MCPTestServer probes one MCP server ephemerally for /mcp test: start,
// handshake, discover, report, shut down. All lifecycle work stays in
// the runtime and mcp packages.
func (m *model) MCPTestServer(name string) (command.MCPTestResult, error) {
	if m.runtime == nil {
		return command.MCPTestResult{}, fmt.Errorf("runtime not available")
	}
	res, err := m.runtime.MCPTestServer(name)
	if err != nil {
		return command.MCPTestResult{}, err
	}
	return command.MCPTestResult{Tools: append([]string(nil), res.Tools...)}, nil
}

// ReasoningCapabilities reports the active model's reasoning capabilities.
func (m *model) ReasoningCapabilities() providers.ReasoningCapabilities {
	if m.runtime == nil {
		return providers.ReasoningCapabilities{}
	}
	return m.runtime.CurrentReasoningCapabilities()
}

// Effort reports the current effort level.
func (m *model) Effort() string {
	if m.runtime == nil {
		return ""
	}
	return m.runtime.CurrentEffort()
}

// SetEffort sets the effort level for the active model.
func (m *model) SetEffort(level string) error {
	if m.runtime == nil {
		return fmt.Errorf("runtime not available")
	}
	return m.runtime.SetEffort(level)
}

// Thinking returns the current thinking config.
func (m *model) Thinking() *providers.ThinkingConfig {
	if m.runtime == nil {
		return nil
	}
	return m.runtime.CurrentThinking()
}

// SetThinking sets the thinking config for the active model.
func (m *model) SetThinking(cfg providers.ThinkingConfig) error {
	if m.runtime == nil {
		return fmt.Errorf("runtime not available")
	}
	return m.runtime.SetThinking(cfg)
}

// ToggleThinking toggles boolean thinking.
func (m *model) ToggleThinking() (bool, error) {
	if m.runtime == nil {
		return false, fmt.Errorf("runtime not available")
	}
	return m.runtime.ToggleThinking()
}

// chooseProvider switches provider and opens the model picker unless one model
// is known. See docs/TUI.md.
func (m model) chooseProvider(id string) (tea.Model, tea.Cmd) {
	if err := m.SetProvider(id); err != nil {
		m.entries = append(m.entries, chatEntry{Role: roleError, Content: err.Error()})
		m.setNotice(statusError, err.Error())
		m.refreshTranscript()
		return m, nil
	}
	m.Println("✓ Provider: %s", providers.DisplayName(id))

	models, state := m.runtime.ModelCatalog(id)
	// Transports without model discovery (Bedrock, Azure) list models
	// only from configuration. When the entry configures neither a
	// models list nor a single default model, the picker would silently
	// reuse whatever model was active before the switch - explain where
	// a native list comes from instead of doing nothing. A configured
	// default alone counts: that model is provider-owned content and is
	// selectable right now. Never invent model IDs here.
	if state == runtime.ModelsUnsupported &&
		!m.runtime.HasOwnModelList(id) &&
		!m.runtime.HasDefaultModel(id) {
		m.Println("no models listed for %s - add providers.%s.models to config.yaml, then reopen /model.",
			providers.DisplayName(id), id)
	}
	switch {
	case len(models) == 0 && state == runtime.ModelsUnsupported:
		// Nothing selectable and nothing to discover; the guidance
		// above already explains why the list is empty.
	case len(models) == 1:
		return m.chooseModel(models[0].ID)
	default:
		picker := newSelectPicker("Model", modelOptions(models, m.modelName, state), scopeModel)
		picker.provider = id
		picker.fetching = state == runtime.ModelsStale
		m.selectPicker = picker
		if picker.fetching {
			m.startDiscovery(id, false)
		}
	}

	m.refreshTranscript()
	return m, nil
}

// chooseModel switches to the model with the given ID and prints a
// confirmation.
func (m model) chooseModel(id string) (tea.Model, tea.Cmd) {
	if err := m.SetModel(id); err != nil {
		m.entries = append(m.entries, chatEntry{Role: roleError, Content: err.Error()})
		m.setNotice(statusError, err.Error())
		m.refreshTranscript()
		return m, nil
	}
	m.Println("✓ Model: %s", providers.ModelDisplayName(m.providerName, id))
	m.refreshTranscript()
	return m, nil
}
