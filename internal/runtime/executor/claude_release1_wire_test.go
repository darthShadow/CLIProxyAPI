package executor

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/signature/signaturetest"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
	"golang.org/x/net/proxy"
)

const (
	release1ClaudeUA        = "claude-cli/2.1.285 (external, cli)"
	release1ClaudeSessionID = "11111111-2222-4333-8444-555555555555"
	release1ClaudeUserID    = `{"device_id":"ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff","account_uuid":"","session_id":"11111111-2222-4333-8444-555555555555"}`
	release1ClaudeOKBody    = `{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`
)

// release1ClaudeUpstream records every request the executor sends.
type release1ClaudeUpstream struct {
	server  *httptest.Server
	hits    atomic.Int32
	body    []byte
	headers http.Header
	uri     string
}

func newRelease1ClaudeUpstream(t *testing.T, status int, headers http.Header, body string) *release1ClaudeUpstream {
	t.Helper()
	upstream := &release1ClaudeUpstream{}
	upstream.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstream.hits.Add(1)
		upstream.body, _ = io.ReadAll(r.Body)
		upstream.headers = r.Header.Clone()
		upstream.uri = r.URL.RequestURI()
		for name, values := range headers {
			for _, value := range values {
				w.Header().Add(name, value)
			}
		}
		if w.Header().Get("Content-Type") == "" {
			w.Header().Set("Content-Type", "application/json")
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(upstream.server.Close)
	return upstream
}

func release1ClaudeConfig() *config.Config {
	return &config.Config{
		ClaudeHeaderDefaults: config.ClaudeHeaderDefaults{
			UserAgent:      release1ClaudeUA,
			PackageVersion: "0.112.1",
			RuntimeVersion: "v26.3.0",
			// The sdk-py, t3-code, and shadow-code labels are native in the deploy files.
			NativeEntrypoints: []string{"sdk-py", "t3-code", "shadow-code"},
		},
	}
}

// release1AsSentConfig sets claude-code.forward-unconfirmed-as-sent.
func release1AsSentConfig(asSent bool) *config.Config {
	cfg := release1ClaudeConfig()
	cfg.ClaudeCode.ForwardUnconfirmedAsSent = asSent
	return cfg
}

func release1ClaudeOAuthAuth(baseURL string) *cliproxyauth.Auth {
	return &cliproxyauth.Auth{
		ID:       "release1-oauth",
		Provider: "claude",
		Attributes: map[string]string{
			"api_key":  "sk-ant-oat-release1",
			"base_url": baseURL,
		},
		Metadata: claudeOAuthTestMetadata(),
	}
}

// release1ClaudeHeaders is a confirmed native Claude Code 2.1.285 main-thread
// request whose SDK and runtime versions differ from the configured tuple.
func release1ClaudeHeaders(userAgent string) http.Header {
	headers := http.Header{}
	headers.Set("User-Agent", userAgent)
	headers.Set("X-App", "cli")
	headers.Set("Anthropic-Beta", "claude-code-20250219,interleaved-thinking-2025-05-14,context-management-2025-06-27,prompt-caching-scope-2026-01-05")
	headers.Set("Anthropic-Version", "2023-06-01")
	headers.Set("Content-Type", "application/json")
	headers.Set("X-Claude-Code-Session-Id", release1ClaudeSessionID)
	headers.Set("X-Claude-Code-Prompt-Id", "22222222-3333-4444-8555-666666666666")
	headers.Set("X-Cc-Compaction-Request", "1")
	headers.Set("X-Stainless-Lang", "js")
	headers.Set("X-Stainless-Runtime", "node")
	headers.Set("X-Stainless-Package-Version", "0.120.0")
	headers.Set("X-Stainless-Runtime-Version", "v26.9.0")
	headers.Set("X-Stainless-Os", "MacOS")
	headers.Set("X-Stainless-Arch", "arm64")
	headers.Set("X-Stainless-Retry-Count", "0")
	headers.Set("X-Stainless-Timeout", "600")
	return headers
}

// release1ClaudePayload has no billing block, no stream field, and the given
// cache_control object on its only system block.
func release1ClaudePayload(cacheControl string) []byte {
	return []byte(`{"model":"claude-opus-5-5","max_tokens":64000,"system":[{"type":"text","text":"You are Claude Code, Anthropic's official CLI for Claude.","cache_control":` + cacheControl + `}],"messages":[{"role":"user","content":[{"type":"text","text":"hello"}]}],"metadata":{"user_id":"` + strings.ReplaceAll(release1ClaudeUserID, `"`, `\"`) + `"}}`)
}

func release1ClaudeExecute(t *testing.T, cfg *config.Config, baseURL string, headers http.Header, payload []byte) error {
	t.Helper()
	executor := NewClaudeExecutor(cfg)
	_, errExecute := executor.Execute(context.Background(), release1ClaudeOAuthAuth(baseURL), cliproxyexecutor.Request{
		Model:   "claude-opus-5-5",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatClaude,
		OriginalRequest: payload,
		Headers:         headers,
	})
	return errExecute
}

func TestRelease1ClaudeConfirmedWireKeepsClientShape(t *testing.T) {
	cases := []struct {
		name         string
		cacheControl string
		wantTTLBeta  bool
	}{
		{name: "5-minute marker", cacheControl: `{"type":"ephemeral"}`, wantTTLBeta: false},
		{name: "1-hour marker", cacheControl: `{"type":"ephemeral","ttl":"1h"}`, wantTTLBeta: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			upstream := newRelease1ClaudeUpstream(t, http.StatusOK, nil, release1ClaudeOKBody)
			if errExecute := release1ClaudeExecute(t, release1ClaudeConfig(), upstream.server.URL, release1ClaudeHeaders(release1ClaudeUA), release1ClaudePayload(tc.cacheControl)); errExecute != nil {
				t.Fatalf("Execute() error = %v", errExecute)
			}
			if got := ojson.GetBytes(upstream.body, "stream"); got.Exists() {
				t.Errorf("upstream body stream = %s, want field absent: %s", got.Raw, upstream.body)
			}
			if got := ojson.GetBytes(upstream.body, "system.0.text").String(); strings.HasPrefix(got, "x-anthropic-billing-header:") {
				t.Errorf("upstream system[0] = %q, want no proxy billing block", got)
			}
			if got := ojson.GetBytes(upstream.body, "system.#").Int(); got != 1 {
				t.Errorf("upstream system blocks = %d, want 1: %s", got, upstream.body)
			}
			for name, want := range map[string]string{
				"X-Stainless-Package-Version": "0.120.0",
				"X-Stainless-Runtime-Version": "v26.9.0",
				"User-Agent":                  release1ClaudeUA,
				"X-Claude-Code-Prompt-Id":     "22222222-3333-4444-8555-666666666666",
				"X-Cc-Compaction-Request":     "1",
			} {
				if got := upstream.headers.Get(name); got != want {
					t.Errorf("upstream %s = %q, want %q", name, got, want)
				}
			}
			betas := upstream.headers.Get("Anthropic-Beta")
			if got := strings.Contains(betas, claudeExtendedCacheTTLBeta); got != tc.wantTTLBeta {
				t.Errorf("Anthropic-Beta = %q, contains %s = %v, want %v", betas, claudeExtendedCacheTTLBeta, got, tc.wantTTLBeta)
			}
		})
	}
}

