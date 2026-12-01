package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	runtimeexecutor "github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// Codex 0.171.0 sends a warmup frame, a first turn, an incremental follow-up,
// and its own local summary turn over the Responses WebSocket. These tests
// replay Codex's recorded frames through the real bridge and Codex executor
// against a fake HTTP upstream, as on the DLab entry.
//
// Named gaps: the upstream here is plain HTTP, so the TLS hello, HTTP/2
// framing, and the gzip request copy that run only toward a real origin are
// not compared. Cloaking is off, as on the DLab entry, so the handshake's
// User-Agent and Originator must reach the upstream unchanged.

const (
	wireClientModel   = "gpt-6.2-sol"
	wireUpstreamModel = "gpt-6-2-sol"
	wireSummaryError  = "compaction summary not supported"
	wireReadDeadline  = 10 * time.Second
)

type codexSeed struct {
	Handshake      map[string]string `json:"handshake"`
	Request        json.RawMessage   `json:"request"`
	ResponseEvents []json.RawMessage `json:"response_events"`
}

func loadCodexSeed(t *testing.T, name string) codexSeed {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "codex_0_171_0_"+name+".json"))
	if err != nil {
		t.Fatalf("read seed %s: %v", name, err)
	}
	var seed codexSeed
	if err := json.Unmarshal(raw, &seed); err != nil {
		t.Fatalf("decode seed %s: %v", name, err)
	}
	return seed
}

// wireUpstream is a fake HTTP Responses upstream. It records each request and
// answers with the next scripted list of events.
type wireUpstream struct {
	server  *httptest.Server
	mu      sync.Mutex
	bodies  [][]byte
	headers []http.Header
	script  [][]json.RawMessage
}

func newWireUpstream(t *testing.T) *wireUpstream {
	t.Helper()
	u := &wireUpstream{}
	u.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		u.bodies = append(u.bodies, body)
		u.headers = append(u.headers, r.Header.Clone())
		var events []json.RawMessage
		if len(u.script) > 0 {
			events, u.script = u.script[0], u.script[1:]
		}
		u.mu.Unlock()
		if events == nil {
			http.Error(w, "no scripted answer left", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, event := range events {
			var compact bytes.Buffer
			if err := json.Compact(&compact, event); err != nil {
				http.Error(w, "scripted event is not JSON: "+err.Error(), http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte("data: " + compact.String() + "\n\n"))
		}
	}))
	t.Cleanup(u.server.Close)
	return u
}

func (u *wireUpstream) enqueue(events []json.RawMessage) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.script = append(u.script, events)
}

func (u *wireUpstream) last() ([]byte, http.Header) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.bodies[len(u.bodies)-1], u.headers[len(u.headers)-1]
}

func (u *wireUpstream) hits() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.bodies)
}

// wireSocket is one downstream WebSocket to the real bridge.
type wireSocket struct {
	conn    *websocket.Conn
	manager *coreauth.Manager
	authID  string
	url     string
}

// newWireSocket builds the bridge as the DLab entry configures it: an
// is-compat codex-api-key entry that maps the client model to the upstream
// name and forces the mapping, with cloaking off and no upstream websocket.
func newWireSocket(t *testing.T, upstream *wireUpstream, handshake map[string]string) *wireSocket {
	t.Helper()
	gin.SetMode(gin.TestMode)
	off := true
	cfg := &config.Config{CodexKey: []config.CodexKey{{
		APIKey:               "dlab-fake-key",
		BaseURL:              upstream.server.URL,
		DisableCodexCloaking: &off,
		Models:               []config.CodexModel{{Name: wireUpstreamModel, Alias: wireClientModel, ForceMapping: true, IsCompat: true}},
	}}}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.SetConfig(cfg)
	manager.RegisterExecutor(runtimeexecutor.NewCodexAutoExecutor(cfg))
	auth := &coreauth.Auth{
		ID: "wire-equality-dlab", Provider: "codex", Status: coreauth.StatusActive,
		Attributes: map[string]string{
			"api_key":                              "dlab-fake-key",
			"base_url":                             upstream.server.URL,
			coreauth.AttributeCodexDisableCloaking: "true",
		},
	}
	if _, err := manager.Register(context.Background(), auth); err != nil {
		t.Fatal(err)
	}
	registry.GetGlobalRegistry().RegisterClient(auth.ID, "codex", []*registry.ModelInfo{{ID: wireClientModel, IsCompat: true}, {ID: wireUpstreamModel, IsCompat: true}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
	manager.RefreshSchedulerEntry(auth.ID)

	handler := NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager))
	router := gin.New()
	router.GET("/v1/responses", handler.ResponsesWebsocket)
	downstream := httptest.NewServer(router)
	t.Cleanup(downstream.Close)

	return dialWireSocket(t, &wireSocket{manager: manager, authID: auth.ID, url: downstream.URL}, handshake)
}

