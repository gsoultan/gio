use std::sync::Arc;

use gio_obs::metrics::{Counter, Gauge, Registry};

/// What a store counts. Without a registry the numbers are kept and shown
/// nowhere.
#[derive(Clone, Debug, Default)]
pub struct Metrics {
    /// Shards the scrubber read.
    pub scrubbed: Arc<Counter>,
    /// Bytes the scrubber read.
    pub scrubbed_bytes: Arc<Counter>,
    /// Shards the scrubber found corrupt and set aside.
    pub corrupt: Arc<Counter>,
    /// Shards the scrubber or a listing could not read.
    pub unreadable: Arc<Counter>,
    /// When the last full pass ended, in seconds since 1970.
    pub last_pass: Arc<Gauge>,
}

impl Metrics {
    /// Counters that `registry` shows, under the names the Go node uses where
    /// it has the same ones.
    #[must_use]
    pub fn register(registry: &mut Registry) -> Self {
        Self {
            scrubbed: registry.counter("gio_scrub_shards_total", "Shards the scrubber read.", &[]),
            scrubbed_bytes: registry.counter("gio_scrub_bytes_total", "Bytes the scrubber read.", &[]),
            corrupt: registry.counter(
                "gio_scrub_corrupt_shards_total",
                "Shards this node's scrubber found corrupt and set aside.",
                &[],
            ),
            unreadable: registry.counter(
                "gio_shard_unreadable_total",
                "Shards the scrubber or a listing could not read. The disk may be failing.",
                &[],
            ),
            last_pass: registry.gauge(
                "gio_scrub_last_pass_timestamp_seconds",
                "When the scrubber last finished reading every shard.",
                &[],
            ),
        }
    }
}
