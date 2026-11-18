package providers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"forcefield/internal/tools"
)

func nebiusServer(t *testing.T, handle func(t *testing.T, w http.ResponseWriter, r *http.Request)) (*httptest.Server, *NebiusProvider) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handle(t, w, r)
	}))
	t.Cleanup(server.Close)
	p := NewNebiusProviderWithClient(server.URL, "test-model", "test-key", nil)
	return server, p
}

// 1. Provider registration and identification
func TestNebiusProviderRegistrationAndIdentification(t *testing.T) {
	preset, ok := PresetByID("nebius")
	if !ok {
		t.Fatal("nebius preset missing from Catalog")
	}
	if preset.ID != "nebius" {
		t.Errorf("ID = %q, want nebius", preset.ID)
	}
	if preset.Name != "Nebius Token Factory" {
		t.Errorf("Name = %q, want Nebius Token Factory", preset.Name)
	}
	if preset.Type != "openai-compatible" {
		t.Errorf("Type = %q, want openai-compatible", preset.Type)
	}
	if preset.BaseURL != DefaultNebiusBaseURL {
		t.Errorf("BaseURL = %q, want %q", preset.BaseURL, DefaultNebiusBaseURL)
	}
	if preset.AuthEnvVar != DefaultNebiusAuthEnvVar {
		t.Errorf("AuthEnvVar = %q, want %q", preset.AuthEnvVar, DefaultNebiusAuthEnvVar)
	}
	if preset.Auth != AuthRequired {
		t.Errorf("Auth = %v, want AuthRequired", preset.Auth)
	}
	if preset.Scope != ScopeCloud {
		t.Errorf("Scope = %q, want cloud", preset.Scope)
	}

	info, ok := ByID("nebius")
	if !ok {
		t.Fatal("nebius missing from Registry")
	}
	if info.Name != "Nebius Token Factory" {
		t.Errorf("Registry Name = %q, want Nebius Token Factory", info.Name)
	}
	if info.Endpoint != DefaultNebiusBaseURL {
		t.Errorf("Registry Endpoint = %q, want %q", info.Endpoint, DefaultNebiusBaseURL)
	}
	if DisplayName("nebius") != "Nebius Token Factory" {
		t.Errorf("DisplayName(nebius) = %q, want Nebius Token Factory", DisplayName("nebius"))
	}

	// Factory registry has nebius
	if !DefaultFactories().HasType("nebius") {
		t.Error("DefaultFactories missing nebius type")
	}
	p, err := DefaultFactories().Create(Spec{
		ID:      "nebius",
		Type:    "nebius",
		BaseURL: DefaultNebiusBaseURL,
		Model:   "meta-llama/Llama-3.3-70B-Instruct",
	})
	if err != nil {
		t.Fatalf("DefaultFactories().Create(nebius) failed: %v", err)
	}
	if p == nil {
		t.Fatal("expected non-nil provider from factory")
	}
}

// 2. Default endpoint resolution
func TestNebiusDefaultEndpointResolution(t *testing.T) {
	p := NewNebiusProvider(Spec{
		APIKey: "key-123",
		Model:  "m",
	})
	if p.spec.BaseURL != DefaultNebiusBaseURL {
		t.Errorf("BaseURL = %q, want default %q", p.spec.BaseURL, DefaultNebiusBaseURL)
	}
	if p.spec.ID != "nebius" {
		t.Errorf("ID = %q, want nebius", p.spec.ID)
	}
	if p.spec.Label != "Nebius Token Factory" {
		t.Errorf("Label = %q, want Nebius Token Factory", p.spec.Label)
	}

	// Custom endpoint override
	pCustom := NewNebiusProvider(Spec{
		BaseURL: "https://custom.tokenfactory.nebius.internal/v1",
		APIKey:  "key-123",
		Model:   "m",
	})
	if pCustom.spec.BaseURL != "https://custom.tokenfactory.nebius.internal/v1" {
		t.Errorf("custom BaseURL = %q", pCustom.spec.BaseURL)
	}
}

