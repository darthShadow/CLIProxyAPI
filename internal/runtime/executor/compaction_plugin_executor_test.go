package executor

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestClaudeExecutor_CompactionPluginPromptOverrideSealAndReplay(t *testing.T) {
	var seen []byte
	var upstreamCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Errorf("read body: %v", errRead)
		}
		seen = append([]byte(nil), body...)
		if ojson.GetBytes(body, "stream").Bool() {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(strings.Join([]string{
				`event: message_start`,
				`data: {"type":"message_start","message":{"id":"msg_2","type":"message","role":"assistant","model":"claude-haiku-4-5-20251001","usage":{"input_tokens":15,"output_tokens":0}}}`,
				`event: content_block_start`,
				`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
				`event: content_block_delta`,
				`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Continuing after replay."}}`,
				`event: content_block_stop`,
				`data: {"type":"content_block_stop","index":0}`,
				`event: message_delta`,
				`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":8}}`,
				`event: message_stop`,
				`data: {"type":"message_stop"}`,
				``,
			}, "\n")))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-haiku-4-5-20251001","content":[{"type":"text","text":"Plugin-prompted summary."}],"stop_reason":"end_turn","usage":{"input_tokens":50,"output_tokens":20}}`))
	}))
	defer server.Close()

	exec := NewClaudeExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{Attributes: map[string]string{
		"api_key":  "key-compaction",
		"base_url": server.URL,
	}}
	customPrompt := `Summarize file edits and "exact" test failures.`
	hooks := &cliproxyexecutor.CompactionHooks{
		Compact: func(_ context.Context, req cliproxyexecutor.CompactionHookRequest) cliproxyexecutor.CompactionHookResponse {
			if req.Alt != "responses/compact" || req.Provider != "claude" {
				t.Errorf("unexpected Compact req: %+v", req)
			}
			return cliproxyexecutor.CompactionHookResponse{
				Handled:       true,
				SummaryPrompt: customPrompt,
				Headers:       http.Header{"X-Compaction-Mode": []string{"override"}},
			}
		},
		Seal: func(_ context.Context, req cliproxyexecutor.CompactionSealHookRequest) cliproxyexecutor.CompactionSealHookResponse {
			if req.Summary != "Plugin-prompted summary." {
				t.Errorf("Seal summary = %q, want Plugin-prompted summary.", req.Summary)
			}
			return cliproxyexecutor.CompactionSealHookResponse{
				Handled:          true,
				EncryptedContent: "plugin-sealed-v1:claude-1",
				ItemID:           "cmp_plugin_claude_1",
				ResponseID:       "resp_plugin_claude_1",
			}
		},
		Expand: func(_ context.Context, req cliproxyexecutor.CompactionExpandHookRequest) cliproxyexecutor.CompactionExpandHookResponse {
			if req.EncryptedContent == "plugin-sealed-v1:claude-1" {
				return cliproxyexecutor.CompactionExpandHookResponse{
					Handled: true,
					Summary: "Recovered plugin summary for Claude replay.",
				}
			}
			return cliproxyexecutor.CompactionExpandHookResponse{}
		},
	}

	// Follow-up turn replaying the plugin capsule must expand it before calling Claude upstream.
	replayPayload := []byte(`{"model":"claude-haiku-4-5-20251001","input":[{"type":"compaction","id":"cmp_plugin_claude_1","encrypted_content":"plugin-sealed-v1:claude-1"},{"type":"message","role":"user","content":[{"type":"input_text","text":"Continue"}]}]}`)
	_, errReplay := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "claude-haiku-4-5-20251001",
		Payload: replayPayload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		ResponseFormat:  sdktranslator.FormatOpenAIResponse,
		OriginalRequest: replayPayload,
		CompactionHooks: hooks,
	})
	if errReplay != nil {
		t.Fatalf("replay Execute() error = %v", errReplay)
	}
	if !strings.Contains(string(seen), "Recovered plugin summary for Claude replay.") {
		t.Fatalf("replay upstream payload did not contain expanded plugin summary: %s", string(seen))
	}
}

