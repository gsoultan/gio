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

# ---- phase 2: versioning, encryption, bucket policies, lifecycle ----

vbucket="smoke-v-$(date +%s)-$RANDOM"
step "versioning on $vbucket"
aws s3 mb "s3://$vbucket"
aws s3api put-bucket-versioning --bucket "$vbucket" --versioning-configuration Status=Enabled
aws s3api get-bucket-versioning --bucket "$vbucket" | grep -q Enabled
echo "first" > "$work/v1.txt"
echo "second" > "$work/v2.txt"
v1="$(aws s3api put-object --bucket "$vbucket" --key doc.txt --body "$work/v1.txt" --query VersionId --output text)"
aws s3api put-object --bucket "$vbucket" --key doc.txt --body "$work/v2.txt" > /dev/null
test "$(aws s3api list-object-versions --bucket "$vbucket" --prefix doc.txt --query 'length(Versions)')" -eq 2
aws s3api get-object --bucket "$vbucket" --key doc.txt --version-id "$v1" "$work/v1.out" > /dev/null
cmp "$work/v1.txt" "$work/v1.out"
aws s3 rm --only-show-errors "s3://$vbucket/doc.txt"
if aws s3api head-object --bucket "$vbucket" --key doc.txt > /dev/null 2>&1; then
  echo "deleted key still visible" >&2; exit 1
fi
test "$(aws s3api list-object-versions --bucket "$vbucket" --query 'length(DeleteMarkers)')" -eq 1

step "server-side encryption"
aws s3 cp --only-show-errors --sse AES256 "$work/small.txt" "s3://$vbucket/sse.txt"
aws s3api head-object --bucket "$vbucket" --key sse.txt --query ServerSideEncryption --output text | grep -q AES256
aws s3api put-bucket-encryption --bucket "$vbucket" --server-side-encryption-configuration \
  '{"Rules":[{"ApplyServerSideEncryptionByDefault":{"SSEAlgorithm":"AES256"}}]}'
aws s3api get-bucket-encryption --bucket "$vbucket" | grep -q AES256
aws s3 cp --only-show-errors "$work/big.bin" "s3://$vbucket/big-encrypted.bin"
aws s3api head-object --bucket "$vbucket" --key big-encrypted.bin --query ServerSideEncryption --output text | grep -q AES256
aws s3 cp --only-show-errors "s3://$vbucket/big-encrypted.bin" "$work/big-enc.out"
cmp "$work/big.bin" "$work/big-enc.out"

step "bucket policy with anonymous read"
echo "public page" > "$work/index.html"
aws s3 cp --only-show-errors "$work/index.html" "s3://$vbucket/public/index.html"
code="$(curl -s -o /dev/null -w '%{http_code}' "$GIO_ENDPOINT/$vbucket/public/index.html")"
test "$code" = 403
aws s3api put-bucket-policy --bucket "$vbucket" --policy "{\"Version\":\"2012-10-17\",\"Statement\":[{\"Effect\":\"Allow\",\"Principal\":\"*\",\"Action\":\"s3:GetObject\",\"Resource\":\"arn:aws:s3:::$vbucket/public/*\"}]}"
aws s3api get-bucket-policy --bucket "$vbucket" --query Policy --output text | grep -q 'public/\*'
curl -fsS "$GIO_ENDPOINT/$vbucket/public/index.html" | cmp - "$work/index.html"
code="$(curl -s -o /dev/null -w '%{http_code}' "$GIO_ENDPOINT/$vbucket/sse.txt")"
test "$code" = 403
aws s3api delete-bucket-policy --bucket "$vbucket"

step "lifecycle configuration"
aws s3api put-bucket-lifecycle-configuration --bucket "$vbucket" --lifecycle-configuration \
  '{"Rules":[{"ID":"tmp","Status":"Enabled","Filter":{"Prefix":"tmp/"},"Expiration":{"Days":7}},
             {"ID":"versions","Status":"Enabled","Filter":{"Prefix":""},"NoncurrentVersionExpiration":{"NoncurrentDays":30},
              "AbortIncompleteMultipartUpload":{"DaysAfterInitiation":2}}]}'
