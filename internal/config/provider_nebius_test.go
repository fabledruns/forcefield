package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestNebiusProviderResolution_PresetDefaults tests resolution of Nebius Token Factory preset defaults.
func TestNebiusProviderResolution_PresetDefaults(t *testing.T) {
	isolateHome(t)
	writeProvidersConfig(t, "model:\n  provider: nebius\n  name: meta-llama/Llama-3.3-70B-Instruct\n")

	t.Setenv("NEBIUS_API_KEY", "nebius-live-token-12345")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	resolved, err := cfg.ResolveProvider("nebius", cfg.Model.Name)
	if err != nil {
		t.Fatalf("ResolveProvider(nebius) error = %v", err)
	}

	if resolved.ID != "nebius" {
		t.Errorf("ID = %q, want nebius", resolved.ID)
	}
	if resolved.Type != "openai-compatible" {
		t.Errorf("Type = %q, want openai-compatible protocol", resolved.Type)
	}
	if resolved.Label != "Nebius Token Factory" {
		t.Errorf("Label = %q, want Nebius Token Factory", resolved.Label)
	}
	if resolved.BaseURL != "https://api.tokenfactory.nebius.com/v1" {
		t.Errorf("BaseURL = %q, want https://api.tokenfactory.nebius.com/v1", resolved.BaseURL)
	}
	if resolved.AuthEnvVar != "NEBIUS_API_KEY" {
		t.Errorf("AuthEnvVar = %q, want NEBIUS_API_KEY", resolved.AuthEnvVar)
	}
	if !resolved.AuthRequired {
		t.Error("AuthRequired = false, want true")
	}
	if resolved.APIKey != "nebius-live-token-12345" {
		t.Errorf("APIKey = %q, want nebius-live-token-12345", resolved.APIKey)
	}

	spec := resolved.Spec(cfg.Model.Name)
	if spec.BaseURL != "https://api.tokenfactory.nebius.com/v1" {
		t.Errorf("spec BaseURL = %q", spec.BaseURL)
	}
	if spec.Model != "meta-llama/Llama-3.3-70B-Instruct" {
		t.Errorf("spec Model = %q", spec.Model)
	}
}

// TestNebiusProviderResolution_CustomOverrides tests custom base_url and api_key_env overrides.
func TestNebiusProviderResolution_CustomOverrides(t *testing.T) {
	isolateHome(t)
	writeProvidersConfig(t, `model:
  provider: nebius
  name: deepseek-ai/DeepSeek-V3

providers:
  nebius:
    base_url: https://internal.tokenfactory.nebius.local/v1
    api_key_env: CUSTOM_NEBIUS_KEY
`)

	t.Setenv("CUSTOM_NEBIUS_KEY", "custom-secret-key-999")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	resolved, err := cfg.ResolveProvider("nebius", cfg.Model.Name)
	if err != nil {
		t.Fatalf("ResolveProvider(nebius) error = %v", err)
	}

	if resolved.BaseURL != "https://internal.tokenfactory.nebius.local/v1" {
		t.Errorf("BaseURL = %q, want custom endpoint", resolved.BaseURL)
	}
	if resolved.AuthEnvVar != "CUSTOM_NEBIUS_KEY" {
		t.Errorf("AuthEnvVar = %q, want CUSTOM_NEBIUS_KEY", resolved.AuthEnvVar)
	}
	if resolved.APIKey != "custom-secret-key-999" {
		t.Errorf("APIKey = %q, want custom-secret-key-999", resolved.APIKey)
	}
}

// TestNebiusProviderResolution_AliasedType tests configuring a custom provider id with type: nebius.
func TestNebiusProviderResolution_AliasedType(t *testing.T) {
	isolateHome(t)
	writeProvidersConfig(t, `model:
  provider: team-nebius
  name: meta-llama/Llama-3.3-70B-Instruct

providers:
  team-nebius:
    type: nebius
`)

	t.Setenv("NEBIUS_API_KEY", "team-key-555")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	resolved, err := cfg.ResolveProvider("team-nebius", cfg.Model.Name)
	if err != nil {
		t.Fatalf("ResolveProvider(team-nebius) error = %v", err)
	}

	if resolved.Type != "openai-compatible" {
		t.Errorf("Type = %q, want openai-compatible protocol", resolved.Type)
	}
	if resolved.BaseURL != "https://api.tokenfactory.nebius.com/v1" {
		t.Errorf("BaseURL = %q, want default Nebius base URL", resolved.BaseURL)
	}
	if resolved.AuthEnvVar != "NEBIUS_API_KEY" {
		t.Errorf("AuthEnvVar = %q, want NEBIUS_API_KEY", resolved.AuthEnvVar)
	}
	if resolved.APIKey != "team-key-555" {
		t.Errorf("APIKey = %q, want team-key-555", resolved.APIKey)
	}
}

// TestNebiusProviderResolution_DotEnvResolution tests resolving NEBIUS_API_KEY from .env file.
func TestNebiusProviderResolution_DotEnvResolution(t *testing.T) {
	isolateHome(t)
	dir := t.TempDir()
	t.Chdir(dir)
	_ = os.WriteFile(filepath.Join(dir, ".env"), []byte("NEBIUS_API_KEY=from-dotenv-file\n"), 0644)

	writeProvidersConfig(t, "model:\n  provider: nebius\n  name: test-model\n")
	t.Setenv("NEBIUS_API_KEY", "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	resolved, err := cfg.ResolveProvider("nebius", cfg.Model.Name)
	if err != nil {
		t.Fatalf("ResolveProvider(nebius) error = %v", err)
	}

	if resolved.APIKey != "from-dotenv-file" {
		t.Errorf("APIKey = %q, want from-dotenv-file", resolved.APIKey)
	}
	if !strings.Contains(resolved.APIKeySource, ".env") {
		t.Errorf("APIKeySource = %q, want it to mention .env", resolved.APIKeySource)
	}

	// Process environment wins over .env
	t.Setenv("NEBIUS_API_KEY", "from-process-env")
	envResolved, err := cfg.ResolveProvider("nebius", cfg.Model.Name)
	if err != nil {
		t.Fatalf("ResolveProvider(nebius) error = %v", err)
	}
	if envResolved.APIKey != "from-process-env" {
		t.Errorf("APIKey = %q, want from-process-env", envResolved.APIKey)
	}
}

// TestNebiusProviderResolution_MissingKeyLeavesAuthRequired tests that missing API key leaves AuthRequired true.
func TestNebiusProviderResolution_MissingKeyLeavesAuthRequired(t *testing.T) {
	isolateHome(t)
	dir := t.TempDir()
	t.Chdir(dir)
	writeProvidersConfig(t, "model:\n  provider: nebius\n  name: test-model\n")
	t.Setenv("NEBIUS_API_KEY", "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	resolved, err := cfg.ResolveProvider("nebius", cfg.Model.Name)
	if err != nil {
		t.Fatalf("ResolveProvider(nebius) error = %v", err)
	}

	if resolved.APIKey != "" {
		t.Errorf("expected empty APIKey, got %q", resolved.APIKey)
	}
	if !resolved.AuthRequired {
		t.Error("AuthRequired = false, want true")
	}
}