func TestRelease1ClaudeBillingErrorsPassThroughUnchanged(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{name: "402 payment required", status: http.StatusPaymentRequired, body: `{"type":"error","error":{"type":"billing_error","message":"Your subscription payment failed."},"request_id":"req_402"}`},
		{name: "403 forbidden", status: http.StatusForbidden, body: `{"type":"error","error":{"type":"permission_error","message":"OAuth authentication is currently not allowed for this organization."},"request_id":"req_403"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			upstream := newRelease1ClaudeUpstream(t, tc.status, http.Header{"X-Upstream-Marker": {"kept"}}, tc.body)
			errExecute := release1ClaudeExecute(t, release1ClaudeConfig(), upstream.server.URL, release1ClaudeHeaders(release1ClaudeUA), release1ClaudePayload(`{"type":"ephemeral"}`))
			if got := upstream.hits.Load(); got != 1 {
				t.Fatalf("upstream hits = %d, want 1", got)
			}
			var terminated *cliproxyexecutor.RequestTerminatedError
			if !errors.As(errExecute, &terminated) || terminated == nil {
				t.Fatalf("Execute() error = %T %v, want direct upstream response", errExecute, errExecute)
			}
			if terminated.HTTPStatus != tc.status {
				t.Fatalf("status = %d, want %d", terminated.HTTPStatus, tc.status)
			}
			if !bytes.Equal(terminated.Body, []byte(tc.body)) {
				t.Fatalf("body = %s, want byte-identical %s", terminated.Body, tc.body)
			}
			if got := terminated.Header.Get("X-Upstream-Marker"); got != "kept" {
				t.Fatalf("X-Upstream-Marker = %q, want kept", got)
			}
			var scoped cliproxyexecutor.RequestScopedError
			if !errors.As(errExecute, &scoped) || !scoped.IsRequestScoped() {
				t.Fatalf("Execute() error = %T, want request-scoped (no retry, no cooldown)", errExecute)
			}
		})
	}
}

func TestRelease1ClaudeStreamPathKeepsBillingRules(t *testing.T) {
	payload := []byte(strings.Replace(string(release1ClaudePayload(`{"type":"ephemeral"}`)), `"max_tokens":64000,`, `"max_tokens":64000,"stream":true,`, 1))
	opts := cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatClaude,
		OriginalRequest: payload,
		Headers:         release1ClaudeHeaders(release1ClaudeUA),
	}
	request := cliproxyexecutor.Request{Model: "claude-opus-5-5", Payload: payload}

	sse := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-opus-5-5\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	upstream := newRelease1ClaudeUpstream(t, http.StatusOK, http.Header{"Content-Type": {"text/event-stream"}}, sse)
	result, errStream := NewClaudeExecutor(release1ClaudeConfig()).ExecuteStream(context.Background(), release1ClaudeOAuthAuth(upstream.server.URL), request, opts)
	if errStream != nil {
		t.Fatalf("ExecuteStream() error = %v", errStream)
	}
	for range result.Chunks {
	}
	if got := ojson.GetBytes(upstream.body, "system.0.text").String(); strings.HasPrefix(got, "x-anthropic-billing-header:") {
		t.Fatalf("stream upstream system[0] = %q, want no proxy billing block", got)
	}

	billingBody := `{"type":"error","error":{"type":"billing_error","message":"Your subscription payment failed."}}`
	billing := newRelease1ClaudeUpstream(t, http.StatusPaymentRequired, nil, billingBody)
	_, errBilling := NewClaudeExecutor(release1ClaudeConfig()).ExecuteStream(context.Background(), release1ClaudeOAuthAuth(billing.server.URL), request, opts)
	var terminated *cliproxyexecutor.RequestTerminatedError
	if !errors.As(errBilling, &terminated) || terminated.HTTPStatus != http.StatusPaymentRequired || string(terminated.Body) != billingBody {
		t.Fatalf("ExecuteStream() error = %T %v, want the upstream 402 unchanged", errBilling, errBilling)
	}
}

// release1ClaudeThinkingReplayPayload is a confirmed Claude Code turn whose
// history replays a signed thinking block; thinking is the raw thinking field,
// or empty for a body without one.
func release1ClaudeThinkingReplayPayload(thinking string, stream bool) []byte {
	fields := `"model":"claude-opus-5-5","max_tokens":64000,`
	if stream {
		fields += `"stream":true,`
	}
	if thinking != "" {
		fields += `"thinking":` + thinking + `,`
	}
	return []byte(`{` + fields + `"system":[{"type":"text","text":"You are Claude Code, Anthropic's official CLI for Claude."}],"messages":[{"role":"user","content":[{"type":"text","text":"hello"}]},{"role":"assistant","content":[{"type":"thinking","thinking":"earlier","signature":"` + preservedThinkingTestSignature + `"},{"type":"text","text":"hi"}]},{"role":"user","content":[{"type":"text","text":"continue"}]}],"metadata":{"user_id":"` + strings.ReplaceAll(release1ClaudeUserID, `"`, `\"`) + `"}}`)
}

func TestRelease1ClaudeConfirmedWireKeepsClientThinking(t *testing.T) {
	sse := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-opus-5-5\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	for _, tc := range []struct {
		name     string
		thinking string
		stream   bool
	}{
		{name: "adaptive", thinking: `{"type":"adaptive"}`},
		{name: "omitted", thinking: ""},
		{name: "adaptive stream", thinking: `{"type":"adaptive"}`, stream: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := release1ClaudeThinkingReplayPayload(tc.thinking, tc.stream)
			var upstream *release1ClaudeUpstream
			if tc.stream {
				upstream = newRelease1ClaudeUpstream(t, http.StatusOK, http.Header{"Content-Type": {"text/event-stream"}}, sse)
				result, errStream := NewClaudeExecutor(release1ClaudeConfig()).ExecuteStream(context.Background(), release1ClaudeOAuthAuth(upstream.server.URL), cliproxyexecutor.Request{Model: "claude-opus-5-5", Payload: payload}, cliproxyexecutor.Options{
					SourceFormat:    sdktranslator.FormatClaude,
					OriginalRequest: payload,
					Headers:         release1ClaudeHeaders(release1ClaudeUA),
				})
				if errStream != nil {
					t.Fatalf("ExecuteStream() error = %v", errStream)
				}
				for range result.Chunks {
				}
			} else {
				upstream = newRelease1ClaudeUpstream(t, http.StatusOK, nil, release1ClaudeOKBody)
				if errExecute := release1ClaudeExecute(t, release1ClaudeConfig(), upstream.server.URL, release1ClaudeHeaders(release1ClaudeUA), payload); errExecute != nil {
					t.Fatalf("Execute() error = %v", errExecute)
				}
			}
			if got := ojson.GetBytes(upstream.body, "thinking"); got.Raw != tc.thinking {
				t.Errorf("upstream thinking = %q, want the client's %q: %s", got.Raw, tc.thinking, upstream.body)
			}
			if betas := upstream.headers.Get("Anthropic-Beta"); strings.Contains(betas, claudeThinkingBindingBeta) {
				t.Errorf("Anthropic-Beta = %q, want no proxy-added %s", betas, claudeThinkingBindingBeta)
			}
			if !strings.Contains(string(upstream.body), preservedThinkingTestSignature) {
				t.Errorf("upstream body lost the replayed signature: %s", upstream.body)
			}
		})
	}
	for _, tc := range []struct {
		name         string
		model        string
		outputConfig string
	}{
		{name: "opus disabled", model: "claude-opus-5-5"},
		{name: "opus disabled with effort", model: "claude-opus-5-5", outputConfig: `{"effort":"high"}`},
		{name: "sonnet disabled", model: "claude-sonnet-5-5"},
		{name: "sonnet disabled with effort", model: "claude-sonnet-5-5", outputConfig: `{"effort":"xhigh"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, path := range []string{"Execute", "ExecuteStream", "countTokensUpstream"} {
				t.Run(path, func(t *testing.T) {
					payload := release1ClaudeThinkingReplayPayload(`{"type":"disabled"}`, path == "ExecuteStream")
					payload = []byte(strings.Replace(string(payload), `"model":"claude-opus-5-5"`, `"model":"`+tc.model+`"`, 1))
					if tc.outputConfig != "" {
						payload = []byte(strings.Replace(string(payload), `"max_tokens":64000,`, `"max_tokens":64000,"output_config":`+tc.outputConfig+`,`, 1))
					}
					upstream := release1ClaudeWireRequest(t, path, release1AsSentConfig(true), release1ClaudeHeaders(release1ClaudeUA), payload, tc.model)
					for _, field := range []string{"thinking", "output_config"} {
						got, want := ojson.GetBytes(upstream.body, field), ojson.GetBytes(payload, field)
						if got.Raw != want.Raw || got.Exists() != want.Exists() {
							t.Errorf("upstream %s = %q (present=%t), want the client's %q (present=%t): %s", field, got.Raw, got.Exists(), want.Raw, want.Exists(), upstream.body)
						}
					}
				})
			}
		})
	}
}

