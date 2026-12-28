# Benchmarks

`scripts/bench.sh` measures gio on one machine: throughput, latency, memory
and processor time, at 4 KiB, 1 MiB and 64 MiB. `cmd/gio-bench`, the driver,
speaks plain S3, so it can measure MinIO the same way. The Rust engine is
compared with the Go numbers below, on the same machine.

## Go baseline

Measured on 2026-12-23, five seconds per cell, 32 requests at once (8 at
64 MiB). The machine is a cloud VM with 4 virtual cores (Intel Xeon, 2.3 GHz,
AVX-512) and one ext4 disk. The load generator ran on it too. The raw results
are in `go-baseline.jsonl`.

| Setup | Operation | Size | Requests/s | MiB/s | p50 ms | p99 ms | Peak memory MiB | CPU s/GiB |
|---|---|---:|---:|---:|---:|---:|---:|---:|
| engine | PUT | 4 KiB | 5,348 | 20.9 | 5.25 | 17.0 | 20.2 | 78.8 |
| engine | GET | 4 KiB | 50,780 | 198 | 0.42 | 3.16 | 20.9 | 9.31 |
| engine | PUT | 1 MiB | 840 | 840 | 32.5 | 103 | 20.7 | 2.24 |
| engine | GET | 1 MiB | 5,942 | 5,946 | 4.40 | 19.8 | 21.8 | 0.39 |
| engine | PUT | 64 MiB | 17.9 | 1,142 | 453 | 649 | 20.1 | 2.02 |
| engine | GET | 64 MiB | 122 | 7,832 | 63.5 | 103 | 20.5 | 0.29 |
| single | PUT | 4 KiB | 2,180 | 8.52 | 14.5 | 20.1 | 29.4 | 211 |
| single | GET | 4 KiB | 12,179 | 47.6 | 2.17 | 9.31 | 30.6 | 44.5 |
| single | PUT | 1 MiB | 695 | 694 | 44.3 | 93.8 | 30.0 | 2.90 |
| single | GET | 1 MiB | 3,928 | 3,925 | 6.13 | 29.6 | 32.6 | 0.58 |
| single | PUT | 64 MiB | 15.5 | 990 | 505 | 748 | 29.4 | 2.14 |
| single | GET | 64 MiB | 105 | 6,730 | 75.1 | 110 | 29.9 | 0.36 |
| cluster-4+2 | PUT | 4 KiB | 332 | 1.30 | 93.7 | 172 | 167 | 2,131 |
| cluster-4+2 | GET | 4 KiB | 7,136 | 27.9 | 4.22 | 12.3 | 187 | 103 |
| cluster-4+2 | PUT | 1 MiB | 177 | 177 | 180 | 220 | 225 | 16.3 |
| cluster-4+2 | GET | 1 MiB | 1,229 | 1,228 | 25.1 | 53.7 | 224 | 2.43 |
| cluster-4+2 | PUT | 64 MiB | 7.76 | 497 | 995 | 1,366 | 239 | 5.49 |
| cluster-4+2 | GET | 64 MiB | 30.5 | 1,948 | 259 | 326 | 279 | 1.36 |

- `engine` is `gio engine` over the blob API, `single` one S3 server, and
  `cluster-4+2` six S3 servers with 4 data and 2 parity shards.
- Memory and processor time are of all server processes together, so the
  cluster's are of six.
- All six cluster nodes share the one disk and the 4 cores. Its numbers
  compare versions, and do not predict a cluster of six machines.
- Reads come from the page cache.
- A cloud VM is noisy. Run the baseline again beside whatever is compared with
  it.

| Setup | Idle memory |
|---|---:|
| engine | 13 MiB |
| single | 13 MiB |
| cluster-4+2 | 94 MiB |

## Shard store in Rust

Measured on 2026-12-28 on such a machine.

`scripts/bench-shards.sh` sends the same requests to a Go node and to
`gio-node`, each on two cores, from the other two. The shards are in memory, so
that the disk does not hide what the servers cost. Writes and small reads have
64 requests at once, those of 1 MiB have 16.

| Request | Go requests/s | Rust requests/s | Rust/Go | Go p99 ms | Rust p99 ms |
|---|---:|---:|---:|---:|---:|
| read 4 KiB | 51,338 | 220,752 | 4.3x | 5.0 | 0.5 |
| write 4 KiB | 23,280 | 90,180 | 3.9x | 12.1 | 1.4 |
| read 64 KiB of 1 MiB | 45,894 | 82,656 | 1.8x | 5.9 | 1.2 |
| read 1 MiB | 7,474 | 8,085 | 1.1x | 8.6 | 5.9 |
| write 1 MiB | 2,654 | 3,026 | 1.1x | 18.3 | 8.6 |

At rest `gio-node` takes 4 MiB and the Go node 17 MiB; at most they took 24
and 25 MiB.

`SETUPS="cluster cluster-rust" DURATION=3s scripts/bench.sh` compares whole
clusters, with and without `gio-node` under every node:

| S3 request | Size | Go MiB/s | with Rust MiB/s | Go p99 ms | with Rust p99 ms | Go memory MiB | with Rust memory MiB |
|---|---|---:|---:|---:|---:|---:|---:|
| PUT | 4 KiB | 1.23 | 1.43 | 114 | 99 | 178 | 250 |
| GET | 4 KiB | 26.5 | 27.9 | 12.9 | 11.7 | 190 | 257 |
| PUT | 1 MiB | 173 | 205 | 237 | 208 | 289 | 382 |
| GET | 1 MiB | 1,266 | 1,080 | 50.9 | 55.5 | 225 | 371 |
| PUT | 64 MiB | 457 | 447 | 1,372 | 1,387 | 243 | 400 |
| GET | 64 MiB | 1,879 | 1,625 | 340 | 387 | 256 | 425 |

The cluster does not gain from it yet. Every shard now takes one more hop
between the Go node and `gio-node`, which costs reads what the faster store
saves and more, and twelve processes take more memory than six. The hop goes
away when erasure coding moves to Rust too.
