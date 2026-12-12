package test

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// release1ClaudeCodeUAPattern is the shape of the pinned Claude Code
// User-Agent. deploy/P.config.yaml holds the only version value; W must equal it.
var release1ClaudeCodeUAPattern = regexp.MustCompile(`^claude-cli/[0-9]+\.[0-9]+\.[0-9]+ \(external, cli\)$`)

// release1NativeEntrypoints is the entrypoint list both deploy files carry
// under claude-header-defaults.native-entrypoints.
var release1NativeEntrypoints = []string{"sdk-py", "t3-code", "shadow-code"}

// release1LoadDeployCopy loads a copy of a tracked deploy file from a temp
// dir: config.LoadConfig persists startup rewrites, which must not reach the
// tracked file.
func release1LoadDeployCopy(t *testing.T, name string) (*config.Config, error) {
	t.Helper()
	data, errRead := os.ReadFile(filepath.Join("..", "deploy", name))
	if errRead != nil {
		t.Fatalf("read %s: %v", name, errRead)
	}
	path := filepath.Join(t.TempDir(), name)
	if errWrite := os.WriteFile(path, data, 0o600); errWrite != nil {
		t.Fatalf("write %s copy: %v", name, errWrite)
	}
	return config.LoadConfig(path)
}

func release1StopStatuses(rules []config.RequestScopedErrorRule) map[int]bool {
	statuses := make(map[int]bool, len(rules))
	for _, rule := range rules {
		if rule.Action == "stop" && len(rule.MatchRegexr) == 1 && rule.MatchRegexr[0] == "^" {
			statuses[rule.Status] = true
		}
	}
	return statuses
}

// release1StatusList returns the statuses of a stop set, to compare W with P.
func release1StatusList(statuses map[int]bool) []int {
	list := make([]int, 0, len(statuses))
	for status := range statuses {
		list = append(list, status)
	}
	return list
}

func release1RequireStatuses(t *testing.T, name string, got map[int]bool, want []int) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s stop statuses = %v, want exactly %v", name, got, want)
	}
	for _, status := range want {
		if !got[status] {
			t.Fatalf("%s stop statuses = %v, missing %d", name, got, status)
		}
	}
}

var (
	release1ClaudeStops = []int{408, 429, 500, 501, 502, 503, 504, 520, 521, 522, 523, 524, 525, 526, 529}
	release1CodexStops  = []int{402, 403, 408, 429, 500, 501, 502, 503, 504, 520, 521, 522, 523, 524, 525, 526, 529}
)

// release1Require429Rows checks the 429 rows: per-minute throttles stop, and a
// plan limit takes credentialAction ("" means no credential row: stock rest and
// move). No unscoped 429 row may remain beside scoped ones.
func release1Require429Rows(t *testing.T, name string, rules []config.RequestScopedErrorRule, credentialAction string) {
	t.Helper()
	got := map[string]string{}
	for _, rule := range rules {
		if rule.Status == 429 {
			got[rule.Scope] = rule.Action
		}
	}
	want := map[string]string{"model": "stop"}
	if credentialAction != "" {
		want["credential"] = credentialAction
	}
	if len(got) != len(want) {
		t.Fatalf("%s 429 rows = %v, want %v", name, got, want)
	}
	for scope, action := range want {
		if got[scope] != action {
			t.Fatalf("%s 429 rows = %v, want %v", name, got, want)
		}
	}
}

