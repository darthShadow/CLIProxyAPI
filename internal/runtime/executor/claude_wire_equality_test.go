package executor

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// The proxy forwards a model request from a real client as that client sent
// it. These tests send each recorded Claude Code request through the real
// executor to a recording upstream, and compare what the upstream received
// with what the client sent, field by field, nested fields included.
//
// The recorder is a loopback TLS server that the executor reaches as
// api.anthropic.com, so the executor takes its first-party branch, the one the
// proxy uses for every real request. Named gaps: the request signing, the gzip
// copy of the body, and the TLS hello run only toward Anthropic's origin and
// are not checked here as protocol behavior. The recorder undoes the gzip
// copy so it can compare the body, and a signing change would show as a body
// diff. Header casing and order on the wire are covered separately by
// claude_executor_wire_casing_test.go (see
// TestApplyClaudeHeaders_WireCasingMatchesRealClient, :103).

// claudeWireEqualityHeaderAllowances names every header the executor may
// change on a confirmed native request, with its source.
//   - Authorization: the proxy replaces the client's credential with the
//     login's (applyClaudeHeaders).
//   - Content-Length and Host: set by the HTTP transport for the new body and
//     target; Go's server reports Host outside the header map.
//   - X-Client-Request-Id: a fresh UUID the proxy adds on the first-party base
//     when the client sent none (claude_executor_request.go:1645-1650; user,
//     2026-12-01, "Keep, allow it").
//   - Anthropic-Beta: oauth-2025-04-20 is inserted when missing, and
//     extended-cache-ttl-2025-04-11 is appended when missing on an OAuth login
//     (withClaudeOAuthCredentialBetas, claude_executor_request.go:740-763;
//     user, 2026-12-01, "Keep all five as allowed (Recommended)").
var claudeWireEqualityHeaderAllowances = map[string]bool{
	"Authorization":       true,
	"Content-Length":      true,
	"Host":                true,
	"Anthropic-Beta":      true,
	"X-Client-Request-Id": true,
}

// claudeWireEqualityControlHeaderAllowances is the as-sent control's list: an
// unconfirmed request is forwarded as sent apart from the credential and the
// transport's own fields. Accept-Encoding is Go's net/http: it adds
// "Accept-Encoding: gzip" when the request sets none (user, 2026-12-01,
// "Keep, transport field").
var claudeWireEqualityControlHeaderAllowances = map[string]bool{
	"Authorization":   true,
	"Content-Length":  true,
	"Host":            true,
	"Accept-Encoding": true,
}

type claudeWireEqualityCase struct {
	name    string
	capture string
	native  bool
}

func splitBetas(value string) []string {
	var parts []string
	for _, part := range strings.Split(value, ",") {
		if part = strings.TrimSpace(part); part != "" {
			parts = append(parts, part)
		}
	}
	return parts
}

// allowedBetaForms returns the two Anthropic-Beta values a native request may
// carry upstream: the client's list with the OAuth beta inserted when missing
// (directly after claude-code-20250219, else first), without and with the
// extended cache TTL beta appended when missing.
func allowedBetaForms(client string) [2]string {
	parts := splitBetas(client)
	seen := map[string]bool{}
	for _, part := range parts {
		seen[part] = true
	}
	if !seen[claudeOAuthBeta] {
		insertAt := 0
		if len(parts) > 0 && parts[0] == claudeCodeBeta {
			insertAt = 1
		}
		parts = append(parts[:insertAt], append([]string{claudeOAuthBeta}, parts[insertAt:]...)...)
	}
	withoutTTL := strings.Join(parts, ",")
	withTTL := withoutTTL
	if !seen[claudeExtendedCacheTTLBeta] {
		withTTL = withoutTTL + "," + claudeExtendedCacheTTLBeta
	}
	return [2]string{withoutTTL, withTTL}
}

func claudeWireFlatten(prefix string, v any, out map[string]string) {
	switch x := v.(type) {
	case map[string]any:
		if len(x) == 0 {
			out[prefix] = "{}"
		}
		for k, child := range x {
			claudeWireFlatten(prefix+"/"+k, child, out)
		}
	case []any:
		if len(x) == 0 {
			out[prefix] = "[]"
		}
		for i, child := range x {
			claudeWireFlatten(prefix+"/"+strconv.Itoa(i), child, out)
		}
	default:
		raw, _ := json.Marshal(x)
		out[prefix] = string(raw)
	}
}

