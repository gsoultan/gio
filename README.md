# gio

gio is an S3-compatible object storage server written in Go. Point the aws CLI or any AWS SDK at it by changing only the endpoint URL.

This is phase 2: a single-node server with object versioning, bucket policies, encryption at rest, lifecycle rules and a web admin console. Clustering and erasure coding come in a later phase.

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
| `--tls-cert`, `--tls-key` | | Serve HTTPS, for the S3 API and the console |
| `-v` | off | Log every request |

## Supported S3 API

| Area | Operations |
| --- | --- |
| Service | ListBuckets |
| Buckets | CreateBucket, DeleteBucket, HeadBucket, GetBucketLocation, ListObjects, ListObjectsV2, GetBucketAcl (owner only) |
| Versioning | Get/PutBucketVersioning, ListObjectVersions, `versionId` on GetObject, HeadObject, DeleteObject, DeleteObjects, CopyObject, UploadPartCopy and tagging, delete markers, suspended versioning |
| Bucket policies | Get/Put/DeleteBucketPolicy, GetBucketPolicyStatus, anonymous access through policies |
| Encryption | SSE-S3 (`AES256`) and SSE-C on PutObject, GetObject, HeadObject, CopyObject and multipart uploads; Get/Put/DeleteBucketEncryption for a bucket default |
| Lifecycle | Get/Put/DeleteBucketLifecycleConfiguration with Expiration, NoncurrentVersionExpiration, ExpiredObjectDeleteMarker and AbortIncompleteMultipartUpload; `x-amz-expiration` on reads and writes |
| Objects | PutObject, GetObject, HeadObject, DeleteObject, DeleteObjects, CopyObject, Get/Put/DeleteObjectTagging, GetObjectAcl (owner only) |
| Multipart | CreateMultipartUpload, UploadPart, UploadPartCopy, CompleteMultipartUpload, AbortMultipartUpload, ListParts, ListMultipartUploads |
| Reads | Range, partNumber, If-Match, If-None-Match, If-Modified-Since, If-Unmodified-Since, response-* overrides |
| Conditional writes | `If-None-Match: *` (create only if absent) and `If-Match` (compare-and-swap) on PutObject, CopyObject and CompleteMultipartUpload |
| Auth | SigV4 header auth, presigned URLs, streaming signed chunks, signed and unsigned trailers |
| Integrity | Content-MD5 and x-amz-checksum-crc32, crc32c, crc64nvme, sha1, sha256, in headers or trailers |

Anything else returns `501 NotImplemented` with a normal S3 XML error body. That includes SSE-KMS, lifecycle transitions (gio has one storage class), Object Lock, ACL changes, CORS and website hosting.

## Versioning

Enable it per bucket with `aws s3api put-bucket-versioning --bucket b --versioning-configuration Status=Enabled`. Every write then adds a version and a plain delete adds a delete marker, as in S3. Deleting with a `versionId` removes that version for good. Suspending versioning makes new writes and deletes use the `null` version again, while older versions stay.

Buckets created before phase 2 keep working: on first start the metadata store is migrated and every existing object becomes its key's `null` version.

## Bucket policies

Bucket policies use the S3 JSON format. The bucket owner can do anything a policy does not explicitly deny, except that the owner can always read, change and remove the policy itself. Other users and anonymous callers need an `Allow`. gio evaluates `Principal` and `NotPrincipal`, `Action` and `NotAction`, `Resource` and `NotResource`, and conditions with the String, Numeric, Date, Bool, IpAddress, Arn and Null operators, including `...IfExists` and `ForAnyValue:`/`ForAllValues:`. Condition keys include `aws:SourceIp`, `aws:SecureTransport`, `aws:UserAgent`, `aws:Referer`, `aws:username`, `aws:PrincipalType`, `s3:prefix`, `s3:delimiter`, `s3:max-keys`, `s3:VersionId`, `s3:x-amz-server-side-encryption` and `s3:RequestObjectTag/<key>`.

A policy principal matches a gio user by account name, access key, `arn:aws:iam::<account>:root` or `arn:aws:iam::<account>:user/<access key>`.

## Encryption at rest

Each encrypted object gets its own random 256-bit data key. The object is split into 64 KiB chunks, each sealed with AES-256-GCM, so ranged reads decrypt only the chunks they touch and any change to the stored bytes is detected. The data key is sealed with the server master key for SSE-S3, or with the client's key for SSE-C, which gio never stores.

On first start gio writes a master key to `data/master.key`. Keep a copy somewhere safe: without it, SSE-S3 objects cannot be read. For real protection of the data directory, keep the key on different storage and pass `--master-key-file`. The master key also seals the secrets of access keys created in the console.

As in S3, SSE-C requests must use HTTPS. Behind a proxy that terminates TLS, pass `--insecure-ssec`.

## Lifecycle rules

gio checks every bucket's lifecycle rules once an hour (`--lifecycle-interval`). Day counts work as in S3: an object written at 15:30 with `Days=1` expires at midnight UTC after one full day. Expiring the current version of a versioned object adds a delete marker; noncurrent versions are counted from the moment the next version replaced them.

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

```
S3 clients ──► s3api (HTTP router, SigV4, policies, handlers) ──► meta (bbolt)   buckets, versions, uploads, users
browser ─────► console (sessions, admin API) ──┘             └──► engine (disk)  object bytes, by blob id
                                                                   ▲
                                                 sse (AES-256-GCM) ┘ encrypts between the two
```

- `engine` stores opaque blobs on local disk. Each write goes to a temp file, is fsynced, then renamed, so a crash never exposes a partial blob.
- `meta` keeps buckets, object versions, multipart state and console users in bbolt, an embedded ordered key-value store. Keys sort bytewise, so listing is a range scan. Versions of a key sort newest first, and the latest non-deleted version is also kept in a separate index so plain listings skip old versions and delete markers.
- `s3api` writes the blob first and then commits the metadata record in one transaction. A crash can leave an unreferenced blob behind, but never a key pointing at missing bytes. Conditional writes are checked inside that transaction, so they are atomic.
- Completing a multipart upload writes a manifest of the part blobs. No bytes are copied, however large the object.

## Testing

```sh
go test -race ./...                 # unit tests and AWS SDK for Go v2 end-to-end tests
scripts/smoke-awscli.sh             # aws CLI against a running server (see the script header)
scripts/s3-tests.sh                 # Ceph s3-tests conformance suite, writes s3-tests-report.txt
```

CI runs all three on every pull request. The s3-tests job fails if fewer than MIN_PASSED tests pass (see `scripts/s3-tests.sh`), so regressions show up while unimplemented features are still expected to fail.

## Known limits

- Single node, no erasure coding or replication.
- No ACL changes, CORS, browser POST uploads, Object Lock, SSE-KMS or lifecycle transitions.
- Blobs left by a crash between the blob write and the metadata commit are not yet garbage-collected.
- An object overwritten while another client is still downloading it can cut that download short, because the old blob is freed right away.
- SigV2 is not supported. aws CLI v1 users need `s3 = signature_version = s3v4` in their config for presigned URLs.
