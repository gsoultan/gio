#!/usr/bin/env bash
# Crash test: kill -9 gio in the middle of writes, restart it, and check
# that every object it lists reads back whole and correct.
#
# Each round starts a batch of single-part and multipart uploads (some of
# them overwriting keys that already exist), kills the server with SIGKILL
# at a random moment, restarts it on the same data directory and then:
#   - every listed object must download, and its bytes must be exactly one
#     of the versions that was ever written to that key;
#   - a key that was complete before the round must still read back;
#   - writes must work again after the restart.
#
#   scripts/crash-test.sh            # needs go, aws, curl, sha256sum
#   ROUNDS=20 scripts/crash-test.sh
#   SIDECAR=1 scripts/crash-test.sh  # needs cargo too
#
# With SIDECAR=1 the server is a cluster of one node, whose blobs gio-node
# stores; with SIDECAR=single it is no cluster, and gio-node is its --engine. In
# odd rounds only gio-node is killed, in even ones both.
set -euo pipefail

root="$(cd "$(dirname "$0")/.." && pwd)"
work="$(mktemp -d)"
pid=""
sidecar=""
cleanup() {
  exec 2>/dev/null
  [ -n "$sidecar" ] && kill -9 "$sidecar" 2>/dev/null || true
  [ -n "$pid" ] && kill -9 "$pid" 2>/dev/null || true
  jobs -p | xargs -r kill -9 2>/dev/null || true
  if [ "${KEEP:-}" = "" ]; then rm -rf "$work"; else echo "kept $work"; fi
}
trap cleanup EXIT

rounds="${ROUNDS:-8}"
port="${PORT:-19400}"
ak=crashtestkey0000
sk=crashtestsecret00000000000000000
export AWS_ACCESS_KEY_ID=$ak AWS_SECRET_ACCESS_KEY=$sk AWS_DEFAULT_REGION=us-east-1
printf '[default]\ns3 =\n    signature_version = s3v4\n    multipart_threshold = 5MB\n    multipart_chunksize = 5MB\n' > "$work/aws.cfg"
export AWS_CONFIG_FILE="$work/aws.cfg"
url="http://127.0.0.1:$port"
s3() { aws --endpoint-url "$url" "$@"; }

go build -o "$work/gio" "$root/cmd/gio"
more=()
if [ -n "${SIDECAR:-}" ]; then
  (cd "$root/rust" && cargo build --release --locked --quiet -p gio-node)
fi
if [ "${SIDECAR:-}" = single ]; then
  head -c 32 /dev/urandom | base64 > "$work/secret"
  keeps=(--blobs "$work/data/engine" --secret-file "$work/secret")
  more=(--engine "unix:$work/node.sock" --engine-secret-file "$work/secret")
elif [ -n "${SIDECAR:-}" ]; then
  head -c 32 /dev/urandom | base64 > "$work/master.key"
  cat > "$work/cluster.json" <<EOF
{"secret": "$(head -c 32 /dev/urandom | base64)", "data": 1, "parity": 0,
 "nodes": [{"id": "n1", "raft": "127.0.0.1:$((port + 1))", "url": "$url"}]}
EOF
  keeps=(--data "$work/data/cluster" --cluster "$work/cluster.json")
  more=(--cluster "$work/cluster.json" --node-id n1 --master-key-file "$work/master.key"
    --shard-store "http://127.0.0.1:$((port + 2))")
fi
start_sidecar() {
  [ -n "${SIDECAR:-}" ] || return 0
  "$root/rust/target/release/gio-node" "${keeps[@]}" --addr "127.0.0.1:$((port + 2)),unix:$work/node.sock" \
    >> "$work/gio.log" 2>&1 &
  sidecar=$!
  for _ in $(seq 100); do
    curl -s -o /dev/null "http://127.0.0.1:$((port + 2))/" && return
    sleep 0.1
  done
  echo "gio-node did not start" >&2; tail -20 "$work/gio.log" >&2; exit 1
}
start() {
  start_sidecar
  "$work/gio" server --data "$work/data" --addr "127.0.0.1:$port" --console-addr "" \
    --access-key $ak --secret-key $sk ${more[@]+"${more[@]}"} >> "$work/gio.log" 2>&1 &
  pid=$!
  for _ in $(seq 100); do
    # A cluster answers 503 until it has a leader.
    case "$(curl -s -o /dev/null -w '%{http_code}' "$url/")" in 000|503) ;; *) return ;; esac
    sleep 0.1
  done
  echo "gio did not start" >&2; tail -20 "$work/gio.log" >&2; exit 1
}

