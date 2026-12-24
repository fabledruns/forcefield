// Package config holds the CUE schema for ~/.forcefield/config.yaml.
//
// Keep this file in sync with internal/config/config.go, which owns the
// authoritative parsing and validation. The rules below mirror what Load
// accepts at runtime, so `cue vet . <config.yaml> -d '#Config'` rejects
// exactly what Forcefield would reject.
//
// Validate a config file against this schema:
//
//	cue vet . path/to/config.yaml -d '#Config' -c
package config

// Provider lists the values accepted for a providers entry's type:
// either a wire protocol Forcefield ships adapters for, or a known
// service whose defaults (endpoint, auth variable) are built in.
#Provider: "ollama" | "lmstudio" | "llama-cpp" | "lemonade" | "nvidia" | "openai" | "anthropic" | "gemini" | "vertex" | "bedrock" | "azure" | "xai" | "openrouter" | "groq" | "mistral" | "together" | "nebius" | "opencode-zen" | "opencode-go" | "openai-compatible" | "openai-responses"

// Permission values for permissions.default and every permissions.tools
// entry. "" is accepted everywhere and means "unset behaves like ask",
// matching validatePermissionValue.
#Permission: "allow" | "deny" | "ask" | ""

// SandboxMode selects the shell execution boundary.
// "" means native (historical behavior, no isolation).
// "isolated" is Linux-only Landlock filesystem confinement (opt-in).
// See internal/sandbox and docs/Sandbox.md for exact guarantees.
#SandboxMode: "native" | "wsl" | "isolated" | ""

// NetworkPolicy is the WSL sandbox network request.
// "" means disabled (fail closed when isolation cannot be established).
#NetworkPolicy: "disabled" | "host" | ""

// nonEmpty constrains strings the runtime requires to be present.
#nonEmpty: string & != ""
// #httpURL is any absolute plain http(s) URL: the adapters concatenate
// the documented API paths onto it, so query strings and fragments are
// rejected at load (mirrors rejectBaseURLSuffix in the Go validators).
#httpURL: string & =~ "^https?://[^?#]+$"

// AgentName lists the built-in specialised agents recognised by the registry.
#AgentName: "coding" | "cyber" | "legal" | "docs" | "research" | "devops" | "general"

// ToolName lists the tool names a tools: override block may address.
#ToolName: "read_file" | "write_file" | "edit_file" | "list_files" | "pwd" | "shell" | "shell_job" | "search_files" | "search_code" | "find_files" | "git" | "secret_scan" | "load_skill" | "update_task_state" | "add_project_memory" | "delegate" | "web_search" | "web_fetch" | "web_extract" | "web_crawl" | "web_research"

// MCPToolName matches namespaced MCP tool override keys
// (mcp__server__tool). Overrides share the native limits mechanism;
// existence of the tool is checked at MCP discovery time, not here.
#MCPToolName: string & =~"^mcp__[A-Za-z0-9_-]+__[A-Za-z0-9_-]+$"

// MCPServerKey matches mcp.servers map keys: 1-32 characters keeping
// qualified tool names predictable and within provider grammars.
#MCPServerKey: string & =~"^[A-Za-z0-9_-]{1,32}$"

// MCPServer is one local stdio MCP server definition under
// mcp.servers. Every field is optional in the file; command is required
// at runtime when the server is enabled, which Go validation enforces
// (CUE cannot express that conditional, so the schema stays permissive
// here and Go remains authoritative). Environment values are literal:
// no variable expansion exists in v1.
#MCPServer: {
	command?:         string
	args?:            [...string]
	cwd?:             string
	env?:             [string]: string
	env_passthrough?: [...string]
	timeout_seconds?: number & >= 0 & <= 300
	enabled?:         bool
}

// AgentConfig is the per-agent override block under agents:. Scalars are
// optional (non-empty replaces). Lists are optional (omitted keeps the
// built-in; explicit replaces, and explicit empty means "none").
// Runtime settings scope the shared run bounds to one agent; positive
// values win over the global agent.* block.
#AgentConfig: {
	description?:   string
	system_prompt?: string
	tools?: [...string]
	skills?: [...string]
	constraints?: [...string]
	provider?: string
	model?:    string

	max_iterations?:           int & >= 0
	max_tool_calls?:           int & >= 0
	max_consecutive_failures?: int & >= 0
	context_window?:           int & >= 0
	context_reserve?:          int & >= 0
	max_context_messages?:     int & >= 0
	context_summary?:          bool
}

// ProviderCapabilities are explicit capability choices for custom
// OpenAI-compatible endpoints. Every field is optional; omitted keeps the
// adapter default. Set a flag to false to honestly advertise that an
// endpoint does not implement that OpenAI feature.
#ProviderCapabilities: {
	streaming?:           bool
	tool_calling?:        bool
	vision?:              bool
	structured_output?:   bool
	reasoning?:           bool
	parallel_tool_calls?: bool
}

// ProviderEntry is one section under providers:. Every field is optional;
// omitted fields fall back to the service's catalog defaults. Secrets are
// never stored here - api_key_env names an environment variable or .env
// key instead, so a saved config.yaml can never contain credentials.
#ProviderEntry: {
	type?:       #Provider
	base_url?:   #httpURL
	api_key_env?: string
	model?:      string
	headers?:    [string]: string
	models?:     [...#nonEmpty]
	api_path?:        string & =~ "^/[^ \\t\\r\\n\\\\?#]+$"
	auth_mode?:       "bearer" | "none" | "header" | ""
	auth_header?:     string
	auth_scheme?:     string
	timeout_seconds?: int & >= 0 & <= 300
	disable_slot_guard?:      bool
	allow_metadata_endpoint?: bool
	project?:           string
	location?:          string
	credentials_file?:  string
	region?:            string
	profile?:           string
	// api_version pins the Azure data-plane api-version (type azure
	// only; Go validation enforces the azure-only scoping). The charset
	// regex mirrors the Go check and blocks query-parameter injection.
	api_version?:    string & =~ "^[A-Za-z0-9._-]{1,64}$"
	capabilities?:    #ProviderCapabilities
}

