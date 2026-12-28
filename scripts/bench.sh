#!/usr/bin/env bash
# Measures gio on this machine and writes one line of JSON per result to
# stdout: throughput, latency, memory and processor time.
#
#   scripts/bench.sh > results.jsonl        # needs go; Linux only
#   DURATION=10s SETUPS="engine single cluster" scripts/bench.sh
#
# Setups:
#   engine   a blob engine alone, over the blob API
#   single   one S3 server that keeps its blobs in files
#   cluster  six S3 servers with 4 data and 2 parity shards; all on one disk,
#            so the numbers compare versions and do not predict a real cluster
#   cluster-rust  the same, with every node's shards in gio-node, on one core
#            each. Not among the defaults; needs cargo
#
# The load generator runs on the same machine and takes its share of the
# processor. Compare only results from the same machine.
set -euo pipefail

root="$(cd "$(dirname "$0")/.." && pwd)"
work="$(mktemp -d "${BENCH_DIR:-${TMPDIR:-/tmp}}/gio-bench.XXXXXX")"
duration="${DURATION:-5s}"
base="${BASE_PORT:-19400}"
pids=()
stop() {
  # Only the servers this script started.
  for p in "${pids[@]}"; do kill "$p" 2>/dev/null || true; done
  for p in "${pids[@]}"; do wait "$p" 2>/dev/null || true; done
  pids=()
}
trap 'stop; rm -rf "$work"' EXIT

(cd "$root" && go build -o "$work/gio" ./cmd/gio && go build -o "$work/bench" ./cmd/gio-bench)
export AWS_ACCESS_KEY_ID=benchmarkkey0000 AWS_SECRET_ACCESS_KEY=benchmarksecret0000000000000000
head -c 32 /dev/urandom | base64 > "$work/secret"
head -c 32 /dev/urandom | base64 > "$work/master.key"
keys=(--access-key "$AWS_ACCESS_KEY_ID" --secret-key "$AWS_SECRET_ACCESS_KEY" --master-key-file "$work/master.key" --console-addr "")

measure() { # label, then flags that name the target
  local label=$1 all
  shift
  all="$(IFS=,; echo "${pids[*]}")"
  sleep 1
  "$work/bench" --label "$label" --pids "$all" --idle
  "$work/bench" --label "$label" --pids "$all" --duration "$duration" "$@"
  stop
  rm -rf "$work/data"
}
wait_for() {
  for _ in $(seq 100); do curl -s -o /dev/null "$1" && return; sleep 0.1; done
  echo "nothing answers at $1" >&2
  exit 1
}

for setup in ${SETUPS:-engine single cluster}; do
  case "$setup" in
    engine)
      "$work/gio" engine --data "$work/data" --addr "127.0.0.1:$base" --secret-file "$work/secret" 2> "$work/log" &
      pids+=("$!")
      wait_for "http://127.0.0.1:$base/"
      measure engine --engine "http://127.0.0.1:$base" --secret-file "$work/secret"
      ;;
    single)
      "$work/gio" server --data "$work/data" --addr "127.0.0.1:$base" "${keys[@]}" 2> "$work/log" &
      pids+=("$!")
      wait_for "http://127.0.0.1:$base/"
      measure single --s3 "http://127.0.0.1:$base"
      ;;
    cluster|cluster-rust)
      nodes=""
      for i in 1 2 3 4 5 6; do
        nodes+="${nodes:+,}{\"id\":\"n$i\",\"raft\":\"127.0.0.1:$((base + 10 + i))\",\"url\":\"http://127.0.0.1:$((base + i))\"}"
      done
      echo "{\"secret\":\"$(cat "$work/secret")\",\"data\":4,\"parity\":2,\"nodes\":[$nodes]}" > "$work/cluster.json"
      label=cluster-4+2
      if [ "$setup" = cluster-rust ]; then
        label=cluster-4+2-rust
        (cd "$root/rust" && cargo build --release --locked --quiet -p gio-node)
        for i in 1 2 3 4 5 6; do
          "$root/rust/target/release/gio-node" --data "$work/data/n$i/cluster" --addr "127.0.0.1:$((base + 20 + i))" \
            --cluster "$work/cluster.json" --cores 1 2> "$work/log-shards$i" &
          pids+=("$!")
          wait_for "http://127.0.0.1:$((base + 20 + i))/"
        done
      fi
      for i in 1 2 3 4 5 6; do
        shards=()
        [ "$setup" = cluster ] || shards=(--shard-store "http://127.0.0.1:$((base + 20 + i))")
        "$work/gio" server --data "$work/data/n$i" --addr "127.0.0.1:$((base + i))" "${keys[@]}" \
          --cluster "$work/cluster.json" --node-id "n$i" ${shards[@]+"${shards[@]}"} 2> "$work/log$i" &
        pids+=("$!")
      done
      leader=""
      for _ in $(seq 100); do
        for i in 1 2 3 4 5 6; do
          if "$work/gio" cluster status --cluster "$work/cluster.json" --node "http://127.0.0.1:$((base + i))" 2>/dev/null | grep -q '"state": "Leader"'; then
            leader=$i
            break 2
          fi
        done
        sleep 0.2
      done
      [ -n "$leader" ] || { echo "the cluster has no leader" >&2; exit 1; }
      measure $label --s3 "http://127.0.0.1:$((base + leader))"
      ;;
    *) echo "unknown setup $setup" >&2; exit 2 ;;
  esac
done
