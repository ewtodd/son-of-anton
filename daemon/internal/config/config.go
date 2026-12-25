// Package config loads the instance's config.toml and .env and resolves
// model endpoints from them.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/ewtodd/son-of-anton/daemon/internal/approval"
)

// Config is the subset of <home>/config.toml the daemon reads. Unknown keys
// and sections are ignored.
type Config struct {
	Model struct {
		Default         string `toml:"default"`
		Provider        string `toml:"provider"`
		ReasoningEffort any    `toml:"reasoning_effort"`
		// SupportsVision declares that every model here takes image parts:
		// user images ride their turns and Read attaches read images.
		// A per-model route under the provider overrides it; unset is true
		// (every model is vision-capable unless the config says otherwise).
		SupportsVision *bool `toml:"supports_vision"`
	} `toml:"model"`
	Models struct {
		// Renamed maps a model name that was renamed to its new name; a pin on
		// the old one keeps working (chains are not followed).
		Renamed map[string]string `toml:"renamed"`
	} `toml:"models"`
	Agent struct {
		ReasoningEffort    any            `toml:"reasoning_effort"`
		ReasoningOverrides map[string]any `toml:"reasoning_overrides"`
		// MessageTimestamps prefixes each user message's API copy with its send
		// time; default true.
		MessageTimestamps *bool `toml:"message_timestamps"`
		// PromptNotifyAfter is how many seconds an unanswered approval or
		// AskUserQuestion question waits before notify-send nudges the user (0 or
		// less: never); default 120.
		PromptNotifyAfter *int `toml:"prompt_notify_after"`
	} `toml:"agent"`
	Memory struct {
		RulesCharLimit int  `toml:"rules_char_limit"`
		FactCharLimit  int  `toml:"fact_char_limit"`
		WriteApproval  bool `toml:"write_approval"`
		RAG            RAG  `toml:"rag"`
	} `toml:"memory"`
	// Checker is the end-of-turn checker (internal/check): a System One
	// endpoint asked about each reply that ends a chat turn on the named models.
	Checker struct {
		BaseURL        string             `toml:"base_url"`
		APIKeyEnv      string             `toml:"api_key_env"`
		Models         []string           `toml:"models"` // served-model prefixes
		TimeoutSeconds *float64           `toml:"timeout_seconds"`
		Cutoffs        map[string]float64 `toml:"cutoffs"`
		RecheckCutoff  *float64           `toml:"recheck_cutoff"`
		MaxRetries     *int               `toml:"max_retries"`
		Questions      []string           `toml:"questions"` // ids asked of a first draft; empty: all
		LogOnly        bool               `toml:"log_only"`  // check every draft, send none back
		Record         bool               `toml:"record"`    // append each check to <home>/checker/checks.jsonl
	} `toml:"checker"`
	Approvals struct {
		Mode string `toml:"mode"`
	} `toml:"approvals"`
	Security struct {
		Lockdown bool `toml:"lockdown"`
		// Path prefixes the file tools may write although they are system
		// configuration (e.g. "/etc/nixos/" on a NixOS host).
		SensitivePathExceptions []string `toml:"sensitive_path_exceptions"`
	} `toml:"security"`
	Git struct {
		AuthorName  string `toml:"author_name"`
		AuthorEmail string `toml:"author_email"`
	} `toml:"git"`
	Compaction struct {
		Enabled   *bool   `toml:"enabled"`
		Threshold float64 `toml:"threshold"`
	} `toml:"compaction"`
	Daemon struct {
		Signal   bool   `toml:"signal"`    // serve this instance's Signal chats
		Instance string `toml:"instance"`  // the instance's name, for fiona's identity
		Cron     bool   `toml:"cron"`      // run the instance's scheduled jobs
		CronTick int    `toml:"cron_tick"` // seconds between ticks (default 60; for tests)
		// Autostart false: a system unit serves this home, so a client never
		// starts a daemon of its own here (Nix sets it for backend = "soa-d").
		Autostart *bool `toml:"autostart"`
		// ImportPython: serve imports the home's Python state.db at start and
		// retires it (Nix sets it for backend = "soa-d").
		ImportPython bool `toml:"import_python"`
	} `toml:"daemon"`
	Cron struct {
		Model string `toml:"model"` // the model of jobs that pin none
	} `toml:"cron"`
	Relay struct {
		AgentHours any `toml:"agent_hours"` // [start, end] hours; see AgentHours
		// WorkerHours is the old name of agent_hours, still read so a
		// configuration that predates the rename keeps its hours.
		WorkerHours any `toml:"worker_hours"`
		// HiddenModels are models a chat may not hand an agent: exact names,
		// or prefixes ending in "/" ("eklow/").
		HiddenModels []string `toml:"hidden_models"`
		// DefaultModel is the model of the agents a chat starts: a new agent
		// whose send names no model, and a send naming "default". Empty: the
		// instance's model.default. It is not checked against HiddenModels.
		DefaultModel string `toml:"default_model"`
	} `toml:"relay"`
	Gateway struct {
		Model                string `toml:"model"`
		SingleUser           bool   `toml:"single_user"`
		GroupSessionsPerUser *bool  `toml:"group_sessions_per_user"`
		DailyReset           *bool  `toml:"daily_reset"`
		DailyResetHour       *int   `toml:"daily_reset_hour"`
		// SharedFolders are folders a chat's file tools (and a Signal-bound
		// cron job's) may read and write beside the notes folder: one a
		// house instance and a personal one both keep household files in.
		SharedFolders []string `toml:"shared_folders"`
	} `toml:"gateway"`
	Physics struct {
		WorkspaceRoot string `toml:"workspace_root"`
		// Python is the physics runtime's bin/python3; its directory is the
		// runtime a sandbox runs commands with.
		Python string `toml:"python"`
		// DataDirs are the directories a sandbox may bind read-only.
		DataDirs []string `toml:"data_dirs"`
		// Model is the agent's model (else model.default); ManagerModel the
		// manager's (else the agent's).
		Model        string `toml:"model"`
		ManagerModel string `toml:"manager_model"`
		// MaxSteps is the tool-step limit of a physics turn (default 400).
		MaxSteps int `toml:"max_steps"`
		// The run limits (defaults: 8 work sessions, 400,000 tokens a session,
		// 3,000,000 tokens in all, 8 hours).
		MaxSessions   int     `toml:"max_sessions"`
		SessionTokens int     `toml:"session_tokens"`
		TotalTokens   int     `toml:"total_tokens"`
		Hours         float64 `toml:"hours"`
	} `toml:"physics"`
	Delegation struct {
		// Model is the model a task child runs on when its call pins none and
		// the parent's model is inherited; "" inherits the parent.
		Model string `toml:"model"`
	} `toml:"delegation"`
	// Images configures generate_image (see ImageEndpoint); no model, no tool.
	Images struct {
		Model    string `toml:"model"`
		Provider string `toml:"provider"` // a [custom_providers] name; "" is [model] provider
	} `toml:"images"`
	Terminal struct {
		Cwd string `toml:"cwd"`
		// HomeMode "cwd": commands get HOME = Cwd, so ~ is the instance's
		// working directory (a service account's home is its state dir).
		HomeMode string `toml:"home_mode"`
	} `toml:"terminal"`
	Web struct {
		SearchFallback   string   `toml:"search_fallback"` // "duckduckgo" (default) or "none"
		DuckDuckGoURL    string   `toml:"duckduckgo_url"`
		ExtractFallbacks []string `toml:"extract_fallbacks"` // opt-in: "wayback", "jina"
		WaybackURL       string   `toml:"wayback_url"`
		JinaURL          string   `toml:"jina_url"`
		AllowPrivateURLs bool     `toml:"allow_private_urls"`
	} `toml:"web"`
	// WebUI is the read-only web view: a Signal chat sends /web for a one-use
	// code, and a browser that signs in with it watches the sessions the chat
	// may see. Empty Listen leaves it off.
	WebUI struct {
		Listen string `toml:"listen"` // host:port; empty: no web view
		// URL is the public address /web gives with a code; its path scopes
		// the login cookie when it is not the root.
		URL string `toml:"url"`
	} `toml:"webui"`
	MCPServers map[string]MCPServer `toml:"mcp_servers"`
	LSP        struct {
		Enabled     *bool                `toml:"enabled"`
		WaitTimeout any                  `toml:"wait_timeout"` // seconds
		IdleTimeout any                  `toml:"idle_timeout"` // seconds; 0 never
		Servers     map[string]LSPServer `toml:"servers"`
	} `toml:"lsp"`
	Platforms struct {
		Signal struct {
			RequireMention  any `toml:"require_mention"`
			ReadUnmentioned any `toml:"read_unmentioned"`
			TypingIndicator any `toml:"typing_indicator"`
			// PrefillAfter is how many seconds a chat that read messages stays
			// quiet before its prompt is prefilled (see PrefillAfter).
			PrefillAfter *int `toml:"prefill_after"`
		} `toml:"signal"`
	} `toml:"platforms"`
	AuxTasks        map[string]AuxiliaryTask  `toml:"auxiliary"`
	CustomProviders map[string]CustomProvider `toml:"custom_providers"`

	dotenv map[string]string
}

