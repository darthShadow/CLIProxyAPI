package auth

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

const forkRenewalInvalidGrant = `token refresh failed with status 400: {"error": "invalid_grant", "error_description": "Refresh token not found or invalid"}`

// forkRenewalFixture registers one login for provider whose access token
// expires at expiry and whose refresh runs through the fake executor.
func forkRenewalFixture(t *testing.T, provider string, expiry time.Time) (*Manager, *unauthorizedRefreshExecutor, *Auth) {
	t.Helper()
	auth := &Auth{
		ID:       provider + "-renewal.json",
		Provider: provider,
		Metadata: map[string]any{
			"access_token":  "renewal-secret-access-token",
			"refresh_token": "renewal-secret-refresh-token",
			"expired":       expiry.UTC().Format(time.RFC3339),
		},
	}
	executor := &unauthorizedRefreshExecutor{id: provider, refreshErr: errors.New(forkRenewalInvalidGrant)}
	m := NewManager(nil, nil, nil)
	m.RegisterExecutor(executor)
	if _, errRegister := m.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("Register() error = %v", errRegister)
	}
	return m, executor, auth
}

func forkRenewalLines(hook *logtest.Hook, level logrus.Level, contains string) []string {
	var lines []string
	for _, entry := range hook.AllEntries() {
		if entry.Level == level && strings.Contains(entry.Message, contains) {
			lines = append(lines, entry.Message)
		}
	}
	return lines
}

func forkRenewalRefresh(t *testing.T, m *Manager, id string) *logtest.Hook {
	t.Helper()
	hook := logtest.NewGlobal()
	t.Cleanup(hook.Reset)
	if _, errRefresh := m.ForceRefreshAuth(context.Background(), id); errRefresh == nil {
		t.Fatal("ForceRefreshAuth() error = nil, want the refresh failure")
	}
	return hook
}

// L-2: a failed Claude refresh logs exactly one Warn naming the auth, whether
// the access token is expired (the fork line) or not (upstream's line).
func TestForkRenewalSignalWarnsOncePerFailedClaudeRefresh(t *testing.T) {
	for _, test := range []struct {
		name   string
		expiry time.Time
	}{
		{name: "expired access token", expiry: time.Now().Add(-time.Hour)},
		{name: "unexpired access token", expiry: time.Now().Add(6 * time.Hour)},
	} {
		t.Run(test.name, func(t *testing.T) {
			m, _, auth := forkRenewalFixture(t, "claude", test.expiry)
			hook := forkRenewalRefresh(t, m, auth.ID)
			lines := forkRenewalLines(hook, logrus.WarnLevel, "credential refresh failed for claude ("+auth.ID+")")
			if len(lines) != 1 {
				t.Fatalf("Warn lines naming the auth = %q, want exactly one", lines)
			}
			if strings.Contains(lines[0], "renewal-secret") {
				t.Fatalf("Warn line holds a token: %q", lines[0])
			}
		})
	}
}

func TestForkRenewalSignalDoesNotWarnForCodex(t *testing.T) {
	m, _, auth := forkRenewalFixture(t, "codex", time.Now().Add(-time.Hour))
	hook := forkRenewalRefresh(t, m, auth.ID)
	if lines := forkRenewalLines(hook, logrus.WarnLevel, "; status "); len(lines) != 0 {
		t.Fatalf("fork Warn lines for codex = %q, want none", lines)
	}
}

