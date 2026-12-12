package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	proxyconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

// The sentinel holds "/", which url.PathEscape writes as "%2F", so the raw and
// the escaped spelling differ and a leak in either form is caught.
const dlabTestKey = "sentinel/key+DLAB-9f3a"

type dlabSeenRequest struct {
	escapedPath string
	rawQuery    string
	authHeader  string
}

type dlabFake struct {
	srv  *httptest.Server
	mu   sync.Mutex
	seen []dlabSeenRequest
}

func (f *dlabFake) requests() []dlabSeenRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]dlabSeenRequest(nil), f.seen...)
}

// dlabClock is the route's clock in a test: it moves only when the test advances it.
type dlabClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *dlabClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *dlabClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// useDLabClock replaces the route's clock until the test ends.
func useDLabClock(t *testing.T) *dlabClock {
	t.Helper()
	clock := &dlabClock{now: time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)}
	previous := dlabNow
	dlabNow = clock.Now
	t.Cleanup(func() { dlabNow = previous })
	return clock
}

func resetDLabCache() {
	dlabLast.Lock()
	defer dlabLast.Unlock()
	dlabLast.key, dlabLast.answer, dlabLast.readAt = "", dlabQuotaAnswer{}, time.Time{}
	dlabLast.failKey, dlabLast.failedAt, dlabLast.failText = "", time.Time{}, ""
}

// newDLabFake starts a fake DLab and points dlabUsageOrigin at it until the test ends.
// It also clears the route's last good answer, which would carry over between tests.
func newDLabFake(t *testing.T, answer http.HandlerFunc) *dlabFake {
	t.Helper()
	resetDLabCache()
	t.Cleanup(resetDLabCache)
	f := &dlabFake{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.seen = append(f.seen, dlabSeenRequest{
			escapedPath: r.URL.EscapedPath(),
			rawQuery:    r.URL.RawQuery,
			authHeader:  r.Header.Get("Authorization"),
		})
		f.mu.Unlock()
		answer(w, r)
	}))
	previous := dlabUsageOrigin
	dlabUsageOrigin = f.srv.URL
	t.Cleanup(func() {
		dlabUsageOrigin = previous
		f.srv.Close()
	})
	return f
}

func dlabUsageBodyJSON(t *testing.T, edit func(root, credits, allowance map[string]any)) string {
	t.Helper()
	allowance := map[string]any{
		"cadence":       "weekly",
		"used":          24000,
		"periodCredits": 30000,
		"nextResetAt":   "2026-12-15T05:30:00+05:30",
	}
	credits := map[string]any{
		"planId":         "pro",
		"planName":       "Pro",
		"bonusRemaining": 3000,
		"expiresAt":      "2026-12-15T05:30:00+05:30",
		"allowance":      allowance,
	}
	root := map[string]any{"credits": credits}
	if edit != nil {
		edit(root, credits, allowance)
	}
	b, err := json.Marshal(root)
	if err != nil {
		t.Fatalf("marshal fake DLab body: %v", err)
	}
	return string(b)
}

func serveDLabBody(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}
}

func newDLabQuotaServer(t *testing.T, codexKeys ...proxyconfig.CodexKey) *Server {
	t.Helper()
	if len(codexKeys) == 0 {
		codexKeys = []proxyconfig.CodexKey{{BaseURL: "https://api.dlabkeys.com/v1", APIKey: dlabTestKey}}
	}
	return newTestServerWithConfig(t, &proxyconfig.Config{
		SDKConfig: sdkconfig.SDKConfig{APIKeys: []string{"test-key"}},
		CodexKey:  codexKeys,
	})
}

func getDLabQuota(server *Server, authorized bool) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/dlab-quota", nil)
	if authorized {
		req.Header.Set("Authorization", "Bearer test-key")
	}
	rr := httptest.NewRecorder()
	server.engine.ServeHTTP(rr, req)
	return rr
}

func decodeDLabAnswer(t *testing.T, rr *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var got map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatalf("answer is not a JSON object: %v; body=%s", err, rr.Body.String())
	}
	return got
}

func assertDLabError(t *testing.T, rr *httptest.ResponseRecorder, status int, text string) {
	t.Helper()
	if rr.Code != status {
		t.Fatalf("status = %d, want %d; body=%s", rr.Code, status, rr.Body.String())
	}
	if got := decodeDLabAnswer(t, rr); !reflect.DeepEqual(got, map[string]any{"error": text}) {
		t.Fatalf("body = %v, want only error %q", got, text)
	}
}