func dialWireSocket(t *testing.T, s *wireSocket, handshake map[string]string) *wireSocket {
	t.Helper()
	header := http.Header{}
	for k, v := range handshake {
		header.Set(k, v)
	}
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(s.url, "http")+"/v1/responses", header)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return &wireSocket{conn: conn, manager: s.manager, authID: s.authID, url: s.url}
}

// redial opens a new socket to the same bridge, manager, and login.
func (s *wireSocket) redial(t *testing.T, handshake map[string]string) *wireSocket {
	t.Helper()
	return dialWireSocket(t, s, handshake)
}

func (s *wireSocket) send(t *testing.T, frame []byte) {
	t.Helper()
	if err := s.conn.WriteMessage(websocket.TextMessage, frame); err != nil {
		t.Fatalf("write frame: %v", err)
	}
}

// readTurn reads frames until the turn ends, with a deadline on every read.
func (s *wireSocket) readTurn(t *testing.T) [][]byte {
	t.Helper()
	var frames [][]byte
	for {
		if err := s.conn.SetReadDeadline(time.Now().Add(wireReadDeadline)); err != nil {
			t.Fatal(err)
		}
		_, payload, err := s.conn.ReadMessage()
		if err != nil {
			t.Fatalf("read frame (after %d frames): %v", len(frames), err)
		}
		frames = append(frames, payload)
		switch ojson.GetBytesNoCopy(payload, "type").String() {
		case "response.completed", "response.incomplete", "response.failed", "error":
			return frames
		}
	}
}

func lastFrame(frames [][]byte) []byte { return frames[len(frames)-1] }

// expectClosed asserts the socket delivers no frame and then closes.
func (s *wireSocket) expectClosed(t *testing.T) {
	t.Helper()
	if err := s.conn.SetReadDeadline(time.Now().Add(wireReadDeadline)); err != nil {
		t.Fatal(err)
	}
	_, payload, err := s.conn.ReadMessage()
	if err == nil {
		t.Fatalf("socket delivered a frame, want a close with no frame: %s", payload)
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		t.Fatalf("socket stayed open until the read deadline, want a close: %v", err)
	}
}

