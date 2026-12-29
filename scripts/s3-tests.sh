#!/usr/bin/env bash
# Run Ceph's S3 conformance suite (https://github.com/ceph/s3-tests) against
# a freshly built gio server, and write a summary to s3-tests-report.txt.
#
# Features gio does not implement yet are excluded by pytest marker. Many
# remaining tests still touch unimplemented features (browser POST uploads,
# public access blocks, object-writer ownership) or RGW-specific behavior,
# so the script does not require every test to pass.
# It fails only when fewer than MIN_PASSED tests pass, which catches
# regressions. Raise MIN_PASSED as features land.
set -euo pipefail

S3_TESTS_REF="${S3_TESTS_REF:-5b3987116eca0b4b8fa57d6b10f3db57bab196b6}"
PORT="${PORT:-9124}"
MIN_PASSED="${MIN_PASSED:-425}"
root="$(cd "$(dirname "$0")/.." && pwd)"
work="${WORK:-$(mktemp -d)}"
report="${REPORT:-$root/s3-tests-report.txt}"

go build -o "$work/gio" "$root/cmd/gio"

if [ ! -d "$work/s3-tests" ]; then
  git clone -q https://github.com/ceph/s3-tests.git "$work/s3-tests"
  git -C "$work/s3-tests" checkout -q "$S3_TESTS_REF"
fi
python3 -m venv "$work/venv"
"$work/venv/bin/pip" install -q -r "$work/s3-tests/requirements.txt"

cat > "$work/users.json" <<'EOF'
[{"AccessKey": "s3testalt000000", "SecretKey": "s3testaltsecret000000000000000000"},
 {"AccessKey": "s3testtenant0000", "SecretKey": "s3testtenantsecret00000000000000"}]
EOF

cat > "$work/s3tests.conf" <<EOF
[DEFAULT]
host = 127.0.0.1
port = $PORT
is_secure = False
ssl_verify = False

[fixtures]
bucket prefix = gio-{random}-
iam name prefix = s3-tests-
iam path prefix = /s3-tests/

[s3 main]
display_name = s3testmain00000
user_id = s3testmain00000
email = main@example.com
api_name = default
access_key = s3testmain00000
secret_key = s3testmainsecret0000000000000000
kms_keyid = alias/testkey-1
kms_keyid2 = alias/testkey-2

[s3 alt]
display_name = s3testalt000000
user_id = s3testalt000000
email = alt@example.com
access_key = s3testalt000000
secret_key = s3testaltsecret000000000000000000

[s3 tenant]
display_name = s3testtenant0000
user_id = s3testtenant0000
email = tenant@example.com
access_key = s3testtenant0000
secret_key = s3testtenantsecret00000000000000
tenant = testx

[iam]
email = s3@example.com
user_id = s3testiam0000000
access_key = s3testiam0000000
secret_key = s3testiamsecret000000000000000000
display_name = iam

[iam root]
access_key = AAAAAAAAAAAAAAAAAAaa
secret_key = aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
user_id = RGW11111111111111111
email = account1@ceph.com

[iam alt root]
access_key = BBBBBBBBBBBBBBBBBBbb
secret_key = bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
user_id = RGW22222222222222222
email = account2@ceph.com
EOF

rm -rf "$work/data"
pids=()
trap 'kill "${pids[@]}" 2>/dev/null || true' EXIT
# ENGINE=remote stores the blobs in a second process, over the blob API. With
# ENGINE=rust that is gio-node, and ENGINE=cluster runs three nodes with a
# gio-node each; the tests then talk to the first. ENGINE=go-cluster is the same
# without gio-node, to compare with.
engine_flags=()
gio_node="$root/rust/target/release/gio-node"
if [ "${ENGINE:-}" = rust ] || [ "${ENGINE:-}" = cluster ]; then
  (cd "$root/rust" && cargo build --release --locked --quiet -p gio-node)
fi
if [ "${ENGINE:-}" = remote ]; then
  head -c 32 /dev/urandom | base64 > "$work/engine.secret"
  "$work/gio" engine --data "$work/data/engine" --addr "unix:$work/engine.sock" \
    --secret-file "$work/engine.secret" > "$work/engine.log" 2>&1 &
  pids+=("$!")
  engine_flags=(--engine "unix:$work/engine.sock" --engine-secret-file "$work/engine.secret")
