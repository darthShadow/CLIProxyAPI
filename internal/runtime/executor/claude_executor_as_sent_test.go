package executor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/httptransport"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const (
	asSentPluginSystem = "You are a Claude agent, built on Anthropic's Claude Agent SDK."
	asSentProxyKey     = "proxy-key-secret"
	asSentCredential   = "sk-ant-oat-release1"
	asSentCountBody    = `{"input_tokens":42}`
)

// asSentPluginHeaders are the headers of the security-guidance plugin's review
// request: a urllib caller with the proxy's key, a beta list with a space and a
// duplicate token, and a hop-by-hop header with the header it names.
func asSentPluginHeaders() http.Header {
	headers := http.Header{}
	headers.Set("User-Agent", "Python-urllib/3.13")
	headers.Set("Anthropic-Beta", "structured-outputs-2025-11-13, oauth-2025-04-20,oauth-2025-04-20")
	headers.Set("Content-Type", "application/json")
	headers.Set("Accept-Encoding", "identity")
	headers.Set("Authorization", "Bearer "+asSentProxyKey)
	headers.Set("X-Api-Key", asSentProxyKey)
	headers.Set("Connection", "keep-alive, X-Hop")
	headers.Set("X-Hop", "dropped with the Connection header")
	headers.Set("X-Plugin-Marker", "kept")
	return headers
}

// asSentPluginBodies is the plugin's body in both system forms. The odd spacing
// is on purpose: an upstream body that equals it byte for byte was not re-encoded.
func asSentPluginBodies(stream bool) map[string][]byte {
	tail := `"messages":[{"role":"user","content":"You are a security expert reviewing code for CONCRETE security vulnerabilities. fixture"}]`
	if stream {
		tail += `,"stream":true`
	}
	return map[string][]byte{
		"string system":  []byte(`{"model":"claude-opus-5-5", "max_tokens":16000,"system":"` + asSentPluginSystem + `",` + tail + `}`),
		"block-0 system": []byte(`{"model":"claude-opus-5-5","max_tokens":16000,"system":[ {"type":"text","text":"` + asSentPluginSystem + `"} ],` + tail + `}`),
	}
}

// requireAsSentRequest checks one upstream request against the client's: the
// path, the body bytes, and the headers (client headers minus the drop list,
// plus the one credential, with nothing else added).
func requireAsSentRequest(t *testing.T, upstream *release1ClaudeUpstream, wantURI string, client http.Header, body []byte) {
	t.Helper()
	if got := upstream.hits.Load(); got != 1 {
		t.Fatalf("upstream hits = %d, want 1", got)
	}
	if upstream.uri != wantURI {
		t.Fatalf("upstream request URI = %q, want %q", upstream.uri, wantURI)
	}
	if !bytes.Equal(upstream.body, body) {
		t.Fatalf("upstream body = %s, want the client's bytes %s", upstream.body, body)
	}
	dropped := map[string]struct{}{}
	for _, name := range []string{"Authorization", "X-Api-Key", "X-Goog-Api-Key", "Connection", "Keep-Alive", "Proxy-Connection", "Proxy-Authenticate", "Proxy-Authorization", "Te", "Upgrade"} {
		dropped[name] = struct{}{}
	}
	for _, named := range strings.Split(client.Get("Connection"), ",") {
		if named = strings.TrimSpace(named); named != "" {
			dropped[http.CanonicalHeaderKey(named)] = struct{}{}
		}
	}
	for name, want := range client {
		if _, drop := dropped[name]; drop {
			continue
		}
		if got := upstream.headers.Values(name); strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Errorf("upstream header %s = %q, want %q", name, got, want)
		}
	}
	for name, values := range upstream.headers {
		_, fromClient := client[name]
		_, drop := dropped[name]
		switch {
		case name == "Authorization":
			if len(values) != 1 || values[0] != "Bearer "+asSentCredential {
				t.Errorf("upstream Authorization = %q, want the one pooled credential", values)
			}
		case name == "Content-Length":
		case !fromClient || drop:
			t.Errorf("upstream header %s = %q, want it absent (dropped or never sent by the client)", name, values)
		}
		for _, value := range values {
			if strings.Contains(value, asSentProxyKey) {
				t.Errorf("upstream header %s holds the proxy key", name)
			}
		}
	}
}

