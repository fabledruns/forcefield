package providers

import (
	"net/http"
)

// DefaultNebiusBaseURL is the default API endpoint for Nebius Token Factory.
const DefaultNebiusBaseURL = "https://api.tokenfactory.nebius.com/v1"

// DefaultNebiusAuthEnvVar is the environment variable holding the Nebius API key.
const DefaultNebiusAuthEnvVar = "NEBIUS_API_KEY"

// NebiusProvider is the OpenAI-compatible transport configured for
// Nebius Token Factory.
type NebiusProvider = OpenAICompatible

// NewNebiusProvider builds an OpenAICompatible provider configured for
// Nebius Token Factory using the given resolved spec.
func NewNebiusProvider(spec Spec) *NebiusProvider {
	if spec.ID == "" {
		spec.ID = "nebius"
	}
	if spec.Label == "" {
		spec.Label = "Nebius Token Factory"
	}
	if spec.BaseURL == "" {
		spec.BaseURL = DefaultNebiusBaseURL
	}
	p := NewOpenAICompatible(spec)
	p.authHintEnv = DefaultNebiusAuthEnvVar
	return p
}

// NewNebiusProviderWithClient builds a Nebius Token Factory provider with an explicit endpoint, model, apiKey, and HTTP client.
func NewNebiusProviderWithClient(endpoint, model, apiKey string, client *http.Client) *NebiusProvider {
	if endpoint == "" {
		endpoint = DefaultNebiusBaseURL
	}
	p := NewOpenAICompatible(Spec{
		ID:      "nebius",
		Type:    "openai-compatible",
		Label:   "Nebius Token Factory",
		BaseURL: endpoint,
		APIKey:  apiKey,
		Model:   model,
	})
	if client != nil {
		p.client = client
	}
	p.authHintEnv = DefaultNebiusAuthEnvVar
	return p
}