// CommandHome is the HOME commands run with: terminal.cwd under
// terminal.home_mode = "cwd", else "" (the daemon's own).
func (c *Config) CommandHome() string {
	if strings.EqualFold(strings.TrimSpace(c.Terminal.HomeMode), "cwd") {
		return c.Terminal.Cwd
	}
	return ""
}

// PermissionMode resolves the [approvals] mode (and the [security] lockdown
// override) into an approval.Mode. An unknown or empty mode is "default".
func (c Config) PermissionMode() approval.Mode {
	if c.Security.Lockdown {
		return approval.Lockdown
	}
	switch c.Approvals.Mode {
	case "manual":
		return approval.Ask
	case "off":
		return approval.Yolo
	default:
		return approval.Default
	}
}

// CustomProvider is one [custom_providers.<name>] table.
type CustomProvider struct {
	BaseURL string                `toml:"base_url"`
	KeyEnv  string                `toml:"key_env"`
	Models  map[string]ModelRoute `toml:"models"`
}

// ModelRoute is one models.<model> table inside a provider.
type ModelRoute struct {
	ReasoningEffort  any      `toml:"reasoning_effort"`
	ReasoningEfforts []string `toml:"reasoning_efforts"`
	ContextLength    int      `toml:"context_length"`
	// Description is what the model is good for, in a few words; the models
	// note a chat gets lists it.
	Description string `toml:"description"`
	// SupportsVision declares that a model that takes text only: set it
	// false to keep image parts away from one text-only model on an
	// otherwise vision-capable endpoint. Unset follows [model]
	// .supports_vision (see SupportsVision).
	SupportsVision *bool `toml:"supports_vision"`
	// PrefillOnly declares that the model's server takes a prefill-only
	// request (max_tokens 0: the prompt is prefilled into its cache and
	// nothing is generated). Unset is false.
	PrefillOnly bool `toml:"prefill_only"`
}

