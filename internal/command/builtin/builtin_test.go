package builtin

import (
	"fmt"
	"strings"
	"testing"

	"forcefield/internal/command"
	"forcefield/internal/providers"
	"forcefield/internal/session"
	"forcefield/internal/skills"
	"forcefield/internal/task"
)

// fakeContext is a minimal in-memory command.Context, used to test
// builtin commands without a real TUI model or runtime.
type fakeContext struct {
	lines    []string
	cleared  bool
	newed    bool
	quit     bool
	model    string
	provider string
	agent    string

	setModelErr    error
	setProviderErr error
	setAgentErr    error

	pickedSessions []session.Session

	openedProviderPicker bool
	openedModelPicker    bool

	stats     command.SessionStats
	info      command.ContextInfo
	toolLines []string

	gitOut string
	gitErr error

	gitAction string
	gitPath   string

	jobs []command.JobSnapshot

	cancelCalled bool
	cancelActive bool

	planTask   string
	planErr    error
	buildCalls int
	buildErr   error
	agentList  []command.AgentSummary

	effort   string
	thinking *providers.ThinkingConfig

	skillCatalog []skills.Skill
	skillBodies  map[string]string
	taskID       string
	tasks        map[string]*task.PersistentTask
	steeringRec  *task.SteeringRecord
	pausedReason string
	resumed      bool
	bindTaskID   string

	pauseErr   error
	resumeErr  error
	steerErr   error
	detailsErr error
	listErr    error
	bindErr    error

	mcpServers []command.MCPServerInfo
	mcpTest    command.MCPTestResult

	mcpServerErr error
	mcpAddErr    error
	mcpRemoveErr error
	mcpEnableErr error
	mcpTestErr   error

	mcpAdded   []mcpAddedCall
	mcpRemoved []string
	mcpEnables []mcpEnableCall
	mcpTested  []string
}

type mcpAddedCall struct {
	name    string
	command string
	args    []string
}

type mcpEnableCall struct {
	name    string
	enabled bool
}

func (f *fakeContext) Println(format string, args ...any) {
	f.lines = append(f.lines, fmt.Sprintf(format, args...))
}
func (f *fakeContext) Clear()            { f.cleared = true }
func (f *fakeContext) NewSession() error { f.newed = true; return nil }
func (f *fakeContext) Quit()             { f.quit = true }
func (f *fakeContext) Model() string     { return f.model }
func (f *fakeContext) Provider() string  { return f.provider }

func (f *fakeContext) SetModel(name string) error {
	if f.setModelErr != nil {
		return f.setModelErr
	}
	f.model = name
	return nil
}

func (f *fakeContext) SetProvider(name string) error {
	if f.setProviderErr != nil {
		return f.setProviderErr
	}
	f.provider = name
	return nil
}

func (f *fakeContext) ReloadProvider() error {
	return nil
}

func (f *fakeContext) OpenSessionPicker(sessions []session.Session) {
	f.pickedSessions = sessions
}

func (f *fakeContext) OpenProviderPicker() { f.openedProviderPicker = true }
func (f *fakeContext) OpenModelPicker()    { f.openedModelPicker = true }

func (f *fakeContext) SessionStats() command.SessionStats { return f.stats }

func (f *fakeContext) ContextInfo() command.ContextInfo { return f.info }

func (f *fakeContext) Tools() []string {
	if len(f.toolLines) == 0 {
		return []string{"read_file: reads files"}
	}
	return f.toolLines
}

func (f *fakeContext) Git(action, path string) (string, error) {
	f.gitAction = action
	f.gitPath = path
	if f.gitErr != nil {
		return "", f.gitErr
	}
	return f.gitOut, nil
}

func (f *fakeContext) Jobs() []command.JobSnapshot { return f.jobs }

func (f *fakeContext) CancelRun() bool { f.cancelCalled = true; return f.cancelActive }

func (f *fakeContext) StartPlan(task string) error { f.planTask = task; return f.planErr }

func (f *fakeContext) StartBuild() error { f.buildCalls++; return f.buildErr }

func (f *fakeContext) ReasoningCapabilities() providers.ReasoningCapabilities {
	return providers.ModelReasoningCapabilities(f.provider, f.model)
}

func (f *fakeContext) Effort() string { return f.effort }

func (f *fakeContext) SetEffort(level string) error {
	caps := f.ReasoningCapabilities()
	if err := caps.ValidateEffort(level); err != nil {
		return err
	}
	f.effort = caps.CanonicalEffort(level)
	return nil
}

func (f *fakeContext) Thinking() *providers.ThinkingConfig {
	if f.thinking == nil {
		return nil
	}
	deep := providers.ThinkingConfig{Level: f.thinking.Level}
	if f.thinking.Enabled != nil {
		v := *f.thinking.Enabled
		deep.Enabled = &v
	}
	if f.thinking.Budget != nil {
		v := *f.thinking.Budget
		deep.Budget = &v
	}
	return &deep
}