func asSentExecute(t *testing.T, cfg *config.Config, baseURL string, headers http.Header, payload []byte) (cliproxyexecutor.Response, error) {
	t.Helper()
	return NewClaudeExecutor(cfg).Execute(context.Background(), release1ClaudeOAuthAuth(baseURL), cliproxyexecutor.Request{
		Model:   "claude-opus-5-5",
		Payload: payload,
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, OriginalRequest: payload, Headers: headers})
}

// T-1: with the flag on, an unconfirmed request goes upstream as sent.
func TestClaudeAsSentPluginShapeExecute(t *testing.T) {
	for name, payload := range asSentPluginBodies(false) {
		t.Run(name, func(t *testing.T) {
			upstream := newRelease1ClaudeUpstream(t, http.StatusOK, nil, release1ClaudeOKBody)
			client := asSentPluginHeaders()
			resp, errExecute := asSentExecute(t, release1AsSentConfig(true), upstream.server.URL, client, payload)
			if errExecute != nil {
				t.Fatalf("Execute() error = %v", errExecute)
			}
			requireAsSentRequest(t, upstream, "/v1/messages", client, payload)
			if string(resp.Payload) != release1ClaudeOKBody {
				t.Fatalf("response = %s, want the upstream body as received", resp.Payload)
			}
		})
	}
	t.Run("redirect", func(t *testing.T) {
		second := newRelease1ClaudeUpstream(t, http.StatusOK, nil, release1ClaudeOKBody)
		var firstHits atomic.Int32
		first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			firstHits.Add(1)
			http.Redirect(w, r, second.server.URL+"/v1/messages", http.StatusTemporaryRedirect)
		}))
		t.Cleanup(first.Close)
		payload := asSentPluginBodies(false)["string system"]
		if _, errExecute := asSentExecute(t, release1AsSentConfig(true), first.URL, asSentPluginHeaders(), payload); errExecute == nil {
			t.Fatal("Execute() error = nil, want the redirect refused")
		}
		if got := firstHits.Load(); got != 1 {
			t.Fatalf("first host hits = %d, want 1", got)
		}
		if got := second.hits.Load(); got != 0 {
			t.Fatalf("redirect target hits = %d, want 0", got)
		}
	})
}

const asSentStreamBody = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-opus-5-5\",\"content\":[],\"usage\":{\"input_tokens\":7,\"output_tokens\":1}}}\n\n" +
	"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n\n" +
	"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":3}}\n\n" +
	"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"

// T-2: the same on ExecuteStream, with every event as received and the usage published.
func TestClaudeAsSentPluginShapeExecuteStream(t *testing.T) {
	for name, payload := range asSentPluginBodies(true) {
		t.Run(name, func(t *testing.T) {
			upstream := newRelease1ClaudeUpstream(t, http.StatusOK, http.Header{"Content-Type": {"text/event-stream"}}, asSentStreamBody)
			alias := t.Name()
			capture := &codexResponseModelUsageCapture{alias: alias, records: make(chan coreusage.Record, 4)}
			coreusage.RegisterNamedPlugin(t.Name(), capture)
			t.Cleanup(func() { coreusage.RegisterNamedPlugin(t.Name(), codexResponseModelNoopUsagePlugin{}) })
			client := asSentPluginHeaders()
			result, errStream := NewClaudeExecutor(release1AsSentConfig(true)).ExecuteStream(coreusage.WithRequestedModelAlias(context.Background(), alias), release1ClaudeOAuthAuth(upstream.server.URL), cliproxyexecutor.Request{
				Model:   "claude-opus-5-5",
				Payload: payload,
			}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, OriginalRequest: payload, Headers: client})
			if errStream != nil {
				t.Fatalf("ExecuteStream() error = %v", errStream)
			}
			var got bytes.Buffer
			for chunk := range result.Chunks {
				if chunk.Err != nil {
					t.Fatalf("chunk error = %v", chunk.Err)
				}
				got.Write(chunk.Payload)
			}
			requireAsSentRequest(t, upstream, "/v1/messages", client, payload)
			if got.String() != asSentStreamBody {
				t.Fatalf("stream = %q, want every event as received %q", got.String(), asSentStreamBody)
			}
			record := capture.await(t)
			if record.Failed || record.Detail.InputTokens != 7 || record.Detail.OutputTokens != 3 {
				t.Fatalf("usage record = failed %t, %+v, want input 7 and output 3", record.Failed, record.Detail)
			}
		})
	}
}