func TestRelease1ClaudeConfirmedWireKeepsUnrecognizedThinking(t *testing.T) {
	unrecognized := signaturetest.ClaudeCAISv4("summary")
	gpt := make([]byte, 73)
	gpt[0] = 0x80
	for _, tc := range []struct {
		name      string
		signature string
		asSent    bool
		userAgent string
		keep      bool
		warn      bool
	}{
		{name: "unrecognized", signature: unrecognized, asSent: true, userAgent: release1ClaudeUA, keep: true},
		{name: "GPT Fernet", signature: base64.URLEncoding.EncodeToString(gpt), asSent: true, userAgent: release1ClaudeUA},
		{name: "empty", asSent: true, userAgent: release1ClaudeUA},
		{name: "unconfirmed", signature: unrecognized, userAgent: "curl/8.9.0"},
		{name: "warn kept unrecognized", signature: unrecognized, asSent: true, userAgent: release1ClaudeUA, warn: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, path := range []string{"Execute", "ExecuteStream", "countTokensUpstream"} {
				t.Run(path, func(t *testing.T) {
					payload := release1ClaudeThinkingReplayPayload(`{"type":"adaptive"}`, path == "ExecuteStream")
					payload = []byte(strings.Replace(string(payload), preservedThinkingTestSignature, tc.signature, 1))
					hook := newSignatureDebugHook(t)
					upstream := release1ClaudeWireRequest(t, path, release1AsSentConfig(tc.asSent), release1ClaudeHeaders(tc.userAgent), payload, "claude-opus-5-5")
					if tc.warn {
						matches := 0
						for _, entry := range hook.AllEntries() {
							if entry.Level != log.WarnLevel || entry.Data["component"] != "signature_sanitizer" || entry.Data["executor"] != "claude" || entry.Data["action"] != "sanitize_claude_messages" {
								continue
							}
							matches++
							if got := entry.Data["kept_unrecognized"]; got != 1 {
								t.Errorf("kept_unrecognized = %v, want 1", got)
							}
							if !strings.Contains(entry.Message, "kept_unrecognized=1") {
								t.Errorf("warn message = %q, want kept_unrecognized=1", entry.Message)
							}
						}
						if matches != 1 {
							t.Errorf("signature sanitizer Warn entries = %d, want 1", matches)
						}
					} else if tc.keep {
						got, want := ojson.GetBytes(upstream.body, "messages").Raw, ojson.GetBytes(payload, "messages").Raw
						if got != want {
							t.Errorf("upstream messages = %s, want the client's %s", got, want)
						}
					} else {
						for _, message := range ojson.GetBytes(upstream.body, "messages").Array() {
							for _, part := range message.Get("content").Array() {
								if part.Get("type").String() == "thinking" {
									t.Errorf("upstream retains a thinking block, want none: %s", upstream.body)
								}
							}
						}
					}
				})
			}
		})
	}
}