// 3. Model discovery: GET /v1/models preserves exact model IDs without prefixing
func TestNebiusModelDiscoveryPreservesIDs(t *testing.T) {
	var gotPath, gotAuth string
	_, p := nebiusServer(t, func(t *testing.T, w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{
			"object": "list",
			"data": [
				{
					"id": "meta-llama/Llama-3.3-70B-Instruct",
					"object": "model",
					"created": 1730000000,
					"owned_by": "nebius"
				},
				{
					"id": "deepseek-ai/DeepSeek-V3",
					"object": "model",
					"created": 1730000001,
					"owned_by": "nebius"
				},
				{
					"id": "Qwen/Qwen2.5-Coder-32B-Instruct",
					"object": "model",
					"created": 1730000002,
					"owned_by": "nebius"
				}
			]
		}`)
	})

	models, err := p.ListModels(context.Background())
	if err != nil {
		t.Fatalf("ListModels error = %v", err)
	}
	if gotPath != "/models" {
		t.Errorf("gotPath = %q, want /models", gotPath)
	}
	if gotAuth != "Bearer test-key" {
		t.Errorf("gotAuth = %q, want Bearer test-key", gotAuth)
	}

	wantIDs := []string{
		"meta-llama/Llama-3.3-70B-Instruct",
		"deepseek-ai/DeepSeek-V3",
		"Qwen/Qwen2.5-Coder-32B-Instruct",
	}
	if len(models) != len(wantIDs) {
		t.Fatalf("len(models) = %d, want %d", len(models), len(wantIDs))
	}
	for i, want := range wantIDs {
		if models[i].ID != want {
			t.Errorf("model[%d].ID = %q, want exact %q (must not prefix or rewrite)", i, models[i].ID, want)
		}
		if models[i].Name != want {
			t.Errorf("model[%d].Name = %q, want exact %q", i, models[i].Name, want)
		}
	}
}

// 4. Non-streaming completion with usage accounting
func TestNebiusCompleteNonStreaming(t *testing.T) {
	var gotBody map[string]any
	var gotAuth, gotAccept string
	_, p := nebiusServer(t, func(t *testing.T, w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotAccept = r.Header.Get("Accept")
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{
			"id": "chatcmpl-nebius-1",
			"object": "chat.completion",
			"created": 1730000000,
			"model": "meta-llama/Llama-3.3-70B-Instruct",
			"choices": [
				{
					"index": 0,
					"message": {
						"role": "assistant",
						"content": "Hello from Nebius Token Factory!"
					},
					"finish_reason": "stop"
				}
			],
			"usage": {
				"prompt_tokens": 12,
				"completion_tokens": 8,
				"total_tokens": 20
			}
		}`)
	})

	resp, err := p.Complete(context.Background(), []Message{{Role: UserRole, Content: "Hello"}}, nil)
	if err != nil {
		t.Fatalf("Complete error = %v", err)
	}
	if gotAuth != "Bearer test-key" {
		t.Errorf("auth header = %q, want Bearer test-key", gotAuth)
	}
	if gotAccept != "application/json" {
		t.Errorf("accept header = %q, want application/json", gotAccept)
	}
	if resp.Content != "Hello from Nebius Token Factory!" {
		t.Errorf("content = %q", resp.Content)
	}
	if resp.StopReason != FinishStop {
		t.Errorf("stop reason = %q, want stop", resp.StopReason)
	}
	if resp.Usage.PromptTokens != 12 || resp.Usage.CompletionTokens != 8 || resp.Usage.TotalTokens != 20 {
		t.Errorf("usage mismatch: %+v", resp.Usage)
	}
	if gotBody["stream"] != false {
		t.Errorf("expected stream = false in body, got %v", gotBody["stream"])
	}
}

