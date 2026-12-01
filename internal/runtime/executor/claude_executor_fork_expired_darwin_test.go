package executor

import (
	"bufio"
	"context"
	"errors"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	claudeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// TestClaudeExecutorRefreshDarkWakeExpiredOnly checks the executor marks an
// access token whose recorded expiry has passed so renewal proceeds in a dark
// wake, and leaves a valid or unknown expiry deferred, including when a 401 has
// rejected the token. A local listener stands in as the proxy: it records the CONNECT
// target and closes the connection, so nothing leaves the machine.
func TestClaudeExecutorRefreshDarkWakeExpiredOnly(t *testing.T) {
	previous := claudeauth.ReadClaudeSystemState
	t.Cleanup(func() { claudeauth.ReadClaudeSystemState = previous })
	claudeauth.ReadClaudeSystemState = func(context.Context) ([]byte, error) {
		return []byte("Current System Capabilities are: CPU Network\nCurrent Power State: 2\n"), nil
	}

	for _, tc := range []struct {
		name        string
		expiry      time.Time
		rejected    bool
		wantReached bool
	}{
		{name: "expired_reaches_token_endpoint", expiry: time.Now().Add(-time.Minute), wantReached: true},
		{name: "valid_defers", expiry: time.Now().Add(4 * time.Hour), wantReached: false},
		{name: "unknown_expiry_defers", wantReached: false},
		{name: "rejected_future_expiry_defers", expiry: time.Now().Add(4 * time.Hour), rejected: true, wantReached: false},
		{name: "rejected_unknown_expiry_defers", rejected: true, wantReached: false},
		{name: "rejected_expired_reaches_token_endpoint", expiry: time.Now().Add(-time.Minute), rejected: true, wantReached: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listener, errListen := net.Listen("tcp", "127.0.0.1:0")
			if errListen != nil {
				t.Fatalf("listen: %v", errListen)
			}
			t.Cleanup(func() { _ = listener.Close() })
			var connects atomic.Int32
			targets := make(chan string, 8)
			go func() {
				for {
					conn, errAccept := listener.Accept()
					if errAccept != nil {
						return
					}
					connects.Add(1)
					line, _ := bufio.NewReader(conn).ReadString('\n')
					targets <- strings.TrimSpace(line)
					_ = conn.Close()
				}
			}()

			metadata := map[string]any{
				"access_token":  "sk-ant-oat-expiry-probe",
				"refresh_token": "claude-refresh-probe",
			}
			if !tc.expiry.IsZero() {
				metadata["expired"] = tc.expiry.UTC().Format(time.RFC3339)
			}
			auth := &cliproxyauth.Auth{
				Provider: "claude",
				ProxyURL: "http://" + listener.Addr().String(),
				Metadata: metadata,
			}
			if tc.rejected {
				auth.RejectedAccessToken = "sk-ant-oat-expiry-probe"
			}

			_, errRefresh := NewClaudeExecutor(&config.Config{}).Refresh(t.Context(), auth)
			if errRefresh == nil {
				t.Fatal("Refresh error = nil; the local proxy closes every connection")
			}
			deferred := errors.Is(errRefresh, claudeauth.ErrClaudeRefreshDeferred)
			if tc.wantReached {
				if deferred {
					t.Fatalf("expired token deferred in a dark wake: %v", errRefresh)
				}
				select {
				case target := <-targets:
					if !strings.Contains(target, "platform.claude.com:443") {
						t.Fatalf("proxy saw %q, want a CONNECT to platform.claude.com:443", target)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("expired token never reached the token endpoint")
				}
				return
			}
			if !deferred || connects.Load() != 0 {
				t.Fatalf("err=%v, connections=%d; want ErrClaudeRefreshDeferred and no connection", errRefresh, connects.Load())
			}
		})
	}
}
