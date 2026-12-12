package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/regexp"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"gopkg.in/yaml.v3"
)

// closedUpstream is a loopback port nothing listens on: a rehearsed proxy's only upstream.
const closedUpstream = "http://127.0.0.1:1"

// The title model of the agy proxy has a row; its request must reach the closed upstream, not the local 400.
const agyTitleModel = "gemini-3.1-flash-lite-preview"

var (
	rehearsedProxies = []struct {
		name string
		port int
	}{{"personal", 18317}, {"work", 18318}, {"codex", 18319}, {"agy", 18320}}

	keyringCall = regexp.MustCompile(`\{\{ keyring "([^"]+)" "([^"]+)" \| quote \}\}`)

	// upstreamLists are the config lists whose items name an upstream by base-url.
	upstreamLists = []string{"claude-api-key", "gemini-api-key", "interactions-api-key", "codex-api-key", "xai-api-key", "meta-api-key", "vertex-api-key", "openai-compatibility"}
)

// rehearsed is one scratch proxy: its rendered config, its folder, and the process running it.
type rehearsed struct {
	name string
	port int
	dir  string
	cfg  *config.Config
	tree *yaml.Node
	cmd  *exec.Cmd
	done chan struct{}
}

func (p *rehearsed) key() secret { return secret("placeholder-cliproxy-" + p.name + "-proxy-key") }

type rehearsal struct {
	t       *tool
	rep     *report
	run     string // the fresh folder this run owns
	cpa     string
	wt      string
	proxies []*rehearsed
}