test "$(aws s3api get-bucket-lifecycle-configuration --bucket "$vbucket" --query 'length(Rules)')" -eq 2
aws s3api put-object --bucket "$vbucket" --key tmp/scratch.txt --body "$work/small.txt" > /dev/null
aws s3api head-object --bucket "$vbucket" --key tmp/scratch.txt --query Expiration --output text | grep -q 'rule-id="tmp"'
aws s3api delete-bucket-lifecycle --bucket "$vbucket"

step "S3 Select over CSV and JSON lines"
printf 'name,qty\napple,3\npear,10\nplum,7\n' > "$work/fruit.csv"
aws s3 cp --only-show-errors "$work/fruit.csv" "s3://$vbucket/fruit.csv"
aws s3api select-object-content --bucket "$vbucket" --key fruit.csv --expression-type SQL \
  --expression "SELECT name FROM S3Object WHERE CAST(qty AS INT) > 5" \
  --input-serialization '{"CSV":{"FileHeaderInfo":"USE"}}' --output-serialization '{"CSV":{}}' "$work/select.out"
test "$(cat "$work/select.out")" = "$(printf 'pear\nplum')"
printf '{"n":1}\n{"n":2}\n' > "$work/n.json"
aws s3 cp --only-show-errors "$work/n.json" "s3://$vbucket/n.json"
aws s3api select-object-content --bucket "$vbucket" --key n.json --expression-type SQL \
  --expression "SELECT SUM(s.n) AS total FROM S3Object s" \
  --input-serialization '{"JSON":{"Type":"LINES"}}' --output-serialization '{"JSON":{}}' "$work/select.json"
grep -q '"total":3' "$work/select.json"

step "STS temporary credentials"
aws sts get-caller-identity --query Arn --output text | grep -q ':user/'
creds="$(aws sts assume-role --role-arn arn:gio:iam::self:role/self --role-session-name smoke \
  --duration-seconds 900 --query 'Credentials.[AccessKeyId,SecretAccessKey,SessionToken]' --output text)"
read -r tmp_ak tmp_sk tmp_tok <<< "$creds"
AWS_ACCESS_KEY_ID="$tmp_ak" AWS_SECRET_ACCESS_KEY="$tmp_sk" AWS_SESSION_TOKEN="$tmp_tok" \
  aws s3 cp --only-show-errors "s3://$vbucket/fruit.csv" "$work/fruit.out"
cmp "$work/fruit.csv" "$work/fruit.out"

step "empty and remove the versioned bucket"
for kind in Versions DeleteMarkers; do
  aws s3api list-object-versions --bucket "$vbucket" --output json \
    --query "{Objects: $kind[].{Key: Key, VersionId: VersionId}}" > "$work/del.json"
  if grep -q VersionId "$work/del.json"; then
    aws s3api delete-objects --bucket "$vbucket" --delete "file://$work/del.json" > /dev/null
  fi
done
aws s3 rb "s3://$vbucket"

step "object lock"
lbucket="$bucket-lock"
aws s3api create-bucket --bucket "$lbucket" --object-lock-enabled-for-bucket > /dev/null
aws s3api put-object-lock-configuration --bucket "$lbucket" --object-lock-configuration \
  '{"ObjectLockEnabled":"Enabled","Rule":{"DefaultRetention":{"Mode":"GOVERNANCE","Days":1}}}'
lver="$(aws s3api put-object --bucket "$lbucket" --key held.txt --body "$work/small.txt" --query VersionId --output text)"
aws s3api get-object-retention --bucket "$lbucket" --key held.txt --query Retention.Mode --output text | grep -q GOVERNANCE
if aws s3api delete-object --bucket "$lbucket" --key held.txt --version-id "$lver" 2> /dev/null; then
  echo "a locked version was deleted" >&2; exit 1
fi
aws s3api put-object-legal-hold --bucket "$lbucket" --key held.txt --legal-hold Status=ON
aws s3api get-object-legal-hold --bucket "$lbucket" --key held.txt --query LegalHold.Status --output text | grep -q ON
aws s3api put-object-legal-hold --bucket "$lbucket" --key held.txt --legal-hold Status=OFF
aws s3api delete-object --bucket "$lbucket" --key held.txt --version-id "$lver" --bypass-governance-retention > /dev/null
aws s3 rb "s3://$lbucket"

printf '\nall aws CLI smoke checks passed\n'