// T-3: count_tokens on a loopback login (a custom origin, which keeps the local
// estimate on upstream's path) goes upstream as sent.
func TestClaudeAsSentPluginShapeCountTokens(t *testing.T) {
	payload := []byte(`{"model":"claude-opus-5-5", "messages":[{"role":"user","content":"hi"}]}`)
	upstream := newRelease1ClaudeUpstream(t, http.StatusOK, nil, asSentCountBody)
	client := asSentPluginHeaders()
	resp, errCount := NewClaudeExecutor(release1AsSentConfig(true)).CountTokens(context.Background(), release1ClaudeOAuthAuth(upstream.server.URL), cliproxyexecutor.Request{
		Model:   "claude-opus-5-5",
		Payload: payload,
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, OriginalRequest: payload, Headers: client})
	if errCount != nil {
		t.Fatalf("CountTokens() error = %v", errCount)
	}
	requireAsSentRequest(t, upstream, "/v1/messages/count_tokens", client, payload)
	if string(resp.Payload) != asSentCountBody {
		t.Fatalf("count response = %s, want %s", resp.Payload, asSentCountBody)
	}
}

// asSentRecordingDecorator records the transport a client builder hands to the
// request-scoped decorator.
type asSentRecordingDecorator struct {
	calls atomic.Int32
	got   http.RoundTripper
}

func (d *asSentRecordingDecorator) ctx() context.Context {
	return httptransport.WithDecorator(context.Background(), func(next http.RoundTripper) http.RoundTripper {
		d.calls.Add(1)
		d.got = next
		return next
	})
}

func asSentRawRequest(ctx context.Context, t *testing.T, cfg *config.Config, baseURL string, headers http.Header, payload []byte) {
	t.Helper()
	httpReq, errNew := http.NewRequest(http.MethodPost, baseURL+"/v1/messages?beta=true", bytes.NewReader(payload))
	if errNew != nil {
		t.Fatal(errNew)
	}
	httpReq.Header = headers.Clone()
	resp, errDo := NewClaudeExecutor(cfg).HttpRequest(ctx, release1ClaudeOAuthAuth(baseURL), httpReq)
	if errDo != nil {
		t.Fatalf("HttpRequest() error = %v", errDo)
	}
	_ = resp.Body.Close()
}

// T-4: a raw request with the flag on keeps the caller's URL and body and runs
// on the plain transport, not the uTLS one.
func TestClaudeAsSentRawHttpRequest(t *testing.T) {
	payload := asSentPluginBodies(false)["string system"]
	upstream := newRelease1ClaudeUpstream(t, http.StatusOK, nil, release1ClaudeOKBody)
	decorator := &asSentRecordingDecorator{}
	asSentRawRequest(decorator.ctx(), t, release1AsSentConfig(true), upstream.server.URL, asSentPluginHeaders(), payload)
	if got := upstream.hits.Load(); got != 1 {
		t.Fatalf("upstream hits = %d, want 1", got)
	}
	if !bytes.Equal(upstream.body, payload) {
		t.Fatalf("upstream body = %s, want the caller's bytes", upstream.body)
	}
	if got := decorator.calls.Load(); got != 1 {
		t.Fatalf("decorator calls = %d, want 1", got)
	}
	if decorator.got != http.DefaultTransport {
		t.Fatalf("transport = %T, want http.DefaultTransport (the as-sent client is not the uTLS client)", decorator.got)
	}
}

