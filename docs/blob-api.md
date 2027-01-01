# Blob API, version 1

The gateway stores objects as blobs through four calls: put, get, stat and
delete (`engine.Engine`). This is the same contract over HTTP/1.1, so the
engine can run in another process and in another language. The Go client is
`engine/remote`. Two servers have the API: `gio engine` in Go, and `gio-node` in
Rust, both for a single node's blobs and for a cluster's.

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
message for logs as its body. `X-Gio-Error` marks the errors that clients act on:
`blob-not-found`, and `members-unknown` from a [cluster's engine](#clusters). A
404 without it means that the server does not have this API.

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

## Clusters

An engine that spreads blobs over a cluster has to know its nodes. The gateway
tells it, before the first blob and after every change:

    PUT /_gio/v1/cluster/{sha256}

    {"self": "n1", "data": 4, "parity": 2, "nodes": [
      {"id": "n1", "active": true},
      {"id": "n2", "active": true, "url": "http://10.0.0.2:9600"}]}

- `sha256` is the hash of the body, in lower-case hex. It is part of the path,
  so the signature covers the list too. The server MUST answer 400 if the body
  does not match it.
- `nodes` has every node, also those that are leaving (`"active": false`), from
  which blobs are read and to which none are written. `url` is where a node has
  its shards, and is left out for the node itself. It MUST be an `http://` URL.
- 204: every request after this one uses the list. The server keeps it on disk,
  so that a restart does not lose it.
- 400: the list is not valid, and the one before stays.

Until it has a list, the server answers requests for blobs with 503 and
`X-Gio-Error: members-unknown`, and the gateway sends the list again. A server
for a single node does not have this path and answers 404.

### Healing

The gateway knows which blobs are in use, and the engine has the shards, so a pass
of the healer takes both. One node does it for the cluster:

    POST /_gio/v1/heal/{time}

- `time` is the Unix time in seconds. Blobs that are not in use and were written
  before it are deleted. It has to be earlier than any upload that is still
  running, because nothing refers to a blob until it is complete.
- The body has the id of every blob in use, 16 bytes each, in any order and more
  than once if that is easier. Behind them are 32 bytes: the HMAC-SHA256, with the
  shared secret, of the path, `"\n"` and the ids. The server MUST answer 403 and do
  nothing if it is wrong, because with half a list the other half would be lost.
- The gateway MUST read the ids after it has chosen `time`, and all from one state
  of its metadata.

The answer is 200 at once, and then a line of JSON for each thing there is to say:

    {"blob": "0f…", "lost": true}
    {"blob": "1e…", "error": "not enough shards available"}
    {"blobs": 1000, "waiting": 7, "copied": 2, "rebuilt": 30, "removed": 2,
     "failed": 1, "missing": 1, "collected": 0, "nodes": [
       {"id": "n1", "down": false, "blobs": 970}, …], "done": false}

- `lost` means that no node has anything of a blob that should be there, and
  `error` that it could not be repaired now. Blobs that were deleted since the
  gateway read its metadata are among them too, so it has to look again.
- The report, here on several lines, comes about every second, and the last has
  `"done": true`. Without that one, or with `{"error": …}`, the pass was not
  completed.
- `copied`, `rebuilt` and `removed` count shards; the others count blobs. The
  `blobs` of a node are those in use of which it had a shard when the pass began. A
  node that is leaving can go once that is zero.
- Closing the connection ends the pass. So does a new list of nodes: the gateway
  closes the connection then and starts another.

### Another layout

    POST /_gio/v1/relayout/{id}

Stores a blob once more if new blobs of its size get other numbers of data and
parity shards by now. The answer is 200 at once, and then a line: `{"blob": "…"}`
with the new id, `{}` if the blob is fine as it is, or `{"error": "…"}`. The old
blob stays until the gateway deletes it.

## Checking a server

The contract in [`testdata/engine`](../testdata/engine/README.md) runs against
any server that is already up:

    GIO_CONTRACT_ENGINE=http://127.0.0.1:9100 GIO_ENGINE_SECRET=... \
      go test ./engine/remote -run ExternalContract -count=1
