package helps

import (
	"net/http"
	"strings"

	"github.com/MoeForge/moego/ojson"
)

// matchesClaudeHelperEnvelope runs the envelope when upstream's helper
// preconditions hold (not count, no claude-code beta, native X-App, a User-Agent
// at the floor, a valid metadata.user_id). The caller has already checked for a
// native entrypoint.
func matchesClaudeHelperEnvelope(headers http.Header, payload []byte, countTokens bool, detection ClaudeCodeRequestDetection) bool {
	if countTokens || detection.BetasPresent || !detection.XAppCLI || !detection.UserAgent || !detection.MetadataUserID {
		return false
	}
	return claudeHelperEnvelopeHolds(headers, payload)
}

// claudeHelperEnvelopeHolds checks a helper request that upstream's measured
// profiles did not match. The caller has already checked upstream's helper
// preconditions and a native entrypoint. The rules run in this order: session
// binding, transport, betas, identity. They never read cch or cc_version.
func claudeHelperEnvelopeHolds(headers http.Header, payload []byte) bool {
	return claudeEnvelopeSessionBound(headers, payload) &&
		claudeEnvelopeTransportHolds(headers) &&
		normalizedClaudeBetaHeader(headers) != "" &&
		claudeEnvelopeIdentityHolds(payload)
}

// claudeEnvelopeSessionBound requires the session header to equal the session
// inside metadata.user_id. isValidUserID has already checked the values.
func claudeEnvelopeSessionBound(headers http.Header, payload []byte) bool {
	userID := ojson.GetBytesNoCopy(payload, "metadata.user_id")
	if userID.Type != ojson.String {
		return false
	}
	session := ojson.Parse(userID.String()).Get("session_id").String()
	return session != "" && headerValue(headers, ClaudeCodeSessionHeader) == session
}

// claudeEnvelopeTransportHolds checks the headers the send path would otherwise
// fill with made-up values.
func claudeEnvelopeTransportHolds(headers http.Header) bool {
	if headerValue(headers, "X-Stainless-Lang") != "js" ||
		headerValue(headers, "X-Stainless-Runtime") != "node" ||
		headerValue(headers, "Content-Type") != "application/json" ||
		!claudePackageVersionPattern.MatchString(headerValue(headers, "X-Stainless-Package-Version")) ||
		!claudeRuntimeVersionPattern.MatchString(headerValue(headers, "X-Stainless-Runtime-Version")) {
		return false
	}
	for _, name := range []string{
		"Anthropic-Version",
		"Anthropic-Dangerous-Direct-Browser-Access",
		"X-Stainless-OS",
		"X-Stainless-Arch",
		"X-Stainless-Retry-Count",
		"X-Stainless-Timeout",
	} {
		if headerValue(headers, name) == "" {
			return false
		}
	}
	return true
}

// claudeEnvelopeIdentityHolds requires system block 0 to be one of the three
// Claude Code identity sentences, or the body to be the system-less probe.
func claudeEnvelopeIdentityHolds(payload []byte) bool {
	system := ojson.GetBytesNoCopy(payload, "system")
	if !system.Exists() {
		return claudeEnvelopeProbeBody(payload)
	}
	if !system.IsArray() {
		return false
	}
	blocks := system.Array()
	if len(blocks) == 0 {
		return false
	}
	for _, block := range blocks {
		if block.Get("type").String() != "text" {
			return false
		}
	}
	switch strings.TrimSpace(blocks[0].Get("text").String()) {
	case "You are Claude Code, Anthropic's official CLI for Claude.",
		"You are Claude Code, Anthropic's official CLI for Claude, running within the Claude Agent SDK.",
		"You are a Claude agent, built on Anthropic's Claude Agent SDK.":
		return true
	}
	return false
}

// claudeEnvelopeProbeBody matches the system-less one-token probe: no system,
// no tools, one user message, and max_tokens 1. Any model passes.
func claudeEnvelopeProbeBody(payload []byte) bool {
	if ojson.GetBytesNoCopy(payload, "tools").Exists() {
		return false
	}
	if maxTokens := ojson.GetBytesNoCopy(payload, "max_tokens"); maxTokens.Type != ojson.Number || maxTokens.Int() != 1 {
		return false
	}
	messages := ojson.GetBytesNoCopy(payload, "messages")
	return messages.IsArray() && len(messages.Array()) == 1 && messages.Get("0.role").String() == "user"
}