// L-3: the first rejected renewal of a Claude login logs one Error naming the
// auth and the expiry; a repeat of the same rejection logs nothing new; a
// success followed by a rejection logs again.
func TestForkRenewalSignalErrorsOncePerRejectedGrant(t *testing.T) {
	expiry := time.Now().Add(6 * time.Hour).UTC().Truncate(time.Second)
	m, executor, auth := forkRenewalFixture(t, "claude", expiry)
	needle := "credential renewal rejected for claude (" + auth.ID + ")"

	hook := forkRenewalRefresh(t, m, auth.ID)
	lines := forkRenewalLines(hook, logrus.ErrorLevel, needle)
	if len(lines) != 1 {
		t.Fatalf("first rejection Error lines = %q, want one", lines)
	}
	if !strings.Contains(lines[0], "expires at "+expiry.Format(time.RFC3339)) || strings.Contains(lines[0], "renewal-secret") {
		t.Fatalf("Error line = %q, want the expiry and no token", lines[0])
	}

	hook.Reset()
	if _, errRefresh := m.ForceRefreshAuth(context.Background(), auth.ID); errRefresh == nil {
		t.Fatal("second ForceRefreshAuth() error = nil")
	}
	if lines = forkRenewalLines(hook, logrus.ErrorLevel, needle); len(lines) != 0 {
		t.Fatalf("second rejection of the same grant logged %q, want nothing", lines)
	}

	executor.mu.Lock()
	executor.refreshErr = nil
	executor.mu.Unlock()
	if _, errRefresh := m.ForceRefreshAuth(context.Background(), auth.ID); errRefresh != nil {
		t.Fatalf("ForceRefreshAuth() after the fix error = %v", errRefresh)
	}
	executor.mu.Lock()
	executor.refreshErr = errors.New(forkRenewalInvalidGrant)
	executor.mu.Unlock()
	hook.Reset()
	if _, errRefresh := m.ForceRefreshAuth(context.Background(), auth.ID); errRefresh == nil {
		t.Fatal("ForceRefreshAuth() after success error = nil")
	}
	if lines = forkRenewalLines(hook, logrus.ErrorLevel, needle); len(lines) != 1 {
		t.Fatalf("rejection after a success logged %q, want one line", lines)
	}
}

func TestForkRenewalSignalErrorsForExpiredClaudeLogin(t *testing.T) {
	m, _, auth := forkRenewalFixture(t, "claude", time.Now().Add(-time.Hour))
	hook := forkRenewalRefresh(t, m, auth.ID)
	lines := forkRenewalLines(hook, logrus.ErrorLevel, "credential renewal rejected for claude ("+auth.ID+")")
	if len(lines) != 1 || !strings.Contains(lines[0], "already expired") {
		t.Fatalf("Error lines = %q, want one line saying already expired", lines)
	}
}

const forkRenewalTerminal = `token refresh failed with status 400: {"error": "refresh_token_expired"}`

// forkRenewalSetUnauthorized marks or clears the terminal unauthorized state
// that hasUnauthorizedAuthFailure reads, as a concurrent request would.
func forkRenewalSetUnauthorized(m *Manager, id string, on bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	current := m.auths[id]
	if on {
		current.Status, current.Unavailable = StatusError, true
		current.LastError = &Error{Code: "unauthorized", HTTPStatus: http.StatusUnauthorized}
		return
	}
	current.Status, current.Unavailable, current.LastError = StatusActive, false, nil
}

