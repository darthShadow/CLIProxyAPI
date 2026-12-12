package diff

import (
	"reflect"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestDiffOAuthRequestScopedErrorsReportsScopeOnlyChange(t *testing.T) {
	old := map[string][]config.RequestScopedErrorRule{"claude": {{Status: 429, MatchRegexr: []string{"^"}, Action: "stop", Scope: "model"}}}
	next := map[string][]config.RequestScopedErrorRule{"claude": {{Status: 429, MatchRegexr: []string{"^"}, Action: "stop", Scope: "credential"}}}
	changes, affected := DiffOAuthRequestScopedErrorsChanges(old, next)
	if !reflect.DeepEqual(changes, []string{"oauth-request-scoped-errors[claude]: updated (1 -> 1 entries)"}) || !reflect.DeepEqual(affected, []string{"claude"}) {
		t.Fatalf("changes = %v, affected = %v, want scope update and claude", changes, affected)
	}
	changes, affected = DiffOAuthRequestScopedErrorsChanges(old, old)
	if len(changes) != 0 || len(affected) != 0 {
		t.Fatalf("identical maps: changes = %v, affected = %v, want empty", changes, affected)
	}
}