// Endpoint is a resolved, ready-to-use model endpoint.
type Endpoint struct {
	BaseURL         string
	APIKey          string
	Model           string
	ReasoningEffort string
}

// Home returns the instance home: $SON_OF_ANTON_HOME when set and non-empty,
// else $HOME/.son-of-anton.
func Home() (string, error) {
	if h := os.Getenv("SON_OF_ANTON_HOME"); h != "" {
		return h, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("config: cannot resolve home: %w", err)
	}
	return filepath.Join(home, ".son-of-anton"), nil
}

// Load reads <home>/config.toml (missing = empty config) and <home>/.env.
func Load(home string) (*Config, error) {
	cfg := &Config{dotenv: map[string]string{}}

	tomlPath := filepath.Join(home, "config.toml")
	data, err := os.ReadFile(tomlPath)
	if err != nil {
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf("config: reading %s: %w", tomlPath, err)
		}
	} else if err := toml.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("config: parsing %s: %w", tomlPath, err)
	}

	envPath := filepath.Join(home, ".env")
	envData, err := os.ReadFile(envPath)
	if err != nil {
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf("config: reading %s: %w", envPath, err)
		}
	} else {
		cfg.dotenv = parseDotEnv(string(envData))
	}
	return cfg, nil
}

// Endpoint resolves the endpoint for model ("" = the configured default
// model). The API key is the process env var named by key_env when set and
// non-empty, else the .env value. The reasoning effort is resolved by
// precedence (agent override, route, model section, agent global) and clamped
// to the route's reasoning_efforts vocabulary.
func (c *Config) Endpoint(model string) (Endpoint, error) {
	if model == "" {
		model = c.Model.Default
	}
	if to, ok := c.Models.Renamed[model]; ok && to != "" {
		model = to
	}
	providerName := c.Model.Provider
	prov, ok := c.CustomProviders[providerName]
	if !ok {
		return Endpoint{}, fmt.Errorf(
			"model provider %q is not configured: no [custom_providers.%s] in config.toml",
			providerName, providerName)
	}
	ep := Endpoint{BaseURL: prov.BaseURL, Model: model}
	if prov.KeyEnv != "" {
		ep.APIKey = c.envKey(prov.KeyEnv)
	}
	ep.ReasoningEffort = c.resolveEffort(model, &prov)
	if route, ok := prov.Models[model]; ok {
		ep.ReasoningEffort = ClampEffort(ep.ReasoningEffort, route.ReasoningEfforts)
	}
	return ep, nil
}

