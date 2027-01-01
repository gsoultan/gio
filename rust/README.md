# gio in Rust

The engine below gio's S3 gateway, being ported from Go layer by layer. The
first four phases of the plan are here: the foundations, the shard store, the
erasure engine, and what repairs and moves shards. `gio-node` stores and reads
the blobs of a cluster or of a single server, and keeps those of a cluster
healthy, next to the Go process that does everything else.

| Crate | Holds |
|---|---|
| `gio-types` | blob ids, blob information, errors, hex |
| `gio-crypto` | SHA-256 and HMAC (SHA-NI, ARMv8), MD5 of up to 8 uploads at once (AVX-512, AVX2, NEON), CRC-32C from `bytesum` |
| `gio-gf` | Reed-Solomon coding (GFNI with AVX-512 or AVX2, AVX2, NEON), the same matrix as Go |
| `gio-codec` | varints, fields and checksummed records for logs, pages and messages |
| `gio-obs` | Prometheus metrics, `key=value` logs, command-line flags |
| `gio-format` | shard files, their names, and the requests for them: footers, checksums, signatures, ranges |
| `gio-store` | a node's shards, or a single server's blobs, on its disk: written aside and renamed, read, listed, scrubbed |
| `gio-erasure` | blobs over many nodes: where shards go, storing and reading them in blocks, repairing them, changing their layout |
| `gio-cluster` | the healer: compares what all nodes have with what is in use, repairs it, and gives way to requests |
| `gio-node` | the server: `gio-node --help` |
| `gio-test` | for tests only: property tests, benchmarks, an allocation counter, the engine contract |
| `gio-no-panic` | for CI only: compiled to check that no request path can panic or allocate |

## Rules, and what checks them

| Rule | Check |
|---|---|
| No third-party crates, for tests either | `ci/check-deps.sh`: only `gio-*`, `kinetio*`, `looma`, `bytesum`, `bytehunt` |
| No panics in library code | clippy denies `unwrap`, `expect`, indexing, unchecked arithmetic; `ci/no-panic.sh` searches the machine code |
| No allocation on a request's path | `ci/no-panic.sh`, and tests with a counting allocator, one of them over the whole of `gio-node` |
| Memory safety | `forbid(unsafe_code)` everywhere but `gio-crypto` (the calls into processor-specific SHA-256 code, and an empty instruction in MD5) and the test allocator; Miri; fuzzing with AddressSanitizer |
| Same answers as Go | the vectors, golden shard files and contract in [`testdata/engine`](../testdata/engine/README.md) |

Fuzzing uses `cargo-fuzz`, in the separate workspace `fuzz/` that only CI
builds.

## Commands

    cargo test --workspace
    cargo clippy --workspace --all-targets -- -D warnings
    cargo bench -p gio-crypto
    GIO_NODE=$PWD/target/release/gio-node go test -C .. ./cluster   # Go and Rust together
    ../scripts/bench-shards.sh                                      # the shard stores compared
    ci/check-deps.sh && ci/no-panic.sh
    cargo +nightly miri test --workspace --exclude gio-store --exclude gio-erasure --exclude gio-cluster --exclude gio-node --lib --tests   # MIRIFLAGS=-Zmiri-disable-isolation
    cd fuzz && cargo +nightly fuzz run decode

A failed property test prints a seed; `GIO_PROP_SEED=<seed>` runs that input
again.
