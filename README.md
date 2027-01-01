# gio

gio is an S3-compatible object storage server. Its storage engine is [moving to Rust](#move-to-rust). Point the aws CLI or any AWS SDK at it by changing only the endpoint URL.

gio runs as a single server or as a cluster. It has object versioning, Object Lock, bucket policies and ACLs, temporary credentials through STS with OIDC login, encryption at rest with SSE-S3, SSE-C and SSE-KMS, lifecycle rules with transitions to remote storage tiers, S3 Select over CSV, JSON and Parquet, CORS, static website hosting, bucket replication, pull-through cache buckets, event notifications, Prometheus metrics and a web admin console with single sign-on. A cluster keeps its metadata in Raft and spreads object data across nodes with erasure coding, so it survives the loss of a node without losing data, and its erasure layout can change while it runs.

## Quick start

Building the server needs Go 1.25 or later.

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
| `--sts-config` | | JSON file of STS roles and OIDC providers, and console single sign-on, see [Temporary credentials](#temporary-credentials-sts-and-oidc) |
| `--website-domain` | | Domains of the static website endpoint: `<bucket>.<domain>` on the S3 port serves the bucket as a website, see [Static websites](#static-websites) |
| `--website-addr` | | Extra listen address that serves every request as a static website, choosing the bucket by Host header |
| `--feed-interval` | `2s` | How often events and replication are sent |
| `--metrics-addr` | | Listen address for Prometheus metrics at `/metrics`; empty disables them |
| `--metrics-token` | | Bearer token scrapers must send. Also `GIO_METRICS_TOKEN` |
| `--cluster` | | Cluster file; runs this server as a cluster node, see [Cluster](#cluster) |
| `--node-id` | | This node's id in the cluster file |
| `--heal-interval` | `1h` | How often the cluster leader checks every object's shards |
| `--scrub-interval` | `24h` | How often each node verifies its shard checksums; `0` disables |
| `--shard-store` | none | The [`gio-node`](#cluster) process that keeps this cluster node's shards and codes its blobs, `http://host:port` or `unix:/path/to/socket` |
| `--node-shards` | none | URL at which other nodes reach that process, for a node that joins and is not in the cluster file |
| `--tls-cert`, `--tls-key` | | Serve HTTPS, for the S3 API, the console and metrics |
| `--engine` | | Blob engine in another process, `http://host:port` or `unix:/path/to/socket`; by default blobs are stored under `--data` |
| `--engine-secret-file` | | File with the secret shared with that engine. Also `GIO_ENGINE_SECRET_FILE` |
| `-v` | off | Log every request |

## Supported S3 API

| Area | Operations |
| --- | --- |
| Service | ListBuckets |
| Buckets | CreateBucket, DeleteBucket, HeadBucket, GetBucketLocation, ListObjects, ListObjectsV2 |
| ACLs | Get/PutBucketAcl, Get/PutObjectAcl (with `versionId`), canned ACLs and `x-amz-grant-*` headers on CreateBucket, PutObject, CopyObject and CreateMultipartUpload, Get/Put/DeleteBucketOwnershipControls |
| CORS and websites | Get/Put/DeleteBucketCors with browser preflight (`OPTIONS`) and CORS response headers; Get/Put/DeleteBucketWebsite, `x-amz-website-redirect-location` |
| Versioning | Get/PutBucketVersioning, ListObjectVersions, `versionId` on GetObject, HeadObject, DeleteObject, DeleteObjects, CopyObject, UploadPartCopy and tagging, delete markers, suspended versioning |
| Bucket policies | Get/Put/DeleteBucketPolicy, GetBucketPolicyStatus, anonymous access through policies |
| Encryption | SSE-S3 (`AES256`), SSE-KMS (`aws:kms`, with encryption context and bucket keys) and SSE-C on PutObject, GetObject, HeadObject, CopyObject and multipart uploads; Get/Put/DeleteBucketEncryption for a bucket default |
| KMS | CreateKey, DescribeKey, ListKeys, EnableKey, DisableKey, ScheduleKeyDeletion, CancelKeyDeletion, CreateAlias, DeleteAlias, ListAliases on the S3 endpoint |
| Events and replication | Get/PutBucketNotificationConfiguration (queue configurations sent to webhooks), Get/Put/DeleteBucketReplication, `x-amz-replication-status` |
| Lifecycle | Get/Put/DeleteBucketLifecycleConfiguration with Expiration, NoncurrentVersionExpiration, Transition, NoncurrentVersionTransition, ExpiredObjectDeleteMarker and AbortIncompleteMultipartUpload; `x-amz-expiration` on reads and writes |
| Storage classes | `x-amz-storage-class` on PutObject, CopyObject and CreateMultipartUpload, reported in listings and on GET and HEAD |
| Objects | PutObject, GetObject, HeadObject, DeleteObject, DeleteObjects, CopyObject, Get/Put/DeleteObjectTagging |
| Object Lock | Get/PutObjectLockConfiguration, Get/PutObjectRetention, Get/PutObjectLegalHold, `x-amz-object-lock-*` headers on writes, `x-amz-bypass-governance-retention` |
| S3 Select | SelectObjectContent over CSV, JSON (document or lines) and Parquet, GZIP and BZIP2 input, CSV or JSON output, scan ranges |
| STS | AssumeRole, AssumeRoleWithWebIdentity, GetCallerIdentity; `x-amz-security-token` on S3 requests |
| Multipart | CreateMultipartUpload, UploadPart, UploadPartCopy, CompleteMultipartUpload, AbortMultipartUpload, ListParts, ListMultipartUploads |
| Reads | Range, partNumber, If-Match, If-None-Match, If-Modified-Since, If-Unmodified-Since, response-* overrides |
| Conditional writes | `If-None-Match: *` (create only if absent) and `If-Match` (compare-and-swap) on PutObject, CopyObject and CompleteMultipartUpload |
| Auth | SigV4 header auth, presigned URLs, streaming signed chunks, signed and unsigned trailers |
| Integrity | Content-MD5 and x-amz-checksum-crc32, crc32c, crc64nvme, sha1, sha256, in headers or trailers |

Anything else returns `501 NotImplemented` with a normal S3 XML error body. That includes DSSE-KMS, browser POST uploads, bucket logging, inventory, analytics, metrics and intelligent-tiering configurations, transfer acceleration, requester pays, public access blocks and RestoreObject.

## ACLs and object ownership

Buckets and objects carry S3 access control lists. Set them with a canned ACL (`private`, `public-read`, `public-read-write`, `authenticated-read`, `bucket-owner-read`, `bucket-owner-full-control`), with `x-amz-grant-*` headers, or with an `AccessControlPolicy` document. Grantees are accounts by canonical id (the account name in gio) and the AllUsers and AuthenticatedUsers groups; e-mail grantees are refused with `UnresolvableGrantByEmailAddress`. A grant allows what the matching S3 permission allows, after bucket policies: an explicit `Deny` still wins.

Ownership controls work as in S3. `BucketOwnerEnforced` turns ACLs off for the bucket: requests that set any ACL other than `bucket-owner-full-control` fail with `AccessControlListNotSupported`, and the owner has full control of every object. Create a bucket with `x-amz-object-ownership` or set it later with PutBucketOwnershipControls.

## CORS

PutBucketCors stores the rules browsers check. gio answers preflight `OPTIONS` requests without credentials, matching the origin, method and requested headers against the rules (with `*` wildcards), and adds `Access-Control-Allow-Origin`, `-Methods`, `-Headers`, `-Expose-Headers`, `-Max-Age` and `Vary: Origin` to matching S3 responses, including errors.

## Static websites

A bucket with a website configuration can be served as a static site: index documents in every folder, an error document, redirects of the whole bucket (`RedirectAllRequestsTo`), routing rules on key prefixes and error codes, and per-object redirects set with `x-amz-website-redirect-location`. A folder requested without a trailing slash is redirected to it. Website requests are anonymous, so objects must be readable through a bucket policy or ACL; only GET and HEAD are allowed.

Website requests reach gio in one of three ways:

- with `--website-domain www.example.com`, the Host `<bucket>.www.example.com` on the S3 port;
- on a separate listener, `--website-addr :8080`, where every request is a website request: the bucket is the part of the Host before a website domain, or else the whole Host, so a CNAME such as `blog.example.com` serves the bucket `blog.example.com`;
- through a proxy in front of the S3 port that adds `X-Gio-Website: 1`, with the bucket chosen by Host the same way.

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

The same file can let people sign in to the [admin console](#admin-console) with the provider. Add a `console` section that names an OIDC client registered with the provider, its redirect URL (the console's `/api/oidc/callback`), and the roles a console session may act as:

```json
"console": {
  "name": "Google", "issuer": "https://accounts.google.com",
  "clientId": "my-client-id", "clientSecret": "...",
  "redirectUrl": "https://gio.example.com:9001/api/oidc/callback",
  "roles": ["readers"], "adminRoles": ["storage-admins"]
}
```

The console uses the authorization code flow with PKCE, then checks the ID token as AssumeRoleWithWebIdentity does, plus its nonce. The first role in `adminRoles`, then in `roles`, whose `webIdentity` trust the token satisfies is used; each must trust the console's `clientId` as an audience. The session acts as that role, limited by its policy, and sessions of an admin role can also manage access keys. Sessions last as long as console sessions do, capped by the role's `maxSessionSeconds`, and end at once if the role is removed from the file. `scopes` defaults to `openid email profile`; leave `clientSecret` out for a public client.

## Encryption at rest

Each encrypted object gets its own random 256-bit data key. The object is split into 64 KiB chunks, each sealed with AES-256-GCM, so ranged reads decrypt only the chunks they touch and any change to the stored bytes is detected. The data key is sealed with the server master key for SSE-S3, or with the client's key for SSE-C, which gio never stores.

On first start gio writes a master key to `data/master.key`. Keep a copy somewhere safe: without it, SSE-S3 objects cannot be read. For real protection of the data directory, keep the key on different storage and pass `--master-key-file`. The master key also seals the secrets of access keys created in the console.

As in S3, SSE-C requests must use HTTPS. Behind a proxy that terminates TLS, pass `--insecure-ssec`.

### SSE-KMS

gio has a built-in key management service that answers the KMS API on the S3 endpoint, so `aws kms` and the SDKs work by pointing them at the same URL. Keys are AES-256 keys whose material is sealed with the master key and kept in the metadata store, so every node of a cluster has them. Each account has its own keys and aliases; `alias/aws/s3` is created on first use as the account's default key.

```sh
aws --endpoint-url http://localhost:9000 kms create-key --description photos
aws --endpoint-url http://localhost:9000 kms create-alias --alias-name alias/photos --target-key-id <key id>
aws --endpoint-url http://localhost:9000 s3 cp cat.jpg s3://photos/ --sse aws:kms --sse-kms-key-id alias/photos
```

Each object's data key is sealed with the KMS key and bound to the object's encryption context (`aws:s3:arn` plus any `x-amz-server-side-encryption-context`). Reads need the key to be enabled: disabling a key, or scheduling its deletion, makes its objects unreadable until it is enabled again or the deletion is cancelled. Bucket default encryption can name a KMS key and turn on bucket keys. Key operations are allowed to the owning account; temporary credentials cannot manage keys.

## Lifecycle rules

gio checks every bucket's lifecycle rules once an hour (`--lifecycle-interval`). Day counts work as in S3: an object written at 15:30 with `Days=1` expires at midnight UTC after one full day. Expiring the current version of a versioned object adds a delete marker; noncurrent versions are counted from the moment the next version replaced them.

### Transitions and storage tiers

Transition and NoncurrentVersionTransition rules move versions to another storage class. A class with no tier configured is only a label: the version reports the new class and its bytes stay where they are. A class with a tier in the targets file moves the bytes to a bucket on another S3 endpoint, such as AWS S3 or a cheaper gio, and frees them locally:

```json
{
  "replication": [{"id": "cold", "endpoint": "https://s3.eu-west-1.amazonaws.com", "region": "eu-west-1", "accessKey": "...", "secretKey": "..."}],
  "tiers": [{"storageClass": "GLACIER", "target": "cold", "bucket": "gio-archive", "prefix": "site-a/"}]
}
```

Tier class names are the S3 classes or upper-case names of your own, such as `COLD`; a rule naming a class that is neither an S3 class nor a configured tier is refused. A moved version stays readable through gio, which reads it back from the tier (ranges included), keeps its metadata, tags, ACL, retention and encryption (encrypted objects are copied as stored, so the tier never sees plaintext), and deletes the tier copy when the version is deleted.

## S3 Select

SelectObjectContent runs a SQL query over one CSV or JSON object and streams back the matching rows, so clients fetch only what they need:

```sh
aws s3api select-object-content --bucket logs --key 2026/06/01.csv.gz --expression-type SQL \
  --expression "SELECT s.path, COUNT(*) FROM S3Object s WHERE CAST(s.status AS INT) >= 500" \
  --input-serialization '{"CSV":{"FileHeaderInfo":"USE"},"CompressionType":"GZIP"}' \
  --output-serialization '{"JSON":{}}' out.json
```

The SQL is the S3 Select dialect: `SELECT` with `*`, columns, aliases and expressions; `FROM S3Object` with an alias and, for JSON, paths such as `S3Object[*].items[*]`; `WHERE`; `LIMIT`; `AND`, `OR`, `NOT`, comparisons, `LIKE`, `BETWEEN`, `IN`, `IS [NOT] NULL` and `IS [NOT] MISSING`, arithmetic, `||` and `CASE`; `CAST` to INT, FLOAT, DECIMAL, STRING, BOOL and TIMESTAMP; the aggregates COUNT, SUM, AVG, MIN and MAX; and the functions LOWER, UPPER, TRIM, SUBSTRING, CHAR_LENGTH, COALESCE, NULLIF, ABS, UTCNOW, TO_TIMESTAMP, TO_STRING, DATE_ADD, DATE_DIFF and EXTRACT. CSV columns are named by the header row with `FileHeaderInfo` `USE`, or by position as `_1`, `_2`. Input can be GZIP or BZIP2 compressed. Parquet objects are read by their schema, with nested groups as JSON objects, lists as arrays, and dates and timestamps as timestamps; they must not be wrapped in GZIP or BZIP2 (Parquet compresses its own pages), and scan ranges do not apply. Scan ranges work on uncompressed CSV and JSON lines and process the records that start inside the range. Results stream as the AWS event stream, with progress and stats messages.

## Pull-through cache

A bucket can be a cache of a bucket on another S3 endpoint, such as AWS S3 or another gio. A GET or HEAD for a key the local bucket does not have fetches it from upstream, stores it in the local bucket and serves it; later reads are local. Add the upstream to the targets file as a replication target and list the cache bucket:

```json
{
  "replication": [{"id": "aws", "endpoint": "https://s3.eu-west-1.amazonaws.com", "region": "eu-west-1", "accessKey": "...", "secretKey": "..."}],
  "cache": [{"bucket": "datasets", "target": "aws", "remoteBucket": "public-datasets", "remotePrefix": "v2/"}]
}
```

Create the local bucket first. Reads are authorized against the local bucket as usual. Content type, other stored headers and user metadata come from upstream, and the copy gets the local bucket's default encryption and Object Lock retention. Concurrent misses for one key share a single download. Writes and deletes stay local, and a locally deleted key (a delete marker in a versioned bucket) is not fetched again. By default a listing shows only what has been cached; with `"listUpstream": true`, ListObjects merges in the upstream keys, so clients see everything they can read. With `"revalidateSeconds": N`, a read of a copy older than N seconds checks upstream first: an unchanged object is served from the cache, a changed one is fetched again, and one deleted upstream is removed. A read with `Cache-Control: no-cache` always checks, and if upstream cannot be reached the cached copy is served. Fills are counted in `gio_cache_fills_total{result}`. The ETag of a cached copy is the MD5 of its bytes, so it differs from the upstream ETag for objects uploaded in parts.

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
- **Changing the layout.** `gio cluster layout --data N --parity M` changes the shard counts while the cluster runs. New objects use them at once; the leader then rewrites existing objects in the background, copying each blob with the old layout to a new one and switching the object to it in one metadata transaction, so reads keep working throughout. `gio cluster status` shows the layout, its `layoutEpoch` and `relayoutDone`, which catches up with the epoch when every object has the new layout.
- **Healing.** The leader checks every object's shards every `--heal-interval` and after membership changes. It rebuilds missing or corrupt shards, moves shards to where they belong after nodes are added or removed, and deletes shards nothing references. If the leader has a `gio-node`, that does the work, and gives way to requests. Each node verifies its own shards' checksums every `--scrub-interval` and sets corrupt ones aside for the healer.
- Internal traffic between nodes is signed with the cluster secret, and the Raft transport authenticates connections with it. Use TLS (`--tls-cert`) or a private network between nodes, because shard data is sent in the clear otherwise.

### Nodes on Rust

`gio-node`, the engine written in Rust, can keep a node's shards and code its blobs instead of the Go process. The files are the same, so a node can switch in either direction with a restart, and a cluster may mix both:

```sh
(cd rust && cargo build --release -p gio-node)
rust/target/release/gio-node --cluster cluster.json --data /srv/gio/cluster --addr 10.0.0.1:9600,unix:/run/gio/node.sock
gio server --cluster cluster.json --node-id n1 --data /srv/gio --shard-store unix:/run/gio/node.sock ...
```

The Go process talks to it over the socket, and the other nodes over the network. Tell them where, with `"shards": "http://10.0.0.1:9600"` next to the node's `url` in the cluster file on every node; `gio cluster add --shards URL` and `gio server --node-shards URL` are for a node that joins later. Without it the other nodes reach the shards through the Go process, which works and is slower.

- `gio-node` does not speak TLS yet. If a node has neither a `shards` URL nor an `http://` one, the others code their blobs in Go, and say so in the log. Requests are signed, but not encrypted: use a private network.
- Never run a node without `--shard-store` while `gio-node` uses its directory.
- `--memory` limits what blobs may take while they are stored and read. `gio-node` also verifies the checksums, and has its own `--scrub-interval`, `--scrub-rate` and `--metrics-addr`.
- `--heal-rate` limits how many megabytes per second `gio-node` moves to heal blobs or change their layout while there are requests. Without requests it goes as fast as it can.

A single server can use it too: `gio-node --blobs /srv/gio/engine --addr unix:/run/gio/node.sock --secret-file FILE`, and `gio server --data /srv/gio --engine unix:/run/gio/node.sock --engine-secret-file FILE`.

[bench/README.md](bench/README.md) has the numbers, and compares them with MinIO.

Administer the cluster from any node:

```sh
gio cluster status --cluster cluster.json --node http://10.0.0.1:9000
gio cluster add    --cluster cluster.json --node http://10.0.0.1:9000 --id n4 --raft 10.0.0.4:9100 --url http://10.0.0.4:9000
gio cluster remove --cluster cluster.json --node http://10.0.0.1:9000 --id n2   # drains n2, then removes it
gio cluster heal   --cluster cluster.json --node http://10.0.0.1:9000
gio cluster layout --cluster cluster.json --node http://10.0.0.1:9000 --data 6 --parity 3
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

The console runs on its own port (`--console-addr`, default `:9001`). Users sign in with an access key and secret key, or with an OpenID Connect provider when the STS config has a [`console` section](#temporary-credentials-sts-and-oidc), and can:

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

## Move to Rust

gio is being ported to Rust one layer at a time, starting with the storage engine. The Rust code is in [rust/](rust/README.md) and uses no third-party crates. The aims are lower memory use, higher throughput, no allocation while serving a request, and no panics.

The server you build today is still the Go one. It can [store its objects with the Rust engine](#nodes-on-rust), in a cluster with `--shard-store` and alone with `--engine`; everything else is Go.

| Step | State |
| --- | --- |
| Foundations: hashes, record formats, logs and metrics in Rust, engine tests shared by Go and Rust, the [blob API](docs/blob-api.md), the [Go baseline](bench/README.md) | done |
| Shard store: `gio-node` keeps a cluster node's shards, in the same files as Go | done |
| Erasure coding, and the engine behind the blob API: `gio-node` stores and reads the blobs of a cluster or a single server | done |
| Healing, scrubbing, rebalancing and changing the layout | done |
| Metadata store and Raft | next |
| S3 API and console | planned |

The Go server and the Rust engine talk through the blob API, so each step can replace its Go counterpart without changing the S3 API or the shard format on disk. In the end no Go is left.

## Testing

```sh
go test -race ./...                 # unit tests and AWS SDK for Go v2 end-to-end tests
scripts/smoke-awscli.sh             # aws CLI against a running server (see the script header)
scripts/s3-tests.sh                 # Ceph s3-tests conformance suite, writes s3-tests-report.txt
scripts/cluster-test.sh             # three-node cluster: kill -9 nodes, change the layout, check no data is lost
scripts/crash-test.sh               # kill -9 a server during writes, check every object reads back
MIXED=1 scripts/cluster-test.sh     # the same with four nodes, two of them on gio-node (needs cargo)
MIXED=all scripts/cluster-test.sh   # and with all four of them on it
SIDECAR=1 scripts/crash-test.sh     # the same with the shards in gio-node
SIDECAR=single scripts/crash-test.sh   # and with a single server's blobs there
scripts/bench.sh                    # throughput, latency, memory and processor time (bench/README.md)
```

`ENGINE=remote scripts/s3-tests.sh` runs the suite with the blobs in a second process, `ENGINE=rust` with them in `gio-node`, and `ENGINE=cluster` against a cluster on `gio-node`. The engines are also tested against the language-neutral files in [testdata/engine](testdata/engine/README.md), which the Rust port in [rust/](rust/README.md) shares.

CI runs all of them on every pull request. The s3-tests job fails if fewer than MIN_PASSED tests pass (see `scripts/s3-tests.sh`), so regressions show up while unimplemented features are still expected to fail.

## Known limits

- Cluster membership changes one node at a time. Changing the erasure layout rewrites every object, which takes as long as copying all the data once.
- In a cluster every metadata write goes through the leader, so write throughput is bounded by one node's bbolt.
- Replication copies new versions only, to one destination per rule, and does not replicate deletes of specific versions.
- Notifications go to webhooks only, not to SQS, SNS or Lambda.
- Objects belong to their bucket's owner, as with `BucketOwnerEnforced`, even when another account writes them; ACL grants to the writer still apply. Public access blocks are not implemented.
- No browser POST uploads or DSSE-KMS. The built-in KMS keeps its keys sealed with the master key; it does not talk to an external KMS or HSM.
- Website endpoints serve over HTTP or HTTPS with the server's certificate; there is no per-bucket certificate.
- S3 Select reads Parquet whole: it cannot skip row groups by statistics, and Parquet input cannot be wrapped in GZIP or BZIP2.
- Storage tiers are other S3 buckets; there is no restore step, because tiered versions stay readable through gio.
- Pull-through cache listings merge upstream keys for ListObjects and ListObjectsV2, not for ListObjectVersions.
- On a single server, blobs left by a crash between the blob write and the metadata commit are not yet garbage-collected. In a cluster, the healer removes them.
- An object overwritten while another client is still downloading it can cut that download short, because the old blob is freed right away.
- SigV2 is not supported. aws CLI v1 users need `s3 = signature_version = s3v4` in their config for presigned URLs.