func (f *fakeContext) SetThinking(cfg providers.ThinkingConfig) error {
	caps := f.ReasoningCapabilities()
	if err := caps.ValidateThinking(cfg); err != nil {
		return err
	}
	if caps.Thinking != nil && caps.Thinking.Kind == providers.ThinkingKindEnum && cfg.Level != "" {
		cfg.Level = caps.CanonicalThinkingLevel(cfg.Level)
	}
	deep := providers.ThinkingConfig{Level: cfg.Level}
	if cfg.Enabled != nil {
		v := *cfg.Enabled
		deep.Enabled = &v
	}
	if cfg.Budget != nil {
		v := *cfg.Budget
		deep.Budget = &v
	}
	f.thinking = &deep
	return nil
}

func (f *fakeContext) ToggleThinking() (bool, error) {
	caps := f.ReasoningCapabilities()
	if caps.Thinking == nil || caps.Thinking.Kind != providers.ThinkingKindBool {
		return false, fmt.Errorf("Current model does not support thinking toggle.")
	}
	enabled := true
	if f.thinking != nil && f.thinking.Enabled != nil {
		enabled = !*f.thinking.Enabled
	}
	tc := providers.ThinkingConfig{Enabled: &enabled}
	if err := f.SetThinking(tc); err != nil {
		return false, err
	}
	return enabled, nil
}

func (f *fakeContext) Skills() []skills.Skill {
	if f.skillCatalog != nil {
		return f.skillCatalog
	}
	return nil
}

func (f *fakeContext) LoadSkill(id string) (string, error) {
	if f.skillBodies != nil {
		if body, ok := f.skillBodies[id]; ok {
			return body, nil
		}
		if body, ok := f.skillBodies[strings.ToLower(id)]; ok {
			return body, nil
		}
		// Try normalized form as well.
		if body, ok := f.skillBodies[skills.NormalizeID(id)]; ok {
			return body, nil
		}
	}
	return "", fmt.Errorf("skill %q: %w", id, skills.ErrSkillNotFound)
}

func (f *fakeContext) Agent() string { return f.agent }
func (f *fakeContext) SetAgent(name string) error {
	if f.setAgentErr != nil {
		return f.setAgentErr
	}
	f.agent = name
	return nil
}
func (f *fakeContext) Agents() []command.AgentSummary {
	if f.agentList != nil {
		return f.agentList
	}
	return []command.AgentSummary{{Name: "general", Description: "general"}, {Name: "coding", Description: "coding"}}
}

func (f *fakeContext) MCPServers() []command.MCPServerInfo { return f.mcpServers }

func (f *fakeContext) MCPServer(name string) (command.MCPServerInfo, error) {
	if f.mcpServerErr != nil {
		return command.MCPServerInfo{}, f.mcpServerErr
	}
	for _, s := range f.mcpServers {
		if s.Name == name {
			return s, nil
		}
	}
	return command.MCPServerInfo{}, fmt.Errorf("mcp server %q not found", name)
}

func (f *fakeContext) MCPAddServer(name, command string, args []string) error {
	if f.mcpAddErr != nil {
		return f.mcpAddErr
	}
	f.mcpAdded = append(f.mcpAdded, mcpAddedCall{name, command, append([]string(nil), args...)})
	return nil
}

func (f *fakeContext) MCPRemoveServer(name string) error {
	if f.mcpRemoveErr != nil {
		return f.mcpRemoveErr
	}
	f.mcpRemoved = append(f.mcpRemoved, name)
	return nil
}

func (f *fakeContext) MCPSetServerEnabled(name string, enabled bool) error {
	if f.mcpEnableErr != nil {
		return f.mcpEnableErr
	}
	f.mcpEnables = append(f.mcpEnables, mcpEnableCall{name, enabled})
	return nil
}

func (f *fakeContext) MCPTestServer(name string) (command.MCPTestResult, error) {
	f.mcpTested = append(f.mcpTested, name)
	if f.mcpTestErr != nil {
		return command.MCPTestResult{}, f.mcpTestErr
	}
	return f.mcpTest, nil
}

func (f *fakeContext) TaskID() string {
	if f.taskID != "" {
		return f.taskID
	}
	return f.stats.TaskID
}

func (f *fakeContext) BindTask(taskID string) error {
	f.bindTaskID = taskID
	if f.bindErr != nil {
		return f.bindErr
	}
	f.taskID = taskID
	return nil
}

func (f *fakeContext) PauseTask(reason string) error {
	f.pausedReason = reason
	return f.pauseErr
}

func (f *fakeContext) ResumeTask() error {
	f.resumed = true
	return f.resumeErr
}

func (f *fakeContext) SteerTask(directive string) (*task.SteeringRecord, error) {
	if f.steerErr != nil {
		return nil, f.steerErr
	}
	if f.steeringRec != nil {
		return f.steeringRec, nil
	}
	return &task.SteeringRecord{
		ID:        "steer-123",
		Directive: directive,
		Status:    task.SteeringPending,
	}, nil
}

func (f *fakeContext) TaskDetails(taskID string) (*task.PersistentTask, error) {
	if f.detailsErr != nil {
		return nil, f.detailsErr
	}
	if taskID == "" {
		taskID = f.taskID
	}
	if f.tasks != nil {
		if t, ok := f.tasks[taskID]; ok {
			return t, nil
		}
	}
	return nil, fmt.Errorf("task %s not found", taskID)
}