// ImageEndpoint resolves [images]: its model, served by its provider ([model]
// provider when it names none), with that provider's base URL and key. ok is
// false, with no error, when no model is set. A provider that is not
// configured, or has no base_url, is an error.
func (c *Config) ImageEndpoint() (ep Endpoint, ok bool, err error) {
	model := strings.TrimSpace(c.Images.Model)
	if model == "" {
		return Endpoint{}, false, nil
	}
	name := strings.TrimSpace(c.Images.Provider)
	if name == "" {
		name = c.Model.Provider
	}
	prov, found := c.CustomProviders[name]
	if !found {
		return Endpoint{}, false, fmt.Errorf(
			"[images] provider %q is not configured: no [custom_providers.%s] in config.toml", name, name)
	}
	if strings.TrimSpace(prov.BaseURL) == "" {
		return Endpoint{}, false, fmt.Errorf("[images] provider %q has no base_url", name)
	}
	ep = Endpoint{BaseURL: strings.TrimRight(strings.TrimSpace(prov.BaseURL), "/"), Model: model}
	if prov.KeyEnv != "" {
		ep.APIKey = c.envKey(prov.KeyEnv)
	}
	return ep, true, nil
}

// resolveEffort picks the first source that declares a level:
// agent.reasoning_overrides[model], the route's reasoning_effort,
// [model].reasoning_effort (only for the default model), agent.reasoning_effort.
func (c *Config) resolveEffort(model string, prov *CustomProvider) string {
	if v, ok := c.Agent.ReasoningOverrides[model]; ok {
		return normalizeEffort(v)
	}
	if route, ok := prov.Models[model]; ok && route.ReasoningEffort != nil {
		return normalizeEffort(route.ReasoningEffort)
	}
	if model == c.Model.Default && c.Model.ReasoningEffort != nil {
		return normalizeEffort(c.Model.ReasoningEffort)
	}
	if c.Agent.ReasoningEffort != nil {
		return normalizeEffort(c.Agent.ReasoningEffort)
	}
	return ""
}

// normalizeEffort maps a config value onto a wire level. A TOML false, or
// "off", "no", "false" (case-insensitive), means "none".
func normalizeEffort(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case bool:
		if x {
			return "true"
		}
		return "none"
	case string:
		s := strings.ToLower(strings.TrimSpace(x))
		switch s {
		case "off", "no", "false":
			return "none"
		default:
			return s
		}
	default:
		return fmt.Sprintf("%v", x)
	}
}

