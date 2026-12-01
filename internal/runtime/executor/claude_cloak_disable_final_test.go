package executor

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// disable-claude-cloak-mode: true is final: no credential or per-key cloak mode
// turns cloaking back on (the fork's no-masquerade rule).
func TestDisableClaudeCloakModeBeatsCloakModeOverrides(t *testing.T) {
	const apiKey = "sk-ant-api-cloak-final"
	for _, tc := range []struct {
		name string
		cfg  *config.Config
		auth *cliproxyauth.Auth
	}{
		{
			name: "auth attribute cloak_mode",
			cfg:  &config.Config{DisableClaudeCloakMode: true},
			auth: &cliproxyauth.Auth{Provider: "claude", Attributes: map[string]string{"api_key": apiKey, "cloak_mode": "always"}},
		},
		{
			name: "per-key cloak mode",
			cfg: &config.Config{
				DisableClaudeCloakMode: true,
				ClaudeKey:              []config.ClaudeKey{{APIKey: apiKey, Cloak: &config.CloakConfig{Mode: "always"}}},
			},
			auth: &cliproxyauth.Auth{Provider: "claude", Attributes: map[string]string{"api_key": apiKey}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy, _ := resolveClaudeWirePolicy(tc.cfg, tc.auth, apiKey, false)
			if policy.Cloak {
				t.Fatalf("resolveClaudeWirePolicy() Cloak = true, want false while disable-claude-cloak-mode is true")
			}
			// Control: the same override still cloaks when the global switch is off.
			enabled := *tc.cfg
			enabled.DisableClaudeCloakMode = false
			if policy, _ = resolveClaudeWirePolicy(&enabled, tc.auth, apiKey, false); !policy.Cloak {
				t.Fatalf("control: resolveClaudeWirePolicy() Cloak = false with the switch off, want true")
			}
		})
	}
}