// captureAllLogs raises the standard logger to Trace and records every entry.
func captureAllLogs(t *testing.T) *logtest.Hook {
	t.Helper()
	logger := log.StandardLogger()
	previousHooks := logger.ReplaceHooks(make(log.LevelHooks))
	previousLevel := logger.GetLevel()
	hook := logtest.NewLocal(logger)
	logger.SetLevel(log.TraceLevel)
	t.Cleanup(func() { logger.ReplaceHooks(previousHooks); logger.SetLevel(previousLevel) })
	return hook
}

// assertNoDLabKeyLeak checks the answer body and every captured log entry for the sentinel, raw and path-escaped.
func assertNoDLabKeyLeak(t *testing.T, rr *httptest.ResponseRecorder, hook *logtest.Hook) {
	t.Helper()
	forms := []string{dlabTestKey, url.PathEscape(dlabTestKey)}
	for _, form := range forms {
		if strings.Contains(rr.Body.String(), form) {
			t.Errorf("answer body leaks the DLab key as %q: %s", form, rr.Body.String())
		}
		for _, entry := range hook.AllEntries() {
			if strings.Contains(entry.Message, form) {
				t.Errorf("log message leaks the DLab key as %q: %s", form, entry.Message)
			}
			for name, value := range entry.Data {
				if strings.Contains(fmt.Sprint(value), form) {
					t.Errorf("log field %q leaks the DLab key as %q: %v", name, form, value)
				}
			}
		}
	}
}

// Q1: a good read answers T3's shape plus the dlab object.
func TestDLabQuotaGoodReadAnswersT3Shape(t *testing.T) {
	fake := newDLabFake(t, serveDLabBody(dlabUsageBodyJSON(t, nil)))
	server := newDLabQuotaServer(t)

	rr := getDLabQuota(server, true)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}
	got := decodeDLabAnswer(t, rr)

	dlab, ok := got["dlab"].(map[string]any)
	if !ok {
		t.Fatalf("answer has no dlab object: %s", rr.Body.String())
	}
	checkedAt, ok := dlab["checkedAt"].(string)
	if !ok {
		t.Fatalf("dlab.checkedAt = %v, want a string", dlab["checkedAt"])
	}
	parsed, err := time.Parse("2006-01-02T15:04:05Z", checkedAt)
	if err != nil {
		t.Fatalf("dlab.checkedAt %q does not parse in UTC Z form: %v", checkedAt, err)
	}
	if age := time.Since(parsed); age < -time.Minute || age > time.Minute {
		t.Fatalf("dlab.checkedAt %q is not the proxy's clock", checkedAt)
	}
	delete(dlab, "checkedAt")

	want := map[string]any{
		"version": 1.0,
		"accounts": []any{map[string]any{
			"id":    "dlab",
			"label": "DLab Pro",
			"windows": []any{map[string]any{
				"id": "allowance", "kind": "weekly", "label": "Weekly credits",
				"usedPercent": 80.0, "resetsAt": "2026-12-15T00:00:00Z",
			}},
		}},
		"dlab": map[string]any{
			"planId": "pro", "planName": "Pro", "cadence": "weekly",
			"allowanceUsed": 24000.0, "allowanceCredits": 30000.0, "allowanceLeft": 6000.0,
			"allowanceResetsAt": "2026-12-15T00:00:00Z",
			"bonusLeft":         3000.0, "planEndsAt": "2026-12-15T00:00:00Z",
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("answer mismatch\n got: %v\nwant: %v", got, want)
	}

	seen := fake.requests()
	if len(seen) != 1 {
		t.Fatalf("fake DLab saw %d requests, want 1", len(seen))
	}
	if wantPath := "/usage/" + url.PathEscape(dlabTestKey); seen[0].escapedPath != wantPath {
		t.Fatalf("upstream escaped path = %q, want %q", seen[0].escapedPath, wantPath)
	}
	if seen[0].rawQuery != "limit=1&offset=0" {
		t.Fatalf("upstream query = %q, want limit=1&offset=0", seen[0].rawQuery)
	}
	if seen[0].authHeader != "" {
		t.Fatalf("upstream Authorization = %q, want none", seen[0].authHeader)
	}
}