func release1ClaudeWireRequest(t *testing.T, path string, cfg *config.Config, headers http.Header, payload []byte, model string) *release1ClaudeUpstream {
	t.Helper()
	responseHeaders := http.Header{}
	responseBody := release1ClaudeOKBody
	if path == "ExecuteStream" {
		responseHeaders.Set("Content-Type", "text/event-stream")
		responseBody = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-opus-5-5\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	} else if path == "countTokensUpstream" || path == "CountTokens" {
		responseBody = `{"input_tokens":1}`
	}
	upstream := newRelease1ClaudeUpstream(t, http.StatusOK, responseHeaders, responseBody)
	executor := NewClaudeExecutor(cfg)
	auth := release1ClaudeOAuthAuth(upstream.server.URL)
	request := cliproxyexecutor.Request{Model: model, Payload: payload}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, OriginalRequest: payload, Headers: headers}
	switch path {
	case "Execute":
		if _, errExecute := executor.Execute(context.Background(), auth, request, opts); errExecute != nil {
			t.Fatalf("Execute() error = %v", errExecute)
		}
	case "ExecuteStream":
		result, errStream := executor.ExecuteStream(context.Background(), auth, request, opts)
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				t.Fatalf("ExecuteStream() chunk error = %v", chunk.Err)
			}
		}
	case "countTokensUpstream":
		if _, errCount := executor.countTokensUpstream(context.Background(), auth, request, opts); errCount != nil {
			t.Fatalf("countTokensUpstream() error = %v", errCount)
		}
	case "CountTokens":
		if _, errCount := executor.CountTokens(context.Background(), auth, request, opts); errCount != nil {
			t.Fatalf("CountTokens() error = %v", errCount)
		}
	default:
		t.Fatalf("unknown executor path %q", path)
	}
	if got := upstream.hits.Load(); got != 1 {
		t.Fatalf("upstream hits = %d, want 1", got)
	}
	return upstream
}

// release1ClaudeHelperPayload sets the stream flag the path under test needs.
func release1ClaudeHelperPayload(payload []byte, stream bool) []byte {
	if stream {
		edited, _ := ojson.SetBytes(payload, "stream", true)
		return edited
	}
	edited, _ := ojson.DeleteBytes(payload, "stream")
	return edited
}

