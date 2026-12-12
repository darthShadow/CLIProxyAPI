package executor

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	core "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestCodexDuplexLaterTurnRefusedWhileIncludedUsageIsExhausted(t *testing.T) {
	for _, guard := range []bool{true, false} {
		t.Run(fmt.Sprintf("guard=%t", guard), func(t *testing.T) {
			var reads, creates atomic.Int32
			var exhausted atomic.Bool
			future := time.Now().Add(time.Hour).Unix()
			firstDone := make(chan *websocket.Conn, 1)
			serverDone := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/wham/usage" {
					reads.Add(1)
					w.Header().Set("Content-Type", "application/json")
					if exhausted.Load() {
						_, _ = w.Write([]byte(codexUsageBodyUsed(false, true, future, "acct-1", 100)))
					} else {
						_, _ = w.Write([]byte(codexUsageBodyUsed(true, false, future, "acct-1", 95)))
					}
					return
				}
				defer close(serverDone)
				conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer func() { _ = conn.Close() }()
				for {
					_, payload, err := conn.ReadMessage()
					if err != nil {
						return
					}
					if got := ojson.GetBytes(payload, "type").String(); got != "response.create" {
						t.Errorf("upstream type = %q, want response.create", got)
						return
					}
					n := creates.Add(1)
					for _, kind := range []string{"response.created", "response.completed"} {
						if err := conn.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf(`{"type":%q,"response":{"id":"resp-%d","output":[]}}`, kind, n))); err != nil {
							t.Error(err)
							return
						}
					}
					if n == 1 {
						firstDone <- conn
					}
				}
			}))
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(func() { cancel(); server.Close(); <-serverDone })
			input := make(chan core.WebsocketInput, 4)
			ctx = core.WithWebsocketInput(core.WithDownstreamWebsocket(ctx), input)
			cfg := &config.Config{Codex: config.CodexConfig{ResponseSteering: true, RefuseExhaustedIncludedUsage: guard}}
			exec := NewCodexAutoExecutor(cfg)
			exec.wsExec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
			auth := codexGuardAuth(t, t.Name(), server.URL, nil)
			auth.Attributes["websockets"] = "true"
			result, err := exec.ExecuteStream(ctx, auth, core.Request{Model: "gpt-6.1-sol", Payload: []byte(`{"model":"gpt-6.1-sol","input":[{"role":"user","content":"turn 1"}]}`)}, core.Options{SourceFormat: sdktranslator.FromString("codex"), Metadata: map[string]any{core.ExecutionSessionMetadataKey: t.Name()}})
			if err != nil {
				t.Fatal(err)
			}
			read := func() ojson.Result {
				t.Helper()
				chunk, ok := <-result.Chunks
				if !ok {
					t.Fatal("socket closed before expected frame")
				}
				if chunk.Err != nil {
					t.Fatal(chunk.Err)
				}
				return ojson.ParseBytes(chunk.Payload)
			}
			for {
				if event := read(); event.Get("type").String() == "response.completed" {
					break
				}
			}
			upstream := <-firstDone
			exhausted.Store(true)
			input <- core.WebsocketInput{Payload: []byte(`{"type":"response.create","event_id":"turn-2","model":"gpt-6.1-sol","input":[{"role":"user","content":"turn 2"}]}`)}
			event := read()
			if guard {
				if event.Get("type").String() != "error" {
					t.Fatalf("second turn frame = %s, want local included-usage error", event.Raw)
				}
				if event.Get("status").Int() != 429 || event.Get("error.type").String() != "rate_limit_error" || event.Get("error.code").String() != "included_usage_exhausted" || event.Get("error.event_id").String() != "turn-2" {
					t.Fatalf("refusal fields = %s", event.Raw)
				}
				msg := event.Get("error.message").String()
				if !strings.HasPrefix(msg, "request refused by proxy: included ChatGPT usage is exhausted until ") || !strings.HasSuffix(msg, "; nothing was sent upstream") {
					t.Fatalf("refusal message = %q", msg)
				}
				if got := reads.Load(); got != 2 {
					t.Fatalf("usage reads = %d, want 2", got)
				}
				if got := creates.Load(); got != 1 {
					t.Fatalf("upstream creates = %d, want 1", got)
				}
				input <- core.WebsocketInput{Payload: []byte(`{"type":"response.create","event_id":"turn-3","model":"gpt-6.1-sol","input":[{"role":"user","content":"turn 3"}]}`)}
				if event := read(); event.Get("error.event_id").String() != "turn-3" {
					t.Fatalf("turn 3 frame = %s, want its own refusal", event.Raw)
				}
				// A frame on the same upstream socket still reaches the client after refusal.
				if err := upstream.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"socket-open","output":[]}}`)); err != nil {
					t.Fatal(err)
				}
				if event := read(); event.Get("response.id").String() != "socket-open" {
					t.Fatalf("post-refusal frame = %s, want socket-open", event.Raw)
				}
			} else {
				for event.Get("type").String() != "response.completed" {
					event = read()
				}
				if got := creates.Load(); got != 2 {
					t.Fatalf("upstream creates = %d, want 2", got)
				}
				if got := reads.Load(); got != 0 {
					t.Fatalf("usage reads = %d, want 0", got)
				}
			}
		})
	}
}
