# Benchmarks

`scripts/bench.sh` measures gio on one machine: throughput, latency, memory
and processor time, at 4 KiB, 1 MiB and 64 MiB. `cmd/gio-bench`, the driver,
speaks plain S3, so it measures MinIO the same way.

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

## Rust engine, Go and MinIO

Measured on 2026-12-29 on the same kind of machine, one setup after the other:
three rounds for the clusters and two for the rest. The tables have the medians,
and `rust-engine.jsonl` every result.

    SETUPS="cluster cluster-rust minio" MINIO=path/to/minio scripts/bench.sh
    SETUPS="engine engine-rust single single-rust" scripts/bench.sh

### Clusters

Six nodes with 4 data and 2 parity shards, on one disk and 4 cores. "With Rust"
is gio with `gio-node` under every node. MinIO is the commit `7aac2a2c5b7c` of
2026-02-12, built with Go, with `EC:2` and otherwise its defaults.

Throughput in MiB/s:

| Operation | Size | Go | with Rust | MinIO |
|---|---|---:|---:|---:|
| PUT | 4 KiB | 1.35 | 1.69 | 1.31 |
| GET | 4 KiB | 29.9 | 51.3 | 10.4 |
| PUT | 1 MiB | 186 | 250 | 246 |
| GET | 1 MiB | 1,379 | 2,397 | 1,095 |
| PUT | 64 MiB | 472 | 809 | 909 |
| GET | 64 MiB | 2,058 | 3,024 | 3,137 |

Processor time in seconds per GiB:

| Operation | Size | Go | with Rust | MinIO |
|---|---|---:|---:|---:|
| PUT | 4 KiB | 2,087 | 1,485 | 1,959 |
| GET | 4 KiB | 97.2 | 54.0 | 352 |
| PUT | 1 MiB | 15.3 | 10.4 | 12.0 |
| GET | 1 MiB | 2.14 | 1.35 | 3.29 |
| PUT | 64 MiB | 5.28 | 4.02 | 3.35 |
| GET | 64 MiB | 1.34 | 0.98 | 0.98 |

99th percentile of the latency in ms:

| Operation | Size | Go | with Rust | MinIO |
|---|---|---:|---:|---:|
| PUT | 4 KiB | 104 | 82.2 | 357 |
| GET | 4 KiB | 11.0 | 6.73 | 26.2 |
| PUT | 1 MiB | 209 | 146 | 196 |
| GET | 1 MiB | 47.7 | 26.3 | 55.1 |
| PUT | 64 MiB | 1,323 | 884 | 757 |
| GET | 64 MiB | 318 | 200 | 267 |

| Memory, MiB | Go | with Rust | MinIO |
|---|---:|---:|---:|
| idle | 109 | 144 | 677 |
| peak | 275 | 354 | 2,579 |

- Against Go, the Rust engine is faster in every row, 1.25 to 1.75 times, and
  takes 24 to 44% less processor time.
- Against MinIO it is ahead for small and 1 MiB objects, by a little for PUT of
  1 MiB, and takes a fifth of the memory when idle and a seventh at most. At
  64 MiB, GET is as fast, and **PUT is about 11% slower** and takes 20% more
  processor time. Most of what is left there are the copy from the Go process to
  `gio-node`, which goes away when the S3 gateway moves to Rust too, and MD5.
- **A cluster takes more memory with the Rust engine than without**, because
  every node is two processes. Of a busy node's 107 MiB, `gio-node` had 66.

### One node

Throughput in MiB/s. "Engine" is the blob API alone, "server" the S3 API:

| Operation | Size | engine, Go | engine, Rust | server, Go | server with Rust |
|---|---|---:|---:|---:|---:|
| PUT | 4 KiB | 20.5 | 17.5 | 8.60 | 7.62 |
| GET | 4 KiB | 178 | 339 | 51.9 | 54.0 |
| PUT | 1 MiB | 862 | 1,131 | 733 | 785 |
| GET | 1 MiB | 5,748 | 10,129 | 4,292 | 3,219 |
| PUT | 64 MiB | 1,116 | 1,285 | 972 | 1,138 |
| GET | 64 MiB | 7,912 | 8,200 | 6,870 | 4,145 |

| Memory, MiB | engine, Go | engine, Rust | server, Go | server with Rust |
|---|---:|---:|---:|---:|
| idle | 15.3 | 5.49 | 15.9 | 20.7 |
| peak | 25.1 | 19.2 | 36.6 | 71.4 |

- The engine alone is faster in Rust and takes less memory, but for PUT of
  4 KiB, where its two rounds were far apart (14.9 and 20.1 MiB/s) and it took
  more processor time.
- **A single server reads large objects more slowly with the Rust engine**, and
  takes twice the memory. The Go server reads files itself, and here the bytes
  go through one more process. Until the gateway is in Rust too, a single server
  has nothing to gain from it but faster large uploads.

## Healing

Measured on 2027-01-01 on such a machine, three rounds of each. Six nodes with
`gio-node` and 4+2 shards, all on one disk, hold 3,000 objects of 1 MiB and as
many of 4 KiB. One node loses all its shards and is healed, while 50 requests
arrive every second, a quarter of each kind. "Go" is the healer in the Go process
over the same `gio-node`, before it moved to Rust.

99th percentile of the latency in ms, from when a request was due:

| Request | Go: before | while healing | Rust: before | while healing |
|---|---:|---:|---:|---:|
| all | 13.0 | 58.3 | 14.3 | 15.3 |
| GET 4 KiB | 2.6 | 11.9 | 2.4 | 2.8 |
| GET 1 MiB | 5.0 | 47.5 | 4.5 | 6.1 |
| PUT 4 KiB | 10.0 | 99.5 | 11.0 | 11.2 |
| PUT 1 MiB | 14.9 | 45.8 | 17.3 | 21.3 |

- At its default of 128 MB/s (`--heal-rate`), the Rust healer makes the slowest
  hundredth of all requests 7% slower; the Go healer, which has no limit, made it
  4.5 times as slow. Objects of 1 MiB suffer most, by 37% for GET and 23% for PUT,
  because here the healer reads and writes the disk that all nodes share.
- The limit has a price: the node was whole after 34 seconds, and after 5 with
  the Go healer. Without requests there is no limit, and both take 5 seconds.
- A pass that finds nothing to do takes 9 seconds for 800,000 blobs with three
  shards each. After a dozen of them the process has 14 MiB of memory, and 13 MiB
  if there are 20,000 blobs; before the first it had 7 MiB. The Go healer keeps
  every blob in memory.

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

Whole clusters did not gain from the shard store alone, because every shard took
one more hop between the Go node and `gio-node`. With erasure coding in
`gio-node` too, they do; see above.
