package management

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const (
	usageOnlyClaudeToken = "fake-claude-token-0001"
	usageOnlyCodexToken  = "fake-codex-token-0002"
	usageReadURL         = "https://api.anthropic.com/api/oauth/usage"
)

// connectRecorder is a loopback HTTP proxy that records each CONNECT request
// head and refuses the tunnel, so no byte leaves the machine.
type connectRecorder struct {
	listener net.Listener
	mu       sync.Mutex
	heads    []string
	wg       sync.WaitGroup
}

func newConnectRecorder(t *testing.T) *connectRecorder {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	r := &connectRecorder{listener: ln}
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		for {
			conn, errAccept := ln.Accept()
			if errAccept != nil {
				return
			}
			r.wg.Add(1)
			go func() {
				defer r.wg.Done()
				defer func() { _ = conn.Close() }()
				var head strings.Builder
				reader := bufio.NewReader(conn)
				for {
					line, errRead := reader.ReadString('\n')
					head.WriteString(line)
					if errRead != nil || line == "\r\n" {
						break
					}
				}
				r.mu.Lock()
				r.heads = append(r.heads, head.String())
				r.mu.Unlock()
				_, _ = conn.Write([]byte("HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"))
			}()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		r.wg.Wait()
	})
	return r
}

func (r *connectRecorder) url() string { return "http://" + r.listener.Addr().String() }

func (r *connectRecorder) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.heads...)
}

type usageOnlyFixture struct {
	handler     *Handler
	router      *gin.Engine
	claudeIndex string
	codexIndex  string
}

func newUsageOnlyFixture(t *testing.T, claudeProxyURL string) *usageOnlyFixture {
	t.Helper()
	gin.SetMode(gin.TestMode)
	manager := coreauth.NewManager(nil, nil, nil)
	claude := &coreauth.Auth{
		ID: "claude-login.json", FileName: "claude-login.json", Provider: "claude", ProxyURL: claudeProxyURL,
		Metadata: map[string]any{"type": "claude", "access_token": usageOnlyClaudeToken},
	}
	codex := &coreauth.Auth{
		ID: "codex-login.json", FileName: "codex-login.json", Provider: "codex",
		Metadata: map[string]any{"type": "codex", "access_token": usageOnlyCodexToken},
	}
	f := &usageOnlyFixture{claudeIndex: claude.EnsureIndex(), codexIndex: codex.EnsureIndex()}
	for _, a := range []*coreauth.Auth{claude, codex} {
		if _, err := manager.Register(context.Background(), a); err != nil {
			t.Fatalf("register %s: %v", a.ID, err)
		}
	}
	f.handler = NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: t.TempDir()}, manager)
	f.router = gin.New()
	f.router.POST("/usage", f.handler.APICallUsageOnly)
	return f
}

func (f *usageOnlyFixture) post(t *testing.T, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/usage", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	f.router.ServeHTTP(rec, req)
	return rec
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// usageBody is the shape T3 and the dashboard send, with one field replaced
// per refusal row.
func usageBody(authIndex, proxyURL string, mutate func(map[string]any)) map[string]any {
	body := map[string]any{
		"auth_index": authIndex,
		"method":     "GET",
		"url":        usageReadURL,
		"header": map[string]any{
			"Authorization":  "Bearer $TOKEN$",
			"anthropic-beta": "oauth-2025-04-20",
			"User-Agent":     "claude-code/0.0.0",
		},
	}
	if proxyURL != "" {
		body["proxy_url"] = proxyURL
	}
	if mutate != nil {
		mutate(body)
	}
	return body
}

func TestAPICallUsageOnlyRefusals(t *testing.T) {
	rec := newConnectRecorder(t)
	f := newUsageOnlyFixture(t, "")
	claude, codex := f.claudeIndex, f.codexIndex
	setHeader := func(k, v string) func(map[string]any) {
		return func(b map[string]any) { b["header"].(map[string]any)[k] = v }
	}
	tests := []struct {
		name string
		body string
	}{
		{"method POST", mustJSON(t, usageBody(claude, rec.url(), func(b map[string]any) { b["method"] = "POST" }))},
		{"url with query", mustJSON(t, usageBody(claude, rec.url(), func(b map[string]any) { b["url"] = usageReadURL + "?x=1" }))},
		{"host example.com", mustJSON(t, usageBody(claude, rec.url(), func(b map[string]any) { b["url"] = "https://example.com/api/oauth/usage" }))},
		{"scheme http", mustJSON(t, usageBody(claude, rec.url(), func(b map[string]any) { b["url"] = "http://api.anthropic.com/api/oauth/usage" }))},
		{"data present", mustJSON(t, usageBody(claude, rec.url(), func(b map[string]any) { b["data"] = "{}" }))},
		{"unknown auth_index", mustJSON(t, usageBody("no-such-index", rec.url(), nil))},
		{"codex login", mustJSON(t, usageBody(codex, rec.url(), nil))},
		{"auth_index codex with authIndex claude", mustJSON(t, usageBody(codex, rec.url(), func(b map[string]any) { b["authIndex"] = claude }))},
		{"no Authorization", mustJSON(t, usageBody(claude, rec.url(), func(b map[string]any) { delete(b["header"].(map[string]any), "Authorization") }))},
		{"Authorization Bearer x", mustJSON(t, usageBody(claude, rec.url(), setHeader("Authorization", "Bearer x")))},
		{"Authorization and authorization", mustJSON(t, usageBody(claude, rec.url(), setHeader("authorization", "Bearer $TOKEN$")))},
		{"token in X-Other", mustJSON(t, usageBody(claude, rec.url(), setHeader("X-Other", "$TOKEN$")))},
		{"body not JSON", "not json"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := f.post(t, tc.body)
			if got.Code != http.StatusForbidden {
				t.Fatalf("status=%d want=%d body=%s", got.Code, http.StatusForbidden, got.Body.String())
			}
		})
	}
	if heads := rec.snapshot(); len(heads) != 0 {
		t.Fatalf("recorder saw %d connection(s) for refused requests, want 0: %q", len(heads), heads)
	}
}