func release1RequireSharedPolicy(t *testing.T, cfg *config.Config) {
	t.Helper()
	if cfg.Host != "127.0.0.1" {
		t.Fatalf("host = %q, want 127.0.0.1", cfg.Host)
	}
	if !cfg.DisableClaudeCloakMode || !cfg.ClaudeCode.ForwardUnconfirmedAsSent || !cfg.ClaudeCode.DisableCloakingModelList {
		t.Fatalf("cloak policy = disable %v, as-sent %v, model list %v; want all true", cfg.DisableClaudeCloakMode, cfg.ClaudeCode.ForwardUnconfirmedAsSent, cfg.ClaudeCode.DisableCloakingModelList)
	}
	// The deploy files also name the native entrypoints (the sdk-py, t3-code, and shadow-code labels).
	if !release1ClaudeCodeUAPattern.MatchString(cfg.ClaudeHeaderDefaults.UserAgent) || cfg.ClaudeHeaderDefaults.StabilizeDeviceProfile != nil || !reflect.DeepEqual(cfg.ClaudeHeaderDefaults.NativeEntrypoints, release1NativeEntrypoints) {
		t.Fatalf("claude-header-defaults = %+v, want a user-agent matching %s and native-entrypoints %v", cfg.ClaudeHeaderDefaults, release1ClaudeCodeUAPattern, release1NativeEntrypoints)
	}
	if scoped := cfg.ForAPIKey(); scoped.ClaudeHeaderDefaults.UserAgent != cfg.ClaudeHeaderDefaults.UserAgent || !reflect.DeepEqual(scoped.ClaudeHeaderDefaults.NativeEntrypoints, release1NativeEntrypoints) || !scoped.ClaudeCode.ForwardUnconfirmedAsSent {
		t.Fatalf("API-key view lost the version tuple, native entrypoints, or as-sent switch: %+v", scoped.ClaudeHeaderDefaults)
	}
	if !cfg.SaveCooldownStatus {
		t.Fatal("save-cooldown-status = false, want true (the held-session cooldown state survives a restart)")
	}
	if !cfg.Codex.RefuseExhaustedIncludedUsage {
		t.Fatal("codex.refuse-exhausted-included-usage = false, want true")
	}
	if !cfg.Codex.UpstreamRequestCompression {
		t.Fatal("codex.upstream-request-compression = false, want true (Codex CLI sends zstd bodies; the executor's encoder matches its frame)")
	}
	if cfg.Discovery.Enabled || cfg.Codex.LiveMediaRelay.Enabled {
		t.Fatalf("discovery.enabled %v, codex.live-media-relay.enabled %v; want false, false (only the user turns either on, after testing it)", cfg.Discovery.Enabled, cfg.Codex.LiveMediaRelay.Enabled)
	}
	if !cfg.PassthroughHeaders || cfg.CommercialMode || cfg.RequestRetry != 0 || cfg.TransientErrorCooldownSeconds != -1 {
		t.Fatalf("passthrough %v, commercial %v, request-retry %d, transient cooldown %d; want true, false, 0, -1", cfg.PassthroughHeaders, cfg.CommercialMode, cfg.RequestRetry, cfg.TransientErrorCooldownSeconds)
	}
	if !cfg.Routing.SessionAffinity || cfg.Routing.SessionAffinityTTL != "1h" {
		t.Fatalf("routing = %+v, want session affinity with 1h TTL", cfg.Routing)
	}
	if cfg.RemoteManagement.AllowRemote || cfg.RemoteManagement.SecretKey != "" || !cfg.RemoteManagement.DisableAutoUpdatePanel {
		t.Fatalf("remote-management allow-remote %v, secret-key set %v, disable-auto-update-panel %v; want false, false (only the live copy holds a bcrypt hash), true", cfg.RemoteManagement.AllowRemote, cfg.RemoteManagement.SecretKey != "", cfg.RemoteManagement.DisableAutoUpdatePanel)
	}
	if !cfg.UsageStatisticsEnabled {
		t.Fatal("usage-statistics-enabled = false, want true")
	}
	if cfg.Routing.SessionAffinitySubagents == nil || !*cfg.Routing.SessionAffinitySubagents {
		t.Fatal("session-affinity-subagents = false, want true")
	}
	if cfg.DisableImageGeneration != config.DisableImageGenerationChat {
		t.Fatalf("disable-image-generation = %v, want chat", cfg.DisableImageGeneration)
	}
	if len(cfg.Payload.Override) != 1 || cfg.Payload.Override[0].Params["text.verbosity"] != "low" {
		t.Fatalf("payload override = %+v, want text.verbosity low", cfg.Payload.Override)
	}
	if len(cfg.Payload.Filter) != 1 || len(cfg.Payload.Filter[0].Params) != 2 || cfg.Payload.Filter[0].Params[0] != "service_tier" {
		t.Fatalf("payload filter = %+v, want service_tier and the image tool", cfg.Payload.Filter)
	}
	if got := cfg.Payload.Filter[0].Params[1]; got != `tools.#(type=="image_generation")` {
		t.Fatalf("payload filter Params[1] = %q, want image_generation", got)
	}
}