func TestCodexExecutor_NativeCompactPassthroughUntouchedAndCompatPluginTakeover(t *testing.T) {
	var seenPath string
	var seenBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenPath = r.URL.Path
		body, _ := io.ReadAll(r.Body)
		seenBody = append([]byte(nil), body...)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp_native_1","object":"response.compaction","output":[{"type":"compaction","id":"cmp_native_1","encrypted_content":"openai-native-capsule"}]}`))
	}))
	defer server.Close()

	exec := NewCodexExecutor(&config.Config{
		CodexKey: []config.CodexKey{{
			APIKey:  "codex-key",
			BaseURL: server.URL,
			Models:  []config.CodexModel{{Name: "deepseek-v4.1-flash", IsCompat: true}},
		}},
	})
	auth := &cliproxyauth.Auth{
		Provider: "codex",
		Attributes: map[string]string{
			"api_key":  "codex-key",
			"base_url": server.URL,
		},
	}

	compactHookCalled := false
	hooks := &cliproxyexecutor.CompactionHooks{
		Compact: func(_ context.Context, _ cliproxyexecutor.CompactionHookRequest) cliproxyexecutor.CompactionHookResponse {
			compactHookCalled = true
			return cliproxyexecutor.CompactionHookResponse{
				Handled:          true,
				EncryptedContent: "plugin-compat-capsule",
				ItemID:           "cmp_compat_plugin_1",
			}
		},
		Expand: func(_ context.Context, req cliproxyexecutor.CompactionExpandHookRequest) cliproxyexecutor.CompactionExpandHookResponse {
			if req.EncryptedContent == "plugin-compat-capsule" {
				return cliproxyexecutor.CompactionExpandHookResponse{
					Handled: true,
					Summary: "Plugin summary carried into native Codex compact",
				}
			}
			return cliproxyexecutor.CompactionExpandHookResponse{}
		},
	}

	// 1. Native /responses/compact passthrough MUST NOT invoke plugin Compact hook,
	//    MUST still forward to /responses/compact, MUST expand plugin capsules,
	//    and MUST preserve unrecognized native OpenAI capsules intact.
	nativePayload := []byte(`{"model":"gpt-5.4","input":[{"type":"compaction","id":"cmp_compat_plugin_1","encrypted_content":"plugin-compat-capsule"},{"type":"compaction","id":"cmp_openai_1","encrypted_content":"openai-native-prev"},{"type":"message","role":"user","content":"continue"}]}`)
	resp, errNative := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "gpt-5.4",
		Payload: nativePayload,
	}, cliproxyexecutor.Options{
		Alt:             "responses/compact",
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		ResponseFormat:  sdktranslator.FormatOpenAIResponse,
		OriginalRequest: nativePayload,
		CompactionHooks: hooks,
	})
	if errNative != nil {
		t.Fatalf("native Execute(responses/compact) error = %v", errNative)
	}
	if compactHookCalled {
		t.Fatal("plugin Compact hook was called on native Codex /responses/compact passthrough")
	}
	if seenPath != "/responses/compact" {
		t.Fatalf("upstream path = %q, want /responses/compact", seenPath)
	}
	if !strings.Contains(string(seenBody), "Plugin summary carried into native Codex compact") {
		t.Fatalf("native /responses/compact did not expand plugin capsule: %s", string(seenBody))
	}
	if !strings.Contains(string(seenBody), "openai-native-prev") {
		t.Fatalf("native /responses/compact dropped native OpenAI capsule: %s", string(seenBody))
	}
	if ojson.GetBytesNoCopy(resp.Payload, "output.0.encrypted_content").String() != "openai-native-capsule" {
		t.Fatalf("native response payload = %s", string(resp.Payload))
	}

}

