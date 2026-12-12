package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A check that reports ok: on a wrong model list hides a routing or config regression.
func TestModelListComparison(t *testing.T) {
	want := []string{"gpt-a", "gpt-b", "gpt-c"}
	tests := []struct {
		name    string
		body    string
		wantErr bool
	}{
		{"exact, any order", `{"data":[{"id":"gpt-c"},{"id":"gpt-a"},{"id":"gpt-b"}]}`, false},
		{"gemini route", `{"models":[{"name":"models/gpt-a"},{"name":"models/gpt-b"},{"name":"models/gpt-c"}]}`, false},
		{"one id missing", `{"data":[{"id":"gpt-a"},{"id":"gpt-b"}]}`, true},
		{"one id extra", `{"data":[{"id":"gpt-a"},{"id":"gpt-b"},{"id":"gpt-c"},{"id":"gpt-d"}]}`, true},
		{"one id repeated", `{"data":[{"id":"gpt-a"},{"id":"gpt-b"},{"id":"gpt-c"},{"id":"gpt-c"}]}`, true},
		{"empty list", `{"data":[]}`, true},
		{"not json", `<html>502</html>`, true},
		{"neither field", `{"error":"x"}`, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := modelIDs([]byte(tt.body))
			if err == nil {
				err = compareModels(want, got)
			}
			if (err != nil) != tt.wantErr {
				t.Fatalf("error = %v, want error: %v", err, tt.wantErr)
			}
		})
	}
}

// A key in stdout, stderr, or an error reaches logs and scrollback. The canary is the key the
// Keychain returns and also a codex-api-key value in each config, so a printed config value fails too.
func TestKeyNeverPrinted(t *testing.T) {
	const canary = "CANARY-7f3a91c2-do-not-print"
	var seenKey string
	unauthorized := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			seenKey = r.Header.Get("Authorization")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
	}))
	defer unauthorized.Close()
	redirectHits := 0
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { redirectHits++ }))
	defer target.Close()
	redirecting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			http.Redirect(w, r, target.URL+"/leak", http.StatusFound)
		}
	}))
	defer redirecting.Close()
	// A login proxy: one login resting on its plan limit passes with a note, one cooled by a 401 fails.
	retryAt := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	var loginsKey string
	logins := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/healthz":
		case r.Header.Get("Authorization") == "":
			w.WriteHeader(http.StatusUnauthorized)
		case r.URL.Path == "/v1/models":
			_, _ = io.WriteString(w, `{"data":[{"id":"claude-x"}]}`)
		case r.URL.Path == "/v8/management/credentials":
			loginsKey = r.Header.Get("Authorization")
			_, _ = fmt.Fprintf(w, `{"files":[
				{"name":"a-401.json","status":"error","cooldowns":[{"scope":"credential","reason":"unauthorized","retry_at":%q}]},
				{"name":"b-quota.json","status":"error","cooldowns":[{"scope":"credential","reason":"credential_quota","retry_at":%q}]}]}`, retryAt, retryAt)
		}
	}))
	defer logins.Close()
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedPort := closed.Addr().(*net.TCPAddr).Port
	_ = closed.Close()

	home := t.TempDir()
	ports := map[string]int{
		"refused":      closedPort,
		"redirect":     redirecting.Listener.Addr().(*net.TCPAddr).Port,
		"unauthorized": unauthorized.Listener.Addr().(*net.TCPAddr).Port,
		"logins":       logins.Listener.Addr().(*net.TCPAddr).Port,
	}
	for name, port := range ports {
		dir := filepath.Join(home, proxyRootRel, name)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		upstream := `codex-api-key:
  - api-key: %q
    base-url: "http://127.0.0.1:1"
    models:
      - {name: "m", alias: "m"}
`
		if name == "logins" { // no model alias, so it is a login proxy
			upstream = "claude-api-key:\n  - api-key: %q\n    base-url: \"http://127.0.0.1:1\"\n"
			for _, f := range []string{"a-401.json", "b-quota.json"} {
				if err := os.MkdirAll(filepath.Join(dir, "auths"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "auths", f), []byte("{}"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
		}
		cfg := fmt.Sprintf(`host: "127.0.0.1"
port: %d
auth-dir: %q
api-keys: ["client-key"]
remote-management:
  secret-key: "management-secret"
`+upstream, port, filepath.Join(dir, "auths"), canary)
		if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(cfg), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	var out, errw bytes.Buffer
	var argv []string
	tl := &tool{
		home: home, out: &out, errw: &errw, http: newHTTPClient(),
		runCmd: func(_ context.Context, c cmdSpec) ([]byte, error) {
			argv = append(argv, c.name+" "+strings.Join(c.args, " ")+" "+strings.Join(c.env, " "))
			return []byte(canary + "\n"), nil
		},
	}
	ctx := context.Background()
	if code := tl.run(ctx, []string{"check", "unauthorized", "redirect", "refused", "logins"}); code != 1 {
		t.Errorf("check exit = %d, want 1", code)
	}
	if loginsKey != "Bearer "+canary {
		t.Errorf("the management key never reached the login list (%q)", loginsKey)
	}
	if got := out.String(); !strings.Contains(got, "fail: logins a-401.json status") ||
		!strings.Contains(got, "note: logins b-quota.json rests until") || strings.Contains(got, "fail: logins b-quota.json") {
		t.Errorf("a 401 cooldown must fail and a credential_quota rest must pass with a note:\n%s", got)
	}
	for _, name := range []string{"unauthorized", "redirect", "refused"} {
		if code := tl.run(ctx, []string{"mgmt", name, "GET", "/v8/management/credentials"}); code != 1 {
			t.Errorf("mgmt %s exit = %d, want 1", name, code)
		}
	}

	if seenKey != "Bearer "+canary {
		t.Fatalf("the key never reached the 401 server (%q), so the test proves nothing", seenKey)
	}
	if redirectHits != 0 {
		t.Errorf("a redirect was followed: %d request(s) reached its target", redirectHits)
	}
	all := out.String() + errw.String() + strings.Join(argv, "\n") + fmt.Sprintf("%v %s %+v %#v", secret(canary), secret(canary), secret(canary), secret(canary))
	if strings.Contains(all, canary) {
		t.Errorf("the key reached output or a command line:\n%s", all)
	}
}