// 5. Streaming chat completion with usage and reasoning
func TestNebiusStreamChatWithUsage(t *testing.T) {
	var gotAccept string
	_, p := nebiusServer(t, func(t *testing.T, w http.ResponseWriter, r *http.Request) {
		gotAccept = r.Header.Get("Accept")
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Fatal("expected flusher")
		}

		sendChunk := func(data string) {
			fmt.Fprintf(w, "data: %s\n\n", data)
			flusher.Flush()
		}

		sendChunk(`{"choices":[{"delta":{"content":"Hello"}}],"finish_reason":null}`)
		sendChunk(`{"choices":[{"delta":{"content":" world!"}}],"finish_reason":null}`)
		sendChunk(`{"choices":[{"delta":{}}],"finish_reason":"stop","usage":{"prompt_tokens":15,"completion_tokens":6,"total_tokens":21}}`)
		sendChunk(`[DONE]`)
	})

	events, err := p.StreamChat(context.Background(), []Message{{Role: UserRole, Content: "stream"}}, nil)
	if err != nil {
		t.Fatalf("StreamChat error = %v", err)
	}
	if gotAccept != "text/event-stream" {
		t.Errorf("accept header = %q, want text/event-stream", gotAccept)
	}

	var sb strings.Builder
	var doneEvent *StreamEvent
	for e := range events {
		if e.Err != nil {
			t.Fatalf("unexpected stream error: %v", e.Err)
		}
		if e.Text != "" {
			sb.WriteString(e.Text)
		}
		if e.Done {
			eCopy := e
			doneEvent = &eCopy
		}
	}

	if sb.String() != "Hello world!" {
		t.Errorf("text = %q, want 'Hello world!'", sb.String())
	}
	if doneEvent == nil {
		t.Fatal("missing terminal done event")
	}
	if doneEvent.StopReason != FinishStop {
		t.Errorf("stop reason = %q, want stop", doneEvent.StopReason)
	}
	if doneEvent.Usage == nil || doneEvent.Usage.TotalTokens != 21 {
		t.Errorf("usage = %+v, want total 21", doneEvent.Usage)
	}
}

// 6. Tool-calling request payload and response handling (streaming and non-streaming)
func TestNebiusToolCalling(t *testing.T) {
	toolDef := tools.Definition{
		Name:        "get_weather",
		Description: "Get weather for location",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"city": map[string]any{"type": "string"},
			},
			"required": []any{"city"},
		},
	}

	t.Run("non-streaming tool call", func(t *testing.T) {
		var gotBody map[string]any
		_, p := nebiusServer(t, func(t *testing.T, w http.ResponseWriter, r *http.Request) {
			_ = json.NewDecoder(r.Body).Decode(&gotBody)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{
				"choices": [
					{
						"message": {
							"role": "assistant",
							"tool_calls": [
								{
									"id": "call_weather_1",
									"type": "function",
									"function": {
										"name": "get_weather",
										"arguments": "{\"city\":\"Helsinki\"}"
									}
								}
							]
						},
						"finish_reason": "tool_calls"
					}
				],
				"usage": {"prompt_tokens": 25, "completion_tokens": 10, "total_tokens": 35}
			}`)
		})

		resp, err := p.Complete(context.Background(), []Message{{Role: UserRole, Content: "what is the weather?"}}, []tools.Definition{toolDef})
		if err != nil {
			t.Fatalf("Complete error = %v", err)
		}
		if len(resp.ToolCalls) != 1 {
			t.Fatalf("expected 1 tool call, got %d", len(resp.ToolCalls))
		}
		tc := resp.ToolCalls[0]
		if tc.ID != "call_weather_1" || tc.Name != "get_weather" {
			t.Errorf("tool call mismatch: %+v", tc)
		}
		if tc.Arguments["city"] != "Helsinki" {
			t.Errorf("arguments city = %v, want Helsinki", tc.Arguments["city"])
		}
		if resp.StopReason != FinishToolCalls {
			t.Errorf("stop reason = %q, want tool_calls", resp.StopReason)
		}
	})

	t.Run("streaming tool call fragments", func(t *testing.T) {
		_, p := nebiusServer(t, func(t *testing.T, w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			sendChunk := func(data string) {
				fmt.Fprintf(w, "data: %s\n\n", data)
				flusher.Flush()
			}
			sendChunk(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_weather_2","type":"function","function":{"name":"get_weather","arguments":""}}]},"finish_reason":null}]}`)
			sendChunk(`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"city\":"}}]},"finish_reason":null}]}`)
			sendChunk(`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"Oslo\"}"}}]},"finish_reason":null}]}`)
			sendChunk(`{"choices":[{"delta":{}}],"finish_reason":"tool_calls"}`)
			sendChunk(`[DONE]`)
		})

		events, err := p.StreamChat(context.Background(), []Message{{Role: UserRole, Content: "weather"}}, []tools.Definition{toolDef})
		if err != nil {
			t.Fatalf("StreamChat error = %v", err)
		}

		var toolCalls []ToolCall
		for e := range events {
			if e.Err != nil {
				t.Fatalf("stream error: %v", e.Err)
			}
			if len(e.ToolCalls) > 0 {
				toolCalls = append(toolCalls, e.ToolCalls...)
			}
		}

		if len(toolCalls) != 1 {
			t.Fatalf("expected 1 streamed tool call, got %d", len(toolCalls))
		}
		tc := toolCalls[0]
		if tc.ID != "call_weather_2" || tc.Name != "get_weather" {
			t.Errorf("tool call mismatch: %+v", tc)
		}
		if tc.Arguments["city"] != "Oslo" {
			t.Errorf("tool call argument city = %v, want Oslo", tc.Arguments["city"])
		}
	})
}

