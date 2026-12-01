package executor

import (
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// expandClaudeResponsesCompaction rewrites sealed compaction items into context
// before translation. Unrecognized capsules fail the request instead of being dropped.
func expandClaudeResponsesCompaction(req *cliproxyexecutor.Request, opts *cliproxyexecutor.Options) error {
	return helps.ExpandResponsesCompactionCapsules(req, opts, "claude")
}

func dropForeignClaudeCompactionItems(payload []byte) []byte {
	return helps.DropForeignResponsesCompactionItems(payload, "claude")
}

func claudeResponsesCompactionRequested(req cliproxyexecutor.Request, opts cliproxyexecutor.Options) bool {
	return opts.Alt == "responses/compact" || helps.HasResponsesCompactionTriggerRequest(req, opts)
}
