package helps

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// The as-sent client is not the uTLS client, and it refuses redirects.
func TestClaudeAsSentClientIsNotUTLS(t *testing.T) {
	var secondHits atomic.Int32
	second := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { secondHits.Add(1) }))
	t.Cleanup(second.Close)
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, second.URL, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(first.Close)

	client := NewClaudeAsSentHTTPClient(context.Background(), &config.Config{}, &cliproxyauth.Auth{ID: "as-sent", Provider: "claude"})
	if _, uTLS := client.Transport.(*fallbackRoundTripper); uTLS {
		t.Fatalf("transport = %T, want a transport that is not the uTLS round tripper", client.Transport)
	}
	resp, errDo := client.Get(first.URL)
	if errDo == nil {
		_ = resp.Body.Close()
		t.Fatal("Get() error = nil, want the redirect refused")
	}
	if got := secondHits.Load(); got != 0 {
		t.Fatalf("redirect target hits = %d, want 0", got)
	}
}
