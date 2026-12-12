package test

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	runtimeexecutor "github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	claudehandlers "github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers/claude"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

// The Claude routes decode a gzip body for classification (upstream's bounded
// ReadRequestBody). An unconfirmed request on the as-sent path still goes
// upstream with the client's compressed bytes and Content-Encoding; a confirmed
// native request is classified on the decoded body; an oversized decoded body
// is refused before any upstream request.

const (
	asSentGzipModel     = "claude-opus-5-5"
	asSentGzipMaxBytes  = 64 << 10
	asSentGzipNativeUA  = "claude-cli/2.1.311 (external, cli)"
	asSentGzipSessionID = "11111111-2222-4333-8444-555555555555"
	asSentGzipUserID    = `{"device_id":"ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff","account_uuid":"","session_id":"11111111-2222-4333-8444-555555555555"}`
	asSentGzipOKBody    = `{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`
)

type asSentGzipUpstream struct {
	server  *httptest.Server
	hits    atomic.Int32
	body    []byte
	headers http.Header
	uri     string
}

func newAsSentGzipUpstream(t *testing.T) *asSentGzipUpstream {
	t.Helper()
	upstream := &asSentGzipUpstream{}
	upstream.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstream.hits.Add(1)
		upstream.body, _ = io.ReadAll(r.Body)
		upstream.headers = r.Header.Clone()
		upstream.uri = r.URL.RequestURI()
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/count_tokens") {
			_, _ = w.Write([]byte(`{"input_tokens":42}`))
			return
		}
		_, _ = w.Write([]byte(asSentGzipOKBody))
	}))
	t.Cleanup(upstream.server.Close)
	return upstream
}

func asSentGzip(t *testing.T, plain []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	if _, errWrite := w.Write(plain); errWrite != nil {
		t.Fatalf("gzip write: %v", errWrite)
	}
	if errClose := w.Close(); errClose != nil {
		t.Fatalf("gzip close: %v", errClose)
	}
	return buf.Bytes()
}

func asSentGzipRouter(t *testing.T, name, baseURL string) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{}
	cfg.ClaudeCode.ForwardUnconfirmedAsSent = true
	cfg.ClaudeHeaderDefaults = config.ClaudeHeaderDefaults{
		UserAgent:      asSentGzipNativeUA,
		PackageVersion: "0.112.1",
		RuntimeVersion: "v26.3.0",
	}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(runtimeexecutor.NewClaudeExecutor(cfg))
	auth := &coreauth.Auth{
		ID:         "as-sent-gzip-" + name,
		Provider:   "claude",
		Status:     coreauth.StatusActive,
		Attributes: map[string]string{"api_key": "sk-ant-api-as-sent-gzip", "base_url": baseURL},
	}
	if _, errReg := manager.Register(context.Background(), auth); errReg != nil {
		t.Fatalf("Register() error = %v", errReg)
	}
	registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: asSentGzipModel}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })

	handler := claudehandlers.NewClaudeCodeAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager))
	router := gin.New()
	router.Use(func(c *gin.Context) { c.Set(handlers.MaxRequestBodyBytesContextKey, int64(asSentGzipMaxBytes)) })
	router.POST("/v1/messages", handler.ClaudeMessages)
	router.POST("/v1/messages/count_tokens", handler.ClaudeCountTokens)
	return router
}

func asSentGzipSend(router *gin.Engine, path string, headers http.Header, body []byte) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	req.Header = headers.Clone()
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

func asSentGzipPluginHeaders() http.Header {
	headers := http.Header{}
	headers.Set("User-Agent", "Python-urllib/3.13")
	headers.Set("Content-Type", "application/json")
	headers.Set("Accept-Encoding", "identity")
	headers.Set("Content-Encoding", "gzip")
	headers.Set("X-Plugin-Marker", "kept")
	return headers
}

func asSentGzipNativeHeaders() http.Header {
	headers := http.Header{}
	headers.Set("User-Agent", asSentGzipNativeUA)
	headers.Set("X-App", "cli")
	headers.Set("Anthropic-Beta", "claude-code-20250219,interleaved-thinking-2025-05-14")
	headers.Set("Anthropic-Version", "2023-06-01")
	headers.Set("Content-Type", "application/json")
	headers.Set("Accept-Encoding", "identity")
	headers.Set("Content-Encoding", "gzip")
	headers.Set("X-Claude-Code-Session-Id", asSentGzipSessionID)
	headers.Set("X-Stainless-Lang", "js")
	headers.Set("X-Stainless-Package-Version", "0.120.0")
	headers.Set("X-Stainless-Runtime", "node")
	headers.Set("X-Stainless-Runtime-Version", "v26.9.0")
	return headers
}

func asSentGzipPluginBody() []byte {
	return []byte(`{"model":"` + asSentGzipModel + `","max_tokens":16000,"system":"You are a Claude agent, built on Anthropic's Claude Agent SDK.","messages":[{"role":"user","content":"fixture"}]}`)
}

func asSentGzipNativeBody() []byte {
	return []byte(`{"model":"` + asSentGzipModel + `","max_tokens":64000,"system":[{"type":"text","text":"You are Claude Code, Anthropic's official CLI for Claude.","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":[{"type":"text","text":"hello"}]}],"metadata":{"user_id":"` + strings.ReplaceAll(asSentGzipUserID, `"`, `\"`) + `"}}`)
}

