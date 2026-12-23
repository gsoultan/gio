# gio

gio is an S3-compatible object storage server written in Go. Point the aws CLI or any AWS SDK at it by changing only the endpoint URL.

gio runs as a single server or as a cluster. It has object versioning, Object Lock, bucket policies, temporary credentials through STS with OIDC login, encryption at rest, lifecycle rules, S3 Select, bucket replication, pull-through cache buckets, event notifications, Prometheus metrics and a web admin console. A cluster keeps its metadata in Raft and spreads object data across nodes with erasure coding, so it survives the loss of a node without losing data.

## Quick start

```sh
go build -o gio ./cmd/gio
./gio server --data ./data --addr :9000
```

On first start gio generates root credentials, saves them in `data/credentials.json` and prints them. To choose your own, set `GIO_ACCESS_KEY` and `GIO_SECRET_KEY`, or pass `--access-key` and `--secret-key`.

The admin console is at http://localhost:9001. Sign in with the root keys.

```sh
export AWS_ACCESS_KEY_ID=... AWS_SECRET_ACCESS_KEY=... AWS_DEFAULT_REGION=us-east-1
aws --endpoint-url http://localhost:9000 s3 mb s3://photos
aws --endpoint-url http://localhost:9000 s3 cp ./cat.jpg s3://photos/
aws --endpoint-url http://localhost:9000 s3 presign s3://photos/cat.jpg
```

From Go:

```go
client := s3.New(s3.Options{
    BaseEndpoint: aws.String("http://localhost:9000"),
    UsePathStyle: true,
    Region:       "us-east-1",
    Credentials:  credentials.NewStaticCredentialsProvider(accessKey, secretKey, ""),
})
```

### Server flags

