package management

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
)

const (
	usageOnlyMethod   = http.MethodGet
	usageOnlyURL      = "https://api.anthropic.com/api/oauth/usage"
	usageOnlyProvider = "claude"
)

// APICallUsageOnly serves the management relay for the one request the proxy
// forwards for a client: the bodyless GET of a Claude login's usage. It refuses
// everything else before any token is resolved or any transport is built, then
// hands the unchanged body to APICall.
func (h *Handler) APICallUsageOnly(c *gin.Context) {
	raw, errRead := io.ReadAll(c.Request.Body)
	if errRead != nil {
		c.JSON(http.StatusForbidden, gin.H{"error": "only the Claude usage read is allowed"})
		return
	}
	var body apiCallRequest
	if errDecode := json.Unmarshal(raw, &body); errDecode != nil || !h.isClaudeUsageRead(body) {
		c.JSON(http.StatusForbidden, gin.H{"error": "only the Claude usage read is allowed"})
		return
	}
	c.Request.Body = io.NopCloser(bytes.NewReader(raw))
	h.APICall(c)
}

func (h *Handler) isClaudeUsageRead(body apiCallRequest) bool {
	if strings.ToUpper(strings.TrimSpace(body.Method)) != usageOnlyMethod || body.URL != usageOnlyURL || body.Data != "" {
		return false
	}
	auth := h.authByIndex(firstNonEmptyString(body.AuthIndexSnake, body.AuthIndexCamel, body.AuthIndexPascal))
	if auth == nil || !strings.EqualFold(strings.TrimSpace(auth.Provider), usageOnlyProvider) {
		return false
	}
	authorizations := 0
	for key, value := range body.Header {
		switch {
		case strings.EqualFold(key, "Authorization"):
			if value != "Bearer $TOKEN$" {
				return false
			}
			authorizations++
		case strings.Contains(value, "$TOKEN$"):
			return false
		}
	}
	return authorizations == 1
}