func (f *fakeContext) ListTasks() ([]task.PersistentTask, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	var res []task.PersistentTask
	for _, t := range f.tasks {
		if t != nil {
			res = append(res, *t)
		}
	}
	return res, nil
}

func TestExit(t *testing.T) {
	ctx := &fakeContext{}
	if err := NewExit().Execute(ctx, nil); err != nil {
		t.Fatalf("Exit.Execute returned an error: %v", err)
	}
	if !ctx.quit {
		t.Fatal("Exit.Execute did not call ctx.Quit()")
	}
}

func TestClear(t *testing.T) {
	ctx := &fakeContext{}
	if err := NewClear().Execute(ctx, nil); err != nil {
		t.Fatalf("Clear.Execute returned an error: %v", err)
	}
	if !ctx.cleared {
		t.Fatal("Clear.Execute did not call ctx.Clear()")
	}
}

func TestNewSession(t *testing.T) {
	ctx := &fakeContext{}
	if err := NewNewSession().Execute(ctx, nil); err != nil {
		t.Fatalf("NewSession.Execute returned an error: %v", err)
	}
	if !ctx.newed {
		t.Fatal("NewSession.Execute did not call ctx.NewSession")
	}
}

func TestModel_NoArgsOpensPicker(t *testing.T) {
	ctx := &fakeContext{model: "qwen3:8b"}
	if err := NewModel().Execute(ctx, nil); err != nil {
		t.Fatalf("Model.Execute returned an error: %v", err)
	}
	if !ctx.openedModelPicker {
		t.Fatal("Model.Execute with no args did not open the model picker")
	}
	if len(ctx.lines) != 0 {
		t.Fatalf("ctx.lines = %v, want no lines when opening the picker", ctx.lines)
	}
}

func TestModel_WithArgSwitches(t *testing.T) {
	ctx := &fakeContext{model: "qwen3:8b"}
	if err := NewModel().Execute(ctx, []string{"llama3"}); err != nil {
		t.Fatalf("Model.Execute returned an error: %v", err)
	}
	if ctx.model != "llama3" {
		t.Fatalf("ctx.model = %q, want %q", ctx.model, "llama3")
	}
}

func TestModel_PropagatesSetModelError(t *testing.T) {
	ctx := &fakeContext{setModelErr: fmt.Errorf("nope")}
	if err := NewModel().Execute(ctx, []string{"llama3"}); err == nil {
		t.Fatal("Model.Execute did not return the error from ctx.SetModel")
	}
}

func TestModel_RejectsTooManyArgs(t *testing.T) {
	ctx := &fakeContext{}
	if err := NewModel().Execute(ctx, []string{"a", "b"}); err == nil {
		t.Fatal("Model.Execute accepted more than one argument")
	}
}

func TestProvider_NoArgsOpensPicker(t *testing.T) {
	ctx := &fakeContext{provider: "ollama"}
	if err := NewProvider().Execute(ctx, nil); err != nil {
		t.Fatalf("Provider.Execute returned an error: %v", err)
	}
	if !ctx.openedProviderPicker {
		t.Fatal("Provider.Execute with no args did not open the provider picker")
	}
	if len(ctx.lines) != 0 {
		t.Fatalf("ctx.lines = %v, want no lines when opening the picker", ctx.lines)
	}
}

func TestProvider_WithArgSwitches(t *testing.T) {
	ctx := &fakeContext{provider: "ollama"}
	if err := NewProvider().Execute(ctx, []string{"lmstudio"}); err != nil {
		t.Fatalf("Provider.Execute returned an error: %v", err)
	}
	if ctx.provider != "lmstudio" {
		t.Fatalf("ctx.provider = %q, want %q", ctx.provider, "lmstudio")
	}
}

func TestProvider_Reload(t *testing.T) {
	ctx := &fakeContext{provider: "bedrock"}
	if err := NewProvider().Execute(ctx, []string{"reload"}); err != nil {
		t.Fatalf("Provider.Execute(reload) error: %v", err)
	}
	if len(ctx.lines) == 0 || !strings.Contains(ctx.lines[0], "reloaded") {
		t.Fatalf("expected reload confirmation message, got: %v", ctx.lines)
	}
}

func TestHelp_ListsAllRegisteredCommands(t *testing.T) {
	reg := command.NewRegistry()
	reg.Register(NewExit())
	reg.Register(NewClear())
	reg.Register(NewModel())
	reg.Register(NewProvider())
	help := NewHelp(reg)
	reg.Register(help)

	ctx := &fakeContext{}
	if err := help.Execute(ctx, nil); err != nil {
		t.Fatalf("Help.Execute returned an error: %v", err)
	}
	if len(ctx.lines) != 1 {
		t.Fatalf("Help.Execute produced %d lines, want 1", len(ctx.lines))
	}

	out := ctx.lines[0]
	for _, want := range []string{"/exit", "/clear", "/model", "/provider", "/help", "/quit", "/?"} {
		if !strings.Contains(out, want) {
			t.Errorf("help output missing %q:\n%s", want, out)
		}
	}
}