func (t *tool) rehearse(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("rehearse", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	wt := fs.String("working-tree", "", "")
	out := fs.String("out", "", "")
	templates := fs.String("templates", "", "")
	cpa := fs.String("cpa", filepath.Join(t.home, ".local/bin/cpa"), "")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || *wt == "" || *out == "" {
		return t.usageError("rehearse needs --working-tree and --out")
	}
	if *templates == "" {
		*templates = filepath.Join(*wt, "home/dot_local/private_share/cliproxy")
	}
	rep := &report{w: t.out}
	runDir, err := freshRunDir(*out)
	if err != nil {
		rep.fail("--out: %v", err)
		return 1
	}
	if abs, err := filepath.Abs(*cpa); err == nil {
		*cpa = abs // the child runs from its own folder, so a relative path would not resolve
	}
	if info, err := os.Stat(*cpa); err != nil || info.IsDir() || info.Mode()&0o111 == 0 {
		rep.fail("cpa binary missing or not executable: %s", *cpa)
		return 1
	}
	r := &rehearsal{t: t, rep: rep, run: runDir, cpa: *cpa, wt: *wt}
	defer r.stopAll()
	if r.prepare(ctx, *templates) && r.startAll(ctx) {
		r.checkRows(ctx)
	}
	if rep.fails > 0 {
		rep.line("fail", "%d check(s) failed; logs in %s", rep.fails, runDir)
		return 1
	}
	rep.ok("all checks passed; logs in %s", runDir)
	return 0
}

// freshRunDir creates a new folder under out, which must resolve under $TMPDIR or /slate.
func freshRunDir(out string) (string, error) {
	abs, err := filepath.Abs(out)
	if err != nil {
		return "", err
	}
	existing, rest := abs, ""
	for {
		if _, err := os.Lstat(existing); err == nil {
			break
		}
		rest = filepath.Join(filepath.Base(existing), rest)
		existing = filepath.Dir(existing)
	}
	real, err := filepath.EvalSymlinks(existing)
	if err != nil {
		return "", err
	}
	full := filepath.Join(real, rest)
	for _, root := range []string{os.Getenv("TMPDIR"), "/slate"} {
		if root == "" {
			continue
		}
		if resolved, err := filepath.EvalSymlinks(root); err == nil && (full == resolved || strings.HasPrefix(full, resolved+"/")) {
			if err := os.MkdirAll(full, 0o700); err != nil {
				return "", err
			}
			return os.MkdirTemp(full, "rehearse-")
		}
	}
	return "", fmt.Errorf("%s is not under $TMPDIR or /slate", out)
}

// prepare renders, rewrites, and validates every proxy config; it starts nothing.
func (r *rehearsal) prepare(ctx context.Context, templates string) bool {
	for _, d := range []string{"home", "tmp", "usage", "chezmoi/src"} {
		if err := os.MkdirAll(filepath.Join(r.run, d), 0o700); err != nil {
			r.rep.fail("scratch folder: %v", err)
			return false
		}
	}
	cz := filepath.Join(r.run, "chezmoi")
	if err := os.WriteFile(filepath.Join(cz, "config.toml"), []byte("[data]\n"), 0o600); err != nil {
		r.rep.fail("scratch chezmoi config: %v", err)
		return false
	}
	ok := true
	for _, spec := range rehearsedProxies {
		p := &rehearsed{name: spec.name, port: spec.port, dir: filepath.Join(r.run, spec.name)}
		if err := r.render(ctx, p, filepath.Join(templates, spec.name, "private_config.yaml.tmpl")); err != nil {
			r.rep.fail("%s %v", p.name, err)
			ok = false
			continue
		}
		r.rep.ok("%s renders with placeholder keys, parses, and every upstream is %s", p.name, closedUpstream)
		r.proxies = append(r.proxies, p)
	}
	return ok
}

func (r *rehearsal) render(ctx context.Context, p *rehearsed, tmpl string) error {
	raw, err := os.ReadFile(tmpl)
	if err != nil {
		return fmt.Errorf("template missing: %s", tmpl)
	}
	stub := keyringCall.ReplaceAllString(string(raw), `"placeholder-${1}-${2}"`)
	// An independent scan: any keyring call the pattern missed would read the real Keychain.
	if strings.Contains(stub, "keyring") {
		return fmt.Errorf("template still holds a keyring call after stubbing; nothing rendered")
	}
	for _, d := range []string{"auths", "work/logs", "static"} {
		if err := os.MkdirAll(filepath.Join(p.dir, d), 0o700); err != nil {
			return err
		}
	}
	cz := filepath.Join(r.run, "chezmoi")
	rendered, err := r.t.runCmd(ctx, cmdSpec{
		name: "chezmoi",
		args: []string{"--source", filepath.Join(cz, "src"), "--working-tree", r.wt, "--config", filepath.Join(cz, "config.toml"),
			"--destination", filepath.Join(cz, "dest"), "--cache", filepath.Join(cz, "cache"),
			"--persistent-state", filepath.Join(cz, "state.boltdb"), "--no-tty", "execute-template"},
		env:   []string{"PATH=" + os.Getenv("PATH"), "HOME=" + filepath.Join(r.run, "home"), "TMPDIR=" + filepath.Join(r.run, "tmp")},
		stdin: []byte(stub),
	})
	if err != nil {
		return fmt.Errorf("template failed to render: %v", err)
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(rendered, &doc); err != nil || len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return fmt.Errorf("rendered config is not a YAML map")
	}
	root := doc.Content[0]
	setScalar(root, "port", strconv.Itoa(p.port), "!!int")
	setScalar(root, "auth-dir", filepath.Join(p.dir, "auths"), "!!str")
	for _, list := range upstreamLists {
		if seq := mapGet(root, list); seq != nil && seq.Kind == yaml.SequenceNode {
			for _, item := range seq.Content {
				if mapGet(item, "base-url") != nil {
					setScalar(item, "base-url", closedUpstream, "!!str")
				}
			}
		}
	}
	data, err := yaml.Marshal(&doc)
	if err != nil {
		return fmt.Errorf("cannot write the rewritten config: %v", err)
	}
	if err := os.WriteFile(filepath.Join(p.dir, "config.yaml"), data, 0o600); err != nil {
		return err
	}
	cfg, err := config.ParseConfigBytes(data)
	if err != nil {
		return fmt.Errorf("config.yaml does not parse: %v", err)
	}
	// Refuse to start unless every upstream, absent or defaulted ones included, is the closed endpoint.
	var urls []string
	for _, k := range cfg.ClaudeKey {
		urls = append(urls, k.BaseURL)
	}
	for _, k := range cfg.GeminiKey {
		urls = append(urls, k.BaseURL)
	}
	for _, k := range cfg.InteractionsKey {
		urls = append(urls, k.BaseURL)
	}
	for _, k := range cfg.CodexKey {
		urls = append(urls, k.BaseURL)
	}
	for _, k := range cfg.XAIKey {
		urls = append(urls, k.BaseURL)
	}
	for _, k := range cfg.MetaKey {
		urls = append(urls, k.BaseURL)
	}
	for _, k := range cfg.VertexCompatAPIKey {
		urls = append(urls, k.BaseURL)
	}
	for _, c := range cfg.OpenAICompatibility {
		urls = append(urls, c.BaseURL)
	}
	for _, u := range urls {
		if u != closedUpstream {
			return fmt.Errorf("refusing to start: an upstream base-url is %q, not %s", u, closedUpstream)
		}
	}
	p.cfg, p.tree = cfg, root
	return nil
}

func mapGet(m *yaml.Node, key string) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

func setScalar(m *yaml.Node, key, value, tag string) {
	node := mapGet(m, key)
	if node == nil {
		m.Content = append(m.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: key, Tag: "!!str"}, &yaml.Node{Kind: yaml.ScalarNode})
		node = m.Content[len(m.Content)-1]
	}
	*node = yaml.Node{Kind: yaml.ScalarNode, Tag: tag, Value: value}
}

