// Command cpactl checks, rehearses, and calls the local CLIProxyAPI proxies.
//
// It is a client of the proxies and never an upstream path: it reads each
// proxy's rendered config, asks the Keychain for the proxy's keys, and talks to
// 127.0.0.1 only. See usage for the commands.
package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	log "github.com/sirupsen/logrus"
)

const usage = `usage: cpactl <command> [args]

  check [<proxy>...]
      Check each running proxy (default: every folder under
      ~/.local/share/cliproxy with a config.yaml; finding none fails).
      One ok:, skip:, note:, or fail: line per check; exit 1 on any fail:.
  rehearse --working-tree <dotfiles> --out <dir> [--templates <dir>] [--cpa <binary>]
      Render each proxy template with placeholder keys, start the given cpa
      (default ~/.local/bin/cpa) on ports 18317-18320 with closed loopback
      upstreams and a scratch environment, run the release checks, and stop
      only what it started. Reads no Keychain item and no live config.
      <dir> must sit under $TMPDIR or /slate.
  mgmt <proxy> <METHOD> <path> [JSON body]
      Call one management route of a running proxy with its management key
      from the Keychain. <path> starts with /v8/management/ or
      /v0/management/. Prints the body as the proxy sends it; some routes,
      such as /v8/management/config/api-keys/codex, include upstream keys.
      Exit 0 on 2xx, 1 otherwise (the body still prints).

Exit 2 on a usage error.
`

const (
	callTimeout    = 30 * time.Second
	commandTimeout = 120 * time.Second
	maxBody        = 8 << 20
)

// secret holds a key. Every fmt verb prints [redacted]; reveal is the only way out.
type secret string

func (secret) String() string { return "[redacted]" }

func (secret) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, "[redacted]") }

func (s secret) reveal() string { return string(s) }

// auth selects the header that carries a key; the zero value sends none.
type auth struct {
	key    secret
	google bool // X-Goog-Api-Key instead of Authorization: Bearer
}

type reply struct {
	status    int
	body      []byte
	truncated bool // the body reached maxBody
}

type cmdSpec struct {
	name  string
	args  []string
	env   []string
	stdin []byte
}

// tool holds everything a command touches outside its own arguments, so a test can swap it.
type tool struct {
	home   string
	out    io.Writer
	errw   io.Writer
	http   *http.Client
	runCmd func(ctx context.Context, c cmdSpec) ([]byte, error)
}

// report prints one line per check and counts the fail: lines.
type report struct {
	w     io.Writer
	fails int
}

func (r *report) ok(f string, a ...any)   { r.line("ok", f, a...) }
func (r *report) note(f string, a ...any) { r.line("note", f, a...) }
func (r *report) skip(f string, a ...any) { r.line("skip", f, a...) }
func (r *report) fail(f string, a ...any) {
	r.fails++
	r.line("fail", f, a...)
}

func (r *report) line(kind, f string, a ...any) {
	_, _ = fmt.Fprintf(r.w, "%s: %s\n", kind, fmt.Sprintf(f, a...))
}

func main() {
	// The config parser logs through logrus; keep any of that off the terminal.
	log.SetOutput(io.Discard)
	home, err := os.UserHomeDir()
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "fail: no home directory")
		os.Exit(1)
	}
	t := &tool{home: home, out: os.Stdout, errw: os.Stderr, http: newHTTPClient(), runCmd: runCommand}
	os.Exit(t.run(context.Background(), os.Args[1:]))
}

// newHTTPClient returns a client that ignores proxy settings and never follows a redirect, so a key
// built into a request goes to the one loopback address it was built for.
func newHTTPClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func (t *tool) run(ctx context.Context, args []string) int {
	if len(args) == 0 {
		return t.usageError("")
	}
	switch args[0] {
	case "check":
		return t.check(ctx, args[1:])
	case "rehearse":
		return t.rehearse(ctx, args[1:])
	case "mgmt":
		return t.mgmt(ctx, args[1:])
	}
	return t.usageError("unknown command " + args[0])
}

func (t *tool) usageError(msg string) int {
	if msg != "" {
		_, _ = fmt.Fprintln(t.errw, "cpactl:", msg)
	}
	_, _ = io.WriteString(t.errw, usage)
	return 2
}

// call sends one request to 127.0.0.1:<port>. It never follows a redirect, so a key goes nowhere else.
func (t *tool) call(ctx context.Context, method string, port int, path string, a auth, body string) (reply, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, fmt.Sprintf("http://127.0.0.1:%d%s", port, path), rd)
	if err != nil {
		return reply{}, fmt.Errorf("build request: %w", err)
	}
	switch {
	case a.key == "":
	case a.google:
		req.Header.Set("X-Goog-Api-Key", a.key.reveal())
	default:
		req.Header.Set("Authorization", "Bearer "+a.key.reveal())
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := t.http.Do(req)
	if err != nil {
		return reply{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return reply{}, fmt.Errorf("read reply: %w", err)
	}
	if len(data) > maxBody {
		return reply{status: resp.StatusCode, body: data[:maxBody], truncated: true}, nil
	}
	return reply{status: resp.StatusCode, body: data}, nil
}

// keyring reads one Keychain item through chezmoi, the reader the config templates use. The value
// comes back on the child's stdout, never in argv, and no error carries the child's output.
func (t *tool) keyring(ctx context.Context, service, user string) (secret, error) {
	out, err := t.runCmd(ctx, cmdSpec{
		name: "chezmoi",
		args: []string{"secret", "keyring", "get", "--service=" + service, "--user=" + user},
	})
	value := strings.TrimSpace(string(out))
	if err != nil || value == "" {
		return "", fmt.Errorf("Keychain read of %s/%s failed", service, user)
	}
	return secret(value), nil
}

// runCommand runs one command and returns its stdout. A failure carries up to 400 bytes of stderr
// only when the caller asked for it by reading the error; keyring never does.
func runCommand(ctx context.Context, c cmdSpec) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, c.name, c.args...)
	if c.env != nil {
		cmd.Env = c.env
	}
	if c.stdin != nil {
		cmd.Stdin = bytes.NewReader(c.stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 400 {
			msg = msg[:400]
		}
		return stdout.Bytes(), fmt.Errorf("%s: %w: %s", c.name, err, msg)
	}
	return stdout.Bytes(), nil
}

// validName keeps a proxy name a single folder name, since it also names a Keychain service.
func validName(name string) bool {
	return name != "" && !strings.HasPrefix(name, ".") && filepath.Base(name) == name && !strings.ContainsAny(name, `\`)
}
