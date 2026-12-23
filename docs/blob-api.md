# Blob API, version 1

The gateway stores objects as blobs through four calls: put, get, stat and
delete (`engine.Engine`). This is the same contract over HTTP/1.1, so the
engine can run in another process and in another language. The Go client is
`engine/remote`, the Go server is `gio engine`, and the Rust engine will serve
the same API.

The key words MUST and MAY are used as in RFC 2119.

## Transport

- HTTP/1.1 over TCP or a Unix socket. On one host, prefer the socket.
- The server MUST accept request bodies with `Content-Length` and with
  `Transfer-Encoding: chunked`. The gateway does not know a blob's size when it
  starts to write.
- The server MUST keep an idle connection open for at least 60 seconds. The
  client closes its own after 30, so it never picks one that is closing.

## Authentication

Every request MUST carry

    X-Gio-Auth: <time>:<signature>

`time` is the Unix time in seconds, in decimal. `signature` is the lower-case
hex HMAC-SHA256 of `method "\n" path "\n" time`, keyed by a secret of at least
32 bytes that both sides are given. `path` is the path as sent, without the
query. Cluster nodes sign the internal API the same way.

The server MUST compare signatures in constant time, and answer 403 without
reading the body when the header is missing, the signature is wrong, or `time`
is more than 5 minutes from its own clock.

The signature covers neither the body nor the other headers, and a request can
be replayed within the 5 minutes. Use a Unix socket or a private network.

## Blobs

A blob lives at `/_gio/v1/blob/{id}`; `id` is 32 hex digits. The client picks a
new random id for every blob and never writes to one twice. Blobs do not change
after they are written.

A malformed id is 400, and another method is 405. An error has a plain-text
message for logs as its body. `X-Gio-Error: blob-not-found` marks the one error
clients act on; a 404 without it means that the server does not have this API.

### PUT

Stores the body.

- 200: the blob is stored and will survive a crash or power loss. The answer has
  `X-Gio-Blob-Size` (decimal) and `X-Gio-Blob-Md5` (32 hex digits) of the
  stored bytes.
- Any other status, or none: the blob is not stored, and never becomes visible.
  If the body ends early, because the connection closes before
  `Content-Length` bytes or before the last chunk, the server MUST store
  nothing.

After a connection error the client cannot know whether the blob was stored, so
it deletes the id.

### GET

Reads the blob, or with `Range` a part of it. Only `bytes=first-last` and
`bytes=first-` are used. The server MUST answer 400 to any other form, because
ignoring it would send the whole blob.

- 200 without `Range`, 206 with it. `Content-Length` is always present, and
  `X-Gio-Blob-Size` is the size of the whole blob. A 206 has
  `Content-Range: bytes first-last/size`, where `last` is cut to the end of the
  blob.
- 404 with `X-Gio-Error: blob-not-found`.
- 416 when `first` is at or past the end, with `Content-Range: bytes */size`.

If reading fails after the headers were sent, the server MUST close the
connection before `Content-Length` bytes have gone out. It MUST NOT send bytes
that failed their checksum.

### HEAD

200 with `X-Gio-Blob-Size`, `X-Gio-Blob-Md5` and `Content-Length`, or 404 as
above. A server that does not keep the MD5 may read the whole blob to answer.

### DELETE

204, also when the blob does not exist. Shards on nodes that cannot be reached
are left to garbage collection.

## Checking a server

The contract in [`testdata/engine`](../testdata/engine/README.md) runs against
any server that is already up:

    GIO_CONTRACT_ENGINE=http://127.0.0.1:9100 GIO_ENGINE_SECRET=... \
      go test ./engine/remote -run ExternalContract -count=1
