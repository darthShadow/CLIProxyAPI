package helps

import (
	"encoding/json"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// admissionTestConfig floors admission at 2.1.311 and names sdk-py and the two
// custom entrypoint labels native, as the deploy files do.
func admissionTestConfig() *config.Config {
	return &config.Config{ClaudeHeaderDefaults: config.ClaudeHeaderDefaults{
		UserAgent:         "claude-cli/2.1.311 (external, cli)",
		NativeEntrypoints: []string{"sdk-py", "t3-code", "shadow-code"},
	}}
}

// The captures are the relay records of Claude Code 2.1.311 helper requests
// from before admission, so their status is the refusal; the tests read only
// their headers and body.
var admissionCaptures = []string{"sdk_ts_title", "cli_title", "sdk_ts_web_fetch", "cli_web_fetch"}

func loadAdmissionCapture(t *testing.T, name string) (http.Header, string) {
	t.Helper()
	raw, errRead := os.ReadFile("testdata/" + name + ".json")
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
	return headers, record.Body
}

func admissionSetBody(t *testing.T, body, path string, value any) string {
	t.Helper()
	edited, errSet := ojson.Set(body, path, value)
	if errSet != nil {
		t.Fatalf("Set(%q) error = %v", path, errSet)
	}
	return edited
}

// admissionUserID rebuilds metadata.user_id from the capture's own device and
// session with the given layout (one %s for device_id, one for session_id).
func admissionUserID(t *testing.T, body, layout string) string {
	t.Helper()
	inner := ojson.Parse(ojson.Get(body, "metadata.user_id").String())
	device, session := inner.Get("device_id").String(), inner.Get("session_id").String()
	if device == "" || session == "" {
		t.Fatalf("capture user_id lacks device_id or session_id")
	}
	return strings.NewReplacer("DEVICE", device, "SESSION", session).Replace(layout)
}

type admissionRow struct {
	name     string
	edit     func(t *testing.T, headers http.Header, body string) string
	rejected bool // a failed rule: neither Confirmed nor HelperProfile; false means admitted
}

func admissionHeaderEdit(edit func(http.Header)) func(*testing.T, http.Header, string) string {
	return func(_ *testing.T, headers http.Header, body string) string {
		edit(headers)
		return body
	}
}

func admissionBodyEdit(path string, value any) func(*testing.T, http.Header, string) string {
	return func(t *testing.T, _ http.Header, body string) string { return admissionSetBody(t, body, path, value) }
}

func runAdmissionRows(t *testing.T, captures []string, rows []admissionRow) {
	t.Helper()
	for _, capture := range captures {
		for _, row := range rows {
			t.Run(capture+"/"+row.name, func(t *testing.T) {
				headers, body := loadAdmissionCapture(t, capture)
				if row.edit != nil {
					body = row.edit(t, headers, body)
				}
				detection := DetectClaudeCodeRequest(headers, []byte(body), false, admissionTestConfig())
				if detection.Confirmed != !row.rejected || detection.HelperProfile != !row.rejected {
					t.Fatalf("Confirmed = %t, HelperProfile = %t, want both %t; detection = %#v", detection.Confirmed, detection.HelperProfile, !row.rejected, detection)
				}
			})
		}
	}
}

// Design test 1: the floor is a full semantic-version comparison.
func TestClaudeAdmissionFloorIsFullSemver(t *testing.T) {
	payload := claudeCodeDetectionPayload(validClaudeCodeMetadataUserID)
	for _, test := range []struct {
		name      string
		version   string
		wantAdmit bool
	}{
		{name: "same patch", version: "2.1.311", wantAdmit: true},
		{name: "newer patch", version: "2.1.322", wantAdmit: true},
		{name: "newer minor", version: "2.2.0", wantAdmit: true},
		{name: "newer major", version: "3.0.0", wantAdmit: true},
		{name: "older patch", version: "2.1.310"},
		{name: "older minor", version: "2.0.999"},
	} {
		t.Run(test.name, func(t *testing.T) {
			headers := confirmedClaudeCodeHeaders()
			headers.Set("User-Agent", "claude-cli/"+test.version+" (external, cli)")
			detection := DetectClaudeCodeRequest(headers, payload, false, admissionTestConfig())
			if detection.Confirmed != test.wantAdmit {
				t.Fatalf("Confirmed = %t, want %t", detection.Confirmed, test.wantAdmit)
			}
		})
	}
}

func TestDetectClaudeCodeRequestAdmitsCronWorkload(t *testing.T) {
	payload := claudeCodeDetectionPayload(validClaudeCodeMetadataUserID)
	for _, test := range []struct {
		name      string
		userAgent string
	}{
		{name: "cli cron", userAgent: "claude-cli/2.1.311 (external, cli, workload/cron)"},
		// The upstream parser accepts any extension field, so another workload is admitted.
		{name: "other workload", userAgent: "claude-cli/2.1.311 (external, cli, workload/batch)"},
		{name: "cron then client-app", userAgent: "claude-cli/2.1.311 (external, cli, workload/cron, client-app/x/1.0)"},
		{name: "sdk-py cron", userAgent: "claude-cli/2.1.311 (external, sdk-py, agent-sdk/0.1.0, workload/cron)"},
		{name: "sdk-ts cron", userAgent: "claude-cli/2.1.311 (external, sdk-ts, agent-sdk/0.3.290, workload/cron)"},
	} {
		t.Run(test.name, func(t *testing.T) {
			headers := confirmedClaudeCodeHeaders()
			headers.Set("User-Agent", test.userAgent)
			detection := DetectClaudeCodeRequest(headers, payload, false, admissionTestConfig())
			if !detection.Confirmed {
				t.Fatalf("Confirmed = false, want true: %#v", detection)
			}
		})
	}
}

// Design tests 2 and 3: the captures pass as captured, with a beta added or
// removed, and with the list reversed.
func TestClaudeAdmissionEnvelopeAdmitsCapturesAndBetaVariants(t *testing.T) {
	betaEdit := func(change func([]string) []string) func(*testing.T, http.Header, string) string {
		return admissionHeaderEdit(func(headers http.Header) {
			headers.Set("Anthropic-Beta", strings.Join(change(strings.Split(headers.Get("Anthropic-Beta"), ",")), ","))
		})
	}
	runAdmissionRows(t, admissionCaptures, []admissionRow{
		{name: "captured"},
		{name: "beta added", edit: betaEdit(func(betas []string) []string { return append(betas, "dangerous-tool-use-2026-09-03") })},
		{name: "beta removed", edit: betaEdit(func(betas []string) []string { return betas[:len(betas)-1] })},
		{name: "list reversed", edit: betaEdit(func(betas []string) []string {
			for i, j := 0, len(betas)-1; i < j; i, j = i+1, j-1 {
				betas[i], betas[j] = betas[j], betas[i]
			}
			return betas
		})},
	})
}

// Design test 4: the session binding reads user_id by field.
func TestClaudeAdmissionEnvelopeSessionBinding(t *testing.T) {
	userID := func(layout string) func(*testing.T, http.Header, string) string {
		return func(t *testing.T, _ http.Header, body string) string {
			return admissionSetBody(t, body, "metadata.user_id", admissionUserID(t, body, layout))
		}
	}
	runAdmissionRows(t, admissionCaptures, []admissionRow{
		{name: "keys reordered", edit: userID(`{"session_id":"SESSION","account_uuid":"","device_id":"DEVICE"}`)},
		{name: "parent_session_id", edit: userID(`{"device_id":"DEVICE","account_uuid":"","session_id":"SESSION","parent_session_id":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"}`)},
		{name: "unknown extra key", edit: userID(`{"device_id":"DEVICE","account_uuid":"","session_id":"SESSION","fixture_extra":"x"}`)},
		{name: "account_uuid absent", edit: userID(`{"device_id":"DEVICE","session_id":"SESSION"}`)},
		{name: "session header differs", edit: admissionHeaderEdit(func(headers http.Header) {
			headers.Set("X-Claude-Code-Session-Id", "99999999-2222-4333-8444-555555555555")
		}), rejected: true},
		{name: "session header absent", edit: admissionHeaderEdit(func(headers http.Header) { headers.Del("X-Claude-Code-Session-Id") }), rejected: true},
	})
}

// Design test 7: the transport rules are presence or pattern checks.
func TestClaudeAdmissionEnvelopeTransport(t *testing.T) {
	rows := []admissionRow{
		{name: "retry count 1", edit: admissionHeaderEdit(func(headers http.Header) { headers.Set("X-Stainless-Retry-Count", "1") })},
		{name: "timeout 300", edit: admissionHeaderEdit(func(headers http.Header) { headers.Set("X-Stainless-Timeout", "300") })},
		{name: "python lang", edit: admissionHeaderEdit(func(headers http.Header) { headers.Set("X-Stainless-Lang", "python") }), rejected: true},
		{name: "bun runtime", edit: admissionHeaderEdit(func(headers http.Header) { headers.Set("X-Stainless-Runtime", "bun") }), rejected: true},
		{name: "text content type", edit: admissionHeaderEdit(func(headers http.Header) { headers.Set("Content-Type", "text/plain") }), rejected: true},
		{name: "package version shape", edit: admissionHeaderEdit(func(headers http.Header) { headers.Set("X-Stainless-Package-Version", "latest") }), rejected: true},
		{name: "runtime version shape", edit: admissionHeaderEdit(func(headers http.Header) { headers.Set("X-Stainless-Runtime-Version", "26.12.1") }), rejected: true},
	}
	for _, name := range []string{
		"Anthropic-Version", "Anthropic-Dangerous-Direct-Browser-Access", "X-Stainless-OS",
		"X-Stainless-Arch", "X-Stainless-Retry-Count", "X-Stainless-Timeout",
	} {
		rows = append(rows, admissionRow{
			name:     name + " absent",
			edit:     admissionHeaderEdit(func(headers http.Header) { headers.Del(name) }),
			rejected: true,
		})
	}
	runAdmissionRows(t, admissionCaptures, rows)
}

// Design test 5 with rev Q1 = A: only block 0 carries the identity.
func TestClaudeAdmissionEnvelopeIdentity(t *testing.T) {
	const billing = "x-anthropic-billing-header: cc_version=2.1.311.abc; cc_entrypoint=cli; cch=00000;"
	runAdmissionRows(t, admissionCaptures, []admissionRow{
		{name: "betas empty", edit: admissionHeaderEdit(func(headers http.Header) { headers.Set("Anthropic-Beta", "") }), rejected: true},
		{name: "custom system prompt", edit: admissionBodyEdit("system.0.text", "Answer in one word."), rejected: true},
		{name: "billing alone", edit: func(t *testing.T, _ http.Header, body string) string {
			return admissionSetBody(t, body, "system", []map[string]string{{"type": "text", "text": billing}})
		}, rejected: true},
		{name: "billing then identity", edit: func(t *testing.T, _ http.Header, body string) string {
			// A billing-bearing Haiku 5.5 helper keeps upstream's measured route,
			// which admits this shape (ADR 0001); a non-Haiku model leaves only the
			// envelope rule, which rejects identity after a billing block.
			body = admissionSetBody(t, body, "model", "claude-opus-5-5")
			return admissionSetBody(t, body, "system", []map[string]string{
				{"type": "text", "text": billing},
				{"type": "text", "text": "You are Claude Code, Anthropic's official CLI for Claude."},
			})
		}, rejected: true},
		{name: "system is a string", edit: admissionBodyEdit("system", "You are Claude Code, Anthropic's official CLI for Claude."), rejected: true},
	})
}

// Design test 6: the system-less probe passes on the session, transport, and
// beta rules plus its own body shape.
func TestClaudeAdmissionEnvelopeProbe(t *testing.T) {
	probe := func(maxTokens int, extra string) func(*testing.T, http.Header, string) string {
		return func(t *testing.T, _ http.Header, body string) string {
			userID := ojson.Get(body, "metadata.user_id").String()
			encoded, _ := json.Marshal(userID)
			return `{"model":"claude-opus-5-5","max_tokens":` + strconv.Itoa(maxTokens) + `,"messages":[{"role":"user","content":"hi"}],"metadata":{"user_id":` + string(encoded) + `}` + extra + `}`
		}
	}
	runAdmissionRows(t, []string{"sdk_ts_web_fetch"}, []admissionRow{
		{name: "probe", edit: probe(1, "")},
		{name: "probe max_tokens 2", edit: probe(2, ""), rejected: true},
		{name: "probe with tools", edit: probe(1, `,"tools":[{"name":"x"}]`), rejected: true},
		{name: "probe with system", edit: probe(1, `,"system":"x"`), rejected: true},
	})
}

// Design tests 8 and 9: an sdk-py helper and a cli-bg main turn are admitted.
func TestClaudeAdmissionSDKPyHelperAndBackgroundSession(t *testing.T) {
	runAdmissionRows(t, []string{"sdk_ts_title"}, []admissionRow{
		{name: "sdk-py title helper", edit: admissionHeaderEdit(func(headers http.Header) {
			headers.Set("User-Agent", strings.Replace(headers.Get("User-Agent"), "sdk-ts", "sdk-py", 1))
		})},
	})
	headers := confirmedClaudeCodeHeaders()
	headers.Set("X-App", "cli-bg")
	detection := DetectClaudeCodeRequest(headers, claudeCodeDetectionPayload(validClaudeCodeMetadataUserID), false, admissionTestConfig())
	if !detection.Confirmed {
		t.Fatalf("cli-bg main turn: detection = %#v, want admitted", detection)
	}
}

// A custom CLAUDE_CODE_ENTRYPOINT label that native-entrypoints lists passes the
// same envelope as the stock labels, with an extra beta too (design test 3).
func TestClaudeAdmissionCustomLabelHelpers(t *testing.T) {
	label := func(name string, extraBeta bool) admissionRow {
		return admissionRow{name: name, edit: admissionHeaderEdit(func(headers http.Header) {
			ua := headers.Get("User-Agent")
			start := strings.Index(ua, "(external, ") + len("(external, ")
			end := start + strings.IndexAny(ua[start:], ",)")
			headers.Set("User-Agent", ua[:start]+name+ua[end:])
			if extraBeta {
				headers.Set("Anthropic-Beta", headers.Get("Anthropic-Beta")+",dangerous-tool-use-2026-09-03")
			}
		})}
	}
	runAdmissionRows(t, admissionCaptures, []admissionRow{
		label("shadow-code", false),
		label("t3-code", false),
		label("t3-code", true),
	})
}

// The T3 WebFetch helper as the live proxy saw it: the sdk-ts web-fetch capture
// with the live User-Agent and beta list, and no tools. It stays confirmed
// native through the envelope, whatever the as-sent flag says.
func TestClaudeLiveT3WebFetchHelperIsConfirmed(t *testing.T) {
	headers, body := loadAdmissionCapture(t, "sdk_ts_web_fetch")
	headers.Set("User-Agent", "claude-cli/2.1.311 (external, t3-code, agent-sdk/0.3.321)")
	headers.Set("Anthropic-Beta", "interleaved-thinking-2025-05-14,context-management-2025-06-27,per-turn-control-2026-07-01,mid-conversation-tool-changes-2026-07-01,effort-2025-11-24,dangerous-tool-use-2026-09-03")
	payload, errDelete := ojson.DeleteBytes([]byte(body), "tools")
	if errDelete != nil {
		t.Fatalf("DeleteBytes(tools) error = %v", errDelete)
	}
	detection := DetectClaudeCodeRequest(headers, payload, false, admissionTestConfig())
	if !detection.Confirmed || !detection.HelperProfile {
		t.Fatalf("detection = %#v, want a confirmed helper", detection)
	}
}