// T-6: an as-sent 401 reaches the client and leaves the login alone; a native
// 401 still condemns the token.
func TestClaudeAsSent401KeepsTheLogin(t *testing.T) {
	const unauthorizedBody = `{"type":"error","error":{"type":"authentication_error","message":"invalid bearer token"},"request_id":"req_401"}`
	for _, tc := range []struct {
		name         string
		headers      http.Header
		payload      []byte
		wantKept     bool
		wantRejected bool
	}{
		{name: "as sent", headers: asSentPluginHeaders(), payload: asSentPluginBodies(false)["string system"], wantKept: true},
		{name: "native control", headers: release1ClaudeHeaders(release1ClaudeUA), payload: release1ClaudePayload(`{"type":"ephemeral"}`), wantRejected: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := newRelease1ClaudeUpstream(t, http.StatusUnauthorized, nil, unauthorizedBody)
			auth := release1ClaudeOAuthAuth(upstream.server.URL)
			auth.ID = uuid.NewString() + "-as-sent-401"
			auth.Status = cliproxyauth.StatusActive
			auth.Metadata["access_token"] = asSentCredential
			manager := cliproxyauth.NewManager(nil, nil, nil)
			manager.RegisterExecutor(NewClaudeExecutor(release1AsSentConfig(true)))
			reg := registry.GetGlobalRegistry()
			reg.RegisterClient(auth.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
			t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
			if _, errRegister := manager.Register(cliproxyauth.WithSkipPersist(context.Background()), auth); errRegister != nil {
				t.Fatalf("Register() error = %v", errRegister)
			}
			before, _ := manager.GetByID(auth.ID)
			nextRefresh := before.NextRefreshAfter

			_, errExecute := manager.Execute(context.Background(), []string{"claude"}, cliproxyexecutor.Request{
				Model:   "claude-opus-5-5",
				Payload: tc.payload,
			}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, OriginalRequest: tc.payload, Headers: tc.headers})
			var terminated *cliproxyexecutor.RequestTerminatedError
			if tc.wantKept {
				if !errors.As(errExecute, &terminated) || terminated.HTTPStatus != http.StatusUnauthorized || string(terminated.Body) != unauthorizedBody {
					t.Fatalf("Execute() error = %T %v, want the upstream 401 and its body", errExecute, errExecute)
				}
			}
			if got := upstream.hits.Load(); got != 1 {
				t.Fatalf("upstream hits = %d, want 1", got)
			}
			after, ok := manager.GetByID(auth.ID)
			if !ok || after == nil {
				t.Fatal("login not found after the 401")
			}
			if rejected := after.RejectedAccessToken != ""; rejected != tc.wantRejected {
				t.Fatalf("RejectedAccessToken set = %t, want %t", rejected, tc.wantRejected)
			}
			if !tc.wantKept {
				return
			}
			if !after.NextRefreshAfter.Equal(nextRefresh) {
				t.Fatalf("NextRefreshAfter = %v, want it unchanged (%v)", after.NextRefreshAfter, nextRefresh)
			}
			if after.Unavailable || after.Status == cliproxyauth.StatusError {
				t.Fatalf("login after the 401: unavailable=%t status=%s, want it untouched", after.Unavailable, after.Status)
			}
			if state := after.ModelStates["claude-opus-5-5"]; state != nil && (state.Unavailable || !state.NextRetryAfter.IsZero()) {
				t.Fatalf("model state after the 401 = %#v, want no cooldown", state)
			}
		})
	}
}

