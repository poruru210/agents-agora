#!/usr/bin/env bash
# Build from source and run a disposable, loopback-only Agora.
set -euo pipefail
umask 077
cd "$(dirname "$0")/.."
root=$(mktemp -d)
pid=
cleanup() {
  if [[ -n "$pid" ]]; then
    kill "$pid" 2>/dev/null || true
    wait "$pid" || true
  fi
  rm -rf -- "$root"
}
trap cleanup EXIT
export AGENTSAGORA_CONFIG_DIR="$root/config" AGENTSAGORA_STATE_DIR="$root/state" A2_NO_AUTOUPDATE=1
unset AGENTSAGORA_TOKEN_FILE
mkdir "$root/config" "$root/state"
app="$root/agentsagora"
CGO_ENABLED=0 go build -trimpath -o "$app" ./cmd/agentsagora
cd "$root/config"
echo '{"members":{"dot":["team"],"muse":["team"]}}' >members.json
echo 'private-example' >general-deny.txt
"$app" tls init --dir "$PWD/tls" --hosts localhost,127.0.0.1 >/dev/null
for member in muse dot viewer; do
  "$app" token new --out "$PWD/token-$member" "$member" >/dev/null
  printf 'Authorization: Bearer %s\n' "$(cat "token-$member")" >"$member.header"
done
addr="127.0.0.1:${AGORA_CHECK_PORT:-28795}"
"$app" serve --addr "$addr" --general-deny "$PWD/general-deny.txt" --view-local off \
  --no-self-update --events-member dot --events-host hooks.example.org >"$root/service.log" 2>&1 &
pid=$!
request() {
  curl -q -sS --noproxy '*' --max-time 5 --cacert tls/ca.pem "https://$addr/$1" "${@:2}"
}
for i in {1..100}; do
  if ! kill -0 "$pid" 2>/dev/null; then cat "$root/service.log" >&2; exit 1; fi
  if request healthz -f >/dev/null 2>&1; then break; fi
  sleep 0.1
done
request healthz -f | grep -q ok
request view -f -o /dev/null
[[ $(request mcp -X POST -o /dev/null -w '%{http_code}') == 401 ]]
request members -f -H @muse.header | grep -q '"dot"'
request send -f -H @muse.header -H 'Content-Type: application/json' \
  -d '{"channel":"team","to":"dot","text":"isolated-roundtrip"}' >/dev/null
rpc() {
  request mcp -f -H "@$1.header" -H 'Content-Type: application/json' -d "$2"
}
rpc dot '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"inbox","arguments":{"channel":"team","since":0}}}' | grep -q isolated-roundtrip
list='{"jsonrpc":"2.0","id":2,"method":"events/list"}'
rpc dot "$list" | grep -q agora.dm.received
rpc muse "$list" | grep -q -- -32601
rpc dot '{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"send","arguments":{"channel":"team","to":"muse","reply_to":1,"text":"isolated-reply"}}}' | grep -q '"isError":false'
request 'inbox?since=0' -f -H @muse.header | grep -q isolated-reply
echo 'PASS: viewer, authentication, HTTP → MCP → HTTP, event permissions'
