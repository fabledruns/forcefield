package runtime

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"forcefield/internal/providers"
	"forcefield/internal/task"
	"forcefield/internal/tools"
)

type mockIntegrationListFilesTool struct {
	workspaceDir string
}

func (m mockIntegrationListFilesTool) Name() string        { return "list_files" }
func (m mockIntegrationListFilesTool) Description() string { return "mock list_files" }
func (m mockIntegrationListFilesTool) InputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path": map[string]any{"type": "string"},
		},
	}
}
func (m mockIntegrationListFilesTool) Execute(_ context.Context, args map[string]any) (tools.Result, error) {
	rel, _ := args["path"].(string)
	if rel == "." {
		rel = ""
	}
	abs := filepath.Join(m.workspaceDir, rel)
	entries, err := os.ReadDir(abs)
	if err != nil {
		return tools.Result{IsError: true, Content: err.Error()}, nil
	}
	var lines []string
	for _, e := range entries {
		lines = append(lines, e.Name())
	}
	return tools.Result{Content: strings.Join(lines, "\n")}, nil
}

type mockIntegrationSearchCodeTool struct {
	workspaceDir string
}

func (m mockIntegrationSearchCodeTool) Name() string        { return "search_code" }
func (m mockIntegrationSearchCodeTool) Description() string { return "mock search_code" }
func (m mockIntegrationSearchCodeTool) InputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"pattern": map[string]any{"type": "string"},
			"path":    map[string]any{"type": "string"},
		},
	}
}
func (m mockIntegrationSearchCodeTool) Execute(_ context.Context, args map[string]any) (tools.Result, error) {
	return tools.Result{
		Content: "cmd/main.go:20:5: http.ListenAndServe(\":8080\", nil)\n",
	}, nil
}

// TestRuntime_DynamicTargetBootstrap_RealisticExplorationSequence verifies the complete
// end-to-end evidence pipeline on a realistic exploration sequence:
// list_files -> read_file -> search_code -> inspect results -> write_file
// confirming that exploration does not stall, target adoption occurs upon file modification,
// and strict target scoping takes over after adoption.
func TestRuntime_DynamicTargetBootstrap_RealisticExplorationSequence(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	wsDir := filepath.Join(t.TempDir(), "workspace")
	if err := os.MkdirAll(filepath.Join(wsDir, "cmd"), 0755); err != nil {
		t.Fatal(err)
	}
	store := task.NewStore(tasksDir)

	// Pre-create workspace files: config.json and cmd/main.go
	if err := os.WriteFile(filepath.Join(wsDir, "config.json"), []byte("{\"port\": 8080}\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "cmd", "main.go"), []byte("package main\n\nimport \"net/http\"\n\nfunc Run() {\n\thttp.ListenAndServe(\":8080\", nil)\n}\n"), 0644); err != nil {
		t.Fatal(err)
	}

	pt := task.NewTask("task-bootstrap-realistic", "Build Go HTTP Server")
	pt.Steps = []task.PlanStep{
		{
			ID:             "step-1",
			Title:          "Build HTTP Server",
			Intent:         task.IntentImplementation,
			Status:         task.StepReady,
			DynamicTargets: true,
		},
	}
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	// Multi-turn script reflecting realistic provider behavior:
	// Turn 1: list_files(".") -> orientation on workspace root
	// Turn 2: read_file("config.json") -> read configuration
	// Turn 3: search_code("ListenAndServe") -> search existing server code
	// Turn 4: read_file("cmd/main.go") -> inspect search results
	// Turn 5: write_file("server.go") -> first modification (adopts targets)
	// Turn 6: finish conversing
	provider := &scriptedProvider{
		turns: [][]providers.StreamEvent{
			// Turn 1: list_files(".")
			{
				{
					ToolCalls: []providers.ToolCall{
						{
							ID:        "call-1-list",
							Name:      "list_files",
							Arguments: map[string]any{"path": "."},
						},
					},
				},
				{Done: true},
			},
			// Turn 2: read_file("config.json")
			{
				{
					ToolCalls: []providers.ToolCall{
						{
							ID:        "call-2-read",
							Name:      "read_file",
							Arguments: map[string]any{"path": "config.json"},
						},
					},
				},
				{Done: true},
			},
			// Turn 3: search_code("ListenAndServe")
			{
				{
					ToolCalls: []providers.ToolCall{
						{
							ID:        "call-3-search",
							Name:      "search_code",
							Arguments: map[string]any{"pattern": "ListenAndServe", "path": "."},
						},
					},
				},
				{Done: true},
			},
			// Turn 4: read_file("cmd/main.go") (inspect results)
			{
				{
					ToolCalls: []providers.ToolCall{
						{
							ID:        "call-4-read-main",
							Name:      "read_file",
							Arguments: map[string]any{"path": "cmd/main.go"},
						},
					},
				},
				{Done: true},
			},
			// Turn 5: write_file("server.go") -> adopts target
			{
				{
					ToolCalls: []providers.ToolCall{
						{
							ID:   "call-5-write-server",
							Name: "write_file",
							Arguments: map[string]any{
								"path":    "server.go",
								"content": "package main\n\nfunc main() {}\n",
							},
						},
					},
				},
				{Done: true},
			},
			// Turn 6: Done conversing
			{
				{Text: "Implementation completed successfully.", Done: true},
			},
		},
	}

	listFiles := mockIntegrationListFilesTool{workspaceDir: wsDir}
	readFile := mockReadFileTool{workspaceDir: wsDir}
	searchCode := mockIntegrationSearchCodeTool{workspaceDir: wsDir}
	writeFile := mockWriteFileTool{workspaceDir: wsDir}

	rt := newTestRuntimeWithLimits(provider, Limits{}, listFiles, readFile, searchCode, writeFile)
	rt.workspaceRoot = wsDir

	binding := TaskBinding{
		TaskID:       pt.ID,
		StepID:       "step-1",
		Store:        store,
		WorkspaceDir: wsDir,
	}
	ctx := WithTaskBinding(context.Background(), binding)

	events, err := rt.StreamChat(ctx, []providers.Message{{Role: providers.UserRole, Content: "Build HTTP server"}})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}

	_, done, errEvent := collectEvents(events)
	if errEvent != nil {
		t.Fatalf("unexpected runtime error: %v", errEvent.Err)
	}
	if done == nil {
		t.Fatal("expected EventDone")
	}

	// Verify resulting persistent task on disk
	finalTask, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("store.Load failed: %v", err)
	}
	s := finalTask.FindStep("step-1")
	if s == nil {
		t.Fatal("step-1 not found")
	}

	// 1. Targets must have been adopted as ["server.go"]
	if len(s.TargetFiles) != 1 || s.TargetFiles[0] != "server.go" {
		t.Errorf("TargetFiles = %v, want [server.go]", s.TargetFiles)
	}
	// 2. DynamicTargets must have flipped to false upon adoption
	if s.DynamicTargets {
		t.Errorf("DynamicTargets = true, want false after adoption")
	}
	// 3. Stall streak must be 0 (no stalls during realistic exploration sequence)
	if s.Progress == nil || s.Progress.StallStreak != 0 {
		t.Errorf("stall streak = %d, want 0", s.Progress.StallStreak)
	}
	// 4. Cumulative stalls must be 0
	if s.Progress.CumulativeStalls != 0 {
		t.Errorf("cumulative stalls = %d, want 0", s.Progress.CumulativeStalls)
	}
}