func compactionTriggerFrame() []byte {
	return []byte(`{"type":"response.create","model":"` + wireClientModel + `","stream":true,"input":[` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"Check the build next."}]},` +
		`{"type":"compaction_trigger"}]}`)
}

// TestResponsesWebsocketWireEqualityRefusesCompactionTrigger pins what the
// bridge does with a compaction trigger on the WebSocket-to-HTTP lane. The
// executor answers 501 (compaction summary not supported), and the bridge
// closes the socket without a frame because shouldExposeResponsesUpstreamError
// (openai_responses_websocket_forward.go) does not expose a 501 and
// writeResponsesWebsocketTerminalError closes the socket either way (user
// ruling 2026-12-01, "No bridge change"). Codex configured with
// remote_compaction = "unsupported" never sends a trigger; the close is the
// safety net, and Codex reconnects. The refusal sends nothing upstream, and a
// later turn on a new socket completes.
func TestResponsesWebsocketWireEqualityRefusesCompactionTrigger(t *testing.T) {
	upstream := newWireUpstream(t)
	first := loadCodexSeed(t, "first_turn")
	socket := newWireSocket(t, upstream, first.Handshake)

	socket.send(t, compactionTriggerFrame())
	socket.expectClosed(t)
	if got := upstream.hits(); got != 0 {
		t.Fatalf("upstream hits after the trigger = %d, want 0", got)
	}
	if auth, ok := socket.manager.GetByID(socket.authID); !ok || auth.Unavailable {
		t.Fatalf("login after the refusal: found=%v unavailable=%v, want available (a refusal is request-scoped)", ok, ok && auth.Unavailable)
	}

	upstream.enqueue([]json.RawMessage{
		json.RawMessage(`{"type":"response.created","response":{"id":"resp_after","status":"in_progress"}}`),
		json.RawMessage(`{"type":"response.completed","response":{"id":"resp_after","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`),
	})
	next := socket.redial(t, first.Handshake)
	next.send(t, []byte(`{"type":"response.create","model":"`+wireClientModel+`","stream":true,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello again"}]}]}`))
	after := next.readTurn(t)
	if got := ojson.GetBytesNoCopy(lastFrame(after), "type").String(); got != "response.completed" {
		t.Fatalf("turn after the refusal ended with %q, want response.completed: %s", got, lastFrame(after))
	}
	if got := upstream.hits(); got != 1 {
		t.Fatalf("upstream hits after the later turn = %d, want 1", got)
	}
}

func decodeAny(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return out
}

// flatten lists every leaf of a JSON value as path=value, so a mismatch names
// the exact field.
func flatten(prefix string, v any, out map[string]string) {
	switch x := v.(type) {
	case map[string]any:
		if len(x) == 0 {
			out[prefix] = "{}"
		}
		for k, child := range x {
			flatten(prefix+"/"+k, child, out)
		}
	case []any:
		if len(x) == 0 {
			out[prefix] = "[]"
		}
		for i, child := range x {
			flatten(prefix+"/"+strconv.Itoa(i), child, out)
		}
	default:
		raw, _ := json.Marshal(x)
		out[prefix] = string(raw)
	}
}

func fieldDiff(want, got map[string]any) []string {
	w, g := map[string]string{}, map[string]string{}
	flatten("", want, w)
	flatten("", got, g)
	var diffs []string
	for k, wv := range w {
		if gv, ok := g[k]; !ok {
			diffs = append(diffs, k+": client "+wv+", upstream absent")
		} else if gv != wv {
			diffs = append(diffs, k+": client "+wv+", upstream "+gv)
		}
	}
	for k, gv := range g {
		if _, ok := w[k]; !ok {
			diffs = append(diffs, k+": client absent, upstream "+gv)
		}
	}
	sort.Strings(diffs)
	return diffs
}

// outputItems returns the items a scripted turn finished, in order. The
// bridge appends them to the next turn's rebuilt transcript.
func outputItems(t *testing.T, seed codexSeed) []any {
	t.Helper()
	var items []any
	for _, event := range seed.ResponseEvents {
		doc := decodeAny(t, event)
		if doc["type"] == "response.output_item.done" {
			items = append(items, doc["item"])
		}
	}
	return items
}