func TestAPICallUsageOnlyPassesTheUsageRead(t *testing.T) {
	withHost := func(b map[string]any) { b["header"].(map[string]any)["Host"] = "api.anthropic.com" }
	camel := func(b map[string]any) { b["authIndex"] = b["auth_index"]; delete(b, "auth_index") }
	lowerMethod := func(b map[string]any) { b["method"] = " get " }
	tests := []struct {
		name         string
		viaLoginOnly bool
		mutate       func(map[string]any)
	}{
		{"T3 shape", false, nil},
		{"with Host header", false, withHost},
		{"with authIndex", false, camel},
		{"method ' get '", false, lowerMethod},
		{"through the login's own proxy_url", true, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := newConnectRecorder(t)
			loginProxy := ""
			bodyProxy := rec.url()
			if tc.viaLoginOnly {
				loginProxy, bodyProxy = rec.url(), ""
			}
			f := newUsageOnlyFixture(t, loginProxy)
			got := f.post(t, mustJSON(t, usageBody(f.claudeIndex, bodyProxy, tc.mutate)))
			if got.Code != http.StatusBadGateway || !strings.Contains(got.Body.String(), "request failed") {
				t.Fatalf("status=%d body=%s want 502 request failed", got.Code, got.Body.String())
			}
			heads := rec.snapshot()
			if len(heads) != 1 || !strings.HasPrefix(heads[0], "CONNECT api.anthropic.com:443 ") {
				t.Fatalf("recorder heads=%q want one CONNECT api.anthropic.com:443", heads)
			}
			if strings.Contains(heads[0], usageOnlyClaudeToken) {
				t.Fatalf("recorder bytes contain the fake token: %q", heads[0])
			}
		})
	}
}

func TestAPICallStopsAtFirstResponse(t *testing.T) {
	var usageHits, otherHits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/usage":
			usageHits.Add(1)
			http.Redirect(w, r, "/other", http.StatusFound)
		default:
			otherHits.Add(1)
		}
	}))
	defer upstream.Close()

	gin.SetMode(gin.TestMode)
	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: t.TempDir()}, coreauth.NewManager(nil, nil, nil))
	router := gin.New()
	router.POST("/call", h.APICall)
	req := httptest.NewRequest(http.MethodPost, "/call", strings.NewReader(mustJSON(t, map[string]any{"method": "GET", "url": upstream.URL + "/usage", "proxy_url": "direct"})))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d want 200 body=%s", rec.Code, rec.Body.String())
	}
	var resp apiCallResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("envelope status_code=%d want %d", resp.StatusCode, http.StatusFound)
	}
	if usageHits.Load() != 1 || otherHits.Load() != 0 {
		t.Fatalf("hits /usage=%d /other=%d want 1 and 0", usageHits.Load(), otherHits.Load())
	}
}