// parseDotEnv parses KEY=VALUE lines, skipping blanks and # comments, an
// optional "export " prefix, and one pair of surrounding quotes.
func parseDotEnv(text string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		eq := strings.IndexByte(line, '=')
		if eq <= 0 {
			continue
		}
		key := strings.TrimSpace(line[:eq])
		val := strings.TrimSpace(line[eq+1:])
		if len(val) >= 2 {
			if (val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'') {
				val = val[1 : len(val)-1]
			}
		}
		out[key] = val
	}
	return out
}

// Routes lists the model routes configured under the model provider, with
// their reasoning_efforts (nil without a vocabulary).
func (c *Config) Routes() map[string][]string {
	out := map[string][]string{}
	for name, route := range c.CustomProviders[c.Model.Provider].Models {
		out[name] = route.ReasoningEfforts
	}
	return out
}

// PromptNotifyAfter is how many seconds an unanswered approval or AskUserQuestion
// question waits before the daemon nudges the user with notify-send. The
// default is 120; 0 or less turns the nudge off.
func (c *Config) PromptNotifyAfter() int {
	if t := c.Agent.PromptNotifyAfter; t != nil {
		return *t
	}
	return 120
}

// SupportsVision says whether model takes image parts. The resolution, first
// hit wins: the model's route under the model provider,
// [model].supports_vision, then the default (true: the harness serves
// vision-capable models, and a text-only one is declared as false).
func (c *Config) SupportsVision(model string) bool {
	if to, ok := c.Models.Renamed[model]; ok && to != "" {
		model = to
	}
	if route, ok := c.CustomProviders[c.Model.Provider].Models[model]; ok && route.SupportsVision != nil {
		return *route.SupportsVision
	}
	if c.Model.SupportsVision != nil {
		return *c.Model.SupportsVision
	}
	return true
}

// TakesPrefill says whether model's route under the model provider declares
// prefill_only.
func (c *Config) TakesPrefill(model string) bool {
	if to, ok := c.Models.Renamed[model]; ok && to != "" {
		model = to
	}
	return c.CustomProviders[c.Model.Provider].Models[model].PrefillOnly
}

// PrefillAfter is how long a chat that read messages without a turn
// ([platforms.signal] read_unmentioned) stays quiet before its prompt is
// prefilled on the model that last answered it, when that model takes
// prefill-only requests (TakesPrefill). The default is 10 s; 0 or less turns
// it off.
func (c *Config) PrefillAfter() time.Duration {
	if t := c.Platforms.Signal.PrefillAfter; t != nil {
		if *t <= 0 {
			return 0
		}
		return time.Duration(*t) * time.Second
	}
	return 10 * time.Second
}

// AuxiliaryTask is one [auxiliary.<task>] table. provider is accepted and
// ignored.
type AuxiliaryTask struct {
	BaseURL string `toml:"base_url"`
	KeyEnv  string `toml:"key_env"`
	Model   string `toml:"model"`
	// Timeout is the task's request timeout in seconds (0: the task's own default).
	Timeout float64 `toml:"timeout"`
}

// CompactionEnabled says whether automatic compaction is on (default true).
func (c *Config) CompactionEnabled() bool {
	return c.Compaction.Enabled == nil || *c.Compaction.Enabled
}

// MessageTimestampsEnabled says whether each user message's API copy carries
// its send time (default true).
func (c *Config) MessageTimestampsEnabled() bool {
	return c.Agent.MessageTimestamps == nil || *c.Agent.MessageTimestamps
}

// CompactionThreshold is the fraction of the context window at which
// automatic compaction starts (default 0.75).
func (c *Config) CompactionThreshold() float64 {
	if t := c.Compaction.Threshold; t > 0 && t <= 1 {
		return t
	}
	return 0.75
}

