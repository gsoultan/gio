#!/usr/bin/env bash
# Smoke test: drive a running gio server with the aws CLI.
#
#   GIO_ENDPOINT=http://localhost:9000 AWS_ACCESS_KEY_ID=... AWS_SECRET_ACCESS_KEY=... scripts/smoke-awscli.sh
#
# Exits non-zero on the first failure.
set -euo pipefail

: "${GIO_ENDPOINT:=http://localhost:9000}"
export AWS_DEFAULT_REGION="${AWS_DEFAULT_REGION:-us-east-1}"
aws() { command aws --endpoint-url "$GIO_ENDPOINT" "$@"; }

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
# aws CLI v1 presigns with SigV2 unless told otherwise; gio speaks SigV4 only.
if [ -z "${AWS_CONFIG_FILE:-}" ]; then
  printf '[default]\ns3 =\n    signature_version = s3v4\n' > "$work/config"
  export AWS_CONFIG_FILE="$work/config"
fi
bucket="smoke-$(date +%s)-$RANDOM"
step() { printf '\n== %s\n' "$*"; }

step "make bucket $bucket"
aws s3 mb "s3://$bucket"
aws s3 ls | grep -q "$bucket"

step "small object round trip"
echo "hello from the aws cli" > "$work/small.txt"
aws s3 cp --only-show-errors "$work/small.txt" "s3://$bucket/dir/small.txt"
aws s3 cp --only-show-errors "s3://$bucket/dir/small.txt" "$work/small.out"
cmp "$work/small.txt" "$work/small.out"

step "100 MiB object (multipart upload, ranged download)"
head -c $((100 * 1024 * 1024)) /dev/urandom > "$work/big.bin"
aws s3 cp --only-show-errors "$work/big.bin" "s3://$bucket/big.bin"
aws s3 cp --only-show-errors "s3://$bucket/big.bin" "$work/big.out"
cmp "$work/big.bin" "$work/big.out"

step "sync a directory"
mkdir -p "$work/tree/a/b"
for i in 1 2 3; do echo "file $i" > "$work/tree/a/b/f$i.txt"; done
echo "space name" > "$work/tree/with space+plus.txt"
aws s3 sync --only-show-errors "$work/tree" "s3://$bucket/tree"
aws s3 sync --only-show-errors "s3://$bucket/tree" "$work/tree-back"
diff -r "$work/tree" "$work/tree-back"

step "list with prefix"
test "$(aws s3 ls "s3://$bucket/tree/a/b/" | wc -l)" -eq 3

step "s3api calls"
aws s3api head-object --bucket "$bucket" --key dir/small.txt > /dev/null
aws s3api copy-object --bucket "$bucket" --key copy.txt --copy-source "$bucket/dir/small.txt" > /dev/null
aws s3api list-objects-v2 --bucket "$bucket" --max-keys 2 > /dev/null
aws s3api put-object-tagging --bucket "$bucket" --key copy.txt --tagging 'TagSet=[{Key=env,Value=smoke}]'
aws s3api get-object-tagging --bucket "$bucket" --key copy.txt | grep -q smoke

step "presigned URL"
url="$(aws s3 presign "s3://$bucket/dir/small.txt" --expires-in 60)"
curl -fsS "$url" | cmp - "$work/small.txt"

step "remove everything"
aws s3 rm --only-show-errors "s3://$bucket" --recursive
aws s3 rb "s3://$bucket"

printf '\nall aws CLI smoke checks passed\n'