func TestKimiAndMetaAndOpenAICompat_PluginCompactionOptInAndPassthrough(t *testing.T) {
	payload := []byte(`{"model":"kimi-k3","input":[{"type":"message","role":"user","content":"hello"}]}`)

	// Kimi /responses/compact without plugin -> still 501.
	kimiExec := NewKimiExecutor(&config.Config{})
	_, errKimiDefault := kimiExec.Execute(context.Background(), &cliproxyauth.Auth{}, cliproxyexecutor.Request{
		Model:   "kimi-k3",
		Payload: payload,
	}, cliproxyexecutor.Options{
		Alt:          "responses/compact",
		SourceFormat: sdktranslator.FormatOpenAIResponse,
	})
	var statusHolder interface{ StatusCode() int }
	if !errors.As(errKimiDefault, &statusHolder) || statusHolder.StatusCode() != http.StatusNotImplemented {
		t.Fatalf("Kimi default /responses/compact err = %v, want 501", errKimiDefault)
	}

	// Meta /responses/compact with plugin takeover -> succeeds cleanly; unhandled -> still 501.
	metaExec := NewMetaExecutor(&config.Config{})
	_, errMetaUnhandled := metaExec.Execute(context.Background(), &cliproxyauth.Auth{}, cliproxyexecutor.Request{
		Model:   "muse-spark-1.2",
		Payload: payload,
	}, cliproxyexecutor.Options{
		Alt:          "responses/compact",
		SourceFormat: sdktranslator.FormatOpenAIResponse,
		CompactionHooks: &cliproxyexecutor.CompactionHooks{
			Compact: func(_ context.Context, _ cliproxyexecutor.CompactionHookRequest) cliproxyexecutor.CompactionHookResponse {
				return cliproxyexecutor.CompactionHookResponse{Handled: false}
			},
		},
	})
	if !errors.As(errMetaUnhandled, &statusHolder) || statusHolder.StatusCode() != http.StatusNotImplemented {
		t.Fatalf("Meta unhandled /responses/compact err = %v, want 501", errMetaUnhandled)
	}

}

