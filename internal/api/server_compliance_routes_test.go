package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	proxyconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

// newComplianceServer builds the real engine with management routes on, as a
// localhost request with the local password sees it. The middleware also needs
// a configured management secret; the local password check runs before it is
// compared, so the stored value is a placeholder.
func newComplianceServer(t *testing.T) *Server {
	t.Helper()
	cfg := &proxyconfig.Config{SDKConfig: sdkconfig.SDKConfig{APIKeys: []string{"test-key"}}}
	cfg.RemoteManagement.SecretKey = "placeholder-secret-hash"
	return newTestServerWithConfig(t, cfg, WithLocalManagementPassword("compliance-password"))
}

func complianceRequest(t *testing.T, s *Server, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("Authorization", "Bearer compliance-password")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.engine.ServeHTTP(rec, req)
	return rec
}

func TestComplianceRoutesVerifyRouteRemoved(t *testing.T) {
	s := newComplianceServer(t)

	if rec := complianceRequest(t, s, http.MethodPost, "/v8/management/credentials/verify", "{}"); rec.Code != http.StatusNotFound {
		t.Fatalf("POST /v8/management/credentials/verify: status=%d want=%d body=%s", rec.Code, http.StatusNotFound, rec.Body.String())
	}
	// A kept v8 management route answers something other than 404, so the 404
	// above is the removal and not a missing management group.
	if rec := complianceRequest(t, s, http.MethodGet, "/v8/management/credentials", ""); rec.Code == http.StatusNotFound {
		t.Fatalf("GET /v8/management/credentials: status=404, management group is not registered; body=%s", rec.Body.String())
	}
}

func TestComplianceRoutesNoVerifyHandlerRegistered(t *testing.T) {
	s := newComplianceServer(t)
	for _, route := range s.engine.Routes() {
		if strings.HasSuffix(route.Handler, ".VerifyAuthFileV8-fm") {
			t.Errorf("route %s %s is served by %s; login verification sends a model request", route.Method, route.Path, route.Handler)
		}
	}
}

func TestComplianceRoutesRelayServesOnlyTheUsageRead(t *testing.T) {
	s := newComplianceServer(t)
	served := map[string]string{}
	for _, route := range s.engine.Routes() {
		if strings.HasSuffix(route.Handler, ".APICall-fm") {
			t.Errorf("route %s %s is served by the general relay %s", route.Method, route.Path, route.Handler)
		}
		served[route.Method+" "+route.Path] = route.Handler
	}
	for _, key := range []string{"POST /v0/management/api-call", "POST /v8/management/requests/api-call"} {
		if handler := served[key]; !strings.HasSuffix(handler, ".APICallUsageOnly-fm") {
			t.Errorf("%s is served by %q, want a handler ending in .APICallUsageOnly-fm", key, handler)
		}
		path := strings.TrimPrefix(key, "POST ")
		rec := complianceRequest(t, s, http.MethodPost, path, `{"method":"POST","url":"https://example.com/"}`)
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s with a refused body: status=%d want=403 body=%s", key, rec.Code, rec.Body.String())
		}
	}
}