func (r *rehearsal) startAll(ctx context.Context) bool {
	for _, p := range r.proxies {
		if err := r.start(ctx, p); err != nil {
			r.rep.fail("%s %v", p.name, err)
			return false
		}
		r.rep.ok("%s ready on 127.0.0.1:%d (pid %d)", p.name, p.port, p.cmd.Process.Pid)
	}
	return true
}

// start runs the cpa with an explicit environment and waits until it is the one answering its port.
func (r *rehearsal) start(ctx context.Context, p *rehearsed) error {
	logPath := filepath.Join(p.dir, "cpa.log")
	logf, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = logf.Close() }()
	cmd := exec.Command(r.cpa, "-config", filepath.Join(p.dir, "config.yaml"), "-local-model")
	cmd.Dir = filepath.Join(p.dir, "work")
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"TMPDIR=" + filepath.Join(r.run, "tmp"),
		"HOME=" + filepath.Join(r.run, "home"),
		"CPA_USAGE_DIR=" + filepath.Join(r.run, "usage"),
		"MANAGEMENT_STATIC_PATH=" + filepath.Join(p.dir, "static/management.html"),
	}
	cmd.Stdout, cmd.Stderr = logf, logf
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("cannot start %s: %v", r.cpa, err)
	}
	p.cmd, p.done = cmd, make(chan struct{})
	go func() { _ = cmd.Wait(); close(p.done) }()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-p.done:
			return fmt.Errorf("proxy exited early; see %s", logPath)
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		if rp, err := r.t.call(ctx, http.MethodGet, p.port, "/healthz", auth{}, ""); err == nil && rp.status == http.StatusOK {
			pids, _ := r.listeners(ctx, p.port)
			if i := slices.IndexFunc(pids, func(pid int) bool { return pid != cmd.Process.Pid }); i >= 0 {
				return fmt.Errorf("port %d is held by pid %d", p.port, pids[i])
			}
			if len(pids) > 0 {
				return nil
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	return fmt.Errorf("did not become ready on %d; see %s", p.port, logPath)
}

// listeners returns the pids and the local addresses listening on a TCP port.
func (r *rehearsal) listeners(ctx context.Context, port int) (pids []int, addrs []string) {
	out, _ := r.t.runCmd(ctx, cmdSpec{name: "lsof", args: []string{"-nP", "-iTCP:" + strconv.Itoa(port), "-sTCP:LISTEN", "-Fpn"}})
	for line := range strings.SplitSeq(string(out), "\n") {
		switch {
		case strings.HasPrefix(line, "p"):
			if pid, err := strconv.Atoi(line[1:]); err == nil && !slices.Contains(pids, pid) {
				pids = append(pids, pid)
			}
		case strings.HasPrefix(line, "n"):
			if !slices.Contains(addrs, line[1:]) {
				addrs = append(addrs, line[1:])
			}
		}
	}
	return pids, addrs
}

// stopAll stops only the processes this run started.
func (r *rehearsal) stopAll() {
	for _, p := range r.proxies {
		if p.cmd == nil {
			continue
		}
		_ = p.cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-p.done:
		case <-time.After(10 * time.Second):
			_ = p.cmd.Process.Kill()
			<-p.done
		}
	}
}