func TestXAIExecutor_ExpandsPluginCapsulePreservesNativeCapsuleAndCompactPassthrough(t *testing.T) {
	var capturedCompactBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Errorf("read xai body: %v", errRead)
		}
		capturedCompactBody = append([]byte(nil), body...)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp_xai_compact","object":"response.compaction","output":[{"type":"compaction","id":"cmp_xai_out","encrypted_content":"xai-out"}]}`))
	}))
	defer server.Close()

	exec := NewXAIExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		ID:       "xai-f3-auth",
		Provider: "xai",
		Attributes: map[string]string{
			"base_url": server.URL,
			"api_key":  "xai-key",
		},
	}

	nativeCapsule := testValidGrokEncryptedContentForSeed(41)
	payload := []byte(`{"model":"grok-4.3","input":[{"type":"compaction","id":"cmp_plugin_xai","encrypted_content":"plugin-v1:xai-state"},{"type":"compaction","id":"cmp_native_xai","encrypted_content":""},{"type":"message","role":"user","content":[{"type":"input_text","text":"next"}]}]}`)
	payload, _ = ojson.SetBytes(payload, "input.1.encrypted_content", nativeCapsule)

	var compactCalls, expandCalls atomic.Int32
	hooks := &cliproxyexecutor.CompactionHooks{
		Compact: func(_ context.Context, _ cliproxyexecutor.CompactionHookRequest) cliproxyexecutor.CompactionHookResponse {
			compactCalls.Add(1)
			return cliproxyexecutor.CompactionHookResponse{Handled: true, Summary: "should-not-run"}
		},
		Expand: func(_ context.Context, req cliproxyexecutor.CompactionExpandHookRequest) cliproxyexecutor.CompactionExpandHookResponse {
			expandCalls.Add(1)
			if req.EncryptedContent == "plugin-v1:xai-state" {
				return cliproxyexecutor.CompactionExpandHookResponse{
					Handled: true,
					Summary: "expanded plugin summary for xai",
				}
			}
			return cliproxyexecutor.CompactionExpandHookResponse{Handled: false}
		},
	}

	// 1. Native /responses/compact passthrough expands plugin capsule, preserves native Grok capsule, and does NOT call plugin Compact.
	_, errCompact := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "grok-4.3",
		Payload: payload,
	}, cliproxyexecutor.Options{
		Alt:             "responses/compact",
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		OriginalRequest: payload,
		CompactionHooks: hooks,
	})
	if errCompact != nil {
		t.Fatalf("XAI Execute(/responses/compact) error = %v", errCompact)
	}
	if compactCalls.Load() != 0 {
		t.Fatalf("XAI native /responses/compact called plugin Compact %d times, want 0", compactCalls.Load())
	}
	if expandCalls.Load() == 0 {
		t.Fatal("XAI did not call plugin Expand")
	}
	compactInputs := ojson.GetBytesNoCopy(capturedCompactBody, "input").Array()
	if len(compactInputs) != 3 {
		t.Fatalf("XAI upstream compact input len = %d, want 3: %s", len(compactInputs), string(capturedCompactBody))
	}
	if compactInputs[0].Get("type").String() != "message" || !strings.Contains(compactInputs[0].Get("content.0.text").String(), "expanded plugin summary for xai") {
		t.Fatalf("input[0] was not expanded plugin summary: %s", compactInputs[0].Raw)
	}
	if compactInputs[1].Get("type").String() != "compaction" || compactInputs[1].Get("encrypted_content").String() != nativeCapsule {
		t.Fatalf("input[1] native Grok compaction item was altered or dropped: %s", compactInputs[1].Raw)
	}

	// 2. Normal XAI Responses preparation also expands plugin capsule and preserves native Grok capsule.
	prepared, errPrep := exec.prepareResponsesRequest(context.Background(), cliproxyexecutor.Request{
		Model:   "grok-4.3",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		OriginalRequest: payload,
		CompactionHooks: hooks,
	}, false)
	if errPrep != nil {
		t.Fatalf("XAI prepareResponsesRequest error = %v", errPrep)
	}
	prepInputs := ojson.GetBytesNoCopy(prepared.body, "input").Array()
	if len(prepInputs) != 3 ||
		!strings.Contains(prepInputs[0].Get("content.0.text").String(), "expanded plugin summary for xai") ||
		prepInputs[1].Get("encrypted_content").String() != nativeCapsule {
		t.Fatalf("XAI prepared input = %s", string(prepared.body))
	}

	// 3. Expand rejection returns plugin status code cleanly.
	_, errRejected := exec.prepareResponsesRequest(context.Background(), cliproxyexecutor.Request{
		Model:   "grok-4.3",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatOpenAIResponse,
		CompactionHooks: &cliproxyexecutor.CompactionHooks{
			Expand: func(_ context.Context, req cliproxyexecutor.CompactionExpandHookRequest) cliproxyexecutor.CompactionExpandHookResponse {
				if req.EncryptedContent == "plugin-v1:xai-state" {
					return cliproxyexecutor.CompactionExpandHookResponse{
						Handled:          true,
						Reject:           true,
						RejectStatusCode: http.StatusUnprocessableEntity,
						RejectMessage:    "expired xai plugin capsule",
					}
				}
				return cliproxyexecutor.CompactionExpandHookResponse{}
			},
		},
	}, false)
	var statusHolder interface{ StatusCode() int }
	if !errors.As(errRejected, &statusHolder) || statusHolder.StatusCode() != http.StatusUnprocessableEntity {
		t.Fatalf("XAI Expand reject err = %v, want 422", errRejected)
	}
}

