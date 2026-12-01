package executor

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const (
	claudeCompactionSummaryPrompt = "Please provide a concise and comprehensive summary"
	claudeCompactionSummaryText   = "Sealed summary of the build."
)

func TestClaudeExecutor_ReplayedCompactionCapsuleIsExpanded(t *testing.T) {
	capsule, errSeal := helps.SealAntigravityCompaction(claudeCompactionSummaryText, "claude-haiku-4-5-20251001")
	if errSeal != nil {
		t.Fatalf("SealAntigravityCompaction() error = %v", errSeal)
	}

	var seen []byte
	server := httptest.NewServer(claudeCompactionUpstream(t, &seen))
	defer server.Close()

	executor := NewClaudeExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{Attributes: map[string]string{
		"api_key":  "key-compaction",
		"base_url": server.URL,
	}}
	payload := []byte(`{"model":"claude-haiku-4-5-20251001","stream":false,"input":[` +
		`{"type":"compaction","encrypted_content":` + ojson.Get(`{"v":"`+capsule+`"}`, "v").Raw + `},` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"continue"}]}]}`)

	_, errExecute := executor.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "claude-haiku-4-5-20251001",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		ResponseFormat:  sdktranslator.FormatOpenAIResponse,
		OriginalRequest: payload,
	})
	if errExecute != nil {
		t.Fatalf("Execute() error = %v", errExecute)
	}
	if !bytes.Contains(seen, []byte(claudeCompactionSummaryText)) {
		t.Fatalf("replayed compaction summary missing from upstream request: %s", seen)
	}
	if bytes.Contains(seen, []byte(`"type":"compaction"`)) || bytes.Contains(seen, []byte(`"type": "compaction"`)) {
		t.Fatalf("compaction item reached upstream request: %s", seen)
	}
}

// A capsule the proxy did not seal is dropped before translation, not sent to
// Claude. The request carries no compaction_trigger: a trigger gets 501 and
// sends nothing, which compaction_refusal_test.go covers.
func TestClaudeExecutor_ForeignCompactionCapsuleIsDropped(t *testing.T) {
	var seen []byte
	server := httptest.NewServer(claudeCompactionUpstream(t, &seen))
	defer server.Close()

	executor := NewClaudeExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{Attributes: map[string]string{
		"api_key":  "key-compaction",
		"base_url": server.URL,
	}}
	payload := []byte(`{"model":"claude-haiku-4-5-20251001","stream":false,"input":[` +
		`{"type":"compaction","encrypted_content":"gAAAAA-openai-native"},` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"continue"}]}]}`)

	if _, errExecute := executor.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "claude-haiku-4-5-20251001",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		ResponseFormat:  sdktranslator.FormatOpenAIResponse,
		OriginalRequest: payload,
	}); errExecute != nil {
		t.Fatalf("Execute() error = %v", errExecute)
	}
	if len(seen) == 0 {
		t.Fatal("the request never reached the upstream")
	}
	if bytes.Contains(seen, []byte("gAAAAA-openai-native")) {
		t.Fatalf("foreign compaction capsule reached upstream: %s", seen)
	}
}

func TestClaudeExecutor_InvalidCompactionCapsuleReturns400(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("invalid compaction capsule must not reach upstream")
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	executor := NewClaudeExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{Attributes: map[string]string{
		"api_key":  "key-compaction",
		"base_url": server.URL,
	}}
	payload := []byte(`{"model":"claude-haiku-4-5-20251001","stream":false,"input":[` +
		`{"type":"compaction","encrypted_content":"cpa-ag-compact-v1:not-valid-base64"},` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"continue"}]}]}`)

	_, errExecute := executor.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "claude-haiku-4-5-20251001",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		ResponseFormat:  sdktranslator.FormatOpenAIResponse,
		OriginalRequest: payload,
	})
	if errExecute == nil {
		t.Fatal("Execute() error = nil, want 400")
	}
	assertStatusErr(t, errExecute, http.StatusBadRequest)
}

func claudeCompactionUpstream(t *testing.T, seen *[]byte) http.Handler {
	t.Helper()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Errorf("read upstream body: %v", errRead)
			http.Error(w, "read", http.StatusBadRequest)
			return
		}
		*seen = body
		if ojson.GetBytes(body, "stream").Bool() {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(strings.Join([]string{
				`event: message_start`,
				`data: {"type":"message_start","message":{"id":"msg_compact","type":"message","role":"assistant","model":"claude-haiku-4-5-20251001","usage":{"input_tokens":11,"output_tokens":0}}}`,
				`event: content_block_start`,
				`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
				`event: content_block_delta`,
				`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Let me examine the current build status."}}`,
				`event: content_block_stop`,
				`data: {"type":"content_block_stop","index":0}`,
				`event: message_delta`,
				`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":7}}`,
				`event: message_stop`,
				`data: {"type":"message_stop"}`,
				``,
			}, "\n")))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg_compact","type":"message","role":"assistant","model":"claude-haiku-4-5-20251001","content":[{"type":"text","text":"Sealed summary of the build."}],"stop_reason":"end_turn","usage":{"input_tokens":11,"output_tokens":7}}`))
	})
}