func (r *rehearsal) row(ok bool, what, detail string) {
	if ok {
		r.rep.ok("%s", what)
		return
	}
	if detail != "" {
		what += " (" + detail + ")"
	}
	r.rep.fail("%s", what)
}

// send makes one request; a connection error reads as status 0.
func (r *rehearsal) send(ctx context.Context, p *rehearsed, method, path string, a auth, body string) reply {
	rp, err := r.t.call(ctx, method, p.port, path, a, body)
	if err != nil {
		return reply{}
	}
	return rp
}

// ids returns the model ids of a 200 reply.
func ids(rp reply) ([]string, error) {
	if rp.status != http.StatusOK {
		return nil, fmt.Errorf("status %d", rp.status)
	}
	return modelIDs(rp.body)
}

// detail is the text after a failed row: the error, else the ids that were listed.
func detail(err error, list []string) string {
	if err != nil {
		return err.Error()
	}
	return strings.Join(list, ",")
}

func hasPrefix(list []string, prefixes ...string) bool {
	return slices.ContainsFunc(list, func(s string) bool {
		return slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(s, p) })
	})
}

func (r *rehearsal) checkRows(ctx context.Context) {
	byName := map[string]*rehearsed{}
	for _, p := range r.proxies {
		byName[p.name] = p
	}
	bearer := func(p *rehearsed) auth { return auth{key: p.key()} }
	status := func(rp reply) string { return fmt.Sprintf("status %d", rp.status) }

	for _, name := range []string{"personal", "work"} {
		p := byName[name]
		list, err := ids(r.send(ctx, p, http.MethodGet, "/v1/models", bearer(p), ""))
		// A rehearsal holds no login, so the list may be empty; the check is the absence of gpt- ids.
		r.row(err == nil && !hasPrefix(list, "gpt-"), name+" /v1/models lists no gpt- id", detail(err, list))
	}

	codex := byName["codex"]
	list, err := ids(r.send(ctx, codex, http.MethodGet, "/v1/models", bearer(codex), ""))
	slugs, errCat := r.catalogSlugs()
	if err == nil && errCat == nil {
		err = compareModels(slugs, list)
		if len(slugs) == 0 {
			err = fmt.Errorf("the catalog lists no model")
		}
	} else if errCat != nil {
		err = errCat
	}
	r.row(err == nil, fmt.Sprintf("codex /v1/models lists exactly the catalog's %d slugs", len(slugs)), detail(err, nil))
	for _, model := range []string{"claude-opus-5-5", "gemini-4-neon"} {
		rp := r.send(ctx, codex, http.MethodPost, "/v1/responses", bearer(codex), fmt.Sprintf(`{"model":%q,"input":"hi"}`, model))
		var e struct {
			Error struct{ Code, Message string }
		}
		_ = json.Unmarshal(rp.body, &e)
		r.row(rp.status == 400 && e.Error.Code == "model_not_found" && e.Error.Message == "unknown provider for model "+model,
			"codex answers "+model+" with a local 400 model_not_found", status(rp))
	}
	// An empty api-keys list accepts every request, so only a refusal check catches it.
	rp := r.send(ctx, codex, http.MethodGet, "/v1/models", auth{}, "")
	r.row(rp.status == 401, "codex /v1/models with no key answers 401", status(rp))
	rp = r.send(ctx, codex, http.MethodGet, "/v1/models", bearer(byName["personal"]), "")
	r.row(rp.status == 401, "codex /v1/models with the personal key answers 401", status(rp))
	rp = r.send(ctx, codex, http.MethodGet, "/v8/management/credentials", bearer(codex), "")
	r.row(rp.status == 401, "codex management call with the client key answers 401", status(rp))

	agy := byName["agy"]
	gemini := auth{key: agy.key(), google: true}
	want := aliasesOf(agy.cfg)
	list, err = ids(r.send(ctx, agy, http.MethodGet, "/v1beta/models", gemini, ""))
	if err == nil {
		err = compareModels(want, list)
	}
	r.row(err == nil && !hasPrefix(list, "gpt-", "claude-"), fmt.Sprintf("agy /v1beta/models lists exactly its %d aliases, no gpt- or claude- id", len(want)), detail(err, list))
	list, err = ids(r.send(ctx, agy, http.MethodGet, "/v1/models", bearer(agy), ""))
	if err == nil {
		err = compareModels(want, list)
	}
	r.row(err == nil, "agy /v1/models with the Bearer key lists the same aliases", detail(err, nil))
	const contents = `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`
	for _, model := range []string{"gpt-6.2-sol", "claude-opus-5-5"} {
		rp = r.send(ctx, agy, http.MethodPost, "/v1beta/models/"+model+":generateContent", gemini, contents)
		r.row(rp.status == 400 && strings.Contains(string(rp.body), model), "agy answers "+model+" with a local 400", status(rp))
	}
	// The title model has a row; the closed upstream answers it, so a local 400, 401, or 404 means the row is lost.
	rp = r.send(ctx, agy, http.MethodPost, "/v1beta/models/"+agyTitleModel+":generateContent", gemini, contents)
	r.row(rp.status != 0 && rp.status != 400 && rp.status != 401 && rp.status != 404, "agy does not answer its title model with a local 400, 401, or 404", status(rp))
	rp = r.send(ctx, agy, http.MethodGet, "/v1beta/models", auth{}, "")
	r.row(rp.status == 401, "agy /v1beta/models with no key answers 401", status(rp))
	rp = r.send(ctx, agy, http.MethodGet, "/v1beta/models", auth{key: codex.key(), google: true}, "")
	r.row(rp.status == 401, "agy /v1beta/models with the codex key answers 401", status(rp))
	rp = r.send(ctx, agy, http.MethodGet, "/v8/management/credentials", bearer(agy), "")
	r.row(rp.status == 401, "agy management call with the client key answers 401", status(rp))
	r.row(agy.cfg.RemoteManagement.DisableAutoUpdatePanel, "agy config keeps the management page auto-update off", "")
	var codexOnly []string
	for _, k := range []string{"codex-api-key", "codex", "disable-image-generation"} {
		if mapGet(agy.tree, k) != nil {
			codexOnly = append(codexOnly, k)
		}
	}
	r.row(len(codexOnly) == 0, "agy config holds no codex-only key", strings.Join(codexOnly, ","))
	// A binary without the fork's startup change fetches Google's Antigravity version at start.
	logData, errLog := os.ReadFile(filepath.Join(agy.dir, "work/logs/main.log"))
	r.row(errLog == nil && len(logData) > 0 && !strings.Contains(string(logData), "antigravity_version.go") && !strings.Contains(string(logData), "xai_version.go"),
		"agy proxy log holds no startup version fetch", "log missing, empty, or names a version fetch")

	serverIDs := map[string]string{}
	for _, p := range r.proxies {
		_, addrs := r.listeners(ctx, p.port)
		r.row(slices.Equal(addrs, []string{fmt.Sprintf("127.0.0.1:%d", p.port)}), p.name+" listens on 127.0.0.1 only", strings.Join(addrs, ","))
		if sid := mapGet(mapGet(p.tree, "server"), "server-id"); sid != nil && sid.Value != "" {
			serverIDs[p.name] = sid.Value
		}
	}
	distinct := map[string]bool{}
	for _, id := range serverIDs {
		distinct[id] = true
	}
	r.row(len(serverIDs) == len(r.proxies) && len(distinct) == len(r.proxies), "the four configs have distinct server-id values", "")
}

func (r *rehearsal) catalogSlugs() ([]string, error) {
	data, err := os.ReadFile(filepath.Join(r.wt, "llm/codex/model-catalog.json"))
	if err != nil {
		return nil, fmt.Errorf("cannot read llm/codex/model-catalog.json")
	}
	var cat struct {
		Models []struct {
			Slug string `json:"slug"`
		} `json:"models"`
	}
	if err := json.Unmarshal(data, &cat); err != nil {
		return nil, fmt.Errorf("model-catalog.json does not parse")
	}
	var out []string
	for _, m := range cat.Models {
		out = append(out, m.Slug)
	}
	return out, nil
}
