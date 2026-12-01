package helps

import (
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestAntigravityCompactionSealAndUnseal(t *testing.T) {
	summary := "This is a test summary of the previous turns with ANSI: \x1b[31mred\x1b[0m and quotes \"hello\" and newlines \n line2."
	model := "gemini-3.7-flash"

	capsule, errSeal := SealAntigravityCompaction(summary, model)
	if errSeal != nil {
		t.Fatalf("SealAntigravityCompaction failed: %v", errSeal)
	}

	if !strings.HasPrefix(capsule, antigravityCompactionCapsulePrefix) {
		t.Fatalf("capsule missing expected prefix: %s", capsule)
	}

	gotSummary, errUnseal := UnsealAntigravityCompaction(capsule)
	if errUnseal != nil {
		t.Fatalf("UnsealAntigravityCompaction failed: %v", errUnseal)
	}

	if gotSummary != summary {
		t.Fatalf("summary mismatch: got %q, want %q", gotSummary, summary)
	}

	// Test tampered capsule
	tampered := capsule[:len(capsule)-4] + "AAAA"
	_, errTampered := UnsealAntigravityCompaction(tampered)
	if errTampered == nil {
		t.Fatal("expected error when decrypting tampered capsule, got nil")
	}

	// Test invalid prefix
	_, errPrefix := UnsealAntigravityCompaction("invalid-prefix:abc")
	if errPrefix == nil {
		t.Fatal("expected error for invalid prefix, got nil")
	}
}

func TestAntigravityCompactionPersistentSecretAcrossAccountSwitch(t *testing.T) {
	// 1. Account A seals a capsule using the fixed secret
	capsule, errSeal := SealAntigravityCompaction("State before account failover", "gemini-3.7-flash")
	if errSeal != nil {
		t.Fatalf("seal before failover: %v", errSeal)
	}

	// 2. Account failover: account switches, capsule must successfully unseal without being bound to old account ID
	summaryAfterSwitch, errUnseal := UnsealAntigravityCompaction(capsule)
	if errUnseal != nil {
		t.Fatalf("failed to unseal capsule after account switch: %v", errUnseal)
	}
	if summaryAfterSwitch != "State before account failover" {
		t.Fatalf("summary mismatch after failover: got %q, want 'State before account failover'", summaryAfterSwitch)
	}
}

func TestExpandAntigravityCompactionCapsules(t *testing.T) {
	originalSummary := "Previous work done with \x1b[32mcontrol chars\x1b[0m and quotes: \"test\""
	capsule, errSeal := SealAntigravityCompaction(originalSummary, "gemini-3.7-flash")
	if errSeal != nil {
		t.Fatalf("seal: %v", errSeal)
	}

	payload := []byte(`{
		"model": "gemini-3.7-flash",
		"input": [
			{"type": "compaction", "id": "cmp-1", "encrypted_content": "` + capsule + `"},
			{"type": "message", "role": "user", "content": "next task"}
		]
	}`)

	expanded, errExpand := ExpandAntigravityCompactionCapsules(payload)
	if errExpand != nil {
		t.Fatalf("ExpandAntigravityCompactionCapsules failed: %v", errExpand)
	}
	if !json.Valid(expanded) {
		t.Fatalf("expanded payload is not valid JSON: %s", string(expanded))
	}

	input := ojson.GetBytes(expanded, "input").Array()
	if len(input) != 2 {
		t.Fatalf("expected 2 items, got %d", len(input))
	}

	firstItem := input[0]
	if firstItem.Get("type").String() != "message" {
		t.Fatalf("expected first item type 'message', got %s", firstItem.Get("type").String())
	}
	if firstItem.Get("role").String() != "developer" {
		t.Fatalf("expected first item role 'developer', got %s", firstItem.Get("role").String())
	}
	expandedText := firstItem.Get("content.0.text").String()
	if !strings.Contains(expandedText, originalSummary) {
		t.Fatalf("expected original summary preserved without corruption, got: %q", expandedText)
	}

	// Test invalid capsule returns error
	badPayload := []byte(`{
		"model": "gemini-3.7-flash",
		"input": [
			{"type": "compaction", "id": "cmp-1", "encrypted_content": "cpa-ag-compact-v1:corrupted"},
			{"type": "message", "role": "user", "content": "next task"}
		]
	}`)
	_, errBad := ExpandAntigravityCompactionCapsules(badPayload)
	if errBad == nil {
		t.Fatal("expected error for corrupted capsule, got nil")
	}
}

func TestExpandResponsesCompactionCapsules(t *testing.T) {
	capsule, errSeal := SealAntigravityCompaction("Summary with text part.", "kimi-k3")
	if errSeal != nil {
		t.Fatalf("SealAntigravityCompaction failed: %v", errSeal)
	}
	rawReq := []byte(`{"input":[{"type":"compaction","encrypted_content":"foreign"},{"type":"compaction","encrypted_content":"` + capsule + `"},{"type":"compaction_trigger"}]}`)
	req := cliproxyexecutor.Request{Payload: rawReq}
	opts := cliproxyexecutor.Options{OriginalRequest: rawReq}
	if !HasResponsesCompactionTriggerRequest(req, opts) {
		t.Fatal("expected HasResponsesCompactionTriggerRequest to be true")
	}
	if errExpand := ExpandResponsesCompactionCapsules(&req, &opts, "kimi"); errExpand != nil {
		t.Fatalf("ExpandResponsesCompactionCapsules failed: %v", errExpand)
	}
	items := ojson.GetBytes(req.Payload, "input").Array()
	if len(items) != 2 || items[0].Get("role").String() != "developer" || !strings.Contains(items[0].Get("content.0.text").String(), "Summary with text part.") {
		t.Fatalf("unexpected expanded input: %s", req.Payload)
	}
}

func TestExpandRecognizedResponsesCompactionCapsules_PreservesForeign(t *testing.T) {
	capsule, errSeal := SealAntigravityCompaction("Sealed CPA summary.", "claude-sonnet-4-6")
	if errSeal != nil {
		t.Fatalf("SealAntigravityCompaction failed: %v", errSeal)
	}

	rawReq := []byte(`{"input":[{"id":"cmp_ag_compact_1","type":"compaction","encrypted_content":"` + capsule + `"},{"id":"cmp_openai_1","type":"compaction","encrypted_content":"gAAAAABopenai-native"},{"type":"message","role":"user","content":"next"}]}`)
	req := cliproxyexecutor.Request{Payload: rawReq}
	opts := cliproxyexecutor.Options{OriginalRequest: rawReq}
	if errExpand := ExpandRecognizedResponsesCompactionCapsules(&req, &opts); errExpand != nil {
		t.Fatalf("ExpandRecognizedResponsesCompactionCapsules failed: %v", errExpand)
	}
	for _, target := range [][]byte{req.Payload, opts.OriginalRequest} {
		items := ojson.GetBytes(target, "input").Array()
		if len(items) != 3 {
			t.Fatalf("input len = %d, want 3; payload=%s", len(items), target)
		}
		if items[0].Get("type").String() != "message" || items[0].Get("role").String() != "developer" || !strings.Contains(items[0].Get("content.0.text").String(), "Sealed CPA summary.") {
			t.Fatalf("items[0] not expanded: %s", items[0].Raw)
		}
		if items[1].Get("type").String() != "compaction" || items[1].Get("encrypted_content").String() != "gAAAAABopenai-native" {
			t.Fatalf("native compaction item not preserved at items[1]: %s", items[1].Raw)
		}
	}

	badReq := cliproxyexecutor.Request{Payload: []byte(`{"input":[{"id":"cmp_ag_compact_1","type":"compaction","encrypted_content":"cpa-ag-compact-v1:invalid"}]}`)}
	badOpts := cliproxyexecutor.Options{}
	if errBad := ExpandRecognizedResponsesCompactionCapsules(&badReq, &badOpts); errBad == nil {
		t.Fatal("expected error for corrupted CPA compaction capsule, got nil")
	}
}

// Fork: the proxy builds no compaction summary or its response frames, so this
// upstream test of their IDs does not apply.
/*
func TestAntigravityCompactionIDsAreDistinctAndStableWithinStream(t *testing.T) {
	seen := make(map[string]bool)
	check := func(id string) {
		t.Helper()
		if id == "" || seen[id] {
			t.Fatalf("missing or duplicate compaction ID: %q", id)
		}
		seen[id] = true
	}
	for range 32 {
		response := ojson.ParseBytes(BuildAntigravityCompactionResponse("model", "capsule", 0, 0, 0))
		check(response.Get("id").String())
		check(response.Get("output.0.id").String())
		frames := BuildAntigravityCompactionStreamChunks("model", "capsule", 0, 0, 0)
		created := ojson.ParseBytes(JSONPayload(bytes.SplitN(frames[0], []byte("\n"), 3)[1])).Get("response.id").String()
		added := ojson.ParseBytes(JSONPayload(bytes.SplitN(frames[2], []byte("\n"), 3)[1])).Get("item.id").String()
		check(created)
		check(added)
		completed := ojson.ParseBytes(JSONPayload(bytes.SplitN(frames[4], []byte("\n"), 3)[1]))
		if completed.Get("response.id").String() != created || completed.Get("response.output.0.id").String() != added {
			t.Fatal("streamed compaction IDs changed before completion")
		}
	}
}
*/
