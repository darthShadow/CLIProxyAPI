package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

const proxyRootRel = ".local/share/cliproxy"

var istZone = time.FixedZone("IST", 5*3600+1800)

// proxy holds what check and mgmt copy out of one rendered config under
// ~/.local/share/cliproxy/<name>: the port, the resolved auth-dir, the model aliases, and the
// codex entry's base-url and model count. Nothing else of the config is kept.
type proxy struct {
	name        string
	port        int
	authDir     string
	aliases     []string // a proxy with none is a login proxy
	codexKeys   int
	codexBase   string
	codexModels int
}

// aliasesOf returns the model names a config declares.
func aliasesOf(cfg *config.Config) []string {
	var out []string
	for _, k := range cfg.CodexKey {
		for _, m := range k.Models {
			out = append(out, m.Alias)
		}
	}
	for _, c := range cfg.OpenAICompatibility {
		for _, m := range c.Models {
			out = append(out, m.Alias)
		}
	}
	return out
}

// loadProxy reads one config as bytes and parses it with ParseConfigBytes, which never writes.
// A non-empty reason is the text after the proxy name in a fail: line; it never holds parser text.
func (t *tool) loadProxy(name string) (proxy, string) {
	data, err := os.ReadFile(filepath.Join(t.home, proxyRootRel, name, "config.yaml"))
	if err != nil {
		return proxy{}, "has no config.yaml under ~/.local/share/cliproxy/" + name
	}
	cfg, err := config.ParseConfigBytes(data)
	if err != nil {
		return proxy{}, "config.yaml does not parse; run cpactl rehearse to see why"
	}
	if cfg.Port <= 0 {
		return proxy{}, "config.yaml names no port"
	}
	p := proxy{name: name, port: cfg.Port, aliases: aliasesOf(cfg), codexKeys: len(cfg.CodexKey), authDir: cfg.AuthDir}
	if p.authDir == "" {
		p.authDir = config.DefaultAuthDir
	}
	if rest, ok := strings.CutPrefix(p.authDir, "~"); ok {
		p.authDir = filepath.Join(t.home, rest) // the tool's home, as for every other path
	}
	if len(cfg.CodexKey) > 0 {
		p.codexBase, p.codexModels = cfg.CodexKey[0].BaseURL, len(cfg.CodexKey[0].Models)
	}
	return p, ""
}

// discover returns the named proxies, or every folder holding a config.yaml.
func (t *tool) discover(rep *report, names []string) []proxy {
	if len(names) == 0 {
		entries, _ := os.ReadDir(filepath.Join(t.home, proxyRootRel))
		for _, e := range entries {
			if _, err := os.Stat(filepath.Join(t.home, proxyRootRel, e.Name(), "config.yaml")); err == nil && validName(e.Name()) {
				names = append(names, e.Name())
			}
		}
		if len(names) == 0 {
			rep.fail("no proxy found under ~/.local/share/cliproxy")
			return nil
		}
	}
	var out []proxy
	seen := map[string]bool{}
	for _, name := range names {
		if seen[name] {
			continue // a repeated name would repeat its management attempts
		}
		seen[name] = true
		if !validName(name) {
			rep.fail("%s is not a proxy folder name", name)
			continue
		}
		p, reason := t.loadProxy(name)
		if reason != "" {
			rep.fail("%s %s", name, reason)
			continue
		}
		out = append(out, p)
	}
	return out
}

func (t *tool) check(ctx context.Context, args []string) int {
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			return t.usageError("check takes proxy names only")
		}
	}
	rep := &report{w: t.out}
	for _, p := range t.discover(rep, args) {
		t.checkProxy(ctx, rep, p)
	}
	if rep.fails > 0 {
		return 1
	}
	return 0
}

// checkProxy runs the checks for one proxy in order; a failure ends that proxy's later checks.
func (t *tool) checkProxy(ctx context.Context, rep *report, p proxy) {
	port := p.port
	failf := func(what, f string, a ...any) { rep.fail("%s %s: %s", p.name, what, fmt.Sprintf(f, a...)) }

	r, err := t.call(ctx, http.MethodGet, port, "/healthz", auth{}, "")
	switch {
	case err != nil:
		rep.fail("%s not listening on 127.0.0.1:%d", p.name, port)
		return
	case r.status != http.StatusOK:
		failf("healthz", "status %d", r.status)
		return
	}
	rep.ok("%s answers on 127.0.0.1:%d", p.name, port)

	proxyKey, err := t.keyring(ctx, "cliproxy-"+p.name, "proxy-key")
	if err != nil {
		failf("proxy key", "%v", err)
		return
	}
	r, err = t.call(ctx, http.MethodGet, port, "/v1/models", auth{key: proxyKey}, "")
	if err != nil {
		failf("/v1/models", "%v", err)
		return
	}
	if r.status != http.StatusOK {
		failf("/v1/models", "status %d", r.status)
		return
	}
	ids, err := modelIDs(r.body)
	if err != nil {
		failf("/v1/models", "%v", err)
		return
	}
	want := p.aliases
	if len(want) > 0 {
		if err := compareModels(want, ids); err != nil {
			failf("/v1/models", "%v", err)
			return
		}
		rep.ok("%s lists exactly the %d models its config names", p.name, len(want))
	} else {
		if len(ids) == 0 {
			failf("/v1/models", "lists no model")
			return
		}
		rep.ok("%s lists %d models", p.name, len(ids))
	}

	r, err = t.call(ctx, http.MethodGet, port, "/v1/models", auth{}, "")
	if err != nil || r.status != http.StatusUnauthorized {
		failf("no-key request", "want status 401, got %s", statusOrErr(r, err))
		return
	}
	rep.ok("%s refuses a request with no key (401)", p.name)

	if len(want) > 0 && p.codexKeys == 0 {
		return // an exact-list proxy without a DLab entry has no management check
	}
	mk := &mgmtReader{t: t, ctx: ctx, port: port, name: p.name, rep: rep}
	if mk.key, err = t.keyring(ctx, "cliproxy-"+p.name, "management-key"); err != nil {
		failf("management key", "%v", err)
		return
	}
	if p.codexKeys > 0 {
		t.checkCodexEntry(mk, p)
		return
	}
	t.checkLogins(mk, p)
}