// 7. Error mapping for HTTP 401, 403, 429, 5xx, and credential redaction
func TestNebiusErrorMappingAndRedaction(t *testing.T) {
	cases := []struct {
		status   int
		body     string
		wantKind ErrorKind
	}{
		{http.StatusUnauthorized, `{"error":{"message":"Invalid API key"}}`, ErrKindAuth},
		{http.StatusForbidden, `{"error":{"message":"Access forbidden"}}`, ErrKindAuth},
		{http.StatusTooManyRequests, `{"error":{"message":"Rate limit reached"}}`, ErrKindRateLimit},
		{http.StatusInternalServerError, `{"error":{"message":"Internal server error"}}`, ErrKindServer},
		{http.StatusBadGateway, `{"error":{"message":"Bad gateway"}}`, ErrKindServer},
		{http.StatusServiceUnavailable, `{"error":{"message":"Service unavailable"}}`, ErrKindServer},
		{http.StatusNotFound, `{"error":{"message":"Model not found"}}`, ErrKindNotFound},
		{http.StatusBadRequest, `{"error":{"message":"Invalid parameter"}}`, ErrKindInvalidRequest},
	}

	for _, tc := range cases {
		t.Run(fmt.Sprintf("status-%d", tc.status), func(t *testing.T) {
			secretKey := "nebius-secret-key-12345"
			_, p := nebiusServer(t, func(t *testing.T, w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				// Test key reflection redaction
				fmt.Fprintf(w, `{"error":{"message":"error with key %s"}}`, secretKey)
			})
			p.spec.APIKey = secretKey
			p.retry = fastRetry

			_, err := p.StreamChat(context.Background(), []Message{{Role: UserRole, Content: "test"}}, nil)
			if err == nil {
				t.Fatalf("expected error for status %d, got nil", tc.status)
			}
			if got := Classify(err); got != tc.wantKind {
				t.Errorf("status %d: Classify() = %v, want %v (err: %v)", tc.status, got, tc.wantKind, err)
			}
			if strings.Contains(err.Error(), secretKey) {
				t.Errorf("error leaked the secret API key: %q", err.Error())
			}
			if !strings.Contains(err.Error(), "[redacted]") {
				t.Errorf("error %q should contain [redacted]", err.Error())
			}
			if tc.status == http.StatusUnauthorized || tc.status == http.StatusForbidden {
				if !strings.Contains(err.Error(), "NEBIUS_API_KEY") {
					t.Errorf("auth error %q should mention NEBIUS_API_KEY hint", err.Error())
				}
			}
		})
	}
}

// 8. Missing credentials error hint
func TestNebiusMissingCredentialsHint(t *testing.T) {
	_, p := nebiusServer(t, func(t *testing.T, w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"error":{"message":"Missing authentication"}}`)
	})
	p.spec.APIKey = ""
	p.retry = fastRetry

	_, err := p.StreamChat(context.Background(), []Message{{Role: UserRole, Content: "test"}}, nil)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "NEBIUS_API_KEY") {
		t.Errorf("error message %q should name NEBIUS_API_KEY in hint", err.Error())
	}
}