// TestResponsesWebsocketWireEquality replays the recorded Codex frames and
// compares each upstream HTTP body with its client frame, field by field.
//
// Ignored framing, each rebuilt by the bridge or the executor. After the
// warmup every turn goes through normalizeResponseSubsequentRequest.
//   - "type" and "previous_response_id": removed by
//     normalizeResponseTranscriptReplacementDoc
//     (openai_responses_websocket_requests.go:301-302); the executor deletes
//     "previous_response_id" again (codex_executor_execute.go, Execute).
//   - the follow-up's "input": the bridge sends the whole transcript, the first
//     turn's input, the first turn's finished output items, then the follow-up's
//     own input (mergeResponsesWebsocketInput, called at
//     openai_responses_websocket_requests.go:165).
//   - the first turn's "previous_response_id": the bridge's own prewarm id
//     replaces the recorded one, because the bridge answers the warmup itself
//     (openai_responses_websocket.go, the pending-prewarm branch near :824-843).
//
// Allowed edits, all in the Codex executor's Execute (codex_executor_execute.go):
//   - the model name, alias to upstream name (SetStringIfDifferentDoc "model").
//   - the deleted fields "generate", "prompt_cache_retention",
//     "safety_identifier", and "stream_options" (Delete calls beside the one for
//     "previous_response_id"); no recorded frame carries them.
//
// No recorded frame carries a field that the added web search or image tool,
// the output budget, instructions, parallel tool calls, tool schemas, the
// multi-agent optimizer, the reasoning replay, or the encrypted-reasoning
// cleanup would change, so the comparison allows none of them; one of them
// changing a field fails the test.
func TestResponsesWebsocketWireEquality(t *testing.T) {
	upstream := newWireUpstream(t)
	seeds := map[string]codexSeed{}
	for _, name := range []string{"warmup", "first_turn", "followup", "local_summary"} {
		seeds[name] = loadCodexSeed(t, name)
	}
	socket := newWireSocket(t, upstream, seeds["first_turn"].Handshake)

	// The warmup frame (generate:false) is answered by the bridge itself.
	socket.send(t, seeds["warmup"].Request)
	prewarmID := ""
	for _, frame := range socket.readTurn(t) {
		if ojson.GetBytesNoCopy(frame, "type").String() == "response.created" {
			prewarmID = ojson.GetBytesNoCopy(frame, "response.id").String()
		}
	}
	if prewarmID == "" || upstream.hits() != 0 {
		t.Fatalf("warmup: prewarm id %q, upstream hits %d, want an id and 0 hits", prewarmID, upstream.hits())
	}

	var priorInput, priorOutput []any
	for _, name := range []string{"first_turn", "followup", "local_summary"} {
		seed := seeds[name]
		client := decodeAny(t, seed.Request)
		if name == "first_turn" {
			// The bridge's own prewarm id stands in for the recorded one.
			client["previous_response_id"] = prewarmID
		}
		sent, err := json.Marshal(client)
		if err != nil {
			t.Fatal(err)
		}
		upstream.enqueue(seed.ResponseEvents)
		socket.send(t, sent)
		if got := ojson.GetBytesNoCopy(lastFrame(socket.readTurn(t)), "type").String(); got != "response.completed" {
			t.Fatalf("%s ended with %q, want response.completed", name, got)
		}

		want := decodeAny(t, seed.Request)
		delete(want, "type")
		delete(want, "previous_response_id")
		want["model"] = wireUpstreamModel
		input, _ := want["input"].([]any)
		if name == "followup" {
			rebuilt := append(append(append([]any{}, priorInput...), priorOutput...), input...)
			want["input"] = rebuilt
			input = rebuilt
		}
		priorInput, priorOutput = input, outputItems(t, seed)

		body, header := upstream.last()
		if diffs := fieldDiff(want, decodeAny(t, body)); len(diffs) > 0 {
			t.Errorf("%s: upstream body differs from the client frame outside the allowed list:\n  %s", name, strings.Join(diffs, "\n  "))
		}
		for _, key := range []string{"User-Agent", "Originator"} {
			if got, wantValue := header.Get(key), seed.Handshake[key]; got != wantValue {
				t.Errorf("%s: upstream %s = %q, want the handshake's %q", name, key, got, wantValue)
			}
		}
		if got := header.Get("Authorization"); got != "Bearer dlab-fake-key" {
			t.Errorf("%s: upstream Authorization = %q, want the entry's key", name, got)
		}
	}
	if got := upstream.hits(); got != 3 {
		t.Fatalf("upstream hits = %d, want 3 (warmup answered locally)", got)
	}
}
