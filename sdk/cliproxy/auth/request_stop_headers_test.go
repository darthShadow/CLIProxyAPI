package auth

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// release1RateLimitedError is a Claude 429 that carries a Retry-After and the
// upstream rate-limit headers.
type release1RateLimitedError struct{ headers http.Header }

func (release1RateLimitedError) Error() string              { return "rate limited" }
func (release1RateLimitedError) StatusCode() int            { return http.StatusTooManyRequests }
func (release1RateLimitedError) RetryAfter() *time.Duration { d := 120 * time.Second; return &d }
func (e release1RateLimitedError) Headers() http.Header     { return e.headers.Clone() }
func (release1RateLimitedError) IsTransientRateLimit() bool { return true }

type release1ClaudeStopExecutor struct{ issue7017Executor }

func (*release1ClaudeStopExecutor) Identifier() string { return "claude" }

// The conductor's terminal error keeps the upstream rate-limit headers after
// it annotates the trusted Retry-After.
func TestRelease1ConductorKeepsRateLimitHeadersWithTrustedRetryAfter(t *testing.T) {
	withQuotaCooldownEnabled(t)
	manager := NewManager(nil, nil, nil)
	manager.RegisterExecutor(&release1ClaudeStopExecutor{issue7017Executor{err: release1RateLimitedError{headers: http.Header{"Anthropic-Ratelimit-Unified-Status": []string{"rejected"}}}}})
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient("claude-stop", "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() { reg.UnregisterClient("claude-stop") })
	if _, errRegister := manager.Register(WithSkipPersist(context.Background()), &Auth{ID: "claude-stop", Provider: "claude", Metadata: map[string]any{"type": "claude"}}); errRegister != nil {
		t.Fatalf("register: %v", errRegister)
	}

	_, errExecute := manager.Execute(context.Background(), []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{})
	if errExecute == nil {
		t.Fatal("expected the terminal 429")
	}
	carrier, ok := errExecute.(interface{ Headers() http.Header })
	if !ok || carrier.Headers().Get("Anthropic-Ratelimit-Unified-Status") != "rejected" {
		t.Fatalf("terminal error %T dropped the upstream rate-limit header", errExecute)
	}
	if !HasTrustedRetryDeadline(errExecute) {
		t.Fatalf("terminal error %T lost the trusted retry deadline", errExecute)
	}
}
