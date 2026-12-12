package auth

import (
	"strings"
	"time"

	log "github.com/sirupsen/logrus"
)

// Renewal health values reported by RenewalHealth.
const (
	renewalHealthOK       = "ok"
	renewalHealthRetrying = "retrying"
	renewalHealthRejected = "rejected"
)

// RenewalHealth summarizes a login's last renewal for the management list and
// the usage page: rejected when the refresh grant is refused (sign-in required
// or an invalid grant), retrying while a transient failure is pending, ok
// otherwise.
func RenewalHealth(auth *Auth) string {
	if auth == nil {
		return renewalHealthOK
	}
	if auth.RequiresSignIn || (auth.RefreshError != nil && isInvalidGrantErrorMessage(auth.RefreshError.Message)) {
		return renewalHealthRejected
	}
	if auth.RefreshError != nil {
		return renewalHealthRetrying
	}
	return renewalHealthOK
}

// isClaudeRenewalSignalAuth reports whether the fork's renewal log lines apply:
// Claude logins only. Other providers keep upstream's lines.
func isClaudeRenewalSignalAuth(auth *Auth) bool {
	return auth != nil && strings.EqualFold(strings.TrimSpace(auth.Provider), "claude")
}

// logClaudeRenewalSignal writes the fork's log lines for one failed Claude
// refresh. The caller holds m.mu. upstreamWarned reports that one of upstream's
// two Warn lines already fired for this failure; rejected reports that the
// refresh grant was newly rejected (a new terminal key, or an invalid_grant
// moving RefreshFailures from 0 to 1), so the Error fires once per rejection
// without a new set. Neither line holds a token.
func logClaudeRenewalSignal(current *Auth, message string, upstreamWarned, rejected bool, now time.Time) {
	if !isClaudeRenewalSignalAuth(current) {
		return
	}
	if !upstreamWarned {
		next := "none"
		if !current.NextRefreshAfter.IsZero() {
			next = current.NextRefreshAfter.UTC().Format(time.RFC3339)
		}
		log.Warnf("credential refresh failed for %s (%s): %s; status %q; next attempt %s", current.Provider, current.ID, message, current.StatusMessage, next)
	}
	if rejected {
		expires := "already expired"
		if exp, ok := current.AccessTokenExpirationTime(); ok && !exp.IsZero() && exp.After(now) {
			expires = exp.UTC().Format(time.RFC3339)
		}
		log.Errorf("credential renewal rejected for %s (%s): %s; sign in again before the access token expires at %s", current.Provider, current.ID, message, expires)
	}
}

// markRenewalRejected records the rejected grant of current and reports whether
// it is new, so each rejected grant signals once on every branch that marks the
// login. It shares RenewalWarnedRefreshToken with upstream's terminal warning;
// a new login or a successful refresh clears the key.
func markRenewalRejected(current *Auth) bool {
	key := current.RejectedRefreshToken + "|" + current.RejectedSIWCRefreshToken
	if key == "|" {
		key = "terminal"
	}
	if current.RenewalWarnedRefreshToken == key {
		return false
	}
	current.RenewalWarnedRefreshToken = key
	return true
}

// logClaudeRenewalFailure is the signal for the returns that leave the common
// call unreached: err is the refresh error and the caller holds m.mu. An error
// that rejects the grant (terminal or invalid_grant) logs the Error once.
func logClaudeRenewalFailure(current *Auth, err error, now time.Time) {
	if !isClaudeRenewalSignalAuth(current) {
		return
	}
	rejected := (isTerminalRefreshError(current, err) || isInvalidGrantError(err)) && markRenewalRejected(current)
	logClaudeRenewalSignal(current, sanitizeRenewalError(current, err).Message, false, rejected, now)
}
