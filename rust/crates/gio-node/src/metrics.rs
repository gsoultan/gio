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
    /// Refused before it was known.
    Other,
}

const OPS: [&str; 6] = ["put", "get", "indexes", "delete", "list", "other"];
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
}

impl Metrics {
    pub(crate) fn register(registry: &mut Registry) -> Self {
        let ops = OPS.map(|op| OpMetrics {
            results: RESULTS.map(|result| {
                let labels = [("op", op), ("result", result)];
                registry.counter("gio_shard_requests_total", "Requests for this node's shards.", &labels)
            }),
            time: registry.histogram(
                "gio_shard_request_seconds",
                "Time until a request for a shard was answered in full.",
                &[("op", op)],
            ),
        });
        let mut bytes = |direction| {
            let help = "Bytes of shards that requests moved.";
            registry.counter("gio_shard_bytes_total", help, &[("direction", direction)])
        };
        Self { ops, written: bytes("written"), read: bytes("read") }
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
