package runtime_test

import (
	"path/filepath"
	"reflect"
	"testing"

	"forcefield/internal/providers"
	"forcefield/internal/runtime"
)

// TestEvidence_ListFiles_NormalizedDirectory verifies that successful list_files
// records normalized workspace-relative directory paths, with workspace root as ".".
func TestEvidence_ListFiles_NormalizedDirectory(t *testing.T) {
	wsDir := t.TempDir()
	ext := runtime.NewEvidenceExtractor(wsDir)

	calls := []providers.ToolCall{
		{
			ID:        "c1",
			Name:      "list_files",
			Arguments: map[string]any{"path": "."},
		},
		{
			ID:        "c2",
			Name:      "list_files",
			Arguments: map[string]any{"path": "examples"},
		},
		{
			ID:        "c3",
			Name:      "list_files",
			Arguments: map[string]any{"path": "examples/skills/"},
		},
		{
			ID:        "c4",
			Name:      "list_files",
			Arguments: map[string]any{"path": wsDir},
		},
		{
			ID:        "c5",
			Name:      "list_files",
			Arguments: map[string]any{"path": filepath.Join(wsDir, "cmd")},
		},
	}
	results := []runtime.ToolResult{
		{Success: true, Content: "file1\nfile2"},
		{Success: true, Content: "skills/"},
		{Success: true, Content: "skill.json"},
		{Success: true, Content: "examples/\ncmd/"},
		{Success: true, Content: "main.go"},
	}

	ev := ext.ExtractTurnEvidence(calls, results)

	expected := []string{".", "cmd", "examples", "examples/skills"}
	if !reflect.DeepEqual(ev.FilesVisited, expected) {
		t.Fatalf("FilesVisited = %v, want %v", ev.FilesVisited, expected)
	}
}

// TestEvidence_ListFiles_FailedProducesNoEvidence verifies that failed or errored
// list_files tool calls produce no evidence.
func TestEvidence_ListFiles_FailedProducesNoEvidence(t *testing.T) {
	ext := runtime.NewEvidenceExtractor(t.TempDir())

	calls := []providers.ToolCall{
		{
			ID:        "c1",
			Name:      "list_files",
			Arguments: map[string]any{"path": "nonexistent"},
		},
		{
			ID:        "c2",
			Name:      "list_files",
			Arguments: map[string]any{"path": "forbidden"},
		},
	}
	results := []runtime.ToolResult{
		{Success: false, IsError: true, Content: "directory does not exist"},
		{Success: false, IsError: false, Content: "permission denied"},
	}

	ev := ext.ExtractTurnEvidence(calls, results)

	if len(ev.FilesVisited) != 0 {
		t.Fatalf("expected empty FilesVisited for failed tool calls, got %v", ev.FilesVisited)
	}
}

// TestEvidence_SearchCode_RecordsMatchesNotPattern verifies that search_code records
// actual matched file paths and match occurrences, not the search pattern.
func TestEvidence_SearchCode_RecordsMatchesNotPattern(t *testing.T) {
	ext := runtime.NewEvidenceExtractor(t.TempDir())

	calls := []providers.ToolCall{
		{
			ID:   "s1",
			Name: "search_code",
			Arguments: map[string]any{
				"pattern": "MySuperSecretHandler",
				"path":    ".",
			},
		},
	}
	results := []runtime.ToolResult{
		{
			Success: true,
			Content: "[search truncated: showing first 2 of 2 matches]\n" +
				"cmd/server.go:15:10: func MySuperSecretHandler() {\n" +
				"internal/handler.go:42:2: \treturn MySuperSecretHandler()\n",
		},
	}

	ev := ext.ExtractTurnEvidence(calls, results)

	// search_code records match occurrences as structured symbols (path:line),
	// but does not preemptively mark files as visited before read_file is invoked.
	if len(ev.FilesVisited) != 0 {
		t.Errorf("FilesVisited = %v, want empty (search_code does not visit files)", ev.FilesVisited)
	}

	// Structured match locations in SymbolsVisited: path:line
	expectedSymbols := []string{"cmd/server.go:15", "internal/handler.go:42"}
	if !reflect.DeepEqual(ev.SymbolsVisited, expectedSymbols) {
		t.Errorf("SymbolsVisited = %v, want %v", ev.SymbolsVisited, expectedSymbols)
	}

	// The search pattern itself must NOT be present as a symbol
	for _, sym := range ev.SymbolsVisited {
		if sym == "MySuperSecretHandler" {
			t.Errorf("search pattern was incorrectly recorded in SymbolsVisited: %v", sym)
		}
	}
}

