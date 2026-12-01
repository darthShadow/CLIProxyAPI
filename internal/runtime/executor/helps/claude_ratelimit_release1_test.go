package helps

import (
	"context"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

func TestRelease1RestUsesRejectedWindowReset(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	unix := func(d time.Duration) string { return strconv.FormatInt(now.Add(d).Unix(), 10) }
	cases := []struct {
		name string
		hdrs [][2]string
		want time.Duration
	}{
		{
			name: "5h rejected, unified names the weekly reset",
			hdrs: [][2]string{
				{"Anthropic-Ratelimit-Unified-Status", "rejected"},
				{"Anthropic-Ratelimit-Unified-5h-Status", "rejected"},
				{"Anthropic-Ratelimit-Unified-5h-Reset", unix(time.Hour)},
				{"Anthropic-Ratelimit-Unified-7d-Status", "allowed"},
				{"Anthropic-Ratelimit-Unified-7d-Reset", unix(6 * 24 * time.Hour)},
				{"Anthropic-Ratelimit-Unified-Reset", unix(6 * 24 * time.Hour)},
			},
			want: time.Hour,
		},
		{
			name: "7d rejected",
			hdrs: [][2]string{
				{"Anthropic-Ratelimit-Unified-Status", "rejected"},
				{"Anthropic-Ratelimit-Unified-7d-Status", "rejected"},
				{"Anthropic-Ratelimit-Unified-7d-Reset", unix(30 * time.Hour)},
				{"Anthropic-Ratelimit-Unified-Reset", unix(30 * time.Hour)},
			},
			want: 30 * time.Hour,
		},
		{
			name: "no window identified, unified reset used",
			hdrs: [][2]string{
				{"Anthropic-Ratelimit-Unified-Status", "rejected"},
				{"Anthropic-Ratelimit-Unified-Reset", unix(2 * time.Hour)},
			},
			want: 2 * time.Hour,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			headers := http.Header{}
			for _, pair := range tc.hdrs {
				headers.Set(pair[0], pair[1])
			}
			got := parseClaudeRateLimitResetWithFuzz(headers, now, 0, 0)
			if got == nil {
				t.Fatal("reset = nil")
			}
			if diff := *got - tc.want; diff < -time.Second || diff > time.Second {
				t.Fatalf("reset = %s, want %s", *got, tc.want)
			}
		})
	}
}

// The reporter resolves its rules through the copy that keeps each rule's
// Scope: a credential-scope 429 reaches the stop-and-cooldown row, a model-scope
// 429 stops at the row before it.
func TestRelease1ReporterRulesKeepScope(t *testing.T) {
	cfg := &config.Config{
		OAuthRequestScopedErrors: map[string][]config.RequestScopedErrorRule{
			"claude": {
				{Status: http.StatusTooManyRequests, Scope: "model", MatchRegexr: []string{"^"}, Action: cliproxyauth.RequestScopedActionStop},
				{Status: http.StatusTooManyRequests, Scope: "credential", MatchRegexr: []string{"^"}, Action: cliproxyauth.RequestScopedActionStopAndCooldown},
			},
		},
	}
	ctx := cliproxyauth.WithRequestScopedErrorConfig(context.Background(), cfg)
	auth := &cliproxyauth.Auth{ID: "scope-rules-test", Provider: "claude", Attributes: map[string]string{"auth_kind": "oauth"}}
	reporter := NewUsageReporter(ctx, "claude", "claude-opus-5-5", auth)

	credential := &cliproxyauth.Error{HTTPStatus: http.StatusTooManyRequests, Code: cliproxyauth.ErrorCodeCredentialQuota, Message: "rate limited"}
	if fail := reporter.failFromErrors(ctx, credential); fail.Code != usage.FailureForceCooldownCode {
		t.Fatalf("credential-scope 429 code = %q, want %q", fail.Code, usage.FailureForceCooldownCode)
	}
	model := &cliproxyauth.Error{HTTPStatus: http.StatusTooManyRequests, Message: "rate limited"}
	if fail := reporter.failFromErrors(ctx, model); fail.Code != usage.FailureRequestScopedCode {
		t.Fatalf("model-scope 429 code = %q, want %q", fail.Code, usage.FailureRequestScopedCode)
	}
}