// Design test 15: an envelope-admitted helper gets the OAuth beta at both send
// sites, and the client's own betas keep their order.
func TestRelease1ClaudeEnvelopeHelperGetsOAuthBetaAndKeepsBetaOrder(t *testing.T) {
	cfg := release1AsSentConfig(true)
	cfg.ClaudeHeaderDefaults.UserAgent = "claude-cli/2.1.311 (external, cli)"
	for _, path := range []string{"Execute", "ExecuteStream"} {
		t.Run(path, func(t *testing.T) {
			headers, payload := release1ClaudeCaptureRequest(t, "cli_web_fetch")
			headers.Set("User-Agent", "claude-cli/2.1.322 (external, cli)")
			headers.Set("Anthropic-Beta", "effort-2025-11-24,interleaved-thinking-2025-05-14,context-management-2025-06-27")
			upstream := release1ClaudeWireRequest(t, path, cfg, headers, payload, "claude-haiku-5-5")
			var betas []string
			for _, beta := range strings.Split(upstream.headers.Get("Anthropic-Beta"), ",") {
				betas = append(betas, strings.TrimSpace(beta))
			}
			next, sawOAuth := 0, false
			own := []string{"effort-2025-11-24", "interleaved-thinking-2025-05-14", "context-management-2025-06-27"}
			for _, beta := range betas {
				sawOAuth = sawOAuth || beta == claudeOAuthBeta
				if next < len(own) && beta == own[next] {
					next++
				}
			}
			if !sawOAuth || next != len(own) {
				t.Fatalf("Anthropic-Beta = %q, want %s and %v in client order", upstream.headers.Get("Anthropic-Beta"), claudeOAuthBeta, own)
			}
		})
	}
}

// Design test 16: cch, cc_version, and thinking-signature bytes are unchanged
// on an envelope-admitted helper (its system and messages match the client's) and on a 2.1.322 main turn, stream and non-stream. A 2.1.322 main turn with a billing block sends the bytes the same
// body sends under the 2.1.311 admission.
func TestRelease1ClaudeAdmittedNewerVersionsKeepBodyBytes(t *testing.T) {
	cfg := release1AsSentConfig(true)
	cfg.ClaudeHeaderDefaults.UserAgent = "claude-cli/2.1.311 (external, cli)"
	longText := strings.Repeat("a long message that fills the body past the gzip threshold. ", 80)
	billing := func(cch string) string {
		return "x-anthropic-billing-header: cc_version=2.1.322.abc; cc_entrypoint=cli;" + cch
	}
	mainBody := func(system0, userText string) []byte {
		body := []byte(`{"model":"claude-opus-5-5","max_tokens":64000,"system":[],"messages":[{"role":"user","content":[{"type":"text","text":"hello"}]}]}`)
		blocks := []string{}
		if system0 != "" {
			blocks = append(blocks, system0)
		}
		blocks = append(blocks, "You are Claude Code, Anthropic's official CLI for Claude.")
		for i, text := range blocks {
			body, _ = ojson.SetBytes(body, "system."+string(rune('0'+i))+".type", "text")
			body, _ = ojson.SetBytes(body, "system."+string(rune('0'+i))+".text", text)
		}
		body, _ = ojson.SetBytes(body, "messages.0.content.0.text", userText)
		body, _ = ojson.SetBytes(body, "metadata.user_id", release1ClaudeUserID)
		return body
	}
	for _, path := range []string{"Execute", "ExecuteStream"} {
		stream := path == "ExecuteStream"
		for _, test := range []struct {
			name string
			body []byte
		}{
			{name: "billing without cch", body: mainBody(billing(""), "hello")},
			{name: "billing with cch", body: mainBody(billing(" cch=1a2b3;"), "hello")},
			{name: "billing with a gzip-sized body", body: mainBody(billing(" cch=1a2b3;"), longText)},
			{name: "no billing block", body: mainBody("", "hello")},
		} {
			t.Run(path+"/main/"+test.name, func(t *testing.T) {
				body := release1ClaudeHelperPayload(test.body, stream)
				reference := release1ClaudeWireRequest(t, path, cfg, release1ClaudeHeaders("claude-cli/2.1.311 (external, cli)"), body, "claude-opus-5-5")
				got := release1ClaudeWireRequest(t, path, cfg, release1ClaudeHeaders("claude-cli/2.1.322 (external, cli)"), body, "claude-opus-5-5")
				if !bytes.Equal(got.body, reference.body) {
					t.Fatalf("2.1.322 body differs from the 2.1.311 body:\n got %s\nwant %s", got.body, reference.body)
				}
				// A billing block is re-signed on every admitted main turn, so only the
				// body without one keeps its system bytes.
				if test.name == "no billing block" {
					if want := ojson.GetBytes(body, "system").Raw; ojson.GetBytes(got.body, "system").Raw != want {
						t.Fatalf("system changed: %s", got.body)
					}
				}
			})
		}
		t.Run(path+"/helper", func(t *testing.T) {
			headers, payload := release1ClaudeCaptureRequest(t, "cli_web_fetch")
			headers.Set("User-Agent", "claude-cli/2.1.322 (external, cli)")
			got := release1ClaudeWireRequest(t, path, cfg, headers, payload, "claude-haiku-5-5")
			for _, field := range []string{"system", "messages"} {
				if want := ojson.GetBytes(payload, field).Raw; ojson.GetBytes(got.body, field).Raw != want {
					t.Fatalf("helper %s changed:\n got %s\nwant %s", field, ojson.GetBytes(got.body, field).Raw, want)
				}
			}
		})
		t.Run(path+"/signature", func(t *testing.T) {
			body := release1ClaudeThinkingReplayPayload(`{"type":"adaptive"}`, stream)
			signature := ojson.GetBytes(body, "messages.1.content.0.signature").String()
			if signature == "" {
				t.Skip("replay payload holds no signature at messages.1.content.0")
			}
			got := release1ClaudeWireRequest(t, path, cfg, release1ClaudeHeaders("claude-cli/2.1.322 (external, cli)"), body, "claude-opus-5-5")
			if gotSignature := ojson.GetBytes(got.body, "messages.1.content.0.signature").String(); gotSignature != signature {
				t.Fatalf("signature changed: %q, want %q", gotSignature, signature)
			}
		})
	}
}

