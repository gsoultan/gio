use std::sync::Arc;
use std::time::Instant;

use gio_obs::metrics::{Counter, Histogram, Registry};

/// What a request does.
#[derive(Clone, Copy, Debug)]
pub(crate) enum Op {
    Put,
    Get,
    Indexes,
    Delete,
    List,
    PutBlob,
    GetBlob,
    StatBlob,
    DeleteBlob,
    Members,
    Heal,
    Relayout,
    /// Refused before it was known.
    Other,
}

/// What each is counted as, and among what.
const OPS: [(&str, &str); 13] = [
    ("shard", "put"),
    ("shard", "get"),
    ("shard", "indexes"),
    ("shard", "delete"),
    ("shard", "list"),
    ("blob", "put"),
    ("blob", "get"),
    ("blob", "stat"),
    ("blob", "delete"),
    ("shard", "members"),
    ("shard", "heal"),
    ("blob", "relayout"),
    ("shard", "other"),
];
const RESULTS: [&str; 3] = ["ok", "refused", "failed"];

#[derive(Debug)]
struct OpMetrics {
    results: [Arc<Counter>; RESULTS.len()],
    time: Arc<Histogram>,
}

/// What the requests are counted in.
#[derive(Debug)]
pub(crate) struct Metrics {
    ops: [OpMetrics; OPS.len()],
    pub(crate) written: Arc<Counter>,
    pub(crate) read: Arc<Counter>,
    pub(crate) blobs_written: Arc<Counter>,
    pub(crate) blobs_read: Arc<Counter>,
}

impl Metrics {
    pub(crate) fn register(registry: &mut Registry) -> Self {
        let ops = OPS.map(|(kind, op)| {
            let (requests, seconds, help) = match kind {
                "blob" => ("gio_blob_requests_total", "gio_blob_request_seconds", "Requests for blobs."),
                _ => (
                    "gio_shard_requests_total",
                    "gio_shard_request_seconds",
                    "Requests for this node's shards.",
                ),
            };
            OpMetrics {
                results: RESULTS
                    .map(|result| registry.counter(requests, help, &[("op", op), ("result", result)])),
                time: registry.histogram(
                    seconds,
                    "Time until a request was answered in full.",
                    &[("op", op)],
                ),
            }
        });
        let mut bytes = |name, help, direction| registry.counter(name, help, &[("direction", direction)]);
        let shards = ("gio_shard_bytes_total", "Bytes of shards that requests moved.");
        let blobs = ("gio_blob_bytes_total", "Bytes of blobs that requests moved.");
        Self {
            ops,
            written: bytes(shards.0, shards.1, "written"),
            read: bytes(shards.0, shards.1, "read"),
            blobs_written: bytes(blobs.0, blobs.1, "written"),
            blobs_read: bytes(blobs.0, blobs.1, "read"),
        }
    }

    /// Counts a request that ended with `status`. One without a status was cut
    /// off by the client.
    pub(crate) fn count(&self, op: Op, status: Option<u16>, started: Instant) {
        let Some(op) = self.ops.get(op as usize) else { return };
        let result = match status {
            Some(200..400) => 0,
            Some(400..500) => 1,
            _ => 2,
        };
        if let Some(counter) = op.results.get(result) {
            counter.add(1);
        }
        op.time.observe(started.elapsed());
    }
}
