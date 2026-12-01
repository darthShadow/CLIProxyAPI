package claude

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

// TestClaudeRefreshExpiredAccessTokenRenewsDuringDarkWake covers the fork's
// expired-only rule: a login whose access token has expired renews when macOS
// lists Network, even without Graphics; every other case keeps upstream's check.
func TestClaudeRefreshExpiredAccessTokenRenewsDuringDarkWake(t *testing.T) {
	const darkWake = "Current System Capabilities are: CPU Network\nCurrent Power State: 2\n"
	for _, tc := range []struct {
		name      string
		state     string
		probeErr  error
		expired   bool
		wantPosts int
	}{
		{name: "expired_dark_wake_renews", state: darkWake, expired: true, wantPosts: 1},
		{name: "valid_token_dark_wake_defers", state: darkWake, expired: false, wantPosts: 0},
		{name: "expired_without_network_defers", state: "Current System Capabilities are: CPU Audio\n", expired: true, wantPosts: 0},
		{name: "expired_unexpected_output_defers", state: "Graphics Network", expired: true, wantPosts: 0},
		{name: "expired_power_probe_unavailable_defers", probeErr: errors.New("pmset unavailable"), expired: true, wantPosts: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetClaudeRefreshState()
			t.Cleanup(resetClaudeRefreshState)

			previous := ReadClaudeSystemState
			t.Cleanup(func() { ReadClaudeSystemState = previous })
			ReadClaudeSystemState = func(context.Context) ([]byte, error) {
				if tc.probeErr != nil {
					return nil, tc.probeErr
				}
				return []byte(tc.state), nil
			}

			posts := 0
			auth := &ClaudeAuth{
				httpClient: &http.Client{
					Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
						switch req.URL.String() {
						case RefreshTokenURL:
							posts++
							return &http.Response{
								StatusCode: http.StatusOK,
								Header:     make(http.Header),
								Body:       io.NopCloser(strings.NewReader(`{"access_token":"claude-new-access","refresh_token":"claude-new-refresh","expires_in":28800}`)),
								Request:    req,
							}, nil
						case ProfileURL:
							return &http.Response{
								StatusCode: http.StatusOK,
								Header:     make(http.Header),
								Body:       io.NopCloser(strings.NewReader(`{"account":{"uuid":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","email":"user@example.com"},"organization":{"uuid":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb","name":"Example Org"}}`)),
								Request:    req,
							}, nil
						default:
							t.Fatalf("unexpected OAuth request URL %s", req.URL)
							return nil, nil
						}
					}),
				},
			}

			ctx := context.Background()
			if tc.expired {
				ctx = WithExpiredAccessToken(ctx)
			}
			token, errRefresh := auth.RefreshTokensWithRetry(ctx, "claude-expired-refresh", 3)
			if tc.wantPosts == 0 {
				if token != nil || !errors.Is(errRefresh, ErrClaudeRefreshDeferred) || posts != 0 {
					t.Fatalf("token=%v, err=%v, posts=%d; want ErrClaudeRefreshDeferred and no token POST", token, errRefresh, posts)
				}
				return
			}
			if errRefresh != nil || token == nil || token.AccessToken != "claude-new-access" || posts != tc.wantPosts {
				t.Fatalf("token=%+v, err=%v, posts=%d; want success after %d token POST", token, errRefresh, posts, tc.wantPosts)
			}
		})
	}
}
