package management

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// L-4: the v8 credential list reports renewal_health for a Claude login:
// rejected for an invalid_grant refresh error, retrying for a transient one,
// and ok when no refresh failed.
func TestListAuthFiles_V8RenewalHealth(t *testing.T) {
	t.Setenv("MANAGEMENT_PASSWORD", "")
	for _, test := range []struct {
		name    string
		refresh error
		want    string
	}{
		{name: "invalid grant", refresh: errors.New(`token refresh failed with status 400: {"error": "invalid_grant", "error_description": "Refresh token not found or invalid"}`), want: "rejected"},
		{name: "transient failure", refresh: errors.New(`token refresh failed with status 503: {"error":"overloaded"}`), want: "retrying"},
		{name: "no failure", want: "ok"},
	} {
		t.Run(test.name, func(t *testing.T) {
			manager := coreauth.NewManager(nil, nil, nil)
			authDir := t.TempDir()
			manager.SetConfig(&config.Config{AuthDir: authDir})
			manager.RegisterExecutor(&failingRefreshManagementExecutor{provider: "claude", err: test.refresh})
			credPath := filepath.Join(authDir, "claude-a.json")
			if errWrite := os.WriteFile(credPath, []byte(`{"type":"claude","email":"a@example.com"}`), 0o600); errWrite != nil {
				t.Fatal(errWrite)
			}
			registerAuthForLookupTest(t, manager, &coreauth.Auth{
				ID:       "claude-a.json",
				Index:    "idx-claude-a",
				FileName: "claude-a.json",
				Provider: "claude",
				Status:   coreauth.StatusActive,
				Metadata: map[string]any{
					"type":          "claude",
					"email":         "a@example.com",
					"access_token":  "valid-access-token-secret",
					"refresh_token": "rt-secret-123",
					"expired":       time.Now().Add(6 * time.Hour).UTC().Format(time.RFC3339),
				},
				Attributes: map[string]string{"path": credPath, "source": credPath},
			})
			if test.refresh != nil {
				_, _ = manager.ForceRefreshAuth(context.Background(), "claude-a.json")
			}

			h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: authDir}, manager)
			rec := httptest.NewRecorder()
			ginCtx, _ := gin.CreateTestContext(rec)
			ginCtx.Request = httptest.NewRequest(http.MethodGet, "/v8/management/credentials?name=claude-a.json", nil)
			ginCtx.Set(ConfigV8ContextKey, true)
			h.ListAuthFiles(ginCtx)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
			}
			var resp struct {
				Files []map[string]any `json:"files"`
			}
			if errUnmarshal := json.Unmarshal(rec.Body.Bytes(), &resp); errUnmarshal != nil || len(resp.Files) != 1 {
				t.Fatalf("unmarshal = %v, files = %d", errUnmarshal, len(resp.Files))
			}
			if got := resp.Files[0]["renewal_health"]; got != test.want {
				t.Fatalf("renewal_health = %v, want %q (entry=%#v)", got, test.want, resp.Files[0])
			}
		})
	}
}
