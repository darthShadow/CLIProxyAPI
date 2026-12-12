package helps

import (
	"context"
	"net/http"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// claudeAsSentDroppedHeaders are the headers an as-sent request never carries:
// the client's credentials (the proxy's own key) and the hop-by-hop set.
var claudeAsSentDroppedHeaders = map[string]struct{}{
	"Authorization":       {},
	"X-Api-Key":           {},
	"X-Goog-Api-Key":      {},
	"Connection":          {},
	"Keep-Alive":          {},
	"Proxy-Connection":    {},
	"Proxy-Authenticate":  {},
	"Proxy-Authorization": {},
	"Te":                  {},
	"Upgrade":             {},
}

// ClaudeAsSentHeaders returns the headers of a request that goes upstream as
// sent: a clone of incoming without the credential headers, the hop-by-hop set,
// and each header that Connection names. Nothing is added; the caller sets the
// one upstream credential last.
func ClaudeAsSentHeaders(incoming http.Header) http.Header {
	dropped := make(map[string]struct{}, len(claudeAsSentDroppedHeaders)+2)
	for name := range claudeAsSentDroppedHeaders {
		dropped[name] = struct{}{}
	}
	for _, value := range incoming.Values("Connection") {
		for _, named := range strings.Split(value, ",") {
			if named = strings.TrimSpace(named); named != "" {
				dropped[http.CanonicalHeaderKey(named)] = struct{}{}
			}
		}
	}
	headers := make(http.Header, len(incoming))
	for name, values := range incoming {
		if _, drop := dropped[http.CanonicalHeaderKey(name)]; drop {
			continue
		}
		headers[name] = append([]string(nil), values...)
	}
	return headers
}

// NewClaudeAsSentHTTPClient returns the client for a request that goes upstream
// as sent: the proxy-aware transport of the login with no Claude Code TLS hello,
// no timeout, and no redirect, so the body and the credential reach only the URL
// the caller chose.
func NewClaudeAsSentHTTPClient(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth) *http.Client {
	client := NewProxyAwareHTTPClient(ctx, cfg, auth, 0)
	client.CheckRedirect = util.RefuseRedirect
	return client
}