func TestCodexWebsocketsDuplex_ExpandRejectionEmitsPerTurnErrorAndKeepsConnectionOpen(t *testing.T) {
	allowTurn2Complete := make(chan struct{})
	var turn2Closed atomic.Bool
	closeTurn2 := func() {
		if turn2Closed.CompareAndSwap(false, true) {
			close(allowTurn2Complete)
		}
	}
	var handlerStarted atomic.Bool
	serverDone := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handlerStarted.Store(true)
		defer close(serverDone)
		conn, errUpgrade := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if errUpgrade != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
		// Turn 1: initial healthy create to establish the duplex connection.
		_, first, errRead := conn.ReadMessage()
		if errRead != nil {
			return
		}
		if ojson.GetBytes(first, "type").String() != "response.create" {
			return
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"r_init","output":[]}}`))
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"r_init","output":[]}}`))

		// Turn 3 (after rejected Turn 2 response.create was handled locally without touching upstream):
		_, second, errRead2 := conn.ReadMessage()
		if errRead2 != nil {
			return
		}
		if ojson.GetBytes(second, "type").String() != "response.create" {
			return
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"r_after_reject","output":[]}}`))
		<-allowTurn2Complete
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"r_after_reject","output":[]}}`))
		_, _, _ = conn.ReadMessage()
	}))

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	input := make(chan cliproxyexecutor.WebsocketInput, 8)
	var inputClosed atomic.Bool
	closeInput := func() {
		if inputClosed.CompareAndSwap(false, true) {
			close(input)
		}
	}
	t.Cleanup(func() {
		// Release any blocked server wait first, cancel context, close input, then shut down server with a bounded wait.
		closeTurn2()
		cancel()
		closeInput()
		server.CloseClientConnections()
		server.Close()
		if handlerStarted.Load() {
			select {
			case <-serverDone:
			case <-time.After(2 * time.Second):
			}
		}
	})
	ctx = cliproxyexecutor.WithWebsocketInput(cliproxyexecutor.WithDownstreamWebsocket(ctx), input)

	exec := NewCodexWebsocketsExecutor(&config.Config{Codex: config.CodexConfig{ResponseSteering: true}})
	exec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
	auth := &cliproxyauth.Auth{
		ID:       "codex-duplex-f4-auth",
		Provider: "codex",
		Attributes: map[string]string{
			"api_key":    "test-key",
			"base_url":   server.URL,
			"websockets": "true",
		},
	}
	req := cliproxyexecutor.Request{
		Model:   "gpt-6-astra",
		Payload: []byte(`{"model":"gpt-6-astra","input":[],"instructions":"base"}`),
	}
	opts := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FromString("codex"),
		Metadata:     map[string]any{cliproxyexecutor.ExecutionSessionMetadataKey: "duplex-f4-session"},
		CompactionHooks: &cliproxyexecutor.CompactionHooks{
			Expand: func(_ context.Context, expandReq cliproxyexecutor.CompactionExpandHookRequest) cliproxyexecutor.CompactionExpandHookResponse {
				if expandReq.EncryptedContent == "bad-capsule-f4" {
					return cliproxyexecutor.CompactionExpandHookResponse{
						Handled:          true,
						Reject:           true,
						RejectStatusCode: http.StatusUnprocessableEntity,
						RejectMessage:    "bad capsule f4",
					}
				}
				return cliproxyexecutor.CompactionExpandHookResponse{}
			},
		},
	}
	result, errStream := exec.ExecuteStream(ctx, auth, req, opts)
	if errStream != nil {
		t.Fatalf("ExecuteStream() error = %v", errStream)
	}

	readEvent := func() []byte {
		t.Helper()
		select {
		case chunk, ok := <-result.Chunks:
			if !ok {
				t.Fatal("duplex stream closed unexpectedly")
			}
			if chunk.Err != nil {
				t.Fatalf("duplex stream emitted fatal chunk.Err: %v", chunk.Err)
			}
			return chunk.Payload
		case <-ctx.Done():
			t.Fatal("timed out waiting for duplex event")
			return nil
		}
	}
	waitEventType := func(wantType string) []byte {
		t.Helper()
		for {
			evt := readEvent()
			if ojson.GetBytes(evt, "type").String() == wantType {
				return evt
			}
		}
	}

	// Wait for initial turn to complete.
	waitEventType("response.completed")

	// Send subsequent response.create carrying a rejected plugin capsule.
	badCreate := []byte(`{"type":"response.create","event_id":"evt_bad_create","model":"gpt-6-astra","input":[{"type":"compaction","id":"cmp_bad","encrypted_content":"bad-capsule-f4"}]}`)
	input <- cliproxyexecutor.WebsocketInput{Payload: badCreate}

	errEvt := waitEventType("error")
	if ojson.GetBytes(errEvt, "status").Int() != http.StatusUnprocessableEntity ||
		ojson.GetBytes(errEvt, "error.event_id").String() != "evt_bad_create" ||
		!strings.Contains(ojson.GetBytes(errEvt, "error.message").String(), "bad capsule f4") {
		t.Fatalf("bad create error event = %s", string(errEvt))
	}

	// Connection must remain open: send a valid response.create next.
	goodCreate := []byte(`{"type":"response.create","event_id":"evt_good_after","model":"gpt-6-astra","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"still alive"}]}]}`)
	input <- cliproxyexecutor.WebsocketInput{Payload: goodCreate}
	waitEventType("response.created")

	// While turn is in-flight, send a response.steer carrying a rejected plugin capsule.
	badSteer := []byte(`{"type":"response.steer","event_id":"evt_bad_steer","previous_response_id":"r_after_reject","input":[{"type":"compaction","id":"cmp_bad_steer","encrypted_content":"bad-capsule-f4"}]}`)
	input <- cliproxyexecutor.WebsocketInput{Payload: badSteer}

	steerErrEvt := waitEventType("error")
	if ojson.GetBytes(steerErrEvt, "status").Int() != http.StatusUnprocessableEntity ||
		ojson.GetBytes(steerErrEvt, "error.event_id").String() != "evt_bad_steer" ||
		!strings.Contains(ojson.GetBytes(steerErrEvt, "error.message").String(), "bad capsule f4") {
		t.Fatalf("bad steer error event = %s", string(steerErrEvt))
	}

	// Let the in-flight turn finish cleanly and verify response.completed arrives on the same connection.
	closeTurn2()
	completedEvt := waitEventType("response.completed")
	if ojson.GetBytes(completedEvt, "response.id").String() != "r_after_reject" {
		t.Fatalf("final completed event = %s", string(completedEvt))
	}
	closeInput()
}