// Q2: answers T3 can always decode, and bodies it must refuse.
func TestDLabQuotaAnswersT3CanAlwaysDecode(t *testing.T) {
	const planEnds = "2026-12-15T00:00:00Z"
	type wantWindow struct {
		kind, label string
		usedPercent float64
		left        float64
		planEndsAt  any // nil means JSON null
	}
	tests := []struct {
		name   string
		edit   func(root, credits, allowance map[string]any)
		window wantWindow
		errMsg string
	}{
		{
			name:   "used above the allowance clamps to 100 and left to 0",
			edit:   func(_, _, a map[string]any) { a["used"] = 33000 },
			window: wantWindow{kind: "weekly", label: "Weekly credits", usedPercent: 100, left: 0, planEndsAt: planEnds},
		},
		{
			name:   "daily cadence is another window",
			edit:   func(_, _, a map[string]any) { a["cadence"] = "daily" },
			window: wantWindow{kind: "other", label: "Daily credits", usedPercent: 80, left: 6000, planEndsAt: planEnds},
		},
		{
			name:   "unknown cadence is another window",
			edit:   func(_, _, a map[string]any) { a["cadence"] = "monthly" },
			window: wantWindow{kind: "other", label: "Credits", usedPercent: 80, left: 6000, planEndsAt: planEnds},
		},
		{
			name:   "no plan end gives null",
			edit:   func(_, c, _ map[string]any) { delete(c, "expiresAt") },
			window: wantWindow{kind: "weekly", label: "Weekly credits", usedPercent: 80, left: 6000},
		},
		{
			// DLab sends subscriptionExpiresAt at the body root, beside credits (shape.txt:156).
			name: "root subscription end is the plan end when credits has none",
			edit: func(r, c, _ map[string]any) {
				delete(c, "expiresAt")
				r["subscriptionExpiresAt"] = "2026-12-20T05:30:00+05:30"
			},
			window: wantWindow{kind: "weekly", label: "Weekly credits", usedPercent: 80, left: 6000, planEndsAt: "2026-12-20T00:00:00Z"},
		},
		{
			name:   "zero period credits is unexpected",
			edit:   func(_, _, a map[string]any) { a["periodCredits"] = 0 },
			errMsg: "dlab usage: unexpected response",
		},
		{
			name:   "missing reset time is unexpected",
			edit:   func(_, _, a map[string]any) { delete(a, "nextResetAt") },
			errMsg: "dlab usage: unexpected response",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			newDLabFake(t, serveDLabBody(dlabUsageBodyJSON(t, tc.edit)))
			rr := getDLabQuota(newDLabQuotaServer(t), true)
			if tc.errMsg != "" {
				assertDLabError(t, rr, http.StatusBadGateway, tc.errMsg)
				return
			}
			if rr.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
			}
			got := decodeDLabAnswer(t, rr)
			window := got["accounts"].([]any)[0].(map[string]any)["windows"].([]any)[0].(map[string]any)
			dlab := got["dlab"].(map[string]any)
			if window["kind"] != tc.window.kind || window["label"] != tc.window.label || window["usedPercent"] != tc.window.usedPercent {
				t.Fatalf("window = %v, want %+v", window, tc.window)
			}
			if dlab["allowanceLeft"] != tc.window.left {
				t.Fatalf("allowanceLeft = %v, want %v", dlab["allowanceLeft"], tc.window.left)
			}
			if planEndsAt, present := dlab["planEndsAt"]; !present || planEndsAt != tc.window.planEndsAt {
				t.Fatalf("planEndsAt = %v (present=%t), want %v", planEndsAt, present, tc.window.planEndsAt)
			}
		})
	}
}

// Q3: who may call and what it needs.
func TestDLabQuotaWhoMayCallAndWhatItNeeds(t *testing.T) {
	t.Run("no client key gets the middleware 401 and no upstream request", func(t *testing.T) {
		fake := newDLabFake(t, serveDLabBody(dlabUsageBodyJSON(t, nil)))
		rr := getDLabQuota(newDLabQuotaServer(t), false)
		if rr.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401; body=%s", rr.Code, rr.Body.String())
		}
		if n := len(fake.requests()); n != 0 {
			t.Fatalf("fake DLab saw %d requests, want 0", n)
		}
	})
	t.Run("no DLab key in the config gets 503 and no upstream request", func(t *testing.T) {
		fake := newDLabFake(t, serveDLabBody(dlabUsageBodyJSON(t, nil)))
		server := newDLabQuotaServer(t, proxyconfig.CodexKey{BaseURL: "https://example.com/v1", APIKey: dlabTestKey})
		assertDLabError(t, getDLabQuota(server, true), http.StatusServiceUnavailable, "dlab usage: no DLab key in this proxy's config")
		if n := len(fake.requests()); n != 0 {
			t.Fatalf("fake DLab saw %d requests, want 0", n)
		}
	})
}