fi
if [ "${ENGINE:-}" = rust ]; then
  head -c 32 /dev/urandom | base64 > "$work/engine.secret"
  "$gio_node" --blobs "$work/data/engine" --addr "unix:$work/engine.sock" \
    --secret-file "$work/engine.secret" > "$work/engine.log" 2>&1 &
  pids+=("$!")
  engine_flags=(--engine "unix:$work/engine.sock" --engine-secret-file "$work/engine.secret")
fi
server() { # data directory, port, more flags
  local data=$1 port=$2
  shift 2
  GIO_ACCESS_KEY=s3testmain00000 GIO_SECRET_KEY=s3testmainsecret0000000000000000 \
    "$work/gio" server --data "$data" --addr "127.0.0.1:$port" --users "$work/users.json" --console-addr "" \
    --insecure-ssec "$@" > "$work/gio-$port.log" 2>&1 &
  pids+=("$!")
}
if [ "${ENGINE:-}" = cluster ] || [ "${ENGINE:-}" = go-cluster ]; then
  head -c 32 /dev/urandom | base64 > "$work/master.key"
  nodes=""
  for i in 0 1 2; do
    shards=""
    if [ "$ENGINE" = cluster ]; then shards=", \"shards\": \"http://127.0.0.1:$((PORT + 20 + i))\""; fi
    nodes="$nodes${nodes:+, }{\"id\": \"n$i\", \"raft\": \"127.0.0.1:$((PORT + 10 + i))\",
      \"url\": \"http://127.0.0.1:$((PORT + i))\"$shards}"
  done
  echo "{\"secret\": \"$(head -c 32 /dev/urandom | base64)\", \"data\": 2, \"parity\": 1, \"nodes\": [$nodes]}" \
    > "$work/cluster.json"
  for i in 0 1 2; do
    if [ "$ENGINE" = cluster ]; then
      "$gio_node" --data "$work/data/n$i/cluster" --addr "127.0.0.1:$((PORT + 20 + i)),unix:$work/n$i.sock" \
        --cluster "$work/cluster.json" > "$work/node-$i.log" 2>&1 &
      pids+=("$!")
      engine_flags=(--shard-store "unix:$work/n$i.sock")
    fi
    server "$work/data/n$i" $((PORT + i)) --cluster "$work/cluster.json" --node-id "n$i" \
      --master-key-file "$work/master.key" "${engine_flags[@]}"
  done
else
  server "$work/data" "$PORT" "${engine_flags[@]}"
fi
# A cluster answers 503 until it has a leader.
for _ in $(seq 100); do
  case "$(curl -s -o /dev/null -w '%{http_code}' "http://127.0.0.1:$PORT/")" in 000|503) sleep 0.1 ;; *) break ;; esac
done

# SSE-KMS tests name two keys; create them in gio's built-in KMS.
"$work/venv/bin/python" -I - "http://127.0.0.1:$PORT" <<'EOF'
import sys, boto3
kms = boto3.client("kms", endpoint_url=sys.argv[1], region_name="us-east-1",
                   aws_access_key_id="s3testmain00000", aws_secret_access_key="s3testmainsecret0000000000000000")
for name in ("testkey-1", "testkey-2"):
    key = kms.create_key(Description=name)["KeyMetadata"]["KeyId"]
    kms.create_alias(AliasName="alias/" + name, TargetKeyId=key)
EOF

# Not implemented yet; see the roadmap. Remove a marker when its feature lands.
excluded="lifecycle_expiration or lifecycle_transition or s3website \
or bucket_logging or bucket_logging_cleanup or storage_class or cloud_transition or cloud_restore \
or appendobject or fails_on_aws or iam_account or iam_user or iam_role or iam_tenant or user_policy \
or role_policy or group or group_policy or object_ownership or auth_aws2 or sns or s3control \
or webidentity_test or abac_test"

cd "$work/s3-tests"
S3TEST_CONF="$work/s3tests.conf" "$work/venv/bin/python" -m pytest s3tests/functional/test_s3.py \
  -q -p no:cacheprovider -m "not ($excluded)" -rfE --tb=line > "$report" 2>&1 || true
summary="$(tail -1 "$report")"
echo "$summary"
passed="$(grep -oE '[0-9]+ passed' <<<"$summary" | grep -oE '[0-9]+' || echo 0)"
if [ -n "${GITHUB_STEP_SUMMARY:-}" ]; then
  printf '### Ceph s3-tests\n\n%s\n\nMinimum passing: %s\n' "$summary" "$MIN_PASSED" >> "$GITHUB_STEP_SUMMARY"
fi
if [ "$passed" -lt "$MIN_PASSED" ]; then
  echo "s3-tests: $passed passed, below the minimum of $MIN_PASSED" >&2
  exit 1
fi
