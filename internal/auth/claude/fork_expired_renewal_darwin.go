//go:build darwin

package claude

import (
	"context"
	"slices"
	"strings"
	"time"
)

func accessTokenExpired(ctx context.Context) bool {
	expired, _ := ctx.Value(expiredAccessTokenContextKey{}).(bool)
	return expired
}

// claudeNetworkAvailable reports whether macOS lists Network among its current
// capabilities. A failed or unparsable power probe reports false, so the caller
// falls back to upstream's check and its deferral errors.
func claudeNetworkAvailable(ctx context.Context) bool {
	probeCtx, cancelProbe := context.WithTimeout(ctx, 2*time.Second)
	defer cancelProbe()
	state, errState := ReadClaudeSystemState(probeCtx)
	if errState != nil {
		return false
	}
	for _, line := range strings.Split(string(state), "\n") {
		capabilities, ok := strings.CutPrefix(strings.TrimSpace(line), "Current System Capabilities are:")
		if ok && slices.Contains(strings.Fields(capabilities), "Network") {
			return true
		}
	}
	return false
}