// claudeWireBodyForCompare decodes a request body and, when allowed, removes
// the two fields of metadata.user_id that the proxy sets per login:
// device_id and account_uuid (user_id is a JSON string holding an object).
func claudeWireBodyForCompare(t *testing.T, body []byte, dropLoginIdentity bool) map[string]any {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if !dropLoginIdentity {
		return doc
	}
	metadata, _ := doc["metadata"].(map[string]any)
	userID, _ := metadata["user_id"].(string)
	if userID == "" {
		return doc
	}
	var identity map[string]any
	if err := json.Unmarshal([]byte(userID), &identity); err != nil {
		t.Fatalf("metadata.user_id is not JSON: %v", err)
	}
	delete(identity, "device_id")
	delete(identity, "account_uuid")
	metadata["user_id"] = identity
	return doc
}

func claudeWireBodyDiff(t *testing.T, client, upstream []byte, dropLoginIdentity bool) []string {
	t.Helper()
	want, got := map[string]string{}, map[string]string{}
	claudeWireFlatten("", claudeWireBodyForCompare(t, client, dropLoginIdentity), want)
	claudeWireFlatten("", claudeWireBodyForCompare(t, upstream, dropLoginIdentity), got)
	var diffs []string
	for key, wantValue := range want {
		if gotValue, ok := got[key]; !ok {
			diffs = append(diffs, key+": client "+wantValue+", upstream absent")
		} else if gotValue != wantValue {
			diffs = append(diffs, key+": client "+wantValue+", upstream "+gotValue)
		}
	}
	for key, gotValue := range got {
		if _, ok := want[key]; !ok {
			diffs = append(diffs, key+": client absent, upstream "+gotValue)
		}
	}
	sort.Strings(diffs)
	return diffs
}

func claudeWireHeaderDiff(client, upstream http.Header, allowed map[string]bool) []string {
	var diffs []string
	names := map[string]bool{}
	for name := range client {
		names[name] = true
	}
	for name := range upstream {
		names[name] = true
	}
	for name := range names {
		if allowed[name] {
			continue
		}
		if strings.Join(client.Values(name), ",") != strings.Join(upstream.Values(name), ",") {
			diffs = append(diffs, name+": client "+strconv.Quote(strings.Join(client.Values(name), ","))+
				", upstream "+strconv.Quote(strings.Join(upstream.Values(name), ",")))
		}
	}
	sort.Strings(diffs)
	return diffs
}

func TestClaudeWireEquality(t *testing.T) {
	cases := []claudeWireEqualityCase{
		{name: "main turn (sdk-cli)", capture: "sdk_cli_main_turn", native: true},
		{name: "cli title", capture: "cli_title", native: true},
		{name: "cli web fetch", capture: "cli_web_fetch", native: true},
		{name: "sdk-ts title", capture: "sdk_ts_title", native: true},
		{name: "sdk-ts web fetch", capture: "sdk_ts_web_fetch", native: true},
		{name: "as-sent control", capture: "", native: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := release1AsSentConfig(true)
			cfg.DisableClaudeCloakMode = true // as deployed; see claudeWireOrigin
			var headers http.Header
			var payload []byte
			if tc.capture != "" {
				headers, payload = release1ClaudeCaptureRequest(t, tc.capture)
			} else {
				// An unconfirmed client: not Claude Code, so forwarded as sent.
				headers = release1ClaudeHeaders("curl/8.9.0")
				payload = release1ClaudePayload(`{"type":"ephemeral"}`)
			}

			// The path assertion comes first: a request the proxy does not
			// confirm as native Claude Code takes a different branch.
			if got := NewClaudeExecutor(cfg).ConfirmsNativeClaudeCode(t.Context(), headers, payload); got != tc.native {
				t.Fatalf("ConfirmsNativeClaudeCode = %v, want %v", got, tc.native)
			}

			var request struct {
				Model  string `json:"model"`
				Stream bool   `json:"stream"`
			}
			if err := json.Unmarshal(payload, &request); err != nil {
				t.Fatalf("decode request: %v", err)
			}
			upstream, _ := claudeWireOrigin(t, request.Stream, request.Model, headers, payload)

			allowed := claudeWireEqualityControlHeaderAllowances
			if tc.native {
				allowed = claudeWireEqualityHeaderAllowances
			}
			var diffs []string
			for _, diff := range claudeWireHeaderDiff(headers, upstream.headers, allowed) {
				diffs = append(diffs, "header "+diff)
			}
			if tc.native {
				forms := allowedBetaForms(headers.Get("Anthropic-Beta"))
				if got := upstream.headers.Get("Anthropic-Beta"); got != forms[0] && got != forms[1] {
					diffs = append(diffs, "header Anthropic-Beta: upstream "+strconv.Quote(got)+
						", want "+strconv.Quote(forms[0])+" or "+strconv.Quote(forms[1]))
				}
			}
			for _, diff := range claudeWireBodyDiff(t, payload, upstream.body, tc.native) {
				diffs = append(diffs, "body "+diff)
			}
			if len(diffs) > 0 {
				t.Errorf("upstream request differs from the client request outside the allowed list:\n  %s", strings.Join(diffs, "\n  "))
			}
		})
	}
}

