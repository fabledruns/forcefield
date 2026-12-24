package builtin

import (
	"strings"
	"testing"

	"forcefield/internal/command"
)

func TestStatusReportsContextState(t *testing.T) {
	ctx := &fakeContext{
		model:    "ornith:9b",
		provider: "ollama",
		stats:    command.SessionStats{ID: "test-session", Messages: 2, Chars: 100},
	}

	if err := NewStatus().Execute(ctx, nil); err != nil {
		t.Fatalf("Status.Execute error = %v", err)
	}

	out := strings.Join(ctx.lines, "\n")
	for _, want := range []string{
		"Provider:  ollama",
		"Model:     ornith:9b",
		"Session:   test-session",
		"Messages:  2 (~100 B of context)",
		"Tools:     1 available",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("status output missing %q:\n%s", want, out)
		}
	}
}

func TestStatusHandlesZeroValues(t *testing.T) {
	// A context reporting zeroed stats (no session yet) must still render
	// without panicking or printing garbage.
	fake := &fakeContext{}
	if err := NewStatus().Execute(fake, nil); err != nil {
		t.Fatalf("Status.Execute error = %v", err)
	}
	out := strings.Join(fake.lines, "\n")
	if !strings.Contains(out, "Messages:  0") {
		t.Errorf("status output missing zero message count:\n%s", out)
	}
}

func TestStatusShowsPlan(t *testing.T) {
	ctx := &fakeContext{
		stats: command.SessionStats{PlanStatus: "draft"},
	}
	if err := NewStatus().Execute(ctx, nil); err != nil {
		t.Fatalf("Status.Execute error = %v", err)
	}
	out := strings.Join(ctx.lines, "\n")
	if !strings.Contains(out, "Plan:") || !strings.Contains(out, "draft") {
		t.Errorf("status output missing plan line:\n%s", out)
	}
	if !strings.Contains(out, "/build") {
		t.Errorf("draft plan line should hint at /build:\n%s", out)
	}
}

func TestStatusHidesPlanWhenNone(t *testing.T) {
	ctx := &fakeContext{}
	if err := NewStatus().Execute(ctx, nil); err != nil {
		t.Fatalf("Status.Execute error = %v", err)
	}
	if out := strings.Join(ctx.lines, "\n"); strings.Contains(out, "Plan:") {
		t.Errorf("status output shows a plan line with no plan:\n%s", out)
	}
}

func TestHumanBytes(t *testing.T) {
	cases := map[int]string{
		0:           "0 B",
		512:         "512 B",
		2048:        "2.0 KB",
		5 * 1024:    "5.0 KB",
		1536 * 1024: "1.5 MB",
	}
	for in, want := range cases {
		if got := humanBytes(in); got != want {
			t.Errorf("humanBytes(%d) = %q, want %q", in, got, want)
		}
	}
}

func TestToolsListsRegisteredTools(t *testing.T) {
	ctx := &fakeContext{}
	if err := NewTools().Execute(ctx, nil); err != nil {
		t.Fatalf("Tools.Execute error = %v", err)
	}
	out := strings.Join(ctx.lines, "\n")
	if !strings.Contains(out, "read_file") || !strings.Contains(out, "Available tools") {
		t.Errorf("tools output = %q", out)
	}
}

func TestStatusShowsAgentSkills(t *testing.T) {
	ctx := &fakeContext{
		agent: "cyber",
		agentList: []command.AgentSummary{
			{Name: "cyber", Description: "c", Skills: []string{"intelligence"}},
			{Name: "general", Description: "g", AllSkills: true},
		},
	}
	if err := NewStatus().Execute(ctx, nil); err != nil {
		t.Fatalf("Status.Execute error = %v", err)
	}
	out := strings.Join(ctx.lines, "\n")
	if !strings.Contains(out, "Skills:") || !strings.Contains(out, "intelligence") {
		t.Errorf("status must show active agent skills, got:\n%s", out)
	}
}

func TestStatusShowsAllSkillsForGeneral(t *testing.T) {
	ctx := &fakeContext{
		agent: "general",
		agentList: []command.AgentSummary{
			{Name: "general", Description: "g", AllSkills: true},
		},
	}
	if err := NewStatus().Execute(ctx, nil); err != nil {
		t.Fatalf("Status.Execute error = %v", err)
	}
	out := strings.Join(ctx.lines, "\n")
	if !strings.Contains(out, "all available") {
		t.Errorf("general must show all-skills, got:\n%s", out)
	}
}

func TestStatusShowsSaveWarningOnlyOnFailure(t *testing.T) {
	failing := &fakeContext{
		stats: command.SessionStats{ID: "s", Messages: 1, Chars: 10, SaveError: "replace session file x after 10 attempts: access denied"},
	}
	if err := NewStatus().Execute(failing, nil); err != nil {
		t.Fatalf("Status.Execute error = %v", err)
	}
	if out := strings.Join(failing.lines, "\n"); !strings.Contains(out, "Save:") || !strings.Contains(out, "WARNING") {
		t.Errorf("status must warn about the recorded save failure, got:\n%s", out)
	}

	healthy := &fakeContext{
		stats: command.SessionStats{ID: "s", Messages: 1, Chars: 10},
	}
	if err := NewStatus().Execute(healthy, nil); err != nil {
		t.Fatalf("Status.Execute error = %v", err)
	}
	if out := strings.Join(healthy.lines, "\n"); strings.Contains(out, "Save:") {
		t.Errorf("status must stay quiet without a save failure, got:\n%s", out)
	}
}

func TestStatusShowsTaskID(t *testing.T) {
	bound := &fakeContext{
		stats: command.SessionStats{ID: "sess-1", TaskID: "task-babbage-123"},
	}
	if err := NewStatus().Execute(bound, nil); err != nil {
		t.Fatalf("Status.Execute error = %v", err)
	}
	out := strings.Join(bound.lines, "\n")
	if !strings.Contains(out, "Task:      task-babbage-123") {
		t.Errorf("status output missing bound task line:\n%s", out)
	}

	unbound := &fakeContext{
		stats: command.SessionStats{ID: "sess-2"},
	}
	if err := NewStatus().Execute(unbound, nil); err != nil {
		t.Fatalf("Status.Execute error = %v", err)
	}
	outUnbound := strings.Join(unbound.lines, "\n")
	if strings.Contains(outUnbound, "Task:") {
		t.Errorf("status output should not display Task line when unbound:\n%s", outUnbound)
	}
}

// compile-time interface check for the new Context methods
var _ command.Context = (*fakeContext)(nil)
