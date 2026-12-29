#!/usr/bin/env bash
# Compares the shard stores in Go and in Rust: the same requests on the
# internal API, from two cores, against a server on the other two.
#
#   scripts/bench-shards.sh             # needs go, cargo, curl, four cores
#   DIR=/dev/shm SECONDS_EACH=5 scripts/bench-shards.sh
#
# DIR is where the shards go. In memory, the default, the disk does not hide
# what the servers cost.
set -euo pipefail

root="$(cd "$(dirname "$0")/.." && pwd)"
work="$(mktemp -d "${DIR:-/dev/shm}/gio-bench.XXXXXX")"
seconds="${SECONDS_EACH:-3}"
port="${PORT:-19800}"
pid=""
cleanup() {
  [ -n "$pid" ] && kill -9 "$pid" 2>/dev/null || true
  rm -rf "$work"
}
trap cleanup EXIT

go build -C "$root" -o "$work/gio" ./cmd/gio
(cd "$root/rust" && cargo build --release --locked --quiet -p gio-node --bins --examples)
bin="$root/rust/target/release"
head -c 32 /dev/urandom | base64 > "$work/master.key"
cat > "$work/cluster.json" <<EOF
{"secret": "$(head -c 32 /dev/urandom | base64)", "data": 1, "parity": 0,
 "nodes": [{"id": "n1", "raft": "127.0.0.1:$((port + 1))", "url": "http://127.0.0.1:$port"}]}
EOF

ticks() { awk '{print $14 + $15}' "/proc/$pid/stat"; }
for server in go rust; do
  rm -rf "$work/data"
  if [ $server = go ]; then
    GOMAXPROCS=2 taskset -c 0,1 "$work/gio" server --data "$work/data" --addr "127.0.0.1:$port" --console-addr "" \
      --cluster "$work/cluster.json" --node-id n1 --access-key benchmarkkey --secret-key benchmarksecret0000 \
      --master-key-file "$work/master.key" 2> "$work/log" &
  else
    taskset -c 0,1 "$bin/gio-node" --data "$work/data" --addr "127.0.0.1:$port" --cluster "$work/cluster.json" \
      --cores 2 2> "$work/log" &
  fi
  pid=$!
  for _ in $(seq 100); do curl -s -o /dev/null "http://127.0.0.1:$port/" && break; sleep 0.1; done
  sleep 2
  printf '\n%s: %d MB resident at rest\n' $server $(($(awk '/VmRSS/ {print $2}' "/proc/$pid/status") / 1024))
  for run in "get 4096 64" "put 4096 64" "part 1048576 64" "get 1048576 16" "put 1048576 16"; do
    read -r what size connections <<< "$run"
    before=$(ticks)
    result="$(taskset -c 2,3 "$bin/examples/load" "127.0.0.1:$port" "$work/cluster.json" "$what" "$size" "$connections" "$seconds")"
    printf '%-4s %7d bytes, %d connections: %s   server CPU %d%%\n' "$what" "$size" "$connections" "$result" \
      $((($(ticks) - before) * 100 / $(getconf CLK_TCK) / seconds))
  done
  printf '%s: %d MB resident at most\n' $server $(($(awk '/VmHWM/ {print $2}' "/proc/$pid/status") / 1024))
  kill "$pid"; wait "$pid" 2>/dev/null || true
  pid=""
done
