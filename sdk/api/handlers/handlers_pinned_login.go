package handlers

import (
	"context"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
)

// pinnedLoginGinKey holds the login a /v1/pinned/:login route pins its request to.
const pinnedLoginGinKey = "pinnedLogin"

// PinLoginFromPath pins the request to the login named in the route's :login segment.
// The pin rides the path because the other places cannot carry it: the Claude handlers
// build their execution context from context.Background() (GetContextWithCancel in
// ClaudeMessages and its two response handlers), so a request-context pin never reaches
// execution; a header pin would be forwarded upstream (helps.ClaudeAsSentHeaders); and a
// per-login model alias rewrites the model in the body (rewriteModelForAuth). A blank
// segment gets 400 so a request never runs unpinned.
func PinLoginFromPath(c *gin.Context) {
	login := strings.TrimSpace(c.Param("login"))
	if login == "" {
		c.AbortWithStatusJSON(http.StatusBadRequest, ErrorResponse{Error: ErrorDetail{
			Message: "Invalid request: the pinned login is empty",
			Type:    "invalid_request_error",
		}})
		return
	}
	c.Set(pinnedLoginGinKey, login)
	c.Next()
}

// pinnedLoginProvider is the only provider a pinned route may serve.
const pinnedLoginProvider = "claude"

// providersForPinnedLogin limits a pinned route to Claude logins. The model's provider set can
// include other providers, and the pin matches a login by ID alone, so without this a non-Claude
// login that serves the model could answer. A pin that names such a login then finds no
// candidate and the handler returns its normal auth error.
func providersForPinnedLogin(ctx context.Context, providers []string) []string {
	ginCtx, _ := ctx.Value("gin").(*gin.Context)
	if pinnedLoginFromGin(ginCtx) == "" {
		return providers
	}
	return []string{pinnedLoginProvider}
}

// pinnedLoginFromGin returns the login PinLoginFromPath set, or "" when the route is not pinned.
func pinnedLoginFromGin(c *gin.Context) string {
	if c == nil {
		return ""
	}
	return c.GetString(pinnedLoginGinKey)
}
