#!/bin/bash
# Proves that Docker enforces limits, starts gVisor sandboxes, and that sentinel records them.
set -euo pipefail
lib=/usr/local/lib/agentopo
image=agentopo-selftest
id=
work=$(mktemp -d)

cleanup() {
  [ -z "$id" ] || docker rm --force "$id" >/dev/null 2>&1 || true
  docker rmi "$image" >/dev/null 2>&1 || true
  rm -rf "$work"
}
trap cleanup EXIT

fail() {
  echo "self-test failed: $1" >&2
  cat "$work"/*.err >&2 2>/dev/null || true
  exit 1
}

[ "$(docker info --format '{{.SwapLimit}}')" = true ] || fail "Docker cannot limit swap"

# The sentinel binary is static, so it doubles as the whole test image.
tar -C "$lib" -cf - sentinel | docker import - "$image" >/dev/null
id=$(docker create --runtime agentopo-gvisor --network none --cpus 1 --memory 256m --memory-swap 256m \
  --pids-limit 1024 "$image" /sentinel trace-config)

# The stream lasts only as long as its input stays open.
mkfifo "$work/request"
timeout 60 "$lib/sentinel" stream <"$work/request" >"$work/events" 2>"$work/stream.err" &
stream=$!
exec 8>"$work/request"
printf '{"container":"%s","workspace":"/workspace","home":"/home/agent"}\n' "$id" >&8
for _ in $(seq 100); do [ -s "$work/events" ] && break; sleep 0.1; done
[ -s "$work/events" ] || fail "sentinel did not accept the sandbox"

timeout 60 docker start --attach "$id" >"$work/out" 2>"$work/sandbox.err" || fail "the sandbox did not run"
grep -q trace_session "$work/out" || fail "the sandbox printed nothing"
wait "$stream" || fail "the event stream was interrupted"
grep -q '"kind":"file.access"' "$work/events" || fail "sentinel recorded nothing"