// Fork: the proxy builds no compaction summary and never calls the plugin
// compaction hook for a trigger, so a Devin compact request gets the 501 refusal
// and the hook is not called (upstream asserted one hook call and a built-in
// summary capsule).
func TestDevinExecutor_CompactAltWithTriggerRefusesWithoutPluginCompact(t *testing.T) {
	exec := NewDevinExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		ID:       "devin-f9-auth",
		Provider: "devin",
		Attributes: map[string]string{
			"api_key": "test-key",
		},
	}
	var compactCalls atomic.Int32
	triggerPayload := []byte(`{"model":"devin/swe-2","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]},{"type":"compaction_trigger"}]}`)
	_, errExec := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "devin/swe-2",
		Payload: triggerPayload,
	}, cliproxyexecutor.Options{
		Alt:             "responses/compact",
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		OriginalRequest: triggerPayload,
		CompactionHooks: &cliproxyexecutor.CompactionHooks{
			Compact: func(_ context.Context, _ cliproxyexecutor.CompactionHookRequest) cliproxyexecutor.CompactionHookResponse {
				compactCalls.Add(1)
				return cliproxyexecutor.CompactionHookResponse{Handled: false}
			},
		},
	})
	var refusal compactionRefusalError
	if !errors.As(errExec, &refusal) || refusal.code != http.StatusNotImplemented || refusal.msg != compactionRefusalText {
		t.Fatalf("Devin Execute error = %v, want the 501 %q refusal", errExec, compactionRefusalText)
	}
	if !refusal.IsRequestScoped() {
		t.Fatal("Devin refusal is not request-scoped")
	}
	if compactCalls.Load() != 0 {
		t.Fatalf("Devin Compact calls = %d, want 0", compactCalls.Load())
	}
}
