package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	sdkaccess "github.com/router-for-me/CLIProxyAPI/v8/sdk/access"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// The fork leaves upstream's /v1/tunnel routes unmounted unless the config sets
// tunnel.enabled. The server is built through NewServer as newTestTunnelAPIServer
// builds it, but without that helper's line that turns the key on.
func TestForkTunnelRouteUnmountedByDefault(t *testing.T) {
	gin.SetMode(gin.TestMode)
	methods := []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodHead, http.MethodTrace, http.MethodConnect}
	for name, tunnel := range map[string]config.TunnelConfig{
		"no tunnel key":   {},
		"tunnel disabled": {Enabled: false},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := &config.Config{SDKConfig: config.SDKConfig{APIKeys: []string{"tenant-a"}}, Tunnel: tunnel}
			server := NewServer(cfg, auth.NewManager(nil, nil, nil), sdkaccess.NewManager(), filepath.Join(t.TempDir(), "config.yaml"), WithRequestLoggerFactory(nil))
			t.Cleanup(func() { _ = server.Stop(context.Background()) })
			for _, method := range methods {
				req := httptest.NewRequest(method, "/v1/tunnel?role=client&uuid=u&name=n", nil)
				req.Header.Set("Authorization", "Bearer tenant-a")
				rec := httptest.NewRecorder()
				server.engine.ServeHTTP(rec, req)
				if rec.Code != http.StatusNotFound {
					t.Errorf("%s /v1/tunnel = %d, want 404 (route not mounted)", method, rec.Code)
				}
			}
		})
	}
}
