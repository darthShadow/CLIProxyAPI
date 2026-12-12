package management

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// Every row names a login that does not exist. Upstream answers that with 404,
// so a 400 proves the refusal runs before the lookup, the session, and the
// only VerifyAfterLogin write.
func TestStartOAuthV8RefusesVerify(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: t.TempDir(), Port: 8317}, coreauth.NewManager(nil, nil, nil))
	router := gin.New()
	router.POST("/v8/management/oauth/auth-url", h.StartOAuthV8)

	const target = `"name": "no-such-file.json"`
	tests := []struct {
		name  string
		query string
		body  string
		want  int
	}{
		{name: "query verify true", query: "?verify=true", body: `{` + target + `}`, want: http.StatusBadRequest},
		{name: "query verify 1", query: "?verify=1", body: `{` + target + `}`, want: http.StatusBadRequest},
		{name: "body verify true", body: `{` + target + `, "verify": true}`, want: http.StatusBadRequest},
		{name: "body verify yes", body: `{` + target + `, "verify": "yes"}`, want: http.StatusBadRequest},
		{name: "query verify_model", query: "?verify_model=m", body: `{` + target + `}`, want: http.StatusBadRequest},
		{name: "body verify_model", body: `{` + target + `, "verify_model": "m"}`, want: http.StatusBadRequest},
		{name: "no verify parameter reaches the lookup", body: `{` + target + `}`, want: http.StatusNotFound},
		{name: "body verify false overrides query verify true", query: "?verify=true", body: `{` + target + `, "verify": false}`, want: http.StatusNotFound},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/v8/management/oauth/auth-url"+tc.query, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("status=%d want=%d body=%s", rec.Code, tc.want, rec.Body.String())
			}
			if tc.want == http.StatusBadRequest && !strings.Contains(rec.Body.String(), "login verification is not supported") {
				t.Fatalf("body=%s want it to contain %q", rec.Body.String(), "login verification is not supported")
			}
		})
	}
}
