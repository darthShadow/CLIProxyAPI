#!/opt/homebrew/bin/bash
# Recovered row 115, fixture F24: the version floor through the real manager. A
# real Claude Code request at the version under test is recorded at the relay
# and replayed with only the User-Agent version changed. One patch newer and one
# minor newer are native: 200 with one upstream send each, on upstream's path
# (/v1/messages?beta=true). One patch older is below the floor, so with
# claude-code.forward-unconfirmed-as-sent it goes upstream as sent: 200 with one
# upstream send, on /v1/messages with no query, and with the replayed body byte
# for byte. Both on P directly and through a W instance's API-key delegate; the
# unchanged replay is accepted (control). The scratch proxy's floor is the
# version under test.
source "$(dirname "$0")/lib.sh"
fixture_init f24 18540
W_PORT=18544
start_stack ok
run_claude -p "Reply ok." --max-turns 1
sed -e "s/port: $CPA_PORT/port: $W_PORT/" -e "s#base-url: \"http://127.0.0.1:$DUMMY_PORT\"#base-url: \"http://127.0.0.1:$CPA_PORT\"#" \
	-e "s#auth-dir: \"$ROOT/auths\"#auth-dir: \"$ROOT/w-auths\"#" -e 's/fixture-upstream-key/fixture-proxy-key/' "$ROOT/cpa.yaml" >"$ROOT/w.yaml"; mkdir -p "$ROOT/w-auths"
HTTPS_PROXY=http://127.0.0.1:9 HTTP_PROXY=http://127.0.0.1:9 NO_PROXY=127.0.0.1,localhost \
	"$ROOT/cpa" -config "$ROOT/w.yaml" -local-model >"$ROOT/w.log" 2>&1 &
PIDS+=("$!"); sleep 2
NEWER="${CLAUDE_VERSION%.*}.$(( ${CLAUDE_VERSION##*.} + 1 ))"
NEWER_MINOR="${CLAUDE_VERSION%%.*}.$(( 10#$(echo "$CLAUDE_VERSION" | cut -d. -f2) + 1 )).0"
OLDER="${CLAUDE_VERSION%.*}.$(( ${CLAUDE_VERSION##*.} - 1 ))"
replay() {
	python3 - "$ROOT/client.jsonl" "$1" "$2" "$ROOT/upstream.jsonl" <<'PY'
import http.client, json, re, sys
record, port, version, upstream = sys.argv[1], int(sys.argv[2]), sys.argv[3], sys.argv[4]
before = sum(1 for _ in open(upstream))
first = next(json.loads(l) for l in open(record) if json.loads(l)["path"].split("?")[0] == "/v1/messages" and json.loads(l)["model"].startswith("claude-") and json.loads(l)["status"] == 200)
headers = {k: v for k, v in first["headers"].items() if k.lower() not in ("host", "content-length", "connection")}
headers = {k: ("Bearer fixture-proxy-key" if k.lower() == "authorization" else v) for k, v in headers.items()}
for k in list(headers):
    if k.lower() == "user-agent":
        headers[k] = re.sub(r"^claude-cli/[0-9]+\.[0-9]+\.[0-9]+", "claude-cli/" + version, headers[k])
conn = http.client.HTTPConnection("127.0.0.1", port, timeout=60)
conn.request("POST", first["path"], body=first["body"].encode(), headers=headers)
resp = conn.getresponse(); resp.read()
sent = [json.loads(l) for l in open(upstream)][before:]
# status, new upstream records, the last one's path, and 1 when its body equals the replayed body
print(resp.status, len(sent), sent[-1]["path"] if sent else "-", int(bool(sent) and sent[-1]["body"] == first["body"]))
PY
}
for port in "$CPA_PORT" "$W_PORT"; do
	for version in "$NEWER" "$NEWER_MINOR"; do
		read -r status sent path same <<<"$(replay "$port" "$version")"
		[ "$status" = 200 ] || fail "port $port version $version got $status, want 200"
		[ "$sent" = 1 ] || fail "port $port version $version made $sent upstream sends, want 1"
		[ "$path" = "/v1/messages?beta=true" ] || fail "port $port version $version went upstream on $path, want /v1/messages?beta=true"
	done
	read -r status sent path same <<<"$(replay "$port" "$OLDER")"
	[ "$status" = 200 ] || fail "port $port version $OLDER got $status, want 200"
	[ "$sent" = 1 ] || fail "port $port version $OLDER made $sent upstream sends, want 1"
	[ "$path" = "/v1/messages" ] || fail "port $port version $OLDER went upstream on $path, want /v1/messages with no query"
	[ "$same" = 1 ] || fail "port $port version $OLDER upstream body differs from the replayed body"
	read -r status sent path same <<<"$(replay "$port" "$CLAUDE_VERSION")"
	[ "$status" = 200 ] || fail "port $port unchanged replay got $status, want 200 (control)"
done
pass "F24: $NEWER and $NEWER_MINOR native with one send each, $OLDER went upstream as sent with one send and its own body on P and through W; $CLAUDE_VERSION accepted"