// Config is the top-level shape of config.yaml. model.provider and
// model.name are strictly required; endpoint is optional when the active
// provider has catalog defaults; every other section is tolerated when
// absent, mirroring config.Load.
#Config: {
	model!: {
		provider!: #nonEmpty // e.g. ollama, openai, or a configured providers key
		endpoint?: #httpURL  // e.g. http://localhost:11434; optional with catalog defaults
		name!:     #nonEmpty // e.g. ornith:9b
	}

	providers?: [string]: #ProviderEntry

	agent?: {
		name?:          string
		system_prompt?: string

		// Long-horizon run limits. Zero/omitted values fall back to
		// runtime.DefaultLimits; negative values are meaningless and are
		// rejected here and by Go config validation (validateRunLimits).
		max_iterations?:           int & >= 0
		max_tool_calls?:           int & >= 0
		max_consecutive_failures?: int & >= 0

		// Context-budget overrides. Omitted values resolve from the
		// provider capability table (known models) or fall back to
		// message-count windowing (unknown models).
		context_window?:       int & >= 0
		context_reserve?:      int & >= 0
		max_context_messages?: int & >= 0
		context_summary?:      bool
	}

	agents?: [#AgentName]: #AgentConfig

	// Multi-agent delegation (the delegate tool). Off by default: with
	// enabled false no delegate tool exists in any universe, and a
	// config naming delegate under agents.*.tools is rejected at load
	// (fail-closed). Ranges mirror Go validation; omitted numeric fields
	// select their documented defaults, while an explicit 0 is rejected.
	// The cross-field semaphore rule lives below (guarded on both fields
	// appearing); there is intentionally no max_children_per_run ==
	// depth relation: a small spawn cap only makes deep chains
	// unreachable (honest refusals at spawn time), and Go validation
	// accepts it too.
	orchestration?: {
		enabled?:                 bool
		max_depth?:               int & >= 1 & <= 3
		max_concurrent_children?: int & >= 1 & <= 8
		max_children_per_run?:    int & >= 1 & <= 64
		max_task_chars?:          int & >= 256 & <= 65536
		max_total_child_turns?:   int & >= 1 & <= 8192
		child_permissions?:       "deny" | "interactive" | ""

		// Cross-field (mirrors the semaphore deadlock rule in
		// validateOrchestration): a nesting chain holds one child slot
		// per depth level at the same time, so an explicit concurrency
		// cap below an explicit depth stalls the chain until the
		// delegate timeout - Go rejects that at load. The guard keeps
		// the relation scoped to the case where both fields appear;
		// omitted values pick the documented defaults (depth <= 3,
		// concurrency 4) which always satisfy it.
		if max_depth != _|_ && max_concurrent_children != _|_ {
			max_concurrent_children: >= max_depth
		}
	}

	permissions?: {
		default?: #Permission
		tools?: [string]: #Permission
	}

	sandbox?: {
		mode?: #SandboxMode
		wsl?: {
			distribution?: string // "" or omitted = system default distribution
			network?:      #NetworkPolicy
		}
		// Linux-only isolated-mode extras: paths granted beyond the
		// built-in policy (read-write workspace and private tmp,
		// read-only system paths). Used only when mode is "isolated".
		isolated?: {
			read?:  [...string] // extra read-only paths
			write?: [...string] // extra writable paths
		}
	}

	// Explicit project root and enforcement mode. Empty root resolves
	// to the Git top-level (else cwd); empty/omitted mode is permissive.
	workspace?: {
		root?: string // "" or omitted = auto-resolve
		mode?: "permissive" | "strict" | ""
	}

	// Local-only execution trace. Disabled unless explicitly enabled;
	// traces never leave the machine.
	tracing?: {
		enabled?: bool
		dir?:     string // "" or omitted = .forcefield/traces
	}

	// Per-tool output/execution overrides. Native keys are tool names;
	// MCP keys are namespaced mcp__server__tool names checked for
	// existence at discovery time. Every field is optional and omitted
	// values resolve to the tool default. timeout_seconds is capped at
	// 300 (the scheduler's hard ceiling). Limits can never disable
	// validation, permissions, output bounds, or redaction.
	tools?: {
		[#ToolName]: {
			max_bytes?:       int & >= 0
			max_lines?:       int & >= 0
			timeout_seconds?: number & >= 0 & <= 300
		}
		[#MCPToolName]: {
			max_bytes?:       int & >= 0
			max_lines?:       int & >= 0
			timeout_seconds?: number & >= 0 & <= 300
		}
	}

	// Local stdio MCP servers. Omitted means zero servers. Shape bounds
	// beyond this schema (server count, command characters, arg/env
	// sizes, key charset) are enforced by Go validation in
	// internal/mcp, which remains authoritative.
	mcp?: {
		servers?: [#MCPServerKey]: #MCPServer
	}

	// Optional explicit directory containing the project's .env file.
	project_dir?: string

	web?: {
		search_provider?:    string
		searxng_base_url?:   string
		brave_api_key_env?:  string
		tavily_api_key_env?: string
		default_backend?:    string
		allowed_domains?:    [...string]
		blocked_domains?:    [...string]
	}
}