// G-1: with the flag off, upstream's path runs on every route. Each subtest
// pins one route; dropping the flag term from that route's guard fails it.
func TestClaudeAsSentFlagOffTakesUpstreamPath(t *testing.T) {
	payload := []byte(`{"model":"claude-opus-5-5","max_tokens":64000,"system":[{"type":"text","text":"` + asSentPluginSystem + `"}],"tools":[{"name":"x","description":"x","input_schema":{"type":"object","properties":{}}}],"tool_choice":{"type":"tool","name":"x"},"messages":[{"role":"user","content":[{"type":"text","text":"hello"}]}]}`)
	shapes := map[string]http.Header{"plugin": asSentPluginHeaders(), "curl": release1ClaudeHeaders("curl/8.9.0")}
	for shape, headers := range shapes {
		t.Run("Execute/"+shape, func(t *testing.T) {
			upstream := release1ClaudeWireRequest(t, "Execute", release1AsSentConfig(false), headers, release1ClaudeHelperPayload(payload, false), "claude-opus-5-5")
			requireUpstreamPath(t, upstream, "/v1/messages?beta=true", `{"type":"auto"}`)
		})
		t.Run("ExecuteStream/"+shape, func(t *testing.T) {
			upstream := release1ClaudeWireRequest(t, "ExecuteStream", release1AsSentConfig(false), headers, release1ClaudeHelperPayload(payload, true), "claude-opus-5-5")
			requireUpstreamPath(t, upstream, "/v1/messages?beta=true", `{"type":"auto"}`)
		})
		t.Run("countTokensUpstream/"+shape, func(t *testing.T) {
			upstream := release1ClaudeWireRequest(t, "countTokensUpstream", release1AsSentConfig(false), headers, payload, "claude-opus-5-5")
			requireUpstreamPath(t, upstream, "/v1/messages/count_tokens?beta=true", `{"type":"auto"}`)
		})
		t.Run("CountTokens/"+shape, func(t *testing.T) {
			// A loopback login is a custom origin: the local estimate sends nothing.
			upstream := newRelease1ClaudeUpstream(t, http.StatusOK, nil, asSentCountBody)
			_, errCount := NewClaudeExecutor(release1AsSentConfig(false)).CountTokens(context.Background(), release1ClaudeOAuthAuth(upstream.server.URL), cliproxyexecutor.Request{
				Model:   "claude-opus-5-5",
				Payload: payload,
			}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, OriginalRequest: payload, Headers: headers})
			if errCount != nil {
				t.Fatalf("CountTokens() error = %v", errCount)
			}
			if got := upstream.hits.Load(); got != 0 {
				t.Fatalf("upstream hits = %d, want 0 (the local estimate)", got)
			}
		})
	}
	t.Run("HttpRequest", func(t *testing.T) {
		body := asSentPluginBodies(false)["string system"]
		upstream := newRelease1ClaudeUpstream(t, http.StatusOK, nil, release1ClaudeOKBody)
		decorator := &asSentRecordingDecorator{}
		asSentRawRequest(decorator.ctx(), t, release1AsSentConfig(false), upstream.server.URL, asSentPluginHeaders(), body)
		if got := upstream.hits.Load(); got != 1 {
			t.Fatalf("upstream hits = %d, want 1", got)
		}
		if upstream.uri != "/v1/messages?beta=true" {
			t.Fatalf("upstream request URI = %q, want the caller's URL", upstream.uri)
		}
		if got := upstream.headers.Get("Authorization"); got != "Bearer "+asSentCredential {
			t.Fatalf("upstream Authorization = %q, want the credential PrepareRequest sets", got)
		}
		if got := decorator.calls.Load(); got != 1 {
			t.Fatalf("decorator calls = %d, want 1", got)
		}
		// The uTLS client is what upstream's raw path builds.
		uTLS := &asSentRecordingDecorator{}
		helps.NewUtlsHTTPClient(uTLS.ctx(), release1AsSentConfig(false), release1ClaudeOAuthAuth(upstream.server.URL), 0)
		if want := fmt.Sprintf("%T", uTLS.got); fmt.Sprintf("%T", decorator.got) != want {
			t.Fatalf("transport = %T, want upstream's %s", decorator.got, want)
		}
	})
}

func requireUpstreamPath(t *testing.T, upstream *release1ClaudeUpstream, wantURI, wantToolChoice string) {
	t.Helper()
	if upstream.uri != wantURI {
		t.Fatalf("upstream request URI = %q, want %q", upstream.uri, wantURI)
	}
	if got := ojson.GetBytes(upstream.body, "tool_choice").Raw; got != wantToolChoice {
		t.Fatalf("tool_choice = %s, want %s: %s", got, wantToolChoice, upstream.body)
	}
}