func statusOrErr(r reply, err error) string {
	if err != nil {
		return err.Error()
	}
	return fmt.Sprintf("status %d", r.status)
}

// mgmtReader makes the read-only management calls of one proxy. After one refusal it makes no
// more: five refused keys ban 127.0.0.1 from that proxy's management API for 30 minutes.
type mgmtReader struct {
	t    *tool
	ctx  context.Context
	port int
	name string
	key  secret
	rep  *report
}

// get returns the 2xx body; on any other outcome it prints the fail: line and returns false.
func (m *mgmtReader) get(path string) ([]byte, bool) {
	r, err := m.t.call(m.ctx, http.MethodGet, m.port, path, auth{key: m.key}, "")
	switch {
	case err != nil:
		m.rep.fail("%s %s: %v", m.name, path, err)
	case r.status == http.StatusUnauthorized || r.status == http.StatusForbidden:
		m.rep.fail("%s management key refused; 5 refusals ban 127.0.0.1 from its management API for 30 minutes", m.name)
	case r.status/100 != 2:
		m.rep.fail("%s %s: status %d", m.name, path, r.status)
	default:
		return r.body, true
	}
	return nil, false
}

// checkCodexEntry checks the DLab entry. The reply's api-key value is not decoded, so it is never held.
func (t *tool) checkCodexEntry(m *mgmtReader, p proxy) {
	body, ok := m.get("/v8/management/config/api-keys/codex")
	if !ok {
		return
	}
	var groups []struct {
		BaseURL string `json:"base-url"`
		Keys    []struct {
			AuthIndex string `json:"auth_index"`
		} `json:"keys"`
		Models []json.RawMessage `json:"models"`
	}
	if err := json.Unmarshal(body, &groups); err != nil {
		m.rep.fail("%s DLab entry: reply does not parse", p.name)
		return
	}
	switch {
	case len(groups) != 1 || p.codexKeys != 1:
		m.rep.fail("%s DLab entry: want one entry, proxy has %d and config has %d", p.name, len(groups), p.codexKeys)
	case groups[0].BaseURL != p.codexBase:
		m.rep.fail("%s DLab entry: base-url differs from the config's", p.name)
	case len(groups[0].Models) != p.codexModels:
		m.rep.fail("%s DLab entry: %d models loaded, config names %d", p.name, len(groups[0].Models), p.codexModels)
	case len(groups[0].Keys) != 1 || groups[0].Keys[0].AuthIndex == "":
		m.rep.fail("%s DLab entry: no auth_index", p.name)
	default:
		m.rep.ok("%s DLab entry loaded for %d models", p.name, p.codexModels)
	}
}

type credential struct {
	Name           string `json:"name"`
	Status         string `json:"status"`
	Disabled       bool   `json:"disabled"`
	RequiresSignIn bool   `json:"requires_sign_in"`
	LastRefresh    string `json:"last_refresh"`
	Cooldowns      []struct {
		Scope   string `json:"scope"`
		Reason  string `json:"reason"`
		RetryAt string `json:"retry_at"`
	} `json:"cooldowns"`
}

// planLimitRest returns when a login's plan-limit rest ends. Only an error status holding a
// credential-scope cooldown with reason credential_quota counts; a 401, an invalid_grant, or any
// other cooldown also sets error and a retry time, but the login needs attention.
func planLimitRest(c credential, now time.Time) (time.Time, bool) {
	if c.Status != "error" {
		return time.Time{}, false
	}
	for _, cd := range c.Cooldowns {
		if until, err := time.Parse(time.RFC3339, cd.RetryAt); err == nil && cd.Scope == "credential" && cd.Reason == "credential_quota" && until.After(now) {
			return until, true
		}
	}
	return time.Time{}, false
}