func TestClaudeAsSentGzipForwardsClientBytesAndEncoding(t *testing.T) {
	for _, path := range []string{"/v1/messages", "/v1/messages/count_tokens"} {
		t.Run(path, func(t *testing.T) {
			upstream := newAsSentGzipUpstream(t)
			router := asSentGzipRouter(t, "unconfirmed"+strings.ReplaceAll(path, "/", "-"), upstream.server.URL)
			compressed := asSentGzip(t, asSentGzipPluginBody())
			rec := asSentGzipSend(router, path, asSentGzipPluginHeaders(), compressed)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
			}
			if got := upstream.hits.Load(); got != 1 {
				t.Fatalf("upstream hits = %d, want 1", got)
			}
			if upstream.uri != path {
				t.Fatalf("upstream URI = %q, want the as-sent path %q", upstream.uri, path)
			}
			if !bytes.Equal(upstream.body, compressed) {
				t.Fatalf("upstream body (%d bytes) is not the client's gzip bytes (%d bytes)", len(upstream.body), len(compressed))
			}
			if got := upstream.headers.Get("Content-Encoding"); got != "gzip" {
				t.Fatalf("upstream Content-Encoding = %q, want gzip", got)
			}
			if got := upstream.headers.Get("X-Plugin-Marker"); got != "kept" {
				t.Fatalf("upstream X-Plugin-Marker = %q, want the client's header", got)
			}
		})
	}
}

func TestClaudeAsSentGzipClassifiesConfirmedOnDecodedBody(t *testing.T) {
	upstream := newAsSentGzipUpstream(t)
	router := asSentGzipRouter(t, "confirmed", upstream.server.URL)
	plain := asSentGzipNativeBody()
	rec := asSentGzipSend(router, "/v1/messages", asSentGzipNativeHeaders(), asSentGzip(t, plain))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if got := upstream.hits.Load(); got != 1 {
		t.Fatalf("upstream hits = %d, want 1", got)
	}
	// The native path posts to /v1/messages?beta=true; the as-sent path keeps
	// the client's path. A confirmed request never takes the as-sent path.
	if upstream.uri != "/v1/messages?beta=true" {
		t.Fatalf("upstream URI = %q, want the native path /v1/messages?beta=true", upstream.uri)
	}
	if got := upstream.headers.Get("Content-Encoding"); got != "" {
		t.Fatalf("upstream Content-Encoding = %q, want none on the native path", got)
	}
	if !bytes.Contains(upstream.body, []byte(`"You are Claude Code, Anthropic's official CLI for Claude."`)) {
		t.Fatalf("upstream body is not the decoded native request: %q", upstream.body)
	}
}

func TestClaudeAsSentGzipRefusesOversizedDecodedBody(t *testing.T) {
	for _, path := range []string{"/v1/messages", "/v1/messages/count_tokens"} {
		t.Run(path, func(t *testing.T) {
			upstream := newAsSentGzipUpstream(t)
			router := asSentGzipRouter(t, "oversized"+strings.ReplaceAll(path, "/", "-"), upstream.server.URL)
			big := []byte(`{"model":"` + asSentGzipModel + `","max_tokens":16,"messages":[{"role":"user","content":"` + strings.Repeat("a", 2*asSentGzipMaxBytes) + `"}]}`)
			compressed := asSentGzip(t, big)
			if len(compressed) >= asSentGzipMaxBytes {
				t.Fatalf("fixture: compressed body %d bytes, want under the %d-byte cap", len(compressed), asSentGzipMaxBytes)
			}
			rec := asSentGzipSend(router, path, asSentGzipPluginHeaders(), compressed)
			if rec.Code != http.StatusRequestEntityTooLarge {
				t.Fatalf("status = %d, want 413; body=%s", rec.Code, rec.Body.String())
			}
			if got := upstream.hits.Load(); got != 0 {
				t.Fatalf("upstream hits = %d, want 0", got)
			}
		})
	}
}

// A compressed body the proxy and upstream could decode differently (several
// gzip members, trailing bytes, or a list of codings) goes upstream decoded,
// as the bytes the proxy read, with no Content-Encoding.
func TestClaudeAsSentGzipSendsAmbiguousBodiesDecoded(t *testing.T) {
	plain := asSentGzipPluginBody()
	for _, tc := range []struct {
		name     string
		encoding string
		body     func(t *testing.T) []byte
	}{
		{name: "two gzip members", encoding: "gzip", body: func(t *testing.T) []byte {
			half := len(plain) / 2
			return append(asSentGzip(t, plain[:half]), asSentGzip(t, plain[half:])...)
		}},
		{name: "coding list", encoding: "identity, gzip", body: func(t *testing.T) []byte { return asSentGzip(t, plain) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := newAsSentGzipUpstream(t)
			router := asSentGzipRouter(t, "ambiguous-"+strings.ReplaceAll(tc.name, " ", "-"), upstream.server.URL)
			headers := asSentGzipPluginHeaders()
			headers.Set("Content-Encoding", tc.encoding)
			rec := asSentGzipSend(router, "/v1/messages", headers, tc.body(t))
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
			}
			if !bytes.Equal(upstream.body, plain) {
				t.Fatalf("upstream body = %q, want the decoded body %q", upstream.body, plain)
			}
			if got := upstream.headers.Get("Content-Encoding"); got != "" {
				t.Fatalf("upstream Content-Encoding = %q, want none", got)
			}
		})
	}
}