| Flag | Default | Meaning |
| --- | --- | --- |
| `--data` | `./data` | Directory for blobs and metadata |
| `--addr` | `:9000` | Listen address |
| `--region` | `us-east-1` | Region reported to clients |
| `--domain` | | Domains for virtual-hosted-style URLs, e.g. `s3.example.com` makes `photos.s3.example.com` address bucket `photos` |
| `--users` | | JSON file of extra users: `[{"AccessKey": "...", "SecretKey": "..."}]`. Each user sees only its own buckets |
| `--console-addr` | `:9001` | Admin console listen address; empty disables the console |
| `--master-key-file` | `<data>/master.key` | 32-byte encryption master key, raw or base64. Also `GIO_MASTER_KEY_FILE` |
| `--lifecycle-interval` | `1h` | How often lifecycle rules run; `0` disables them |
| `--insecure-ssec` | off | Accept SSE-C keys over plain HTTP, for use behind a TLS-terminating proxy |
| `--targets` | | JSON file of webhook, replication and cache targets, see [Event notifications](#event-notifications) and [Pull-through cache](#pull-through-cache) |
| `--sts-config` | | JSON file of STS roles and OIDC providers, see [Temporary credentials](#temporary-credentials-sts-and-oidc) |
| `--feed-interval` | `2s` | How often events and replication are sent |
| `--metrics-addr` | | Listen address for Prometheus metrics at `/metrics`; empty disables them |
| `--metrics-token` | | Bearer token scrapers must send. Also `GIO_METRICS_TOKEN` |
| `--cluster` | | Cluster file; runs this server as a cluster node, see [Cluster](#cluster) |
| `--node-id` | | This node's id in the cluster file |
| `--heal-interval` | `1h` | How often the cluster leader checks every object's shards |
| `--scrub-interval` | `24h` | How often each node verifies its shard checksums; `0` disables |
| `--tls-cert`, `--tls-key` | | Serve HTTPS, for the S3 API, the console and metrics |
| `-v` | off | Log every request |

## Supported S3 API

| Area | Operations |
| --- | --- |
| Service | ListBuckets |
| Buckets | CreateBucket, DeleteBucket, HeadBucket, GetBucketLocation, ListObjects, ListObjectsV2, GetBucketAcl (owner only) |
| Versioning | Get/PutBucketVersioning, ListObjectVersions, `versionId` on GetObject, HeadObject, DeleteObject, DeleteObjects, CopyObject, UploadPartCopy and tagging, delete markers, suspended versioning |
| Bucket policies | Get/Put/DeleteBucketPolicy, GetBucketPolicyStatus, anonymous access through policies |
| Encryption | SSE-S3 (`AES256`) and SSE-C on PutObject, GetObject, HeadObject, CopyObject and multipart uploads; Get/Put/DeleteBucketEncryption for a bucket default |
| Events and replication | Get/PutBucketNotificationConfiguration (queue configurations sent to webhooks), Get/Put/DeleteBucketReplication, `x-amz-replication-status` |
| Lifecycle | Get/Put/DeleteBucketLifecycleConfiguration with Expiration, NoncurrentVersionExpiration, ExpiredObjectDeleteMarker and AbortIncompleteMultipartUpload; `x-amz-expiration` on reads and writes |
| Objects | PutObject, GetObject, HeadObject, DeleteObject, DeleteObjects, CopyObject, Get/Put/DeleteObjectTagging, GetObjectAcl (owner only) |
| Object Lock | Get/PutObjectLockConfiguration, Get/PutObjectRetention, Get/PutObjectLegalHold, `x-amz-object-lock-*` headers on writes, `x-amz-bypass-governance-retention` |
| S3 Select | SelectObjectContent over CSV and JSON (document or lines), GZIP and BZIP2 input, CSV or JSON output, scan ranges |
| STS | AssumeRole, AssumeRoleWithWebIdentity, GetCallerIdentity; `x-amz-security-token` on S3 requests |
| Multipart | CreateMultipartUpload, UploadPart, UploadPartCopy, CompleteMultipartUpload, AbortMultipartUpload, ListParts, ListMultipartUploads |
| Reads | Range, partNumber, If-Match, If-None-Match, If-Modified-Since, If-Unmodified-Since, response-* overrides |
| Conditional writes | `If-None-Match: *` (create only if absent) and `If-Match` (compare-and-swap) on PutObject, CopyObject and CompleteMultipartUpload |
| Auth | SigV4 header auth, presigned URLs, streaming signed chunks, signed and unsigned trailers |
| Integrity | Content-MD5 and x-amz-checksum-crc32, crc32c, crc64nvme, sha1, sha256, in headers or trailers |

Anything else returns `501 NotImplemented` with a normal S3 XML error body. That includes SSE-KMS, lifecycle transitions (gio has one storage class), ACL changes, CORS and website hosting.

## Versioning

Enable it per bucket with `aws s3api put-bucket-versioning --bucket b --versioning-configuration Status=Enabled`. Every write then adds a version and a plain delete adds a delete marker, as in S3. Deleting with a `versionId` removes that version for good. Suspending versioning makes new writes and deletes use the `null` version again, while older versions stay.

Buckets created before phase 2 keep working: on first start the metadata store is migrated and every existing object becomes its key's `null` version.

## Object Lock

Create a bucket with `--object-lock-enabled-for-bucket` to use Object Lock; versioning is turned on and cannot be suspended. Each version can carry a retention period and a legal hold, set on upload with the `x-amz-object-lock-*` headers, later with PutObjectRetention and PutObjectLegalHold, or from the bucket's default retention:

```sh
aws s3api create-bucket --bucket records --object-lock-enabled-for-bucket
aws s3api put-object-lock-configuration --bucket records --object-lock-configuration \
  '{"ObjectLockEnabled":"Enabled","Rule":{"DefaultRetention":{"Mode":"COMPLIANCE","Years":7}}}'
```

A locked version cannot be deleted or overwritten in place, by anyone, until its retention date passes and its legal hold is off. A plain delete still adds a delete marker, as in S3. In `COMPLIANCE` mode the date can only move later. In `GOVERNANCE` mode a caller with `s3:BypassGovernanceRetention` (the bucket owner, or a user a policy allows) can shorten or remove it by sending `x-amz-bypass-governance-retention: true`. Lifecycle rules skip locked versions. Setting a retention needs `s3:PutObjectRetention` and a legal hold `s3:PutObjectLegalHold`, so a policy can give uploaders one without the other.

## Bucket policies

Bucket policies use the S3 JSON format. The bucket owner can do anything a policy does not explicitly deny, except that the owner can always read, change and remove the policy itself. Other users and anonymous callers need an `Allow`. gio evaluates `Principal` and `NotPrincipal`, `Action` and `NotAction`, `Resource` and `NotResource`, and conditions with the String, Numeric, Date, Bool, IpAddress, Arn and Null operators, including `...IfExists` and `ForAnyValue:`/`ForAllValues:`. Condition keys include `aws:SourceIp`, `aws:SecureTransport`, `aws:UserAgent`, `aws:Referer`, `aws:username`, `aws:PrincipalType`, `s3:prefix`, `s3:delimiter`, `s3:max-keys`, `s3:VersionId`, `s3:x-amz-server-side-encryption` and `s3:RequestObjectTag/<key>`.

A policy principal matches a gio user by account name, access key, `arn:aws:iam::<account>:root` or `arn:aws:iam::<account>:user/<access key>`.

## Temporary credentials (STS and OIDC)

gio answers Security Token Service calls on the S3 endpoint, so `aws sts ...`, the SDKs' credential providers and tools that log in with OIDC all work by pointing them at the same URL. Temporary credentials last 15 minutes to 12 hours, are sent with `x-amz-security-token`, and are self-contained: any node of a cluster accepts them, and gio stores nothing per session. They are sealed with the master key, so rotating it ends every session.

Any user can get temporary credentials for itself with the built-in role `self`, optionally narrowed by a session policy:

```sh
aws sts assume-role --role-arn arn:gio:iam::self:role/self --role-session-name ci \
  --policy '{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:GetObject","Resource":"arn:aws:s3:::builds/*"}]}'
```

Other roles, and the OIDC providers whose ID tokens can assume them, are defined in the file passed with `--sts-config`:

```json
{
  "providers": [{"issuer": "https://accounts.google.com"}],
  "roles": [
    {"name": "uploader", "owner": "media", "users": ["ci-key"], "maxSessionSeconds": 3600,
     "policy": {"Version": "2012-10-17", "Statement": [{"Effect": "Allow", "Action": "s3:PutObject", "Resource": "arn:aws:s3:::incoming/*"}]}},
    {"name": "readers", "owner": "media",
     "webIdentity": {"issuer": "https://accounts.google.com", "audiences": ["my-client-id"], "claims": {"email": ["*@example.com"]}},
     "policy": {"Version": "2012-10-17", "Statement": [{"Effect": "Allow", "Action": ["s3:GetObject", "s3:ListBucket"], "Resource": "*"}]}}
  ]
}
```

A role acts as its `owner` account, limited by its `policy` and by any session policy; buckets it creates belong to the owner. `users` lists the access keys or accounts that may call AssumeRole for it. `webIdentity` lets holders of an ID token from that issuer call AssumeRoleWithWebIdentity: gio fetches the provider's keys through OIDC discovery (or `jwksUrl`), checks the signature (RS, PS and ES algorithms), issuer, audience, expiry and the listed claims, which accept `*` and `?` wildcards. Bucket policies can name a session by its role ARN `arn:gio:iam::<owner>:role/<name>`, by `arn:gio:sts::<owner>:assumed-role/<name>/<session>`, or by the token's subject. Temporary credentials cannot call AssumeRole again.

## Encryption at rest

Each encrypted object gets its own random 256-bit data key. The object is split into 64 KiB chunks, each sealed with AES-256-GCM, so ranged reads decrypt only the chunks they touch and any change to the stored bytes is detected. The data key is sealed with the server master key for SSE-S3, or with the client's key for SSE-C, which gio never stores.

On first start gio writes a master key to `data/master.key`. Keep a copy somewhere safe: without it, SSE-S3 objects cannot be read. For real protection of the data directory, keep the key on different storage and pass `--master-key-file`. The master key also seals the secrets of access keys created in the console.

As in S3, SSE-C requests must use HTTPS. Behind a proxy that terminates TLS, pass `--insecure-ssec`.

## Lifecycle rules

gio checks every bucket's lifecycle rules once an hour (`--lifecycle-interval`). Day counts work as in S3: an object written at 15:30 with `Days=1` expires at midnight UTC after one full day. Expiring the current version of a versioned object adds a delete marker; noncurrent versions are counted from the moment the next version replaced them.

## S3 Select

SelectObjectContent runs a SQL query over one CSV or JSON object and streams back the matching rows, so clients fetch only what they need:

```sh
aws s3api select-object-content --bucket logs --key 2026/06/01.csv.gz --expression-type SQL \
  --expression "SELECT s.path, COUNT(*) FROM S3Object s WHERE CAST(s.status AS INT) >= 500" \
  --input-serialization '{"CSV":{"FileHeaderInfo":"USE"},"CompressionType":"GZIP"}' \
  --output-serialization '{"JSON":{}}' out.json
```

The SQL is the S3 Select dialect: `SELECT` with `*`, columns, aliases and expressions; `FROM S3Object` with an alias and, for JSON, paths such as `S3Object[*].items[*]`; `WHERE`; `LIMIT`; `AND`, `OR`, `NOT`, comparisons, `LIKE`, `BETWEEN`, `IN`, `IS [NOT] NULL` and `IS [NOT] MISSING`, arithmetic, `||` and `CASE`; `CAST` to INT, FLOAT, DECIMAL, STRING, BOOL and TIMESTAMP; the aggregates COUNT, SUM, AVG, MIN and MAX; and the functions LOWER, UPPER, TRIM, SUBSTRING, CHAR_LENGTH, COALESCE, NULLIF, ABS, UTCNOW, TO_TIMESTAMP, TO_STRING, DATE_ADD, DATE_DIFF and EXTRACT. CSV columns are named by the header row with `FileHeaderInfo` `USE`, or by position as `_1`, `_2`. Input can be GZIP or BZIP2 compressed; Parquet is not supported. Scan ranges work on uncompressed CSV and JSON lines and process the records that start inside the range. Results stream as the AWS event stream, with progress and stats messages.

## Pull-through cache

A bucket can be a cache of a bucket on another S3 endpoint, such as AWS S3 or another gio. A GET or HEAD for a key the local bucket does not have fetches it from upstream, stores it in the local bucket and serves it; later reads are local. Add the upstream to the targets file as a replication target and list the cache bucket:

```json
{
  "replication": [{"id": "aws", "endpoint": "https://s3.eu-west-1.amazonaws.com", "region": "eu-west-1", "accessKey": "...", "secretKey": "..."}],
  "cache": [{"bucket": "datasets", "target": "aws", "remoteBucket": "public-datasets", "remotePrefix": "v2/"}]
}
```

Create the local bucket first. Reads are authorized against the local bucket as usual. Content type, other stored headers and user metadata come from upstream, and the copy gets the local bucket's default encryption and Object Lock retention. Concurrent misses for one key share a single download. Writes, deletes and listings stay local: a listing shows only what has been cached, and a locally deleted key (a delete marker in a versioned bucket) is not fetched again. Cached copies are not revalidated against upstream; use a lifecycle expiration rule to refresh them. Fills are counted in `gio_cache_fills_total{result}`. The ETag of a cached copy is the MD5 of its bytes, so it differs from the upstream ETag for objects uploaded in parts.

## Event notifications

gio posts S3 event notification JSON to webhooks. Operators list the webhooks in a targets file passed with `--targets`, and bucket owners subscribe to them with a normal notification configuration whose queue ARN is `arn:gio:sqs:<region>:<webhook id>:webhook`:

```json
{
  "webhooks": [{"id": "audit", "url": "https://hooks.example.com/s3", "authToken": "optional bearer token"}],
  "replication": [{"id": "dr", "endpoint": "https://dr.example.com:9000", "accessKey": "...", "secretKey": "...", "pathStyle": true}]
}
```

```sh
aws s3api put-bucket-notification-configuration --bucket photos --notification-configuration '{
  "QueueConfigurations": [{"QueueArn": "arn:gio:sqs:us-east-1:audit:webhook",
    "Events": ["s3:ObjectCreated:*", "s3:ObjectRemoved:*"],
    "Filter": {"Key": {"FilterRules": [{"Name": "prefix", "Value": "raw/"}]}}}]}'
```

Supported events are `s3:ObjectCreated:*` (Put, Post, Copy, CompleteMultipartUpload), `s3:ObjectRemoved:*` (Delete, DeleteMarkerCreated) and `s3:LifecycleExpiration:*`, with prefix and suffix filters.

Every change is written to a change log in the same metadata transaction as the change itself, and a sender works through the log from a saved cursor. So events are delivered at least once, in order, even across restarts and cluster leader changes; receivers should use the `sequencer` to drop duplicates. A webhook that keeps failing is retried with backoff and an event is dropped after 10 attempts, which shows in the logs and the `gio_feed_changes_total{result="dropped"}` metric.

## Bucket replication

A bucket with versioning enabled can copy every new version to a bucket on another S3 endpoint, gio or not. Name a target from the targets file in the rule's destination as `arn:gio:replication::<target id>:<bucket>`; with exactly one target, `arn:aws:s3:::<bucket>` works too:

```sh
aws s3api put-bucket-replication --bucket photos --replication-configuration '{
  "Role": "", "Rules": [{"ID": "all", "Status": "Enabled", "Priority": 1, "Filter": {"Prefix": ""},
    "DeleteMarkerReplication": {"Status": "Enabled"},
    "Destination": {"Bucket": "arn:gio:replication::dr:photos"}}]}'
```

New versions show `x-amz-replication-status: PENDING` until they are copied, then `COMPLETED`; the copy on the other side shows `REPLICA` and is not replicated back, so two sites can replicate to each other. Rules filter by prefix and tags and can replicate delete markers. Content type, user metadata and tags are copied, and SSE-S3 objects are decrypted and stored encrypted on the other side. SSE-C objects cannot be replicated, because gio does not keep the customer's key, and are marked `FAILED`, as are versions that still fail after 8 attempts. Objects written before the rule was set are not copied.

## Cluster

A cluster is three or more `gio server` processes that share a cluster file:

```json
{
  "secret": "at least 32 random characters, the same on every node",
  "data": 4, "parity": 2,
  "nodes": [
    {"id": "n1", "raft": "10.0.0.1:9100", "url": "http://10.0.0.1:9000", "console": "http://10.0.0.1:9001"},
    {"id": "n2", "raft": "10.0.0.2:9100", "url": "http://10.0.0.2:9000"},
    {"id": "n3", "raft": "10.0.0.3:9100", "url": "http://10.0.0.3:9000"}
  ]
}
```

```sh
gio server --cluster cluster.json --node-id n1 --data /srv/gio \
  --access-key ... --secret-key ... --master-key-file /etc/gio/master.key
```

Every node needs the same root keys and master key. Clients can talk to any node.

- **Metadata** (buckets, versions, uploads, users, configuration) is replicated with Raft. Followers forward S3 and console requests to the leader, which runs the transaction and replicates it. A cluster keeps working while a majority of nodes is up.
- **Object data** is split into 1 MiB blocks and erasure coded into `data + parity` shards (default 4+2), each with a CRC32C checksum per chunk. Shards are spread over the nodes by rendezvous hashing; with fewer nodes than shards, the layout shrinks so that losing one node never loses data. Objects up to 128 KiB are mirrored to three nodes instead. A read needs any `data` shards and rebuilds the rest on the fly.
- **Healing.** The leader checks every object's shards every `--heal-interval` and after membership changes. It rebuilds missing or corrupt shards, moves shards to where they belong after nodes are added or removed, and deletes shards nothing references. Each node verifies its own shards' checksums every `--scrub-interval` and sets corrupt ones aside for the healer.
- Internal traffic between nodes is signed with the cluster secret, and the Raft transport authenticates connections with it. Use TLS (`--tls-cert`) or a private network between nodes, because shard data is sent in the clear otherwise.

Administer the cluster from any node:

```sh
gio cluster status --cluster cluster.json --node http://10.0.0.1:9000
gio cluster add    --cluster cluster.json --node http://10.0.0.1:9000 --id n4 --raft 10.0.0.4:9100 --url http://10.0.0.4:9000
gio cluster remove --cluster cluster.json --node http://10.0.0.1:9000 --id n2   # drains n2, then removes it
gio cluster heal   --cluster cluster.json --node http://10.0.0.1:9000
```

Start a new node with `--node-id n4 --node-raft 10.0.0.4:9100 --node-url http://10.0.0.4:9000` before adding it. Removing a node first drains it: it stays readable while the healer moves its shards away, and leaves once nothing depends on it.

## Metrics

With `--metrics-addr`, gio serves Prometheus metrics at `/metrics`:

| Metric | Meaning |
| --- | --- |
| `gio_s3_requests_total{api,code}` | S3 requests by API name (such as `PutObject`) and HTTP status |
| `gio_s3_request_duration_seconds{api}` | Request latency histogram |
| `gio_s3_received_bytes_total{api}`, `gio_s3_sent_bytes_total{api}` | Body bytes in and out |
| `gio_feed_changes_total{result}` | Event and replication deliveries: delivered, retried, dropped |
| `gio_lifecycle_actions_total` | Versions expired and uploads aborted by lifecycle rules |
| `gio_cache_fills_total{result}` | Pull-through cache misses: filled, upstream_miss, error |
| `gio_cluster_leader`, `gio_cluster_members{state}` | Whether this node leads, and members by state |
| `gio_raft_applied_index`, `gio_raft_term` | Raft progress |
| `gio_heal_passes_total`, `gio_heal_shards_total{action}`, `gio_heal_last_pass{kind}` | Healer work; alert on `gio_heal_last_pass{kind="missing"} > 0` or `{kind="failed"} > 0` |
| `gio_scrub_corrupt_shards_total` | Corrupt shards found by the scrubber |
| `gio_build_info`, `go_goroutines`, `go_memstats_heap_alloc_bytes`, `process_start_time_seconds` | Process |

## Admin console

The console runs on its own port (`--console-addr`, default `:9001`). Users sign in with an access key and secret key, and can:

- create and delete buckets, browse folders, upload, download and delete objects
- show every version of every object, download old versions, delete versions and remove delete markers
- turn versioning on or suspend it, and set default encryption
- edit the bucket policy and lifecycle rules, with templates for common cases
- see object counts and sizes per bucket, and server uptime and totals

Admin users also manage access keys: create keys (shown once), put keys in a shared account, and delete keys. Keys from `--access-key` and `--users` are listed but cannot be changed in the console.

Bucket and object actions in the console go through the same S3 handlers as SDK requests, as the signed-in user, so ownership, policies, versioning and encryption all apply. Sessions are signed HTTP-only cookies with `SameSite=Strict`, every state-changing call needs a custom header, and the page is served with a strict Content Security Policy. Serve the console over HTTPS (`--tls-cert`) when it is reachable from other machines.

## Design

A single server:

```
S3 clients ──► s3api (HTTP router, SigV4, policies, handlers) ──► meta (bbolt)   buckets, versions, uploads, users
browser ─────► console (sessions, admin API) ──┘             └──► engine (disk)  object bytes, by blob id
                                                                   ▲
                                                 sse (AES-256-GCM) ┘ encrypts between the two
```

- `engine` stores opaque blobs on local disk. Each write goes to a temp file, is fsynced, then renamed, so a crash never exposes a partial blob.
- The engine can run in another process: `gio server --engine unix:/path/to/socket --engine-secret-file FILE` stores blobs through the [blob API](docs/blob-api.md), which `gio engine` serves. This is how the engine will move to Rust.
- `meta` keeps buckets, object versions, multipart state and console users in bbolt, an embedded ordered key-value store. Keys sort bytewise, so listing is a range scan. Versions of a key sort newest first, and the latest non-deleted version is also kept in a separate index so plain listings skip old versions and delete markers.
- `s3api` writes the blob first and then commits the metadata record in one transaction. A crash can leave an unreferenced blob behind, but never a key pointing at missing bytes. Conditional writes are checked inside that transaction, so they are atomic.
- Completing a multipart upload writes a manifest of the part blobs. No bytes are copied, however large the object.

In a cluster, `meta` sends each write transaction through Raft: the leader records the transaction's changes, and every node applies the same changes to its own bbolt file, skipping any it has already applied, so a restart that replays the log is harmless. `engine` becomes `engine/erasure` over `cluster`, which stores shards in each node's data directory and moves them between nodes over HTTP.

## Testing

```sh
go test -race ./...                 # unit tests and AWS SDK for Go v2 end-to-end tests
scripts/smoke-awscli.sh             # aws CLI against a running server (see the script header)
scripts/s3-tests.sh                 # Ceph s3-tests conformance suite, writes s3-tests-report.txt
scripts/cluster-test.sh             # three-node cluster: kill -9 nodes, check that no data is lost
scripts/crash-test.sh               # kill -9 a server during writes, check every object reads back
scripts/bench.sh                    # throughput, latency, memory and processor time (bench/README.md)
```

`ENGINE=remote scripts/s3-tests.sh` runs the suite with the blobs in a second process. The engines are also tested against the language-neutral files in [testdata/engine](testdata/engine/README.md), which the Rust port in [rust/](rust/README.md) shares.

CI runs all of them on every pull request. The s3-tests job fails if fewer than MIN_PASSED tests pass (see `scripts/s3-tests.sh`), so regressions show up while unimplemented features are still expected to fail.

## Known limits

- Cluster membership changes one node at a time, and the erasure layout (data and parity counts) is fixed when the cluster is created.
- In a cluster every metadata write goes through the leader, so write throughput is bounded by one node's bbolt.
- Replication copies new versions only, to one destination per rule, and does not replicate deletes of specific versions.
- Notifications go to webhooks only, not to SQS, SNS or Lambda.
- No ACL changes, CORS, website hosting, browser POST uploads, SSE-KMS or lifecycle transitions.
- S3 Select reads CSV and JSON, not Parquet.
- The admin console signs in with access keys only, not through an OIDC provider; OIDC login is available to S3 clients through AssumeRoleWithWebIdentity.
- Pull-through cache buckets do not list upstream keys or revalidate cached copies.
- On a single server, blobs left by a crash between the blob write and the metadata commit are not yet garbage-collected. In a cluster, the healer removes them.
- An object overwritten while another client is still downloading it can cut that download short, because the old blob is freed right away.
- SigV2 is not supported. aws CLI v1 users need `s3 = signature_version = s3v4` in their config for presigned URLs.
