package auth

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestRelease1HeldSessionRetryAfterUntilBoundReset(t *testing.T) {
	model := "claude-opus-5-5"
	now := time.Now()
	reset := now.Add(90 * time.Minute)
	manager := NewManager(nil, nil, nil)
	for _, auth := range []*Auth{
		{ID: "held-resting", Provider: "claude", ModelStates: map[string]*ModelState{model: {Unavailable: true, NextRetryAfter: reset}}},
		{ID: "held-no-reset", Provider: "claude"},
	} {
		if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
			t.Fatalf("register %s: %v", auth.ID, errRegister)
		}
	}

	got := manager.heldSessionRetryAfter(errHeldSessionUnavailable("held-resting"), model, now)
	var authErr *Error
	if !errors.As(got, &authErr) || authErr.StatusCode() != http.StatusTooManyRequests {
		t.Fatalf("error = %v, want a 429 *Error", got)
	}
	header := SafeResponseHeaders(got).Get("Retry-After")
	seconds, errParse := strconv.Atoi(header)
	if errParse != nil || seconds < 5390 || seconds > 5401 {
		t.Fatalf("Retry-After = %q, want about 5400 seconds (the bound account's reset)", header)
	}

	plain := manager.heldSessionRetryAfter(errHeldSessionUnavailable("held-no-reset"), model, now)
	if SafeResponseHeaders(plain).Get("Retry-After") != "" {
		t.Fatalf("Retry-After present without a known reset: %v", SafeResponseHeaders(plain))
	}
	if !errors.As(plain, &authErr) || authErr.StatusCode() != http.StatusTooManyRequests {
		t.Fatalf("error without reset = %v, want the 429", plain)
	}

	other := &Error{Code: "auth_not_found", Message: "no auth available"}
	if manager.heldSessionRetryAfter(other, model, now) != other {
		t.Fatal("a non-hold error was changed")
	}
}

// heldPoolExecutor only makes its provider routable; selection sends nothing.
type heldPoolExecutor struct{ provider string }

func (e heldPoolExecutor) Identifier() string { return e.provider }

func (heldPoolExecutor) Execute(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, errors.New("unexpected Execute")
}

func (heldPoolExecutor) ExecuteStream(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	return nil, errors.New("unexpected ExecuteStream")
}

func (heldPoolExecutor) Refresh(_ context.Context, auth *Auth) (*Auth, error) { return auth, nil }

func (heldPoolExecutor) CountTokens(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, errors.New("unexpected CountTokens")
}

func (heldPoolExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, errors.New("unexpected HttpRequest")
}

// When every candidate is unavailable, the manager's availability check fails
// before the selector runs. A held session must still get the held-session 429
// with Retry-After from its bound credential, not the pool error with the
// earliest reset of any candidate. Both manager paths (single provider and
// mixed) and the execute path, which annotates the terminal error with the pool
// reset, run through the real manager, each with both reset cases (bound
// credential resting 90 minutes, bound credential unavailable with no known
// reset). The other credential rests in a 10-minute quota cooldown.
func TestRelease1HeldSessionRetryAfterUntilBoundResetWhenEveryCandidateRests(t *testing.T) {
	const provider = "release1-held-pool"
	model := provider + "-model"
	for _, path := range []string{"single", "mixed", "execute"} {
		for _, boundReset := range []time.Duration{90 * time.Minute, 0} {
			name := path + ", bound reset " + boundReset.String()
			t.Run(name, func(t *testing.T) {
				ctx := context.Background()
				selector := newHoldTestSelector(t, true, &sequenceSelector{})
				manager := NewManager(nil, selector, nil)
				manager.RegisterExecutor(heldPoolExecutor{provider: provider})
				reg := registry.GetGlobalRegistry()
				for _, id := range []string{provider + "-a", provider + "-b"} {
					reg.RegisterClient(id, provider, []*registry.ModelInfo{{ID: model}})
					id := id
					t.Cleanup(func() { reg.UnregisterClient(id) })
					if _, errRegister := manager.Register(ctx, &Auth{ID: id, Provider: provider}); errRegister != nil {
						t.Fatalf("register %s: %v", id, errRegister)
					}
				}
				pick := func() (*Auth, error) {
					opts := holdTestOpts("session-pool-"+path, "")
					if path == "single" {
						auth, _, errPick := manager.pickNext(ctx, provider, model, opts, nil)
						return auth, errPick
					}
					auth, _, _, errPick := manager.pickNextMixed(ctx, []string{provider}, model, opts, nil)
					return auth, errPick
				}
				bound, errBind := pick()
				if errBind != nil || bound == nil {
					t.Fatalf("bind pick = %v, %v", bound, errBind)
				}
				now := time.Now()
				manager.mu.Lock()
				for id, auth := range manager.auths {
					state := &ModelState{Unavailable: true, NextRetryAfter: now.Add(10 * time.Minute), Quota: QuotaState{Exceeded: true, NextRecoverAt: now.Add(10 * time.Minute)}}
					if id == bound.ID {
						state = &ModelState{Unavailable: true}
						if boundReset > 0 {
							state.NextRetryAfter = now.Add(boundReset)
						}
					}
					auth.ModelStates = map[string]*ModelState{model: state}
				}
				manager.mu.Unlock()

				var got *Auth
				var errPick error
				if path == "execute" {
					// The real execute path annotates the terminal error with the pool reset.
					_, errPick = manager.Execute(ctx, []string{provider}, cliproxyexecutor.Request{Model: model}, holdTestOpts("session-pool-"+path, ""))
				} else {
					got, errPick = pick()
				}
				if errPick == nil {
					t.Fatalf("pick = %s, want the held-session 429 while every candidate rests", got.ID)
				}
				var authErr *Error
				if !errors.As(errPick, &authErr) || authErr.StatusCode() != http.StatusTooManyRequests {
					t.Fatalf("pick error = %v, want the held-session 429 (the pool error is 503)", errPick)
				}
				var cooldown interface{ IsModelCooldown() bool }
				if errors.As(errPick, &cooldown) && cooldown.IsModelCooldown() {
					t.Fatalf("pick error = %v, want no model cooldown: the pool's quota reset is not the held session's", errPick)
				}
				header := SafeResponseHeaders(errPick).Get("Retry-After")
				if boundReset == 0 {
					if header != "" {
						t.Fatalf("Retry-After = %q, want none: the bound credential has no known reset (the pool's other credential resets in 600 s)", header)
					}
					if _, ok := parseHeldResetSeconds(authErr.Message); ok {
						t.Fatalf("message = %q, want no reset suffix: the bound credential has no known reset", authErr.Message)
					}
					return
				}
				seconds, errParse := strconv.Atoi(header)
				if errParse != nil || seconds < 5390 || seconds > 5401 {
					t.Fatalf("Retry-After = %q, want about 5400 seconds (the bound credential's reset, not the pool's 600)", header)
				}
				if parsed, ok := parseHeldResetSeconds(authErr.Message); !ok || parsed != seconds || parsed < 5390 || parsed > 5401 {
					t.Fatalf("message = %q, want a reset suffix equal to Retry-After %d (the bound credential's reset, not the pool's 600)", authErr.Message, seconds)
				}
			})
		}
	}
}

