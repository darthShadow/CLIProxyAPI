#!/opt/homebrew/bin/bash
# Recovered row 125, fixture F34: with every cloak input planted (global switch
# off and a per-key cloak block with mode "always"), confirmed Claude
# Code requests reach the upstream without cloak rewrites, and an unconfirmed
# caller in the shape of the security-guidance plugin's review request goes upstream
# as sent: 200 with one send, on /v1/messages with no query, carrying its own
# body, User-Agent, and Anthropic-Beta. The OAuth cloak_mode attribute needs a
# login file and stays with the step A3 Go tests.
source "$(dirname "$0")/lib.sh"
fixture_init f34 18470
start_stack ok
python3 - "$ROOT/cpa.yaml" <<'PY'
import sys
path = sys.argv[1]
text = open(path).read()
text = text.replace("disable-claude-cloak-mode: true", "disable-claude-cloak-mode: false")
text = text.replace('''    base-url: "http://127.0.0.1:''', '''    cloak:
      mode: "always"
    base-url: "http://127.0.0.1:''', 1)
open(path, "w").write(text)
PY
kill "${PIDS[1]}"; sleep 1
HTTPS_PROXY=http://127.0.0.1:9 HTTP_PROXY=http://127.0.0.1:9 NO_PROXY=127.0.0.1,localhost \
	"$ROOT/cpa" -config "$ROOT/cpa.yaml" -local-model >"$ROOT/cpa2.log" 2>&1 &
PIDS+=("$!"); sleep 2
run_claude -p "Reply ok." --max-turns 1
before=$(wc -l <"$ROOT/upstream.jsonl")
PLUGIN_BODY='{"model":"claude-opus-5-5","max_tokens":16000,"system":"You are a Claude agent, built on Anthropic'"'"'s Claude Agent SDK.","messages":[{"role":"user","content":"You are a security expert reviewing code for CONCRETE security vulnerabilities. fixture"}]}'
printf '%s' "$PLUGIN_BODY" >"$ROOT/plugin.body"
curl -s -o "$ROOT/plugin.json" -w '%{http_code}' -H 'Authorization: Bearer fixture-proxy-key' -H 'Content-Type: application/json' \
	-H 'User-Agent: Python-urllib/3.13' -H 'Anthropic-Beta: structured-outputs-2025-11-13,oauth-2025-04-20' \
	--data-binary @"$ROOT/plugin.body" "http://127.0.0.1:$CPA_PORT/v1/messages" >"$ROOT/plugin.status"
after=$(wc -l <"$ROOT/upstream.jsonl")
[ "$(cat "$ROOT/plugin.status")" = 200 ] || fail "plugin-shaped caller got $(cat "$ROOT/plugin.status"), want 200"
[ $((after - before)) = 1 ] || fail "plugin-shaped caller made $((after - before)) upstream sends, want 1"
sent=$(records "$ROOT/upstream.jsonl" '[r["path"], r["body"] == open("'"$ROOT"'/plugin.body").read(), {k.lower(): v for k, v in r["headers"].items()}.get("user-agent"), {k.lower(): v for k, v in r["headers"].items()}.get("anthropic-beta"), "fallbacks" in r["body"]]' | tail -n 1)
want="['/v1/messages', True, 'Python-urllib/3.13', 'structured-outputs-2025-11-13,oauth-2025-04-20', False]"
[ "$sent" = "$want" ] || fail "plugin-shaped caller went upstream as $sent, want $want"
cloaked=$(records "$ROOT/upstream.jsonl" '"fallbacks" in r["body"]' | grep -c True || true)
[ "$cloaked" = 0 ] || fail "a confirmed request carries a cloak rewrite (injected fallbacks)"
pass "F34: cloak inputs planted, confirmed request unrewritten, plugin-shaped request went upstream as sent with one send and its own body"
