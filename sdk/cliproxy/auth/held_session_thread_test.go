package auth

import (
	"context"
	"sync"
	"testing"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// heldThreadExecutor confirms every request as native Claude Code, so the held
// session may move, and records which login each send reaches.
type heldThreadExecutor struct {
	confirmingClaudeExecutor
	mu    *sync.Mutex
	sends *[]string
}

func (e heldThreadExecutor) Execute(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	*e.sends = append(*e.sends, auth.ID)
	return cliproxyexecutor.Response{Payload: []byte(`{}`)}, nil
}

// A held session that the fork moved to account B never sends a request that
// continues a thread owned by account A to B: upstream's continuation pin runs
// before selection, so the move does not bypass it. A plain request on the same
// session still moves to B.
func TestHeldSessionThreadContinuationStaysOffTheNewAccount(t *testing.T) {
	f := newHeldMoveFixture(t, "single", "claude")
	var (
		mu    sync.Mutex
		sends []string
	)
	f.manager.RegisterExecutor(heldThreadExecutor{confirmingClaudeExecutor: confirmingClaudeExecutor{heldPoolExecutor: heldPoolExecutor{"claude"}, confirm: true}, mu: &mu, sends: &sends})
	f.rest("held-move-a", true)

	ctx := coreusage.WithAPIKey(context.Background(), "held-thread-key")
	opts := f.opts("", "manual")
	opts.SourceFormat = sdktranslator.FormatClaude
	threadReq := cliproxyexecutor.Request{Model: heldMoveModel, Payload: []byte(`{"model":"` + heldMoveModel + `","messages":[],"thread":{"type":"continue","previous_message_id":"msg_a"}}`)}
	plainReq := cliproxyexecutor.Request{Model: heldMoveModel, Payload: []byte(`{"model":"` + heldMoveModel + `","messages":[]}`)}
	scope := cliproxysession.ClaudeThreadCallerScope(coreusage.APIKeyFromContext(ctx), opts.Metadata, threadReq.Metadata)
	cliproxysession.RememberClaudeThreadAuth(scope, "msg_a", "held-move-a")

	_, _ = f.manager.Execute(ctx, []string{"claude"}, threadReq, opts)
	mu.Lock()
	got := append([]string(nil), sends...)
	mu.Unlock()
	for _, id := range got {
		if id == "held-move-b" {
			t.Fatalf("a thread continuation owned by held-move-a reached held-move-b; sends = %v", got)
		}
	}

	mu.Lock()
	sends = sends[:0]
	mu.Unlock()
	if _, err := f.manager.Execute(ctx, []string{"claude"}, plainReq, opts); err != nil {
		t.Fatalf("plain request after the move error = %v, want it sent to held-move-b", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(sends) != 1 || sends[0] != "held-move-b" {
		t.Fatalf("plain request sends = %v, want one send to held-move-b (the control that proves the move is live)", sends)
	}
}