// Fork C1: the tool-choice downgrade runs only for a request that is not
// confirmed Claude Code, on the execute, stream, and count paths.
func TestRelease1ClaudeConfirmedWireKeepsToolChoice(t *testing.T) {
	payload := []byte(`{"model":"claude-opus-5-5","max_tokens":64000,"system":[{"type":"text","text":"You are Claude Code, Anthropic's official CLI for Claude."}],"tools":[{"name":"x","description":"x","input_schema":{"type":"object","properties":{}}}],"tool_choice":{"type":"tool","name":"x"},"messages":[{"role":"user","content":[{"type":"text","text":"hello"}]}],"metadata":{"user_id":"` + strings.ReplaceAll(release1ClaudeUserID, `"`, `\"`) + `"}}`)
	for _, test := range []struct {
		name       string
		cfg        *config.Config
		userAgent  string
		wantChoice string
	}{
		{name: "confirmed", cfg: release1AsSentConfig(true), userAgent: release1ClaudeUA, wantChoice: `{"type":"tool","name":"x"}`},
		{name: "unconfirmed", cfg: release1AsSentConfig(false), userAgent: "curl/8.9.0", wantChoice: `{"type":"auto"}`},
	} {
		for _, path := range []string{"Execute", "ExecuteStream", "countTokensUpstream"} {
			t.Run(test.name+"/"+path, func(t *testing.T) {
				upstream := release1ClaudeWireRequest(t, path, test.cfg, release1ClaudeHeaders(test.userAgent), release1ClaudeHelperPayload(payload, path == "ExecuteStream"), "claude-opus-5-5")
				if got := ojson.GetBytes(upstream.body, "tool_choice").Raw; got != test.wantChoice {
					t.Fatalf("tool_choice = %s, want %s: %s", got, test.wantChoice, upstream.body)
				}
			})
		}
	}
}

func release1ClaudeLoopbackCertificate(t *testing.T, host string) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: host},
		DNSNames:     []string{host},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}
}

// P-3: a finished stream (a finite SSE body that ends with message_stop and
// then EOF) leaves its connection to the pool, so the second request reuses it.
func TestRelease1ClaudeFinishedStreamReusesConnection(t *testing.T) {
	const host = "api.anthropic.com"
	const streamData = "event: message_start\n" +
		`data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"model":"claude-opus-5-5","stop_reason":null,"usage":{"input_tokens":1,"output_tokens":1}}}` + "\n\n" +
		"event: message_stop\n" +
		`data: {"type":"message_stop"}` + "\n\n"
	certificate := release1ClaudeLoopbackCertificate(t, host)
	roots := x509.NewCertPool()
	roots.AddCert(certificate.Leaf)

	var newConns atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(streamData))
	}))
	server.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS13, NextProtos: []string{"http/1.1"}}
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			newConns.Add(1)
		}
	}
	server.StartTLS()
	defer server.Close()

	serverAddr := server.Listener.Addr().String()
	dialer := release1ClaudeDialerFunc(func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, serverAddr)
	})
	transport := helps.NewClaudeCodeRoundTripperForDialerAndRoots(dialer, roots)
	t.Cleanup(transport.CloseIdleConnections)

	var (
		mu     sync.Mutex
		reused []bool
	)
	trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
		mu.Lock()
		reused = append(reused, info.Reused)
		mu.Unlock()
	}}
	auth := release1ClaudeOAuthAuth("https://" + host)
	payload := release1ClaudeHelperPayload(release1ClaudePayload(`{"type":"ephemeral"}`), true)
	for round := 1; round <= 2; round++ {
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
		ctx = httptrace.WithClientTrace(ctx, trace)
		result, err := NewClaudeExecutor(release1ClaudeConfig()).ExecuteStream(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-5-5", Payload: payload}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatClaude,
			OriginalRequest: payload,
			Headers:         release1ClaudeHeaders(release1ClaudeUA),
		})
		if err != nil {
			t.Fatalf("round %d ExecuteStream() error = %v", round, err)
		}
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				t.Fatalf("round %d chunk error = %v", round, chunk.Err)
			}
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(reused) != 2 || reused[0] || !reused[1] {
		t.Fatalf("GotConn reused = %v, want [false true] (connections = %d)", reused, newConns.Load())
	}
}

type release1ClaudeDialerFunc func(ctx context.Context, network, addr string) (net.Conn, error)

func (f release1ClaudeDialerFunc) Dial(network, addr string) (net.Conn, error) {
	return f(context.Background(), network, addr)
}

func (f release1ClaudeDialerFunc) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return f(ctx, network, addr)
}

var _ proxy.ContextDialer = release1ClaudeDialerFunc(nil)