# Every version ever written is kept in src/ under its sha256.
mkdir -p "$work/src" "$work/out"
make_file() { # size in KiB -> prints the sha256 of a new random file
  local f="$work/src/new"
  head -c $(($1 * 1024)) /dev/urandom > "$f"
  local h; h=$(sha256sum "$f" | cut -c1-64)
  mv "$f" "$work/src/$h"
  echo "$h"
}
declare -A durable # key -> sha256 of the version known to be complete

start
s3 s3 mb s3://crash > /dev/null
s3 s3api put-bucket-versioning --bucket crash --versioning-configuration Status=Enabled
s3 s3 mb s3://plain > /dev/null

for round in $(seq "$rounds"); do
  printf '\n== round %d/%d\n' "$round" "$rounds"
  # Uploads in flight when the server dies: new keys, overwrites, and
  # multipart objects in both buckets.
  writers=()
  for i in $(seq 6); do
    case $((i % 3)) in
      0) size=$((6 * 1024 + RANDOM % 8192)) ;; # multipart, 6-14 MiB
      1) size=$((1 + RANDOM % 64)) ;;
      2) size=$((100 + RANDOM % 2000)) ;;
    esac
    h=$(make_file "$size")
    bucket=crash; [ $((i % 2)) = 0 ] && bucket=plain
    key="k$((RANDOM % 5))"
    echo "$bucket/$key $h" >> "$work/written"
    s3 s3 cp --only-show-errors "$work/src/$h" "s3://$bucket/$key" > /dev/null 2>&1 &
    writers+=("$!")
  done
  sleep "0.$((RANDOM % 9 + 1))"
  if [ -n "$sidecar" ]; then kill -9 "$sidecar"; wait "$sidecar" 2>/dev/null || true; fi
  if [ -n "$sidecar" ] && [ $((round % 2)) = 1 ]; then
    start_sidecar
    for w in "${writers[@]}"; do wait "$w" 2>/dev/null || true; done
  else
    kill -9 "$pid"; wait "$pid" 2>/dev/null || true
    for w in "${writers[@]}"; do wait "$w" 2>/dev/null || true; done
    start
  fi

  checked=0
  for bucket in crash plain; do
    while read -r key; do
      [ -z "$key" ] && continue
      s3 s3 cp --only-show-errors "s3://$bucket/$key" "$work/out/obj"
      h=$(sha256sum "$work/out/obj" | cut -c1-64)
      if ! grep -qx "$bucket/$key $h" "$work/written"; then
        echo "CORRUPT: $bucket/$key reads back bytes that were never written ($h)" >&2; exit 1
      fi
      checked=$((checked + 1))
    done < <(s3 s3api list-objects-v2 --bucket "$bucket" --query 'Contents[].Key' --output text | tr '\t' '\n' | grep -v '^None$' || true)
  done
  # Every noncurrent version in the versioned bucket reads back too.
  while read -r key vid; do
    [ -z "$key" ] && continue
    s3 s3api get-object --bucket crash --key "$key" --version-id "$vid" "$work/out/v" > /dev/null
    h=$(sha256sum "$work/out/v" | cut -c1-64)
    grep -qx "crash/$key $h" "$work/written" || { echo "CORRUPT: crash/$key version $vid" >&2; exit 1; }
    checked=$((checked + 1))
  done < <(s3 s3api list-object-versions --bucket crash --query 'Versions[].[Key,VersionId]' --output text | grep -v '^None$' || true)

  for k in "${!durable[@]}"; do
    b=${k%%/*}
    s3 s3api head-object --bucket "$b" --key "${k#*/}" > /dev/null \
      || { echo "LOST: $k was complete before the crash and is gone" >&2; exit 1; }
  done

  # After the restart a write goes through and is durable from here on.
  h=$(make_file 300)
  s3 s3 cp --only-show-errors "$work/src/$h" "s3://plain/after-$round"
  echo "plain/after-$round $h" >> "$work/written"
  durable["plain/after-$round"]=$h
  echo "round $round: $checked objects and versions read back correctly"
done

# Abandoned multipart uploads are still listed and can be aborted.
s3 s3api list-multipart-uploads --bucket crash --query 'Uploads[].[Key,UploadId]' --output text | grep -v '^None$' |
  while read -r key id; do [ -n "$key" ] && s3 s3api abort-multipart-upload --bucket crash --key "$key" --upload-id "$id"; done || true

printf '\ncrash test passed: %d rounds of kill -9 during writes, no corrupt or lost objects\n' "$rounds"