// RouteDescription is the configured description of a model under the model
// provider, "" when unset.
func (c *Config) RouteDescription(model string) string {
	return strings.TrimSpace(c.CustomProviders[c.Model.Provider].Models[model].Description)
}

// AgentModelHidden reports whether relay.hidden_models keeps model from
// agents: an exact entry, or an entry ending in "/" that model starts with.
func (c *Config) AgentModelHidden(model string) bool {
	for _, h := range c.Relay.HiddenModels {
		if h == model || (strings.HasSuffix(h, "/") && strings.HasPrefix(model, h)) {
			return true
		}
	}
	return false
}

// RouteContextLength is the configured context window of a model under the
// model provider, 0 when unset.
func (c *Config) RouteContextLength(model string) int {
	return c.CustomProviders[c.Model.Provider].Models[model].ContextLength
}

// Auxiliary resolves the endpoint of an auxiliary task (compaction,
// title_generation): each field the task leaves unset comes from fallback.
// The key is the task's key_env variable from the process environment, then
// .env.
func (c *Config) Auxiliary(task string, fallback Endpoint) Endpoint {
	t, ok := c.AuxTasks[task]
	if !ok {
		return fallback
	}
	out := fallback
	if t.BaseURL != "" {
		out.BaseURL = t.BaseURL
	}
	if t.Model != "" {
		out.Model = t.Model
	}
	if t.KeyEnv != "" {
		out.APIKey = c.envKey(t.KeyEnv)
	}
	return out
}

// envKey is the value of an environment variable: the process environment
// when set and non-empty, else .env.
func (c *Config) envKey(name string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return c.dotenv[name]
}

// AuxiliaryTimeout is an auxiliary task's configured request timeout; 0 when
// unset.
func (c *Config) AuxiliaryTimeout(task string) time.Duration {
	return time.Duration(c.AuxTasks[task].Timeout * float64(time.Second))
}

// HasAuxiliary says whether an [auxiliary.<task>] table is configured.
func (c *Config) HasAuxiliary(task string) bool {
	_, ok := c.AuxTasks[task]
	return ok
}

// RAG is the [memory.rag] table. Pointer fields are the ones whose explicit
// value (an empty prompt, a zero score) must win over a model's default.
type RAG struct {
	Enabled                           bool     `toml:"enabled"`
	BaseURL                           string   `toml:"base_url"`
	APIKey                            string   `toml:"api_key"`
	APIKeyEnv                         string   `toml:"api_key_env"`
	Model                             string   `toml:"model"`
	TopK                              *int     `toml:"top_k"`
	MinScore                          *float64 `toml:"min_score"`
	DocumentPrompt                    *string  `toml:"document_prompt"`
	QueryPrompt                       *string  `toml:"query_prompt"`
	SearchTimeoutSeconds              *float64 `toml:"search_timeout_seconds"`
	FailureCooldownSeconds            *float64 `toml:"failure_cooldown_seconds"`
	NotesDir                          string   `toml:"notes_dir"`
	MaxChunkChars                     int      `toml:"max_chunk_chars"`
	RerankModel                       string   `toml:"rerank_model"`
	RerankCandidates                  *int     `toml:"rerank_candidates"`
	RerankMinScore                    *float64 `toml:"rerank_min_score"`
	RerankTimeoutSeconds              *float64 `toml:"rerank_timeout_seconds"`
	SessionSearchRerankTimeoutSeconds *float64 `toml:"session_search_rerank_timeout_seconds"`
}

// Getenv is the value of an environment variable: the process environment
// when set and non-empty, else .env.
func (c *Config) Getenv(name string) string { return c.envKey(name) }

// ChatModel is the model for chat sessions: gateway.model when set, else the
// default model ("").
func (c *Config) ChatModel() string { return strings.TrimSpace(c.Gateway.Model) }