// L-3 (every rejection path): a terminal refusal of the grant logs one Error
// whichever branch of the refresh failure handler marks the login, and the same
// grant refused again logs nothing new. No line holds a token.
func TestForkRenewalSignalErrorsOncePerTerminalRejection(t *testing.T) {
	forced := func(m *Manager, id string) error {
		_, err := m.ForceRefreshAuth(context.Background(), id)
		return err
	}
	for _, test := range []struct {
		name    string
		expiry  time.Time
		prepare func(*Auth)
		arm     func(*Manager, *unauthorizedRefreshExecutor, string)
		refresh func(*Manager, string) error
	}{
		{
			name:    "expired access token",
			expiry:  time.Now().Add(-time.Hour),
			refresh: forced,
		},
		{
			name:   "rejected access token",
			expiry: time.Now().Add(6 * time.Hour),
			refresh: func(m *Manager, id string) error {
				_, err := m.refreshAuthForRequest(withForceRefresh(context.Background()), id, "renewal-secret-access-token")
				return err
			},
		},
		{
			name:    "disabled login",
			expiry:  time.Now().Add(-time.Hour),
			prepare: func(a *Auth) { a.Disabled = true },
			refresh: forced,
		},
		{
			name:   "already unauthorized, forced refresh",
			expiry: time.Now().Add(6 * time.Hour),
			prepare: func(a *Auth) {
				a.Status, a.Unavailable = StatusError, true
				a.LastError = &Error{Code: "unauthorized", HTTPStatus: http.StatusUnauthorized}
			},
			refresh: forced,
		},
		{
			name:   "unauthorized while the refresh runs",
			expiry: time.Now().Add(-time.Hour),
			arm: func(m *Manager, executor *unauthorizedRefreshExecutor, id string) {
				forkRenewalSetUnauthorized(m, id, false)
				executor.mu.Lock()
				executor.onRefresh = func() { forkRenewalSetUnauthorized(m, id, true) }
				executor.mu.Unlock()
			},
			refresh: func(m *Manager, id string) error {
				_, err := m.refreshAuthForRequest(context.Background(), id, "")
				return err
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			m, executor, auth := forkRenewalFixture(t, "claude", test.expiry)
			executor.mu.Lock()
			executor.refreshErr = errors.New(forkRenewalTerminal)
			executor.mu.Unlock()
			if test.prepare != nil {
				m.mu.Lock()
				test.prepare(m.auths[auth.ID])
				m.mu.Unlock()
			}
			needle := "credential renewal rejected for claude (" + auth.ID + ")"
			hook := logtest.NewGlobal()
			t.Cleanup(hook.Reset)
			for attempt, want := range []int{1, 0} {
				hook.Reset()
				if test.arm != nil {
					test.arm(m, executor, auth.ID)
				}
				if errRefresh := test.refresh(m, auth.ID); errRefresh == nil {
					t.Fatalf("attempt %d: refresh error = nil, want the refresh failure", attempt+1)
				}
				lines := forkRenewalLines(hook, logrus.ErrorLevel, needle)
				if len(lines) != want {
					t.Fatalf("attempt %d: Error lines = %q, want %d", attempt+1, lines, want)
				}
				for _, entry := range hook.AllEntries() {
					if strings.Contains(entry.Message, "renewal-secret") {
						t.Fatalf("attempt %d: log line holds a token: %q", attempt+1, entry.Message)
					}
				}
			}
		})
	}
}

// L-3 (Concern d): the non-forced early return records the rejected grant, so a
// later branch that records the same grant logs nothing new. One Error line in
// total, and no line holds a token.
func TestForkRenewalSignalEarlyReturnRecordsTheGrant(t *testing.T) {
	m, executor, auth := forkRenewalFixture(t, "claude", time.Now().Add(-time.Hour))
	executor.mu.Lock()
	executor.refreshErr = errors.New(forkRenewalTerminal)
	executor.mu.Unlock()
	needle := "credential renewal rejected for claude (" + auth.ID + ")"
	hook := logtest.NewGlobal()
	t.Cleanup(hook.Reset)

	// The login turns unauthorized while the refresh runs: the early return.
	forkRenewalSetUnauthorized(m, auth.ID, false)
	executor.mu.Lock()
	executor.onRefresh = func() { forkRenewalSetUnauthorized(m, auth.ID, true) }
	executor.mu.Unlock()
	if _, errRefresh := m.refreshAuthForRequest(context.Background(), auth.ID, ""); errRefresh == nil {
		t.Fatal("early-return refresh error = nil, want the refresh failure")
	}
	// The same grant is rejected again on the branch of an already unauthorized login.
	executor.mu.Lock()
	executor.onRefresh = nil
	executor.mu.Unlock()
	if _, errRefresh := m.ForceRefreshAuth(context.Background(), auth.ID); errRefresh == nil {
		t.Fatal("forced refresh error = nil, want the refresh failure")
	}
	if lines := forkRenewalLines(hook, logrus.ErrorLevel, needle); len(lines) != 1 {
		t.Fatalf("Error lines = %q, want 1", lines)
	}
	for _, entry := range hook.AllEntries() {
		if strings.Contains(entry.Message, "renewal-secret") {
			t.Fatalf("log line holds a token: %q", entry.Message)
		}
	}
}
