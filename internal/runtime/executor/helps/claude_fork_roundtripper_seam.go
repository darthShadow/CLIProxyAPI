package helps

import (
	"crypto/x509"
	"net/http"

	"golang.org/x/net/proxy"
)

// NewClaudeCodeRoundTripperForDialerAndRoots exposes the Claude Code uTLS
// transport constructor to executor tests that drive a loopback TLS server
// through the executor's own stream path. Production code uses the cached
// constructors.
func NewClaudeCodeRoundTripperForDialerAndRoots(dialer proxy.Dialer, roots *x509.CertPool) *http.Transport {
	return newClaudeCodeRoundTripperForDialerAndRoots(dialer, roots)
}
