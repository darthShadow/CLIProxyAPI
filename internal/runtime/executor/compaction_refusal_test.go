package executor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// The proxy never writes a compaction summary itself, because that would be a
// model request of its own. Each executor that once did answers a
// compaction_trigger with one 501 and sends nothing upstream.
const compactionRefusalText = "compaction summary not supported"

// compactionUpstream counts every request that reaches an upstream, over HTTP
// or through a context round tripper.
type compactionUpstream struct {
	server *httptest.Server
	hits   atomic.Int32
}

func newCompactionUpstream(t *testing.T) *compactionUpstream {
	t.Helper()
	up := &compactionUpstream{}
	up.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up.hits.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{}`)
	}))
	t.Cleanup(up.server.Close)
	return up
}

// context carries a counting round tripper for executors that do not use the
// auth's base URL.
func (u *compactionUpstream) context() context.Context {
	rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		u.hits.Add(1)
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{}`)), Request: req}, nil
	})
	return context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt)) //nolint:staticcheck -- shared key contract.
}

func compactionTriggerPayload(model string, stream bool) []byte {
	return []byte(fmt.Sprintf(`{"model":%q,"stream":%v,"input":[`+
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"Check the build next."}]},`+
		`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"OK, I will check the build."}]},`+
		`{"type":"compaction_trigger"}]}`, model, stream))
}

type compactionExecutor interface {
	Execute(context.Context, *cliproxyauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error)
	ExecuteStream(context.Context, *cliproxyauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error)
}

func compactionOptions(payload []byte, stream bool, alt string) cliproxyexecutor.Options {
	return cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		ResponseFormat:  sdktranslator.FormatOpenAIResponse,
		Stream:          stream,
		Alt:             alt,
		OriginalRequest: payload,
	}
}

func runCompactionExecute(ctx context.Context, e compactionExecutor, auth *cliproxyauth.Auth, model string, alt string) error {
	payload := compactionTriggerPayload(model, false)
	_, err := e.Execute(ctx, auth, cliproxyexecutor.Request{Model: model, Payload: payload}, compactionOptions(payload, false, alt))
	return err
}

func runCompactionStream(ctx context.Context, e compactionExecutor, auth *cliproxyauth.Auth, model string, alt string) error {
	payload := compactionTriggerPayload(model, true)
	res, err := e.ExecuteStream(ctx, auth, cliproxyexecutor.Request{Model: model, Payload: payload}, compactionOptions(payload, true, alt))
	if res != nil {
		for range res.Chunks {
		}
	}
	return err
}

func requireCompactionRefused(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("request succeeded, want a 501 compaction refusal")
	}
	var status statusErr
	if !errors.As(err, &status) || status.code != http.StatusNotImplemented || !strings.Contains(status.msg, compactionRefusalText) {
		t.Fatalf("error = %v (%T), want statusErr 501 containing %q", err, err, compactionRefusalText)
	}
}

func TestCompactionRefusal(t *testing.T) {
	antigravityAuth := func(base string) *cliproxyauth.Auth {
		return &cliproxyauth.Auth{
			ID: "antigravity-auth-test", Provider: "antigravity",
			Metadata: map[string]any{
				"access_token": "test-token",
				"expired":      time.Now().Add(24 * time.Hour).Format(time.RFC3339),
				"project_id":   "test-proj",
			},
			Attributes: map[string]string{"base_url": base},
		}
	}
	keyAuth := func(provider, base string) *cliproxyauth.Auth {
		return &cliproxyauth.Auth{Provider: provider, Attributes: map[string]string{"api_key": "test-key", "base_url": base}}
	}
	codexAuth := func(base string) *cliproxyauth.Auth {
		return &cliproxyauth.Auth{Provider: "codex", Attributes: map[string]string{"api_key": "test-compat-key", "base_url": base + "/v1"}}
	}
	codexCfg := func(base string) *config.Config {
		return &config.Config{CodexKey: []config.CodexKey{{
			APIKey: "test-compat-key", BaseURL: base + "/v1",
			Models: []config.CodexModel{{Name: "deepseek-v4.1-flash", IsCompat: true}},
		}}}
	}

	type row struct {
		name string
		run  func(t *testing.T, up *compactionUpstream) error
	}
	rows := []row{
		{"antigravity Execute", func(t *testing.T, up *compactionUpstream) error {
			e := NewAntigravityExecutor(&config.Config{RequestRetry: 1})
			return runCompactionExecute(context.Background(), e, antigravityAuth(up.server.URL), "gemini-3.7-flash", "")
		}},
		{"antigravity Execute responses/compact", func(t *testing.T, up *compactionUpstream) error {
			e := NewAntigravityExecutor(&config.Config{RequestRetry: 1})
			return runCompactionExecute(context.Background(), e, antigravityAuth(up.server.URL), "gemini-3.7-flash", "responses/compact")
		}},
		{"antigravity ExecuteStream", func(t *testing.T, up *compactionUpstream) error {
			e := NewAntigravityExecutor(&config.Config{RequestRetry: 1})
			return runCompactionStream(context.Background(), e, antigravityAuth(up.server.URL), "gemini-3.7-flash", "")
		}},
		{"codex Execute", func(t *testing.T, up *compactionUpstream) error {
			return runCompactionExecute(context.Background(), NewCodexExecutor(codexCfg(up.server.URL)), codexAuth(up.server.URL), "deepseek-v4.1-flash", "")
		}},
		{"codex ExecuteStream", func(t *testing.T, up *compactionUpstream) error {
			return runCompactionStream(context.Background(), NewCodexExecutor(codexCfg(up.server.URL)), codexAuth(up.server.URL), "deepseek-v4.1-flash", "")
		}},
		{"codex websocket executor Execute", func(t *testing.T, up *compactionUpstream) error {
			return runCompactionExecute(context.Background(), NewCodexWebsocketsExecutor(codexCfg(up.server.URL)), codexAuth(up.server.URL), "deepseek-v4.1-flash", "")
		}},
		{"codex websocket executor ExecuteStream", func(t *testing.T, up *compactionUpstream) error {
			return runCompactionStream(context.Background(), NewCodexWebsocketsExecutor(codexCfg(up.server.URL)), codexAuth(up.server.URL), "deepseek-v4.1-flash", "")
		}},
		{"meta Execute", func(t *testing.T, up *compactionUpstream) error {
			return runCompactionExecute(context.Background(), NewMetaExecutor(&config.Config{}), keyAuth("meta", up.server.URL), "muse-wonder-1.0", "")
		}},
		{"meta ExecuteStream", func(t *testing.T, up *compactionUpstream) error {
			return runCompactionStream(context.Background(), NewMetaExecutor(&config.Config{}), keyAuth("meta", up.server.URL), "muse-wonder-1.0", "")
		}},
		{"devin Execute", func(t *testing.T, up *compactionUpstream) error {
			auth := &cliproxyauth.Auth{ID: "devin-compaction", Provider: "devin", Attributes: map[string]string{"api_key": "test-devin-key"}}
			return runCompactionExecute(up.context(), NewDevinExecutor(&config.Config{}), auth, "devin/swe-2", "")
		}},
		{"devin ExecuteStream", func(t *testing.T, up *compactionUpstream) error {
			auth := &cliproxyauth.Auth{ID: "devin-compaction", Provider: "devin", Attributes: map[string]string{"api_key": "test-devin-key"}}
			return runCompactionStream(up.context(), NewDevinExecutor(&config.Config{}), auth, "devin/swe-2", "")
		}},
		{"openai-compatible Execute", func(t *testing.T, up *compactionUpstream) error {
			e := NewOpenAICompatExecutor("openai-compatibility", &config.Config{})
			return runCompactionExecute(context.Background(), e, keyAuth("openai-compatibility", up.server.URL+"/v1"), "cline-pass/deepseek-v4.1-flash", "")
		}},
		{"openai-compatible ExecuteStream", func(t *testing.T, up *compactionUpstream) error {
			e := NewOpenAICompatExecutor("openai-compatibility", &config.Config{})
			return runCompactionStream(context.Background(), e, keyAuth("openai-compatibility", up.server.URL+"/v1"), "cline-pass/deepseek-v4.1-flash", "")
		}},
		{"kimi Execute", func(t *testing.T, up *compactionUpstream) error {
			return runCompactionExecute(context.Background(), NewKimiExecutor(&config.Config{}), keyAuth("kimi", up.server.URL), "kimi-k3", "")
		}},
		{"kimi ExecuteStream", func(t *testing.T, up *compactionUpstream) error {
			return runCompactionStream(context.Background(), NewKimiExecutor(&config.Config{}), keyAuth("kimi", up.server.URL), "kimi-k3", "")
		}},
		// Claude rows run on an OAuth login and cover both arms of
		// claudeResponsesCompactionRequested: the compact path and a trigger item.
		{"claude Execute compaction_trigger", func(t *testing.T, up *compactionUpstream) error {
			return runCompactionExecute(context.Background(), NewClaudeExecutor(release1AsSentConfig(true)), release1ClaudeOAuthAuth(up.server.URL), "claude-haiku-4-5-20251001", "")
		}},
		{"claude Execute responses/compact", func(t *testing.T, up *compactionUpstream) error {
			return runCompactionExecute(context.Background(), NewClaudeExecutor(release1AsSentConfig(true)), release1ClaudeOAuthAuth(up.server.URL), "claude-haiku-4-5-20251001", "responses/compact")
		}},
		{"claude ExecuteStream compaction_trigger", func(t *testing.T, up *compactionUpstream) error {
			return runCompactionStream(context.Background(), NewClaudeExecutor(release1AsSentConfig(true)), release1ClaudeOAuthAuth(up.server.URL), "claude-haiku-4-5-20251001", "")
		}},
		{"claude ExecuteStream responses/compact", func(t *testing.T, up *compactionUpstream) error {
			return runCompactionStream(context.Background(), NewClaudeExecutor(release1AsSentConfig(true)), release1ClaudeOAuthAuth(up.server.URL), "claude-haiku-4-5-20251001", "responses/compact")
		}},
	}
	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			up := newCompactionUpstream(t)
			err := tc.run(t, up)
			if got := up.hits.Load(); got != 0 {
				t.Errorf("upstream hits = %d, want 0", got)
			}
			requireCompactionRefused(t, err)
		})
	}
}
