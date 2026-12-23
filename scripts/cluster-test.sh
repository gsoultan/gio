#!/usr/bin/env bash
# Cluster exit gate: lose a node, lose no data.
#
# Starts a three-node gio cluster on localhost (2 data + 1 parity shards),
# writes objects with the aws CLI, kills a node with SIGKILL (the leader,
# to force an election), checks every object reads back through the
# survivors and that writes continue, brings the node back, lets the
# healer rebuild its shards, then kills a different node and checks again,
# including the objects written while the first node was down.
#
#   scripts/cluster-test.sh            # needs go, aws, curl
set -euo pipefail

root="$(cd "$(dirname "$0")/.." && pwd)"
work="$(mktemp -d)"
pids=()
cleanup() {
  exec 2>/dev/null
  for p in "${pids[@]:-}"; do kill -9 "$p" 2>/dev/null || true; done
  if [ "${KEEP:-}" = "" ]; then rm -rf "$work"; else echo "kept $work"; fi
}
trap cleanup EXIT

base="${BASE_PORT:-19300}"
ak=clustertestkey00
sk=clustertestsecret000000000000000
export AWS_ACCESS_KEY_ID=$ak AWS_SECRET_ACCESS_KEY=$sk AWS_DEFAULT_REGION=us-east-1
printf '[default]\ns3 =\n    signature_version = s3v4\n' > "$work/aws.cfg"
export AWS_CONFIG_FILE="$work/aws.cfg"

go build -o "$work/gio" "$root/cmd/gio"
head -c 32 /dev/urandom | base64 > "$work/master.key"
cat > "$work/cluster.json" <<EOF
{"secret": "$(head -c 32 /dev/urandom | base64)",
 "data": 2, "parity": 1,
 "nodes": [
  {"id": "n1", "raft": "127.0.0.1:$((base+11))", "url": "http://127.0.0.1:$((base+1))"},
  {"id": "n2", "raft": "127.0.0.1:$((base+12))", "url": "http://127.0.0.1:$((base+2))"},
  {"id": "n3", "raft": "127.0.0.1:$((base+13))", "url": "http://127.0.0.1:$((base+3))"}
 ]}
EOF

declare -A pid
start() {
  local i=$1
  "$work/gio" server --data "$work/d$i" --addr "127.0.0.1:$((base+i))" --console-addr "" \
    --cluster "$work/cluster.json" --node-id "n$i" --access-key $ak --secret-key $sk \
    --master-key-file "$work/master.key" --heal-interval 1h >> "$work/n$i.log" 2>&1 &
  pid[$i]=$!
  pids+=("$!")
}
url() { echo "http://127.0.0.1:$((base+$1))"; }
s3() { local n=$1; shift; aws --endpoint-url "$(url "$n")" "$@"; }
status() { "$work/gio" cluster status --cluster "$work/cluster.json" --node "$(url "$1")"; }
dead=()
# leader prints the number of the node that says it is the leader.
leader() {
  for _ in $(seq 150); do
    for i in 1 2 3; do
      [[ " ${dead[*]:-} " == *" $i "* ]] && continue
      if status "$i" 2>/dev/null | grep -q '"state": "Leader"'; then echo "$i"; return; fi
    done
    sleep 0.2
  done
  echo "no leader" >&2; exit 1
}
kill_node() { kill -9 "${pid[$1]}"; wait "${pid[$1]}" 2>/dev/null || true; dead+=("$1"); }
revive() {
  local keep=()
  for d in "${dead[@]:-}"; do [ "$d" != "$1" ] && [ -n "$d" ] && keep+=("$d"); done
  dead=("${keep[@]:-}")
  start "$1"
}
step() { printf '\n== %s\n' "$*"; }
check_all() { # node, list of keys
  local n=$1; shift
  for k in "$@"; do
    s3 "$n" s3 cp --only-show-errors "s3://gate/$k" "$work/out"
    cmp "$work/out" "$work/src/$k" || { echo "MISMATCH $k via n$n" >&2; exit 1; }
  done
}

for i in 1 2 3; do start "$i"; done
step "cluster up, leader is n$(leader)"

mkdir -p "$work/src"
head -c 100 /dev/urandom > "$work/src/tiny.bin"
head -c $((300 * 1024)) /dev/urandom > "$work/src/mid.bin"
head -c $((40 * 1024 * 1024)) /dev/urandom > "$work/src/big.bin"
for i in $(seq 1 20); do echo "file $i" > "$work/src/f$i.txt"; done
keys=(tiny.bin mid.bin big.bin $(for i in $(seq 1 20); do echo f$i.txt; done))

step "write through a follower (forwarded to the leader)"
l=$(leader); f=$(( l % 3 + 1 ))
s3 "$f" s3 mb s3://gate
for k in "${keys[@]}"; do s3 "$f" s3 cp --only-show-errors "$work/src/$k" "s3://gate/$k"; done
check_all "$l" "${keys[@]}"

step "kill -9 the leader n$l"
kill_node "$l"
nl=$(leader)
echo "new leader n$nl"
survivor=$(( l % 3 + 1 ))
check_all "$survivor" "${keys[@]}"

step "writes continue with a node down"
head -c $((12 * 1024 * 1024)) /dev/urandom > "$work/src/while-down.bin"
s3 "$survivor" s3 cp --only-show-errors "$work/src/while-down.bin" "s3://gate/while-down.bin"
keys+=(while-down.bin)
check_all "$survivor" "${keys[@]}"

step "bring n$l back and heal"
revive "$l"
healed=""
for _ in $(seq 60); do
  sleep 1
  ld=$(leader)
  "$work/gio" cluster heal --cluster "$work/cluster.json" --node "$(url "$ld")" > /dev/null || continue
  sleep 1
  rep="$(status "$ld")"
  # A clean pass: every blob checked, nothing failed, no node down.
  if echo "$rep" | grep -q '"failed": 0' && echo "$rep" | grep -q '"missing": 0' \
     && ! echo "$rep" | grep -q nodesDown && ! echo "$rep" | grep -q '"blobs": 0,'; then
    healed=1; break
  fi
done
echo "$rep" | sed -n '/lastHeal/,/}/p'
[ -n "$healed" ] || { echo "healer never finished a clean pass" >&2; exit 1; }
ls "$work/d$l/cluster/shards"/*/ | grep -c . | xargs echo "shards on n$l:"

step "kill -9 a different node"
other=$(( l % 3 + 1 ))
if [ "$other" = "$l" ]; then other=$(( other % 3 + 1 )); fi
kill_node "$other"
leader > /dev/null
reader=$l
check_all "$reader" "${keys[@]}"

step "bring n$other back and change the erasure layout to 1+1"
revive "$other"
ld=$(leader)
"$work/gio" cluster layout --cluster "$work/cluster.json" --node "$(url "$ld")" --data 1 --parity 1 > /dev/null
relaid=""
for _ in $(seq 120); do
  sleep 1
  rep="$(status "$(leader)" 2>/dev/null)" || continue
  if echo "$rep" | grep -q '"layoutEpoch": 1' && echo "$rep" | grep -q '"relayoutDone": 1'; then
    relaid=1; break
  fi
done
[ -n "$relaid" ] || { echo "existing objects were never rewritten with the new layout" >&2; echo "$rep" >&2; exit 1; }
check_all "$other" "${keys[@]}"

printf '\ncluster exit gate passed: lost a node twice, lost no data, changed the layout live\n'
