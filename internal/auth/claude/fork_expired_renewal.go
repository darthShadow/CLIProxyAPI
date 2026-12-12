package claude

import "context"

type expiredAccessTokenContextKey struct{}

// WithExpiredAccessToken marks ctx as a renewal whose access token has already
// expired. On macOS such a renewal needs only Network, not Graphics, because an
// expired login serves nothing while it waits for an interactive wake.
func WithExpiredAccessToken(ctx context.Context) context.Context {
	return context.WithValue(ctx, expiredAccessTokenContextKey{}, true)
}
