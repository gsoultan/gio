#!/usr/bin/env bash
# Measures gio on this machine and writes one line of JSON per result to
# stdout: throughput, latency, memory and processor time.
#
#   scripts/bench.sh > results.jsonl        # needs go; Linux only
#   DURATION=10s SIZES=1MiB SETUPS="engine single cluster" scripts/bench.sh
#
# Setups:
#   engine   a blob engine alone, over the blob API
#   single   one S3 server that keeps its blobs in files
#   cluster  six S3 servers with 4 data and 2 parity shards; all on one disk,
#            so the numbers compare versions and do not predict a real cluster
#   engine-rust, single-rust, cluster-rust  the same with gio-node as the engine.
#            Not among the defaults; need cargo
#   minio    six MinIO servers with 4 data and 2 parity shards. Needs MINIO, the
#            path of its binary; go install github.com/minio/minio@latest makes it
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
  "$work/bench" --label "$label" --pids "$all" --duration "$duration" --sizes "${SIZES:-4KiB,1MiB,64MiB}" "$@"
  stop
  rm -rf "$work/data"
}
wait_for() {
  for _ in $(seq 100); do curl -s -o /dev/null "$1" && return; sleep 0.1; done
  echo "nothing answers at $1" >&2
  exit 1
}

gio_node="$root/rust/target/release/gio-node"
case " ${SETUPS:-} " in *-rust\ *) (cd "$root/rust" && cargo build --release --locked --quiet -p gio-node) ;; esac

for setup in ${SETUPS:-engine single cluster}; do
  case "$setup" in
    engine-rust)
      "$gio_node" --blobs "$work/data" --addr "127.0.0.1:$base" --secret-file "$work/secret" 2> "$work/log" &
      pids+=("$!")
      wait_for "http://127.0.0.1:$base/"
      measure engine-rust --engine "http://127.0.0.1:$base" --secret-file "$work/secret"
      ;;
    single-rust)
      "$gio_node" --blobs "$work/data/engine" --addr "unix:$work/node.sock" --secret-file "$work/secret" 2> "$work/log-node" &
      pids+=("$!")
      "$work/gio" server --data "$work/data" --addr "127.0.0.1:$base" "${keys[@]}" \
        --engine "unix:$work/node.sock" --engine-secret-file "$work/secret" 2> "$work/log" &
      pids+=("$!")
      wait_for "http://127.0.0.1:$base/"
      measure single-rust --s3 "http://127.0.0.1:$base"
      ;;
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
    minio)
      for i in 1 2 3 4 5 6; do
        mkdir -p "$work/data/m$i"
        # The disks are on one machine here, which it refuses otherwise.
        MINIO_CI_CD=1 MINIO_BROWSER=off MINIO_STORAGE_CLASS_STANDARD=EC:2 \
          MINIO_ROOT_USER="$AWS_ACCESS_KEY_ID" MINIO_ROOT_PASSWORD="$AWS_SECRET_ACCESS_KEY" \
          "$MINIO" server --quiet --address "127.0.0.1:$((base + i))" \
          "http://127.0.0.1:$((base + 1))/$work/data/m1" "http://127.0.0.1:$((base + 2))/$work/data/m2" \
          "http://127.0.0.1:$((base + 3))/$work/data/m3" "http://127.0.0.1:$((base + 4))/$work/data/m4" \
          "http://127.0.0.1:$((base + 5))/$work/data/m5" "http://127.0.0.1:$((base + 6))/$work/data/m6" \
          > "$work/log$i" 2>&1 &
        pids+=("$!")
      done
      for _ in $(seq 300); do
        curl -sf -o /dev/null "http://127.0.0.1:$((base + 1))/minio/health/cluster" && break
        sleep 0.1
      done
      measure minio-4+2 --s3 "http://127.0.0.1:$((base + 1))"
      ;;
    cluster|cluster-rust)
      nodes=""
      for i in 1 2 3 4 5 6; do
        shards=""
        [ "$setup" = cluster ] || shards=",\"shards\":\"http://127.0.0.1:$((base + 20 + i))\""
        nodes+="${nodes:+,}{\"id\":\"n$i\",\"raft\":\"127.0.0.1:$((base + 10 + i))\",\"url\":\"http://127.0.0.1:$((base + i))\"$shards}"
      done
      echo "{\"secret\":\"$(cat "$work/secret")\",\"data\":4,\"parity\":2,\"nodes\":[$nodes]}" > "$work/cluster.json"
      label=cluster-4+2
      if [ "$setup" = cluster-rust ]; then
        label=cluster-4+2-rust
        for i in 1 2 3 4 5 6; do
          "$gio_node" --data "$work/data/n$i/cluster" --addr "127.0.0.1:$((base + 20 + i)),unix:$work/n$i.sock" \
            --cluster "$work/cluster.json" 2> "$work/log-shards$i" &
          pids+=("$!")
          wait_for "http://127.0.0.1:$((base + 20 + i))/"
        done
      fi
      for i in 1 2 3 4 5 6; do
        flags=()
        [ "$setup" = cluster ] || flags=(--shard-store "unix:$work/n$i.sock")
        "$work/gio" server --data "$work/data/n$i" --addr "127.0.0.1:$((base + i))" "${keys[@]}" \
          --cluster "$work/cluster.json" --node-id "n$i" ${flags[@]+"${flags[@]}"} 2> "$work/log$i" &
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
