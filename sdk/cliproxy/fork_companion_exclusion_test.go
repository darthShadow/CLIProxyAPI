package cliproxy

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/watcher/synthesizer"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// TestForkCompanionExclusionNeverServes pins the "reads companion" invariant: a
// Claude login file with per-file excluded_models ["*"] registers no models and
// is never a route candidate, on first load and after a reload; the same file
// without the field registers models and is one.
func TestForkCompanionExclusionNeverServes(t *testing.T) {
	const companion = `{"type":"claude","email":"u@example.com","access_token":"x","weight":0,"excluded_models":["*"]}`
	const serving = `{"type":"claude","email":"u@example.com","access_token":"x"}`

	rows := []struct {
		name       string
		raw        string
		reload     bool
		wantModels bool
	}{
		{name: "companion first load", raw: companion, wantModels: false},
		{name: "companion after reload", raw: companion, reload: true, wantModels: false},
		{name: "control without excluded_models", raw: serving, wantModels: true},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			cfg := &config.Config{AuthDir: t.TempDir()}
			manager := coreauth.NewManager(nil, nil, nil)
			manager.RegisterExecutor(executor.NewClaudeExecutor(cfg))
			service := &Service{cfg: cfg, coreManager: manager}
			path := filepath.Join(cfg.AuthDir, "claude-u.json")
			if errWrite := os.WriteFile(path, []byte(row.raw), 0o600); errWrite != nil {
				t.Fatal(errWrite)
			}
			synthCtx := &synthesizer.SynthesisContext{Config: cfg, AuthDir: cfg.AuthDir, Now: time.Now(), IDGenerator: synthesizer.NewStableIDGenerator()}
			load := func() *coreauth.Auth {
				t.Helper()
				auths, errSynth := synthesizer.SynthesizeAuthFile(synthCtx, path, []byte(row.raw))
				if errSynth != nil || len(auths) != 1 {
					t.Fatalf("%s: synthesis = (%d auths, %v), want 1 auth and no error", row.name, len(auths), errSynth)
				}
				return auths[0]
			}

			auth := load()
			reg := GlobalModelRegistry()
			reg.UnregisterClient(auth.ID)
			t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
			registered, errRegister := manager.Register(t.Context(), auth)
			if errRegister != nil {
				t.Fatalf("%s: register: %v", row.name, errRegister)
			}
			service.registerModelsForAuth(t.Context(), registered)
			if row.reload {
				updated, errUpdate := manager.Update(t.Context(), load())
				if errUpdate != nil {
					t.Fatalf("%s: update: %v", row.name, errUpdate)
				}
				service.registerModelsForAuth(t.Context(), updated)
			}

			models := reg.GetModelsForClient(auth.ID)
			if got := len(models) > 0; got != row.wantModels {
				t.Fatalf("%s: registry holds %d models for %s, want models=%v", row.name, len(models), auth.ID, row.wantModels)
			}
			// Every row routes the same catalog model, so only the exclusion differs.
			routeModel := registry.GetClaudeModels()[0].ID
			if row.wantModels && !reg.ClientSupportsModel(auth.ID, routeModel) {
				t.Fatalf("%s: control registered %d models but not catalog model %q", row.name, len(models), routeModel)
			}
			got := manager.HasAlternativeTargetForModel(t.Context(), []string{"claude"}, routeModel, cliproxyexecutor.Options{}, "")
			if got != row.wantModels {
				t.Fatalf("%s: HasAlternativeTargetForModel(%q) = %v, want %v", row.name, routeModel, got, row.wantModels)
			}
		})
	}
}