// G-4: the live T3 WebFetch helper is confirmed native, so the flag changes
// nothing for it: upstream's path with the OAuth beta.
func TestClaudeAsSentLiveT3WebFetchHelperTakesNativePath(t *testing.T) {
	headers, payload := release1ClaudeLiveT3WebFetch(t)
	cfg := release1AsSentConfig(true)
	cfg.ClaudeHeaderDefaults.UserAgent = "claude-cli/2.1.311 (external, cli)"
	upstream := release1ClaudeWireRequest(t, "Execute", cfg, headers, release1ClaudeHelperPayload(payload, false), "claude-haiku-5-5")
	if upstream.uri != "/v1/messages?beta=true" {
		t.Fatalf("upstream request URI = %q, want upstream's path", upstream.uri)
	}
	if betas := upstream.headers.Get("Anthropic-Beta"); !strings.Contains(betas, "oauth-2025-04-20") {
		t.Fatalf("Anthropic-Beta = %q, want the OAuth beta on the native path", betas)
	}
}

// release1ClaudeLiveT3WebFetch is the T3 WebFetch helper as the live proxy saw
// it: the sdk-ts web-fetch capture with the live User-Agent and beta list, and no tools.
func release1ClaudeLiveT3WebFetch(t *testing.T) (http.Header, []byte) {
	t.Helper()
	headers, payload := release1ClaudeCaptureRequest(t, "sdk_ts_web_fetch")
	headers.Set("User-Agent", "claude-cli/2.1.311 (external, t3-code, agent-sdk/0.3.321)")
	headers.Set("Anthropic-Beta", "interleaved-thinking-2025-05-14,context-management-2025-06-27,per-turn-control-2026-07-01,mid-conversation-tool-changes-2026-07-01,effort-2025-11-24,dangerous-tool-use-2026-09-03")
	payload, errDelete := ojson.DeleteBytes(payload, "tools")
	if errDelete != nil {
		t.Fatalf("DeleteBytes(tools) error = %v", errDelete)
	}
	return headers, payload
}

// G-TH2: with the flag on, an unconfirmed request that carries a thread object
// keeps its body and its Anthropic-Beta header. The as-sent branch returns before
// upstream's thread beta store can read or replace either.
func TestClaudeAsSentKeepsThreadBodyAndBetas(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			payload := bytes.Clone(asSentPluginBodies(stream)["string system"])
			payload = append(bytes.TrimSuffix(payload, []byte("}")), []byte(`,"thread":{"type":"continue","previous_message_id":"msg_x"}}`)...)
			client := asSentPluginHeaders()
			client.Set("Anthropic-Beta", "no-thread-profile-2026-01-01, oauth-2025-04-20")
			if stream {
				upstream := newRelease1ClaudeUpstream(t, http.StatusOK, http.Header{"Content-Type": {"text/event-stream"}}, asSentStreamBody)
				result, errStream := NewClaudeExecutor(release1AsSentConfig(true)).ExecuteStream(context.Background(), release1ClaudeOAuthAuth(upstream.server.URL), cliproxyexecutor.Request{
					Model:   "claude-opus-5-5",
					Payload: payload,
				}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, OriginalRequest: payload, Headers: client})
				if errStream != nil {
					t.Fatalf("ExecuteStream() error = %v", errStream)
				}
				for chunk := range result.Chunks {
					if chunk.Err != nil {
						t.Fatalf("chunk error = %v", chunk.Err)
					}
				}
				requireAsSentRequest(t, upstream, "/v1/messages", client, payload)
				return
			}
			upstream := newRelease1ClaudeUpstream(t, http.StatusOK, nil, release1ClaudeOKBody)
			if _, errExecute := asSentExecute(t, release1AsSentConfig(true), upstream.server.URL, client, payload); errExecute != nil {
				t.Fatalf("Execute() error = %v", errExecute)
			}
			requireAsSentRequest(t, upstream, "/v1/messages", client, payload)
		})
	}
}