// Upstream's marker branch still runs on a confirmed body: a commentary block
// becomes text and a signed thinking block reaches upstream byte-identical.
func TestRelease1ClaudeConfirmedWireRestoresCommentaryMarker(t *testing.T) {
	signed := signaturetest.ClaudeCAISv4("summary")
	payload := []byte(`{"model":"claude-opus-5-5","max_tokens":64000,"system":[{"type":"text","text":"You are Claude Code, Anthropic's official CLI for Claude."}],"messages":[{"role":"user","content":[{"type":"text","text":"hello"}]},{"role":"assistant","content":[{"type":"thinking","thinking":"earlier","signature":"` + signed + `"},{"type":"thinking","thinking":"note","signature":"cpa:commentary:v1"},{"type":"text","text":"hi"}]},{"role":"user","content":[{"type":"text","text":"continue"}]}],"metadata":{"user_id":"` + strings.ReplaceAll(release1ClaudeUserID, `"`, `\"`) + `"}}`)
	for _, path := range []string{"Execute", "ExecuteStream", "countTokensUpstream"} {
		t.Run(path, func(t *testing.T) {
			upstream := release1ClaudeWireRequest(t, path, release1AsSentConfig(true), release1ClaudeHeaders(release1ClaudeUA), release1ClaudeHelperPayload(payload, path == "ExecuteStream"), "claude-opus-5-5")
			if got := ojson.GetBytes(upstream.body, "messages.1.content.0").Raw; got != ojson.GetBytes(payload, "messages.1.content.0").Raw {
				t.Fatalf("signed thinking block = %s, want it byte-identical", got)
			}
			if got := ojson.GetBytes(upstream.body, "messages.1.content.1").Raw; got != `{"type":"text","text":"note"}` {
				t.Fatalf("commentary block = %s, want {\"type\":\"text\",\"text\":\"note\"}", got)
			}
		})
	}
}

// Fork: with the as-sent flag on, an unconfirmed client's thinking signature and
// forced tool_choice reach upstream as sent on every send path. With the flag
// off the same requests take upstream's preparation (rows above).
func TestRelease1ClaudeAsSentKeepsClientSignatureAndToolChoice(t *testing.T) {
	unrecognized := signaturetest.ClaudeCAISv4("summary")
	toolPayload := []byte(`{"model":"claude-opus-5-5","max_tokens":64,"tools":[{"name":"x","description":"x","input_schema":{"type":"object","properties":{}}}],"tool_choice":{"type":"tool","name":"x"},"messages":[{"role":"user","content":[{"type":"text","text":"hello"}]}]}`)
	for _, path := range []string{"Execute", "ExecuteStream", "CountTokens"} {
		t.Run("signature/"+path, func(t *testing.T) {
			payload := release1ClaudeThinkingReplayPayload(`{"type":"adaptive"}`, path == "ExecuteStream")
			payload = []byte(strings.Replace(string(payload), preservedThinkingTestSignature, unrecognized, 1))
			upstream := release1ClaudeWireRequest(t, path, release1AsSentConfig(true), release1ClaudeHeaders("curl/8.9.0"), payload, "claude-opus-5-5")
			if !bytes.Equal(upstream.body, payload) {
				t.Fatalf("upstream body = %s, want the client's bytes with its signature %s", upstream.body, payload)
			}
		})
		t.Run("tool_choice/"+path, func(t *testing.T) {
			payload := release1ClaudeHelperPayload(toolPayload, path == "ExecuteStream")
			upstream := release1ClaudeWireRequest(t, path, release1AsSentConfig(true), release1ClaudeHeaders("curl/8.9.0"), payload, "claude-opus-5-5")
			if got := ojson.GetBytes(upstream.body, "tool_choice").Raw; got != `{"type":"tool","name":"x"}` {
				t.Fatalf("tool_choice = %s, want {\"type\":\"tool\",\"name\":\"x\"}: %s", got, upstream.body)
			}
		})
	}
}

// A confirmed helper whose User-Agent carries a client-app field is native, so a
// held session may move it (the confirmer reads detection.Confirmed alone).
func TestRelease1ClaudeConfirmsNativeClaudeCodeForClientAppHelper(t *testing.T) {
	cfg := release1AsSentConfig(true)
	cfg.ClaudeHeaderDefaults.UserAgent = "claude-cli/2.1.311 (external, cli)"
	for _, capture := range []string{"cli_title", "sdk_ts_title"} {
		t.Run(capture, func(t *testing.T) {
			headers, payload := release1ClaudeCaptureRequest(t, capture)
			headers.Set("User-Agent", strings.Replace(headers.Get("User-Agent"), ")", ", client-app/x)", 1))
			if _, detection := detectIncomingClaudeCodeRequest(context.Background(), headers, payload, false, cfg); !detection.Confirmed {
				t.Fatalf("detection = %#v, want a confirmed helper", detection)
			}
			if !NewClaudeExecutor(cfg).ConfirmsNativeClaudeCode(context.Background(), headers, payload) {
				t.Fatal("ConfirmsNativeClaudeCode = false, want true for a confirmed helper")
			}
		})
	}
}