func TestRelease1PersonalProxyConfig(t *testing.T) {
	cfg, errLoad := release1LoadDeployCopy(t, "P.config.yaml")
	if errLoad != nil {
		t.Fatalf("LoadConfig(P) error = %v", errLoad)
	}
	if cfg.AuthDir != "~/.local/share/cliproxy/P/auths" {
		t.Fatalf("P auth-dir = %q, want ~/.local/share/cliproxy/P/auths", cfg.AuthDir)
	}
	release1RequireSharedPolicy(t, cfg)
	if cfg.RemoteManagement.DisableControlPanel {
		t.Fatal("P disable-control-panel = true, want the pinned management page served")
	}
	if cfg.Routing.Strategy != "soonest-reset" {
		t.Fatalf("P routing strategy = %q, want soonest-reset", cfg.Routing.Strategy)
	}
	if cfg.Port != 8317 || cfg.MaxRetryCredentials != 1 || !cfg.Routing.SessionAffinityHold {
		t.Fatalf("port %d, max-retry-credentials %d, hold %v; want 8317, 1, true", cfg.Port, cfg.MaxRetryCredentials, cfg.Routing.SessionAffinityHold)
	}
	if len(cfg.ClaudeKey) != 0 || len(cfg.CodexKey) != 0 {
		t.Fatalf("P has %d claude and %d codex API keys, want none (login files only)", len(cfg.ClaudeKey), len(cfg.CodexKey))
	}
	if len(cfg.APIKeys) != 1 {
		t.Fatalf("P access keys = %d, want 1 (personal-proxy)", len(cfg.APIKeys))
	}
	release1RequireStatuses(t, "P claude", release1StopStatuses(cfg.OAuthRequestScopedErrors["claude"]), release1ClaudeStops)
	release1RequireStatuses(t, "P codex", release1StopStatuses(cfg.OAuthRequestScopedErrors["codex"]), release1CodexStops)
	release1Require429Rows(t, "P claude", cfg.OAuthRequestScopedErrors["claude"], "stop-and-cooldown")
	release1Require429Rows(t, "P codex", cfg.OAuthRequestScopedErrors["codex"], "stop-and-cooldown")
}

func TestRelease1WorkProxyConfig(t *testing.T) {
	cfg, errLoad := release1LoadDeployCopy(t, "W.config.yaml")
	if errLoad != nil {
		t.Fatalf("LoadConfig(W) error = %v", errLoad)
	}
	p, errLoadP := release1LoadDeployCopy(t, "P.config.yaml")
	if errLoadP != nil {
		t.Fatalf("LoadConfig(P) error = %v", errLoadP)
	}
	if cfg.AuthDir != "~/.local/share/cliproxy/W/auths" {
		t.Fatalf("W auth-dir = %q, want ~/.local/share/cliproxy/W/auths", cfg.AuthDir)
	}
	release1RequireSharedPolicy(t, cfg)
	if cfg.ClaudeHeaderDefaults.UserAgent != p.ClaudeHeaderDefaults.UserAgent {
		t.Fatalf("W user-agent %q, want P's %q (P holds the only version value)", cfg.ClaudeHeaderDefaults.UserAgent, p.ClaudeHeaderDefaults.UserAgent)
	}
	pClaudeStops := release1StatusList(release1StopStatuses(p.OAuthRequestScopedErrors["claude"]))
	pCodexStops := release1StatusList(release1StopStatuses(p.OAuthRequestScopedErrors["codex"]))
	if cfg.RemoteManagement.DisableControlPanel {
		t.Fatal("W disable-control-panel = true, want the pinned management page served")
	}
	if cfg.Port != 8318 || cfg.MaxRetryCredentials != 1 || !cfg.Routing.SessionAffinityHold {
		t.Fatalf("port %d, max-retry-credentials %d, hold %v; want 8318, 1, true", cfg.Port, cfg.MaxRetryCredentials, cfg.Routing.SessionAffinityHold)
	}
	if cfg.Routing.Strategy != "soonest-reset" {
		t.Fatalf("W routing strategy = %q, want soonest-reset", cfg.Routing.Strategy)
	}
	if len(cfg.ClaudeKey) != 0 || len(cfg.CodexKey) != 0 {
		t.Fatalf("W has %d claude and %d codex API keys, want none (login files only)", len(cfg.ClaudeKey), len(cfg.CodexKey))
	}
	if len(cfg.APIKeys) != 1 {
		t.Fatalf("W access keys = %d, want 1", len(cfg.APIKeys))
	}
	release1RequireStatuses(t, "W claude", release1StopStatuses(cfg.OAuthRequestScopedErrors["claude"]), pClaudeStops)
	release1RequireStatuses(t, "W codex", release1StopStatuses(cfg.OAuthRequestScopedErrors["codex"]), pCodexStops)
	release1Require429Rows(t, "W claude", cfg.OAuthRequestScopedErrors["claude"], "stop-and-cooldown")
	release1Require429Rows(t, "W codex", cfg.OAuthRequestScopedErrors["codex"], "stop-and-cooldown")
}