// Q4: the key never leaves on an upstream error.
func TestDLabQuotaKeyStaysOutOfUpstreamErrors(t *testing.T) {
	tests := []struct {
		name    string
		answer  http.HandlerFunc
		errText string
	}{
		{
			name: "500 with the request path in the body",
			answer: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(r.URL.EscapedPath() + " " + r.URL.Path))
			},
			errText: "dlab usage: http 500",
		},
		{
			name: "302 with the path in Location",
			answer: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Location", r.URL.EscapedPath())
				w.WriteHeader(http.StatusFound)
			},
			errText: "dlab usage: http 302",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			hook := captureAllLogs(t)
			fake := newDLabFake(t, tc.answer)
			rr := getDLabQuota(newDLabQuotaServer(t), true)
			assertDLabError(t, rr, http.StatusBadGateway, tc.errText)
			if n := len(fake.requests()); n != 1 {
				t.Fatalf("fake DLab saw %d requests, want 1", n)
			}
			assertNoDLabKeyLeak(t, rr, hook)
		})
	}
}

// Q5: the key never leaves on a dropped connection (the *url.Error case).
func TestDLabQuotaKeyStaysOutOfDroppedConnection(t *testing.T) {
	hook := captureAllLogs(t)
	newDLabFake(t, func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		_ = conn.Close()
	})
	rr := getDLabQuota(newDLabQuotaServer(t), true)
	assertDLabError(t, rr, http.StatusBadGateway, "dlab usage: unreachable")
	assertNoDLabKeyLeak(t, rr, hook)
}

// DLab's body is read up to 1 MiB; a valid object followed by more bytes than the cap is refused,
// not answered from its prefix.
func TestDLabQuotaBodyOverTheCapIsUnexpected(t *testing.T) {
	newDLabFake(t, serveDLabBody(dlabUsageBodyJSON(t, nil)+strings.Repeat(" ", 1<<20)))
	assertDLabError(t, getDLabQuota(newDLabQuotaServer(t), true), http.StatusBadGateway, "dlab usage: unexpected response")
}

// A burst of requests, then repeats within 5 minutes, make one DLab call. The fake holds the first
// call open until the test releases it.
func TestDLabQuotaBurstAndRepeatsMakeOneDLabCall(t *testing.T) {
	const burst = 8
	clock := useDLabClock(t)
	started := make(chan struct{}, burst)
	release := make(chan struct{})
	good := serveDLabBody(dlabUsageBodyJSON(t, nil))
	fake := newDLabFake(t, func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		<-release
		good(w, r)
	})
	server := newDLabQuotaServer(t)

	var wg sync.WaitGroup
	for range burst {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if rr := getDLabQuota(server, true); rr.Code != http.StatusOK {
				t.Errorf("burst status = %d, want 200; body=%s", rr.Code, rr.Body.String())
			}
		}()
	}
	<-started
	close(release)
	wg.Wait()

	clock.advance(dlabCacheTTL - time.Second)
	if rr := getDLabQuota(server, true); rr.Code != http.StatusOK {
		t.Fatalf("repeat status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}
	if n := len(fake.requests()); n != 1 {
		t.Fatalf("fake DLab saw %d requests, want 1", n)
	}
}

// After the 5 minutes a DLab 429 answers 200 with the last good answer, checkedAt unchanged,
// and the next 5 minutes make no further DLab call.
func TestDLabQuotaServesLastGoodWhenDLabLimitsAfterExpiry(t *testing.T) {
	clock := useDLabClock(t)
	var limited atomic.Bool
	good := serveDLabBody(dlabUsageBodyJSON(t, nil))
	fake := newDLabFake(t, func(w http.ResponseWriter, r *http.Request) {
		if limited.Load() {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		good(w, r)
	})
	server := newDLabQuotaServer(t)

	first := getDLabQuota(server, true)
	limited.Store(true)
	clock.advance(dlabCacheTTL)
	second := getDLabQuota(server, true)

	if second.Code != http.StatusOK || second.Body.String() != first.Body.String() {
		t.Fatalf("status = %d, want 200 with the first answer\n first: %s\nsecond: %s", second.Code, first.Body.String(), second.Body.String())
	}
	if checkedAt := decodeDLabAnswer(t, second)["dlab"].(map[string]any)["checkedAt"]; checkedAt != "2026-12-12T10:00:00Z" {
		t.Fatalf("checkedAt = %v, want the original read time 2026-12-12T10:00:00Z", checkedAt)
	}

	clock.advance(dlabCacheTTL - time.Second)
	if third := getDLabQuota(server, true); third.Code != http.StatusOK || third.Body.String() != first.Body.String() {
		t.Fatalf("request inside the wait: status = %d, body=%s", third.Code, third.Body.String())
	}
	if n := len(fake.requests()); n != 2 {
		t.Fatalf("fake DLab saw %d requests, want 2 (the read and the one 429)", n)
	}
}