type claudeWireRecording struct {
	mu      sync.Mutex
	hits    int
	body    []byte
	headers http.Header
}

// claudeWireOrigin sends one request through the real executor to a TLS
// recorder that stands in for api.anthropic.com and returns what it saw.
func claudeWireOrigin(t *testing.T, stream bool, model string, headers http.Header, payload []byte) (*claudeWireRecording, string) {
	t.Helper()
	const host = "api.anthropic.com"
	certificate := release1ClaudeLoopbackCertificate(t, host)
	roots := x509.NewCertPool()
	roots.AddCert(certificate.Leaf)

	recording := &claudeWireRecording{}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Header.Get("Content-Encoding") == "gzip" {
			reader, err := gzip.NewReader(bytes.NewReader(body))
			if err == nil {
				body, _ = io.ReadAll(reader)
			}
		}
		recording.mu.Lock()
		recording.hits++
		recording.body = body
		recording.headers = r.Header.Clone()
		recording.headers.Set("Host", r.Host)
		// Named gap: the gzip copy. The body above is already decoded, so its
		// framing header is dropped from the comparison with it.
		recording.headers.Del("Content-Encoding")
		recording.mu.Unlock()
		if stream {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"model\":\"" + model + "\",\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(release1ClaudeOKBody))
	}))
	server.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS13, NextProtos: []string{"http/1.1"}}
	server.StartTLS()
	t.Cleanup(server.Close)

	serverAddr := server.Listener.Addr().String()
	dialer := release1ClaudeDialerFunc(func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, serverAddr)
	})
	transport := helps.NewClaudeCodeRoundTripperForDialerAndRoots(dialer, roots)
	t.Cleanup(transport.CloseIdleConnections)
	ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", http.RoundTripper(transport))

	// Fork: the deployed templates set disable-claude-cloak-mode: true, so the
	// executor under test runs with it (ExplicitNever); cloak mode auto fills in
	// first-party signals that no deployed proxy sends.
	cfg := release1AsSentConfig(true)
	cfg.DisableClaudeCloakMode = true
	executor := NewClaudeExecutor(cfg)
	auth := release1ClaudeOAuthAuth("https://" + host)
	request := cliproxyexecutor.Request{Model: model, Payload: payload}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, OriginalRequest: payload, Headers: headers}
	path := "Execute"
	if stream {
		path = "ExecuteStream"
		result, err := executor.ExecuteStream(ctx, auth, request, opts)
		if err != nil {
			t.Fatalf("ExecuteStream() error = %v", err)
		}
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				t.Fatalf("ExecuteStream() chunk error = %v", chunk.Err)
			}
		}
	} else if _, err := executor.Execute(ctx, auth, request, opts); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	recording.mu.Lock()
	defer recording.mu.Unlock()
	if recording.hits != 1 {
		t.Fatalf("upstream hits = %d, want 1", recording.hits)
	}
	return recording, path
}
