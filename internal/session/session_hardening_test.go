package session

import (
	"testing"
	"time"

	"forcefield/internal/providers"
)

func TestAppendToolCallToLastAssistant_PreservesMultipleIDLessCalls(t *testing.T) {
	s := New()
	s.AppendToolCallToLastAssistant(providers.ToolCall{
		Name:      "read_file",
		Arguments: map[string]any{"path": "a.go"},
	}, "")
	s.AppendToolCallToLastAssistant(providers.ToolCall{
		Name:      "read_file",
		Arguments: map[string]any{"path": "b.go"},
	}, "")

	if len(s.Messages) != 1 {
		t.Fatalf("expected 1 coalesced assistant message, got %d", len(s.Messages))
	}
	if got := len(s.Messages[0].ToolCalls); got != 2 {
		t.Fatalf("expected both ID-less tool calls to persist, got %d", got)
	}
	if s.Messages[0].ToolCalls[0].Arguments["path"] != "a.go" || s.Messages[0].ToolCalls[1].Arguments["path"] != "b.go" {
		t.Fatalf("unexpected tool calls: %+v", s.Messages[0].ToolCalls)
	}
}

func TestRepairInterruptedTurn_InsertsCancelledResultAfterOrphanedAssistant(t *testing.T) {
	now := time.Now()
	s := New()
	s.Messages = []Message{
		{Role: string(providers.UserRole), Content: "turn 1", Time: now},
		{
			Role: string(providers.AssistantRole),
			Time: now,
			ToolCalls: []providers.ToolCall{
				{ID: "call-1", Name: "echo"},
				{ID: "call-2", Name: "echo"},
			},
		},
		{
			Role:       string(providers.ToolRole),
			ToolCallID: "call-1",
			Name:       "echo",
			Content:    "ok-1",
			Time:       now,
		},
		{Role: string(providers.UserRole), Content: "turn 2", Time: now},
		{Role: string(providers.AssistantRole), Content: "later answer", Time: now},
	}

	repaired := s.RepairInterruptedTurn()
	if repaired != 1 {
		t.Fatalf("expected 1 repair, got %d", repaired)
	}
	if len(s.Messages) != 6 {
		t.Fatalf("expected 6 messages after repair, got %d", len(s.Messages))
	}
	// Existing result for call-1 stays at index 2; synthetic cancelled result
	// for call-2 is inserted immediately after at index 3, before "turn 2".
	if s.Messages[2].Role != string(providers.ToolRole) || s.Messages[2].ToolCallID != "call-1" || s.Messages[2].Content != "ok-1" {
		t.Fatalf("expected existing call-1 result at index 2, got %+v", s.Messages[2])
	}
	if s.Messages[3].Role != string(providers.ToolRole) || s.Messages[3].ToolCallID != "call-2" {
		t.Fatalf("expected synthetic cancelled result for call-2 at index 3, got %+v", s.Messages[3])
	}
	if s.Messages[4].Role != string(providers.UserRole) || s.Messages[4].Content != "turn 2" {
		t.Fatalf("expected turn 2 user message at index 4, got %+v", s.Messages[4])
	}
}
