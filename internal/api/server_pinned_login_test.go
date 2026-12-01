package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

const (
	pinnedLoginModel    = "claude-pinned-login-model"
	pinnedLoginLoginA   = "claude-pinned-a@example.com.json"
	pinnedLoginLoginB   = "claude-pinned-b@example.com.json"
	pinnedLoginDisabled = "claude-pinned-off@example.com.json"
	pinnedLoginCodex    = "codex-pinned@example.com.json"

	pinnedLoginMessage = `{"model":"` + pinnedLoginModel + `","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`
	pinnedLoginStream  = `{"model":"` + pinnedLoginModel + `","max_tokens":8,"stream":true,"messages":[{"role":"user","content":"hi"}]}`
)

// pinnedLoginExecutor answers Messages requests and records which login served each one.
type pinnedLoginExecutor struct {
	provider string
	mu       sync.Mutex
	seen     []string
}

func (e *pinnedLoginExecutor) Identifier() string { return e.provider }

func (e *pinnedLoginExecutor) record(a *auth.Auth) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.seen = append(e.seen, a.ID)
}

func (e *pinnedLoginExecutor) served() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.seen...)
}

func (e *pinnedLoginExecutor) Execute(_ context.Context, a *auth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
	e.record(a)
	return coreexecutor.Response{Payload: []byte(`{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)}, nil
}

func (e *pinnedLoginExecutor) ExecuteStream(_ context.Context, a *auth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	e.record(a)
	chunks := make(chan coreexecutor.StreamChunk, 1)
	chunks <- coreexecutor.StreamChunk{Payload: []byte("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")}
	close(chunks)
	return &coreexecutor.StreamResult{Chunks: chunks}, nil
}

func (e *pinnedLoginExecutor) Refresh(_ context.Context, a *auth.Auth) (*auth.Auth, error) {
	return a, nil
}

func (e *pinnedLoginExecutor) CountTokens(_ context.Context, a *auth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
	e.record(a)
	return coreexecutor.Response{Payload: []byte(`{"input_tokens":1}`)}, nil
}

func (e *pinnedLoginExecutor) HttpRequest(context.Context, *auth.Auth, *http.Request) (*http.Response, error) {
	return nil, &auth.Error{Code: "not_implemented", HTTPStatus: http.StatusNotImplemented}
}

// pinnedLoginRig is the real router with two Claude logins and one disabled Claude login.
// The auth manager routes the way the live proxies do: session affinity with hold, and
// soonest reset as the fallback.
type pinnedLoginRig struct {
	server *Server
	exec   *pinnedLoginExecutor
	codex  *pinnedLoginExecutor
}

func newPinnedLoginRig(t *testing.T) *pinnedLoginRig {
	t.Helper()
	server := newTestServerWithOptions(t)
	manager := server.handlers.AuthManager

	subagentAffinity := true
	manager.SetSelector(auth.NewSessionAffinitySelectorWithConfig(auth.SessionAffinityConfig{
		Fallback:         &auth.SoonestResetSelector{},
		TTL:              time.Hour,
		SubagentAffinity: &subagentAffinity,
		Hold:             true,
	}))

	exec := &pinnedLoginExecutor{provider: "claude"}
	manager.RegisterExecutor(exec)
	codex := &pinnedLoginExecutor{provider: "codex"}
	manager.RegisterExecutor(codex)

	ids := []string{pinnedLoginLoginA, pinnedLoginLoginB, pinnedLoginDisabled}
	for _, id := range ids {
		login := &auth.Auth{ID: id, Provider: "claude", Status: auth.StatusActive, Disabled: id == pinnedLoginDisabled}
		if _, err := manager.Register(context.Background(), login); err != nil {
			t.Fatalf("register %s: %v", id, err)
		}
		registry.GetGlobalRegistry().RegisterClient(id, "claude", []*registry.ModelInfo{{ID: pinnedLoginModel}})
	}
	t.Cleanup(func() {
		for _, id := range ids {
			registry.GetGlobalRegistry().UnregisterClient(id)
		}
	})
	return &pinnedLoginRig{server: server, exec: exec, codex: codex}
}

// addCodexLogin registers a Codex login that serves the same model name as the Claude logins.
func (r *pinnedLoginRig) addCodexLogin(t *testing.T) {
	t.Helper()
	login := &auth.Auth{ID: pinnedLoginCodex, Provider: "codex", Status: auth.StatusActive}
	if _, err := r.server.handlers.AuthManager.Register(context.Background(), login); err != nil {
		t.Fatalf("register %s: %v", pinnedLoginCodex, err)
	}
	registry.GetGlobalRegistry().RegisterClient(pinnedLoginCodex, "codex", []*registry.ModelInfo{{ID: pinnedLoginModel}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(pinnedLoginCodex) })
}

// post sends one Messages request through the router. An empty key sends no Authorization
// header; an empty session sends no Claude Code session header.
func (r *pinnedLoginRig) post(path, key, session, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	if session != "" {
		req.Header.Set("X-Claude-Code-Session-Id", session)
	}
	rr := httptest.NewRecorder()
	r.server.engine.ServeHTTP(rr, req)
	return rr
}

func pinnedPath(login string) string {
	return "/v1/pinned/" + login + "/v1/messages?beta=true"
}

func TestPinnedLoginServesOnlyThePinnedLogin(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "non-stream", body: pinnedLoginMessage},
		{name: "stream", body: pinnedLoginStream},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newPinnedLoginRig(t)
			for i := range 3 {
				rr := rig.post(pinnedPath(pinnedLoginLoginB), "test-key", "", tc.body)
				if rr.Code != http.StatusOK {
					t.Fatalf("call %d: status = %d, want 200; body=%s", i, rr.Code, rr.Body.String())
				}
			}
			got := rig.exec.served()
			want := []string{pinnedLoginLoginB, pinnedLoginLoginB, pinnedLoginLoginB}
			if strings.Join(got, ",") != strings.Join(want, ",") {
				t.Fatalf("served by %v, want %v", got, want)
			}
		})
	}
}

func TestPinnedLoginRefusedPinsReachNoLogin(t *testing.T) {
	for _, tc := range []struct {
		name       string
		path       string
		wantStatus int
	}{
		{name: "unknown login", path: pinnedPath("claude-missing@example.com.json"), wantStatus: http.StatusServiceUnavailable},
		{name: "disabled login", path: pinnedPath(pinnedLoginDisabled), wantStatus: http.StatusServiceUnavailable},
		{name: "empty login segment", path: "/v1/pinned//v1/messages", wantStatus: http.StatusBadRequest},
		{name: "blank login segment", path: "/v1/pinned/%20/v1/messages", wantStatus: http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newPinnedLoginRig(t)
			rr := rig.post(tc.path, "test-key", "", pinnedLoginMessage)
			if rr.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body=%s", rr.Code, tc.wantStatus, rr.Body.String())
			}
			if got := rig.exec.served(); len(got) != 0 {
				t.Fatalf("a refused pin reached login(s) %v", got)
			}
		})
	}
}

// The pinned route serves Claude logins only: a Codex login that serves the same model name
// is refused with the normal auth error, in both request modes.
func TestPinnedLoginRefusesNonClaudeLogin(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "non-stream", body: pinnedLoginMessage},
		{name: "stream", body: pinnedLoginStream},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newPinnedLoginRig(t)
			rig.addCodexLogin(t)
			rr := rig.post(pinnedPath(pinnedLoginCodex), "test-key", "", tc.body)
			if rr.Code != http.StatusServiceUnavailable {
				t.Fatalf("status = %d, want 503; body=%s", rr.Code, rr.Body.String())
			}
			if got := append(rig.exec.served(), rig.codex.served()...); len(got) != 0 {
				t.Fatalf("a non-Claude pin reached login(s) %v", got)
			}
		})
	}
}

// A fresh Claude Code session pinned to one login stays on it under the live selector, and an
// ordinary unpinned session keeps its binding across the pinned runs.
func TestPinnedLoginLiveSelectorShape(t *testing.T) {
	rig := newPinnedLoginRig(t)
	const (
		ordinarySession = "11111111-1111-4111-8111-111111111111"
		sessionA        = "22222222-2222-4222-8222-222222222222"
		sessionB        = "33333333-3333-4333-8333-333333333333"
	)

	if rr := rig.post("/v1/messages", "test-key", ordinarySession, pinnedLoginStream); rr.Code != http.StatusOK {
		t.Fatalf("unpinned bind: status = %d; body=%s", rr.Code, rr.Body.String())
	}
	served := rig.exec.served()
	if len(served) != 1 {
		t.Fatalf("unpinned bind served by %v, want one login", served)
	}
	bound := served[0]

	for _, pin := range []struct{ login, session string }{{pinnedLoginLoginA, sessionA}, {pinnedLoginLoginB, sessionB}} {
		for i := range 3 {
			if rr := rig.post(pinnedPath(pin.login), "test-key", pin.session, pinnedLoginStream); rr.Code != http.StatusOK {
				t.Fatalf("pinned %s call %d: status = %d; body=%s", pin.login, i, rr.Code, rr.Body.String())
			}
		}
	}
	want := []string{bound, pinnedLoginLoginA, pinnedLoginLoginA, pinnedLoginLoginA, pinnedLoginLoginB, pinnedLoginLoginB, pinnedLoginLoginB}
	if got := rig.exec.served(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("calls = %v, want %v", got, want)
	}

	if rr := rig.post("/v1/messages", "test-key", ordinarySession, pinnedLoginStream); rr.Code != http.StatusOK {
		t.Fatalf("unpinned again: status = %d; body=%s", rr.Code, rr.Body.String())
	}
	got := rig.exec.served()
	if last := got[len(got)-1]; last != bound {
		t.Fatalf("ordinary session moved from %s to %s", bound, last)
	}
}

func TestPinnedLoginRequiresClientKey(t *testing.T) {
	for _, tc := range []struct {
		name string
		key  string
	}{
		{name: "no key", key: ""},
		{name: "wrong key", key: "wrong-key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newPinnedLoginRig(t)
			rr := rig.post(pinnedPath(pinnedLoginLoginB), tc.key, "", pinnedLoginMessage)
			if rr.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401; body=%s", rr.Code, rr.Body.String())
			}
			if got := rig.exec.served(); len(got) != 0 {
				t.Fatalf("an unauthenticated pin reached login(s) %v", got)
			}
		})
	}
}
