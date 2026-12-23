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
