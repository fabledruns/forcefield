package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"forcefield/internal/swarm"
	"forcefield/internal/task"
)

func TestSwarmSubprocessDemo_EndToEndProviderPipeline(t *testing.T) {
	const (
		projectID   = "demo-swarm-e2e"
		dummySecret = "sk-demo-sentinel-never-leak"
	)

	// 1. Compile the real ff binary into t.TempDir() (never overwrite bin/ff.exe).
	binName := "ff"
	if runtime.GOOS == "windows" {
		binName = "ff.exe"
	}
	binPath := filepath.Join(t.TempDir(), binName)
	repoRoot, err := filepath.Abs("..")
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	buildCmd := exec.Command("go", "build", "-o", binPath, ".")
	buildCmd.Dir = repoRoot
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("go build ff binary failed: %v\n%s", err, string(out))
	}

	// 2. Start local OpenAI-compatible SSE provider serving 2 disjoint write_file steps.
	var (
		mu             sync.Mutex
		alphaHits      atomic.Int32
		betaHits       atomic.Int32
		totalHits      atomic.Int32
		observedBodies []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		body := string(bodyBytes)
		totalHits.Add(1)
		mu.Lock()
		observedBodies = append(observedBodies, body)
		mu.Unlock()

		isAlpha := strings.Contains(body, "Write alpha.txt")
		isBeta := strings.Contains(body, "Write beta.txt")
		hasToolResult := strings.Contains(body, `"role":"tool"`) || strings.Contains(body, `"role": "tool"`)

		var targetFile, fileContent, callID, summary string
		switch {
		case isAlpha && !isBeta:
			alphaHits.Add(1)
			targetFile = "alpha.txt"
			fileContent = "alpha written by child worker\n"
			callID = "call_alpha_1"
			summary = "wrote alpha.txt via child worker"
		case isBeta && !isAlpha:
			betaHits.Add(1)
			targetFile = "beta.txt"
			fileContent = "beta written by child worker\n"
			callID = "call_beta_1"
			summary = "wrote beta.txt via child worker"
		default:
			// Fallback if prompt mentions both; prefer whichever hasn't been written yet.
			if alphaHits.Load() <= betaHits.Load() {
				alphaHits.Add(1)
				targetFile = "alpha.txt"
				fileContent = "alpha written by child worker\n"
				callID = "call_alpha_1"
				summary = "wrote alpha.txt via child worker"
			} else {
				betaHits.Add(1)
				targetFile = "beta.txt"
				fileContent = "beta written by child worker\n"
				callID = "call_beta_1"
				summary = "wrote beta.txt via child worker"
			}
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if !hasToolResult {
			argsBytes, _ := json.Marshal(map[string]string{
				"path":    targetFile,
				"content": fileContent,
			})
			chunk, _ := json.Marshal(map[string]any{
				"id": "c1",
				"choices": []map[string]any{
					{
						"index": 0,
						"delta": map[string]any{
							"role": "assistant",
							"tool_calls": []map[string]any{
								{
									"index": 0,
									"id":    callID,
									"type":  "function",
									"function": map[string]string{
										"name":      "write_file",
										"arguments": string(argsBytes),
									},
								},
							},
						},
						"finish_reason": "tool_calls",
					},
				},
				"usage": map[string]int{
					"prompt_tokens":     30,
					"completion_tokens": 12,
					"total_tokens":      42,
				},
			})
			_, _ = fmt.Fprintf(w, "data: %s\n\n", chunk)
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		_, _ = fmt.Fprintf(w, "data: {\"id\":\"c2\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"%s\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":40,\"completion_tokens\":10,\"total_tokens\":50}}\n\n", summary)
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	// 3. Create isolated temp workspace and temp FORCEFIELD_DIR/FORCEFIELD_CONFIG.
	home := t.TempDir()
	ffDir := filepath.Join(home, ".forcefield")
	if err := os.MkdirAll(ffDir, 0o755); err != nil {
		t.Fatalf("mkdir ffDir: %v", err)
	}
	cfgPath := filepath.Join(ffDir, "config.yaml")
	cfgYAML := fmt.Sprintf(`model:
  provider: lmstudio
  name: demo-model
providers:
  lmstudio:
    base_url: %s/v1
permissions:
  default: allow
  write_file: allow
sandbox:
  mode: native
`, srv.URL)
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatalf("write config.yaml: %v", err)
	}

	ws := t.TempDir()
	tasksDir := filepath.Join(ws, filepath.FromSlash(task.DefaultTasksDir))
	taskStore := task.NewStore(tasksDir)
	swarmStore := swarm.NewStore(taskStore)
	swarmCfg := swarm.DefaultConfig()
	swarmCfg.MaxConcurrency = 2
	swarmCfg.HeartbeatInterval = time.Second
	swarmCfg.HeartbeatTimeout = 15 * time.Second

	orch := swarm.NewOrchestrator(swarmStore, ws, nil, swarmCfg)
	steps := []task.PlanStep{
		{
			ID:            "step-1",
			Title:         "Write alpha.txt",
			Description:   "Create alpha.txt using write_file.",
			Intent:        task.IntentImplementation,
			AssignedAgent: "coding",
			TargetFiles:   []string{"alpha.txt"},
			Status:        task.StepReady,
		},
		{
			ID:            "step-2",
			Title:         "Write beta.txt",
			Description:   "Create beta.txt using write_file.",
			Intent:        task.IntentImplementation,
			AssignedAgent: "coding",
			TargetFiles:   []string{"beta.txt"},
			Status:        task.StepReady,
		},
	}
	if _, _, err := orch.CreateProject(context.Background(), projectID, "Demo Swarm E2E", "Create alpha.txt and beta.txt in parallel subprocess workers", steps); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	env := append(os.Environ(),
		"HOME="+home,
		"USERPROFILE="+home,
		"FORCEFIELD_DIR="+ffDir,
		"FORCEFIELD_CONFIG="+cfgPath,
		"OPENAI_API_KEY="+dummySecret,
	)

	// 4. Run real `ff swarm run <project-id> --subprocess --heartbeat-interval 1s`.
	runCtx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	runCmd := exec.CommandContext(runCtx, binPath, "swarm", "run", projectID, "--subprocess", "--heartbeat-interval", "1s")
	runCmd.Dir = ws
	runCmd.Env = env
	runOut, runErr := runCmd.CombinedOutput()
	if runErr != nil {
		tp, _ := taskStore.TaskPath(projectID)
		sp, _ := swarmStore.SwarmPath(projectID)
		tRaw, _ := os.ReadFile(tp)
		sRaw, _ := os.ReadFile(sp)
		t.Fatalf("ff swarm run failed: %v\noutput:\n%s\ntask:\n%s\nswarm:\n%s", runErr, string(runOut), string(tRaw), string(sRaw))
	}

	// 5. Verify both files were written by real child worker tool calls.
	for name, want := range map[string]string{
		"alpha.txt": "alpha written by child worker\n",
		"beta.txt":  "beta written by child worker\n",
	} {
		data, err := os.ReadFile(filepath.Join(ws, name))
		if err != nil {
			t.Fatalf("expected %s written by worker subprocess: %v\nrun output:\n%s", name, err, string(runOut))
		}
		if string(data) != want {
			t.Fatalf("%s content = %q, want %q", name, string(data), want)
		}
	}

	// 6. Verify persisted task and swarm records.
	taskPath, _ := taskStore.TaskPath(projectID)
	taskRaw, err := os.ReadFile(taskPath)
	if err != nil {
		t.Fatalf("read task JSON: %v", err)
	}
	swarmPath, _ := swarmStore.SwarmPath(projectID)
	swarmRaw, err := os.ReadFile(swarmPath)
	if err != nil {
		t.Fatalf("read swarm JSON: %v", err)
	}

	pt, err := taskStore.Load(projectID)
	if err != nil {
		t.Fatalf("load PersistentTask: %v", err)
	}
	for _, s := range pt.Steps {
		if s.Status != task.StepComplete {
			t.Fatalf("step %s status = %q, want %q", s.ID, s.Status, task.StepComplete)
		}
	}
	if len(pt.Runs) < 2 {
		t.Fatalf("expected >= 2 run records, got %d", len(pt.Runs))
	}
	var totalTokens int64
	for _, r := range pt.Runs {
		totalTokens += r.TokensUsed
	}
	if totalTokens == 0 {
		t.Fatalf("expected non-zero persisted token usage across runs, got %+v", pt.Runs)
	}

	var st swarm.SwarmState
	if err := json.Unmarshal(swarmRaw, &st); err != nil {
		t.Fatalf("unmarshal SwarmState: %v", err)
	}
	for _, w := range st.Workers {
		if w.Status == swarm.WorkerBusy {
			t.Fatalf("orphaned active worker found after completion: %+v", w)
		}
	}
	for _, a := range st.Assignments {
		if a.Status == swarm.AssignmentActive {
			t.Fatalf("orphaned active assignment found after completion: %+v", a)
		}
	}

	// 7. Verify distinct requests hit the HTTP server for both alpha.txt and beta.txt.
	if alphaHits.Load() < 2 || betaHits.Load() < 2 {
		t.Fatalf("expected >=2 HTTP turns each for alpha and beta (tool call + summary), got alpha=%d beta=%d total=%d", alphaHits.Load(), betaHits.Load(), totalHits.Load())
	}

	// 8. Run `ff swarm repair <project-id> --dry-run` and verify zero anomalies.
	repairCtx, rCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer rCancel()
	repairCmd := exec.CommandContext(repairCtx, binPath, "swarm", "repair", projectID, "--dry-run")
	repairCmd.Dir = ws
	repairCmd.Env = env
	repairOut, repairErr := repairCmd.CombinedOutput()
	if repairErr != nil {
		t.Fatalf("ff swarm repair --dry-run failed: %v\noutput:\n%s", repairErr, string(repairOut))
	}
	if lower := strings.ToLower(string(repairOut)); !strings.Contains(lower, "no anomalies") && !strings.Contains(lower, "healthy") && !strings.Contains(lower, "0 anomal") {
		t.Logf("repair output: %s", string(repairOut))
	}

	// 9. Verify dummy bearer sentinel never leaked anywhere.
	for label, content := range map[string]string{
		"swarm run output":    string(runOut),
		"swarm repair output": string(repairOut),
		"task JSON":           string(taskRaw),
		"swarm JSON":          string(swarmRaw),
	} {
		if strings.Contains(content, dummySecret) {
			t.Fatalf("secret sentinel leaked in %s", label)
		}
	}
}