// A measured helper without the OAuth beta, such as the Agent SDK session title
// that reaches the proxy with the proxy's own key, gets it on an OAuth
// credential, as a confirmed main turn does.
func TestClaudeHelperProfileGetsOAuthBetaOnOAuthCredential(t *testing.T) {
	const titleBetas = "interleaved-thinking-2025-05-14,context-management-2025-06-27,structured-outputs-2025-12-15"
	incoming := http.Header{}
	incoming.Set("Anthropic-Beta", titleBetas)
	req := newClaudeHeaderTestRequest(t, nil)
	if errHeaders := applyClaudeHeadersWithNativeProfile(req, claudeOAuthAuthForBetaPolicy(), claudeRaceProbeOAuthKey, false, nil,
		[]byte(`{"model":"claude-haiku-4-5-20251001","tools":[]}`), nil, incoming, true, true); errHeaders != nil {
		t.Fatalf("applyClaudeHeadersWithNativeProfile() error = %v", errHeaders)
	}
	if got, want := req.Header.Get("Anthropic-Beta"), "oauth-2025-04-20,"+titleBetas; got != want {
		t.Fatalf("Anthropic-Beta = %q, want %q", got, want)
	}
}

// Claude Code 2.1.295 sends effort-2025-11-24 with output_config.effort on its
// Haiku 5.5 session title. A confirmed client keeps the beta it sent, although
// the body is a Haiku helper.
func TestClaudeConfirmedClientKeepsItsEffortBeta(t *testing.T) {
	const titleBetas = "interleaved-thinking-2025-05-14,effort-2025-11-24,structured-outputs-2025-12-15"
	incoming := http.Header{}
	incoming.Set("Anthropic-Beta", titleBetas)
	req := newClaudeHeaderTestRequest(t, nil)
	body := []byte(`{"model":"claude-haiku-5-5","system":[{"type":"text","text":"You are naming a coding session."}],` +
		`"output_config":{"effort":"medium","format":{"type":"json_schema","schema":{"type":"object","properties":{"title":{"type":"string"}}}}}}`)
	if errHeaders := applyClaudeHeadersWithNativeProfile(req, &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "fixture-key"}}, "fixture-key",
		false, nil, body, &config.Config{}, incoming, true, true); errHeaders != nil {
		t.Fatalf("applyClaudeHeadersWithNativeProfile() error = %v", errHeaders)
	}
	if got := req.Header.Get("Anthropic-Beta"); got != titleBetas {
		t.Fatalf("Anthropic-Beta = %q, want %q", got, titleBetas)
	}
}

func TestRelease1ClaudeConfirmsNativeClaudeCodeLikeTheRefusal(t *testing.T) {
	cases := []struct {
		name, userAgent string
		empty, want     bool
	}{
		{name: "configured", userAgent: release1ClaudeUA, want: true},
		{name: "newer", userAgent: "claude-cli/2.1.286 (external, cli)", want: true},
		{name: "below-floor", userAgent: "claude-cli/2.1.280 (external, cli)"},
		{name: "vscode", userAgent: "claude-cli/2.1.285 (external, claude-vscode)", want: true},
		{name: "curl", userAgent: "curl/8.9.0"},
		{name: "switch-off", userAgent: "curl/8.9.0"},
		{name: "switch-off-native", userAgent: release1ClaudeUA, want: true},
		{name: "empty-payload", userAgent: release1ClaudeUA, empty: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, ok := any(NewClaudeExecutor(release1ClaudeConfig())).(interface {
				ConfirmsNativeClaudeCode(context.Context, http.Header, []byte) bool
			})
			if !ok {
				t.Fatal("ClaudeExecutor does not implement ConfirmsNativeClaudeCode")
			}
			payload := release1ClaudePayload(`{"type":"ephemeral"}`)
			if tc.empty {
				payload = nil
			}
			if got := e.ConfirmsNativeClaudeCode(context.Background(), release1ClaudeHeaders(tc.userAgent), payload); got != tc.want {
				t.Fatalf("ConfirmsNativeClaudeCode = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRelease1ClaudeConfirmsNativeClaudeCodeWithResolvedHeaders(t *testing.T) {
	cfg := release1ClaudeConfig()
	headers := release1ClaudeHeaders(release1ClaudeUA)
	headers.Del("User-Agent")
	request := &http.Request{Header: http.Header{"User-Agent": []string{release1ClaudeUA}}}
	ctx := context.WithValue(context.Background(), "gin", &gin.Context{Request: request})
	payload := release1ClaudePayload(`{"type":"ephemeral"}`)
	_, detection := detectIncomingClaudeCodeRequest(ctx, headers, payload, false, cfg)
	if !detection.Confirmed {
		t.Fatalf("detection.Confirmed = false, want true with resolved User-Agent")
	}
	if got := NewClaudeExecutor(cfg).ConfirmsNativeClaudeCode(ctx, headers, payload); !got {
		t.Fatalf("ConfirmsNativeClaudeCode = %v, want true with resolved User-Agent", got)
	}
}

func release1ClaudeCaptureRequest(t *testing.T, name string) (http.Header, []byte) {
	t.Helper()
	raw, errRead := os.ReadFile("helps/testdata/" + name + ".json")
	if errRead != nil {
		t.Fatalf("ReadFile() error = %v", errRead)
	}
	var record struct {
		Headers map[string]string `json:"headers"`
		Body    string            `json:"body"`
	}
	if errDecode := json.Unmarshal(raw, &record); errDecode != nil {
		t.Fatalf("Unmarshal() error = %v", errDecode)
	}
	headers := http.Header{}
	for key, value := range record.Headers {
		headers.Set(key, value)
	}
	return headers, []byte(record.Body)
}
