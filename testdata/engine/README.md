# Engine test data

Both engines, in Go and in Rust, are tested against these files, so neither
language's tests decide on their own what is right.

| File | Holds |
|---|---|
| `engine.contract` | what every engine does |
| `erasure.contract` | what the erasure-coding engine does when nodes fail |
| `golden/` | shard files written by the Go engine |
| `vectors/` | inputs and results of the pure functions both languages share |

`golden/` and `vectors/` are written by `go run ./cmd/gio-golden`. CI runs it
and fails if a byte changes. A change there means the format changed, and
existing data can no longer be read.

## Test bytes

`seed=S len=N` stands for the first N bytes of SplitMix64 seeded with S, each
output written little-endian:

    S += 0x9E3779B97F4A7C15
    z = S
    z = (z ^ z >> 30) * 0xBF58476D1CE4E5B9
    z = (z ^ z >> 27) * 0x94D049BB133111EB
    output z ^ z >> 31

## Contract files

One step per line; `#` starts a comment line. `case NAME` starts a case with a
new, empty engine. Words with `=` are options, and `fails` in front of a step
means it must return an error.

| Step | Meaning |
|---|---|
| `put B seed= len= [md5=]` | store the bytes as blob B, and check the size and MD5 returned |
| `put B ... break-at=N` | the source fails after N bytes |
| `put B ... cut-at=N` | the source is cut off after N bytes, as when a client disconnects |
| `get B [off=] [n=]` | read, and compare with what was put; no `n` reads to the end |
| `stat B [len=] [md5=]` | check the size and MD5 |
| `delete B` | delete; a missing blob is not an error |
| `missing B` | get and stat both say "not found" |

Only in `erasure.contract`:

| Step | Meaning |
|---|---|
| `cluster nodes= data= parity= [block=] [small=]` | the engine runs on nodes n1, n2, ... in memory |
| `down B rank=R`, `down node=N`, `up` | make the node holding B's shard R, or node N, unreachable; `up` brings all back |
| `wipe B rank=R` | empty the node holding shard R |
| `add-nodes count=N` | add nodes |
| `corrupt B shard=I at=N` | flip every bit of byte N of shard file I |
| `scrub B shard=I` | verify the shard file |
| `heal B [rebuilt=N]` | put every shard where it belongs |
| `shards B count=N` | the cluster holds N shard files of B |
| `placed B count=N` | N shards exist, each only on its own node |

## Golden files

`golden/index.txt` lists the blobs:

    blob NAME data= parity= block= seed= len= md5= file=
    shard INDEX size= sha256=

`file` holds the blob's shard files one after another, in index order. It is
`-` for large blobs, where only the hashes are kept.
