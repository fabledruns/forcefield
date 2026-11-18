package command

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"forcefield/internal/providers"
	"forcefield/internal/session"
	"forcefield/internal/skills"
	"forcefield/internal/task"
)

// fakeContext is an in-memory Context used across tests in this package.
// It records everything commands do to it, without pulling in the TUI or
// the runtime.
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
func (f *fakeContext) ReloadProvider() error { return nil }
func (f *fakeContext) OpenSessionPicker(sessions []session.Session) {
	f.pickedSessions = sessions
}
func (f *fakeContext) OpenProviderPicker() {}
func (f *fakeContext) OpenModelPicker()    {}

func (f *fakeContext) SessionStats() SessionStats {
	return SessionStats{ID: "test-session", Messages: 2, Chars: 100}
}

func (f *fakeContext) ContextInfo() ContextInfo { return ContextInfo{} }

func (f *fakeContext) Tools() []string { return []string{"read_file: reads files"} }

func (f *fakeContext) Git(action, path string) (string, error) { return "", nil }

func (f *fakeContext) Jobs() []JobSnapshot { return nil }

func (f *fakeContext) CancelRun() bool { return false }

func (f *fakeContext) StartPlan(task string) error { return nil }

func (f *fakeContext) StartBuild() error { return nil }

func (f *fakeContext) ReasoningCapabilities() providers.ReasoningCapabilities {
	return providers.ModelReasoningCapabilities(f.provider, f.model)
}

func (f *fakeContext) Effort() string { return "" }

func (f *fakeContext) SetEffort(level string) error {
	caps := f.ReasoningCapabilities()
	return caps.ValidateEffort(level)
}

func (f *fakeContext) Thinking() *providers.ThinkingConfig { return nil }

func (f *fakeContext) SetThinking(cfg providers.ThinkingConfig) error {
	caps := f.ReasoningCapabilities()
	return caps.ValidateThinking(cfg)
}

func (f *fakeContext) ToggleThinking() (bool, error) {
	caps := f.ReasoningCapabilities()
	if caps.Thinking == nil || caps.Thinking.Kind != providers.ThinkingKindBool {
		return false, fmt.Errorf("Current model does not support thinking toggle.")
	}
	return true, nil
}

func (f *fakeContext) Skills() []skills.Skill { return nil }

func (f *fakeContext) LoadSkill(id string) (string, error) {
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
func (f *fakeContext) Agents() []AgentSummary {
	return []AgentSummary{{Name: "general", Description: "general"}, {Name: "coding", Description: "coding"}}
}

func (f *fakeContext) MCPServers() []MCPServerInfo                 { return nil }
func (f *fakeContext) MCPServer(string) (MCPServerInfo, error)     { return MCPServerInfo{}, nil }
func (f *fakeContext) MCPAddServer(string, string, []string) error { return nil }
func (f *fakeContext) MCPRemoveServer(string) error                { return nil }
func (f *fakeContext) MCPSetServerEnabled(string, bool) error      { return nil }
func (f *fakeContext) MCPTestServer(string) (MCPTestResult, error) { return MCPTestResult{}, nil }
func (f *fakeContext) TaskID() string                              { return "" }
func (f *fakeContext) BindTask(string) error                       { return nil }
func (f *fakeContext) PauseTask(string) error                      { return nil }
func (f *fakeContext) ResumeTask() error                           { return nil }
func (f *fakeContext) SteerTask(directive string) (*task.SteeringRecord, error) {
	return &task.SteeringRecord{ID: "steer-test", Directive: directive, Status: task.SteeringPending}, nil
}
func (f *fakeContext) TaskDetails(string) (*task.PersistentTask, error) {
	return &task.PersistentTask{ID: "test-task", Status: task.TaskRunning}, nil
}
func (f *fakeContext) ListTasks() ([]task.PersistentTask, error) { return nil, nil }

// echoCommand records the args it was called with and can be told to fail.
type echoCommand struct {
	calledWith []string
	failWith   error
}

func (c *echoCommand) Name() string        { return "echo" }
func (c *echoCommand) Aliases() []string   { return []string{"e"} }
func (c *echoCommand) Description() string { return "echoes its arguments" }
func (c *echoCommand) Usage() string       { return "/echo [args...]" }
func (c *echoCommand) Execute(ctx Context, args []string) error {
	c.calledWith = args
	if c.failWith != nil {
		return c.failWith
	}
	ctx.Println("echo: %s", strings.Join(args, " "))
	return nil
}

func TestDispatch_NonCommandPassesThrough(t *testing.T) {
	reg := NewRegistry()
	ctx := &fakeContext{}

	isCommand, err := Dispatch(ctx, reg, "hello there")
	if isCommand {
		t.Fatalf("Dispatch reported a plain chat message as a command")
	}
	if err != nil {
		t.Fatalf("Dispatch returned an error for non-command input: %v", err)
	}
}

func TestDispatch_RunsCommandWithArgs(t *testing.T) {
	reg := NewRegistry()
	cmd := &echoCommand{}
	reg.Register(cmd)
	ctx := &fakeContext{}

	isCommand, err := Dispatch(ctx, reg, "/echo one two")
	if !isCommand || err != nil {
		t.Fatalf("Dispatch(/echo one two) = %v, %v; want true, nil", isCommand, err)
	}
	if want := []string{"one", "two"}; strings.Join(cmd.calledWith, ",") != strings.Join(want, ",") {
		t.Fatalf("command received args %v, want %v", cmd.calledWith, want)
	}
	if len(ctx.lines) != 1 || ctx.lines[0] != "echo: one two" {
		t.Fatalf("ctx.lines = %v, want [\"echo: one two\"]", ctx.lines)
	}
}

func TestDispatch_ResolvesAlias(t *testing.T) {
	reg := NewRegistry()
	cmd := &echoCommand{}
	reg.Register(cmd)
	ctx := &fakeContext{}

	isCommand, err := Dispatch(ctx, reg, "/e hi")
	if !isCommand || err != nil {
		t.Fatalf("Dispatch(/e hi) = %v, %v; want true, nil", isCommand, err)
	}
	if len(cmd.calledWith) != 1 || cmd.calledWith[0] != "hi" {
		t.Fatalf("alias dispatch did not reach the aliased command: %v", cmd.calledWith)
	}
}

func TestDispatch_UnknownCommandSuggestsClosestMatch(t *testing.T) {
	reg := NewRegistry()
	reg.Register(&echoCommand{})
	ctx := &fakeContext{}

	isCommand, err := Dispatch(ctx, reg, "/ehco")
	if !isCommand {
		t.Fatalf("Dispatch reported an unknown slash command as not a command")
	}
	if err == nil {
		t.Fatalf("Dispatch did not return an error for an unknown command")
	}
	if !strings.Contains(err.Error(), "/echo") {
		t.Fatalf("error %q does not suggest the close match /echo", err.Error())
	}
}

func TestDispatch_CommandExecutionErrorIsWrapped(t *testing.T) {
	reg := NewRegistry()
	failure := errors.New("boom")
	reg.Register(&echoCommand{failWith: failure})
	ctx := &fakeContext{}

	isCommand, err := Dispatch(ctx, reg, "/echo")
	if !isCommand {
		t.Fatalf("Dispatch reported a recognized command as not a command")
	}
	if !errors.Is(err, failure) {
		t.Fatalf("Dispatch(err) = %v, want it to wrap %v", err, failure)
	}
}