// SharedFolders is [gateway] shared_folders cleaned: absolute paths only, in
// order, without duplicates. warns names each entry left out, and why.
func (c *Config) SharedFolders() (dirs []string, warns []string) {
	seen := map[string]bool{}
	for _, d := range c.Gateway.SharedFolders {
		d = strings.TrimSpace(d)
		switch {
		case d == "":
		case !filepath.IsAbs(d):
			warns = append(warns, fmt.Sprintf("[gateway] shared_folders: %q is not an absolute path; left out", d))
		case !seen[filepath.Clean(d)]:
			seen[filepath.Clean(d)] = true
			dirs = append(dirs, filepath.Clean(d))
		}
	}
	return dirs, warns
}

// ChatResetHour is the local hour at which a chat's conversation starts over:
// gateway.daily_reset (default true) at gateway.daily_reset_hour (default 4).
// ok is false when the reset is off. An hour outside 0-23 falls back to 4,
// and warn says so.
func (c *Config) ChatResetHour() (hour int, ok bool, warn string) {
	if c.Gateway.DailyReset != nil && !*c.Gateway.DailyReset {
		return 0, false, ""
	}
	h := c.Gateway.DailyResetHour
	if h == nil {
		return 4, true, ""
	}
	if *h < 0 || *h > 23 {
		return 4, true, fmt.Sprintf("gateway.daily_reset_hour = %d is not an hour (0-23); chats start over at 4", *h)
	}
	return *h, true, ""
}

// AgentHours is relay.agent_hours (relay.worker_hours is its old name): the
// hour agents may start and the hour they stop (0-23, wrapping midnight). ok
// is false when agents may run at any time: the key is absent or empty, the
// hours are equal, or the value is malformed (warn then says so).
func (c *Config) AgentHours() (start, end int, ok bool, warn string) {
	v := c.Relay.AgentHours
	if v == nil {
		v = c.Relay.WorkerHours
	}
	if v == nil {
		return 0, 0, false, ""
	}
	list, isList := v.([]any)
	if isList && len(list) == 0 {
		return 0, 0, false, ""
	}
	var hours [2]int
	valid := isList && len(list) == 2
	for i := 0; valid && i < 2; i++ {
		n, isInt := list[i].(int64)
		if !isInt || n < 0 || n > 23 {
			valid = false
			break
		}
		hours[i] = int(n)
	}
	if !valid {
		return 0, 0, false, fmt.Sprintf("relay.agent_hours = %v is not two hours (0-23); agents may run at any time", v)
	}
	if hours[0] == hours[1] {
		return 0, 0, false, ""
	}
	return hours[0], hours[1], true, ""
}

// SignalSetting reads a Signal setting that config.toml may spell as a
// boolean or as a string ("true", "yes", ...); set is false when absent.
func SignalSetting(v any) (value, set bool) {
	switch x := v.(type) {
	case bool:
		return x, true
	case string:
		switch strings.ToLower(strings.TrimSpace(x)) {
		case "true", "1", "yes", "on":
			return true, true
		case "false", "0", "no", "off":
			return false, true
		}
	}
	return false, false
}

// MCPServer is one [mcp_servers.<name>] table. Timeouts are in seconds.
// Values in env and headers may be any TOML scalar; they are used as text.
type MCPServer struct {
	Command        string         `toml:"command"`
	Args           []string       `toml:"args"`
	Env            map[string]any `toml:"env"`
	Cwd            string         `toml:"cwd"`
	URL            string         `toml:"url"`
	Headers        map[string]any `toml:"headers"`
	Enabled        *bool          `toml:"enabled"`
	Timeout        any            `toml:"timeout"`
	ConnectTimeout any            `toml:"connect_timeout"`
	Tools          struct {
		Include []string `toml:"include"`
		Exclude []string `toml:"exclude"`
	} `toml:"tools"`
}

// LSPServer is one [lsp.servers.<id>] table. Extensions and RootMarkers
// define a server the built-in table lacks.
type LSPServer struct {
	Disabled              bool           `toml:"disabled"`
	Command               []string       `toml:"command"`
	Env                   map[string]any `toml:"env"`
	InitializationOptions any            `toml:"initialization_options"`
	Extensions            []string       `toml:"extensions"`
	RootMarkers           []string       `toml:"root_markers"`
}
