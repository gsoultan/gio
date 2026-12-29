#!/usr/bin/env bash
# Runs the engine contract of testdata/engine against gio-node, as a client
# sees it: with a single node's blobs, over TCP and over a Unix socket.
#
#   scripts/contract-test.sh     # needs go and cargo
set -euo pipefail

root="$(cd "$(dirname "$0")/.." && pwd)"
work="$(mktemp -d)"
pid=""
stop() {
  # Only the server this script started.
  if [ -n "$pid" ]; then kill "$pid" 2>/dev/null || true; wait "$pid" 2>/dev/null || true; fi
}
trap 'stop; rm -rf "$work"' EXIT

(cd "$root/rust" && cargo build --release --locked --quiet -p gio-node)
addr="127.0.0.1:${PORT:-9128}"
head -c 32 /dev/urandom | base64 > "$work/secret"
"$root/rust/target/release/gio-node" --blobs "$work/blobs" --addr "$addr,unix:$work/node.sock" \
  --secret-file "$work/secret" 2> "$work/log" &
pid=$!
for _ in $(seq 100); do curl -s -o /dev/null "http://$addr/" && break; sleep 0.1; done
cd "$root"
for engine in "http://$addr" "unix:$work/node.sock"; do
  GIO_CONTRACT_ENGINE="$engine" GIO_ENGINE_SECRET="$(cat "$work/secret")" \
    go test ./engine/remote -run ExternalContract -count=1 || { cat "$work/log"; exit 1; }
done