// TestEvidence_SearchCode_ZeroMatches verifies that zero-match searches do not
// produce visited files, symbols, or discoveries.
func TestEvidence_SearchCode_ZeroMatches(t *testing.T) {
	ext := runtime.NewEvidenceExtractor(t.TempDir())

	calls := []providers.ToolCall{
		{
			ID:   "s1",
			Name: "search_code",
			Arguments: map[string]any{
				"pattern": "NonExistentSymbol",
				"path":    ".",
			},
		},
	}
	results := []runtime.ToolResult{
		{
			Success: true,
			Content: "no matches for \"NonExistentSymbol\" under . (files over 512 KiB are not searched; if a match may be inside one, use read_file)\n",
		},
	}

	ev := ext.ExtractTurnEvidence(calls, results)

	if len(ev.FilesVisited) != 0 {
		t.Errorf("expected empty FilesVisited for 0 matches, got %v", ev.FilesVisited)
	}
	if len(ev.SymbolsVisited) != 0 {
		t.Errorf("expected empty SymbolsVisited for 0 matches, got %v", ev.SymbolsVisited)
	}
	if len(ev.Discoveries) != 0 {
		t.Errorf("expected empty Discoveries for 0 matches, got %v", ev.Discoveries)
	}
}

// TestEvidence_UpdateTaskState_UnverifiedDiscovery verifies that model-authored discovery
// strings without supporting independent tool observations are rejected as unverified.
func TestEvidence_UpdateTaskState_UnverifiedDiscovery(t *testing.T) {
	ext := runtime.NewEvidenceExtractor(t.TempDir())

	// Unverified discovery called alone
	calls := []providers.ToolCall{
		{
			ID:   "u1",
			Name: "update_task_state",
			Arguments: map[string]any{
				"discovery": "I believe the port is 8080 and the system is Windows",
			},
		},
	}
	results := []runtime.ToolResult{
		{Success: true, Content: "Phase: implementing\nDiscoveries:\n  - I believe the port is 8080 and the system is Windows\n"},
	}

	ev := ext.ExtractTurnEvidence(calls, results)

	if len(ev.Discoveries) != 0 {
		t.Fatalf("expected empty Discoveries for unverified model text, got %v", ev.Discoveries)
	}
}

// TestEvidence_UpdateTaskState_VerifiedDiscovery verifies that a discovery referencing
// an independently recorded tool observation in the same turn is accepted.
func TestEvidence_UpdateTaskState_VerifiedDiscovery(t *testing.T) {
	ext := runtime.NewEvidenceExtractor(t.TempDir())

	calls := []providers.ToolCall{
		{
			ID:        "r1",
			Name:      "read_file",
			Arguments: map[string]any{"path": "config.json"},
		},
		{
			ID:   "u1",
			Name: "update_task_state",
			Arguments: map[string]any{
				"discovery": "Observed port 8080 in config.json",
			},
		},
	}
	results := []runtime.ToolResult{
		{Success: true, Content: "{\"port\": 8080}\n"},
		{Success: true, Content: "Phase: implementing\n"},
	}

	ev := ext.ExtractTurnEvidence(calls, results)

	expectedDiscoveries := []string{"Observed port 8080 in config.json"}
	if !reflect.DeepEqual(ev.Discoveries, expectedDiscoveries) {
		t.Fatalf("Discoveries = %v, want %v", ev.Discoveries, expectedDiscoveries)
	}
}