// checkLogins compares the proxy's login list with the file names in auth-dir (names only, never
// the files) and checks each login's state and each companion's model list.
func (t *tool) checkLogins(m *mgmtReader, p proxy) {
	body, ok := m.get("/v8/management/credentials")
	if !ok {
		return
	}
	var list struct {
		Files []credential `json:"files"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		m.rep.fail("%s credentials: reply does not parse", p.name)
		return
	}
	entries, err := os.ReadDir(p.authDir)
	if err != nil {
		m.rep.fail("%s credentials: cannot read auth-dir", p.name)
		return
	}
	var onDisk, listed []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") {
			onDisk = append(onDisk, e.Name())
		}
	}
	for _, c := range list.Files {
		listed = append(listed, c.Name)
	}
	if err := compareSets(onDisk, listed); err != nil {
		m.rep.fail("%s credentials: %v (auths/ vs proxy list)", p.name, err)
		return
	}
	var notes []string
	bad := false
	for _, c := range list.Files {
		until, resting := planLimitRest(c, time.Now())
		switch {
		case c.Disabled:
			m.rep.fail("%s %s is disabled", p.name, c.Name)
			bad = true
		case c.RequiresSignIn:
			m.rep.fail("%s %s needs sign-in", p.name, c.Name)
			bad = true
		case c.Status == "active":
		case resting: // a login resting on a plan limit reports status=error until its retry time
			notes = append(notes, fmt.Sprintf("%s %s rests until %s (%s UTC) (plan limit)", p.name, c.Name,
				until.In(istZone).Format("2006-01-02 15:04 IST"), until.UTC().Format("15:04")))
		default:
			m.rep.fail("%s %s status %q needs attention", p.name, c.Name, c.Status)
			bad = true
		}
	}
	if !bad {
		m.rep.ok("%s %d logins match auths/, each active and enabled", p.name, len(list.Files))
	}
	for _, n := range notes {
		m.rep.note("%s", n)
	}
	if bad {
		return // a failure ends the proxy's later checks
	}
	t.checkCompanions(m, p, list.Files)
}

// checkCompanions checks each reads- companion: once refreshed after cpa was installed it lists no model.
func (t *tool) checkCompanions(m *mgmtReader, p proxy, files []credential) {
	var installed time.Time
	for _, c := range files {
		if !strings.HasPrefix(c.Name, "reads-") {
			continue
		}
		if installed.IsZero() {
			info, err := os.Stat(filepath.Join(t.home, ".local/bin/cpa"))
			if err != nil {
				m.rep.fail("%s companion %s: cannot stat ~/.local/bin/cpa", p.name, c.Name)
				return
			}
			installed = info.ModTime()
		}
		refreshed, err := time.Parse(time.RFC3339, c.LastRefresh)
		if err != nil || !refreshed.After(installed) {
			m.rep.skip("%s companion %s not refreshed since cpa was installed", p.name, c.Name)
			continue
		}
		body, ok := m.get("/v8/management/credentials/models?name=" + url.QueryEscape(c.Name))
		if !ok {
			return
		}
		var models struct {
			Models *[]json.RawMessage `json:"models"`
		}
		if err := json.Unmarshal(body, &models); err != nil || models.Models == nil {
			m.rep.fail("%s companion %s: reply does not parse", p.name, c.Name)
			return
		}
		if n := len(*models.Models); n != 0 {
			m.rep.fail("%s companion %s: want no models, got %d", p.name, c.Name, n)
			continue
		}
		m.rep.ok("%s companion %s lists no models", p.name, c.Name)
	}
}

// modelIDs reads a model list from either route: OpenAI's {"data":[{"id"}]} or Gemini's
// {"models":[{"name":"models/<id>"}]}. A reply holding neither is malformed.
func modelIDs(body []byte) ([]string, error) {
	var reply struct {
		Data *[]struct {
			ID string `json:"id"`
		} `json:"data"`
		Models *[]struct {
			Name string `json:"name"`
		} `json:"models"`
	}
	if err := json.Unmarshal(body, &reply); err != nil || (reply.Data == nil && reply.Models == nil) {
		return nil, fmt.Errorf("malformed model list")
	}
	ids := []string{}
	if reply.Data != nil {
		for _, m := range *reply.Data {
			ids = append(ids, m.ID)
		}
	}
	if reply.Models != nil {
		for _, m := range *reply.Models {
			ids = append(ids, strings.TrimPrefix(m.Name, "models/"))
		}
	}
	return ids, nil
}

// compareModels fails on any id missing from, extra in, or repeated in got.
func compareModels(want, got []string) error {
	return diffSets("model", want, got)
}

func compareSets(want, got []string) error { return diffSets("file", want, got) }

func diffSets(kind string, want, got []string) error {
	var missing, extra, dup []string
	seen := map[string]bool{}
	for _, g := range got {
		if seen[g] && !slices.Contains(dup, g) {
			dup = append(dup, g)
		}
		seen[g] = true
	}
	for _, w := range want {
		if !seen[w] {
			missing = append(missing, w)
		}
	}
	for g := range seen {
		if !slices.Contains(want, g) {
			extra = append(extra, g)
		}
	}
	if len(missing)+len(extra)+len(dup) == 0 {
		return nil
	}
	slices.Sort(extra)
	return fmt.Errorf("%s list differs: missing %v, extra %v, duplicate %v", kind, missing, extra, dup)
}
