# gio

gio is an S3-compatible object storage server written in Go. Point the aws CLI or any AWS SDK at it by changing only the endpoint URL.

This is phase 1: a single-node server. Clustering, erasure coding and versioning come in later phases.

## Quick start

```sh
go build -o gio ./cmd/gio
./gio server --data ./data --addr :9000
```

On first start gio generates root credentials, saves them in `data/credentials.json` and prints them. To choose your own, set `GIO_ACCESS_KEY` and `GIO_SECRET_KEY`, or pass `--access-key` and `--secret-key`.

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
| `--tls-cert`, `--tls-key` | | Serve HTTPS |
| `-v` | off | Log every request |

## Supported S3 API

| Area | Operations |
| --- | --- |
| Service | ListBuckets |
| Buckets | CreateBucket, DeleteBucket, HeadBucket, GetBucketLocation, GetBucketVersioning (always unversioned), ListObjects, ListObjectsV2, ListObjectVersions (one `null` version per key) |
| Objects | PutObject, GetObject, HeadObject, DeleteObject, DeleteObjects, CopyObject, Get/Put/DeleteObjectTagging |
| Multipart | CreateMultipartUpload, UploadPart, UploadPartCopy, CompleteMultipartUpload, AbortMultipartUpload, ListParts, ListMultipartUploads |
| Reads | Range, partNumber, If-Match, If-None-Match, If-Modified-Since, If-Unmodified-Since, response-* overrides |
| Conditional writes | `If-None-Match: *` (create only if absent) and `If-Match` (compare-and-swap) on PutObject, CopyObject and CompleteMultipartUpload |
| Auth | SigV4 header auth, presigned URLs, streaming signed chunks, signed and unsigned trailers |
| Integrity | Content-MD5 and x-amz-checksum-crc32, crc32c, crc64nvme, sha1, sha256, in headers or trailers |

Anything else returns `501 NotImplemented` with a normal S3 XML error body.

## Design

```
S3 clients ──► s3api (HTTP router, SigV4, handlers) ──► meta (bbolt)   buckets, object records, uploads
                                                   └──► engine (disk)  object bytes, by blob id
```

- `engine` stores opaque blobs on local disk. Each write goes to a temp file, is fsynced, then renamed, so a crash never exposes a partial blob.
- `meta` keeps buckets, object records and multipart state in bbolt, an embedded ordered key-value store. Keys sort bytewise, so listing is a range scan.
- `s3api` writes the blob first and then commits the metadata record in one transaction. A crash can leave an unreferenced blob behind, but never a key pointing at missing bytes. Conditional writes are checked inside that transaction, so they are atomic.
- Completing a multipart upload writes a manifest of the part blobs. No bytes are copied, however large the object.

## Testing

```sh
go test -race ./...                 # unit tests and AWS SDK for Go v2 end-to-end tests
scripts/smoke-awscli.sh             # aws CLI against a running server (see the script header)
scripts/s3-tests.sh                 # Ceph s3-tests conformance suite, writes s3-tests-report.txt
```

CI runs all three on every pull request. The s3-tests job fails if fewer than 200 tests pass, so regressions show up while unimplemented features are still expected to fail.

## Known limits in phase 1

- Single node, no erasure coding or replication.
- No versioning, ACLs, bucket policies, lifecycle, CORS, browser POST uploads, object lock or server-side encryption yet.
- Blobs left by a crash between the blob write and the metadata commit are not yet garbage-collected.
- An object overwritten while another client is still downloading it can cut that download short, because the old blob is freed right away.
- SigV2 is not supported. aws CLI v1 users need `s3 = signature_version = s3v4` in their config for presigned URLs.
