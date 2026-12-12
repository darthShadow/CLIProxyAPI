package executor

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// codexUserAgentSeenUpstream sends one Codex request with cloaking off and
// returns the User-Agent the upstream receives.
func codexUserAgentSeenUpstream(t *testing.T, clientUserAgent string) string {
	t.Helper()
	var got string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("User-Agent")
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"output\":[],\"usage\":{\"input_tokens\":0,\"output_tokens\":0,\"total_tokens\":0}}}\n\n"))
	}))
	defer server.Close()

	cfg := &config.Config{Codex: config.CodexConfig{DisableCodexCloaking: true}}
	auth := &cliproxyauth.Auth{Provider: "codex", Attributes: map[string]string{"base_url": server.URL, "api_key": "test"}}

	ctx := context.Background()
	if clientUserAgent != "" {
		gin.SetMode(gin.TestMode)
		ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ginCtx.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		ginCtx.Request.Header.Set("User-Agent", clientUserAgent)
		ctx = context.WithValue(ctx, "gin", ginCtx) //nolint:staticcheck -- "gin" is the shared Gin context key contract.
	}

	result, err := NewCodexExecutor(cfg).ExecuteStream(ctx, auth, cliproxyexecutor.Request{
		Model:   "gpt-5.4",
		Payload: []byte(`{"model":"gpt-5.4","stream":true,"input":[{"type":"message","role":"user","content":"hi"}]}`),
	}, cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FromString("openai-response"),
		Stream:       true,
	})
	if err != nil {
		t.Fatalf("ExecuteStream error: %v", err)
	}
	for range result.Chunks {
	}
	return got
}

func TestCodexUserAgentFallbackIsEmpty(t *testing.T) {
	got := codexUserAgentSeenUpstream(t, "")
	if strings.Contains(got, "codex-tui") || got == codexUserAgent {
		t.Fatalf("upstream User-Agent = %q, want no invented Codex identity", got)
	}
}

func TestCodexUserAgentFallbackKeepsClientUserAgent(t *testing.T) {
	const want = "codex_cli_rs/9.9.9 (test)"
	if got := codexUserAgentSeenUpstream(t, want); got != want {
		t.Fatalf("upstream User-Agent = %q, want the client's %q", got, want)
	}
}