// parseHeldResetSeconds reads the seconds out of the first "(reset after ...)"
// in message with a Go copy of T3's parser regex, and reports whether one was found.
func parseHeldResetSeconds(message string) (int, bool) {
	match := heldResetAfterPattern.FindStringSubmatch(message)
	if match == nil {
		return 0, false
	}
	var total int
	for index, unit := range []int{3600, 60, 1} {
		if match[index+1] == "" {
			continue
		}
		value, errParse := strconv.Atoi(match[index+1])
		if errParse != nil {
			return 0, false
		}
		total += value * unit
	}
	return total, true
}

var heldResetAfterPattern = regexp.MustCompile(`\(reset after (?:(\d+)h ?)?(?:(\d+)m ?)?(?:(\d+)s)?\)`)

// Both held-session refusals carry the bound credential's reset in their message,
// with the same whole-second value as Retry-After. Never the pool's reset.
func TestRelease1HeldSessionMessageCarriesBoundReset(t *testing.T) {
	const model = "claude-opus-5-5"
	now := time.Date(2026, time.November, 15, 12, 0, 0, 0, time.UTC)
	manager := NewManager(nil, nil, nil)
	for _, auth := range []*Auth{
		{ID: "held-reset-exact", Provider: "claude", ModelStates: map[string]*ModelState{model: {Unavailable: true, NextRetryAfter: now.Add(90 * time.Minute)}}},
		{ID: "held-reset-round", Provider: "claude", ModelStates: map[string]*ModelState{model: {Unavailable: true, NextRetryAfter: now.Add(90*time.Minute + 500*time.Millisecond)}}},
		{ID: "held-reset-none", Provider: "claude"},
	} {
		if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
			t.Fatalf("register %s: %v", auth.ID, errRegister)
		}
	}
	for name, build := range map[string]func(string) error{
		"plain":      errHeldSessionUnavailable,
		"plan limit": errHeldSessionPlanLimited,
	} {
		base := build("held-reset-none").(*heldSessionUnavailableError).base.Message
		for _, row := range []struct {
			authID, retryAfter, suffix string
			seconds                    int
		}{
			{"held-reset-exact", "5400", " (reset after 1h30m0s)", 5400},
			{"held-reset-round", "5401", " (reset after 1h30m1s)", 5401},
		} {
			t.Run(name+" "+row.authID, func(t *testing.T) {
				got := manager.heldSessionRetryAfter(build(row.authID), model, now)
				var authErr *Error
				if !errors.As(got, &authErr) || authErr.StatusCode() != http.StatusTooManyRequests || authErr.Code != "auth_unavailable" {
					t.Fatalf("error = %v, want a 429 auth_unavailable *Error", got)
				}
				if header := SafeResponseHeaders(got).Get("Retry-After"); header != row.retryAfter {
					t.Fatalf("Retry-After = %q, want %q", header, row.retryAfter)
				}
				if want := base + row.suffix; authErr.Message != want {
					t.Fatalf("message = %q, want %q", authErr.Message, want)
				}
				if text := got.Error(); strings.Contains(text, "last upstream error") {
					t.Fatalf("Error() = %q, want no last upstream error clause", text)
				}
				if seconds, ok := parseHeldResetSeconds(authErr.Message); !ok || seconds != row.seconds {
					t.Fatalf("parsed reset = %d, %t, want %d seconds from %q", seconds, ok, row.seconds, authErr.Message)
				}
			})
		}
		t.Run(name+" no known reset", func(t *testing.T) {
			got := manager.heldSessionRetryAfter(build("held-reset-none"), model, now)
			var authErr *Error
			if !errors.As(got, &authErr) || authErr.StatusCode() != http.StatusTooManyRequests {
				t.Fatalf("error = %v, want the 429", got)
			}
			if authErr.Message != base {
				t.Fatalf("message = %q, want the base message %q", authErr.Message, base)
			}
			if header := SafeResponseHeaders(got).Get("Retry-After"); header != "" {
				t.Fatalf("Retry-After = %q, want none without a known reset", header)
			}
		})
	}

	other := &Error{Code: "auth_not_found", Message: "no auth available"}
	if manager.heldSessionRetryAfter(other, model, now) != other {
		t.Fatal("a non-hold error was changed")
	}
}
