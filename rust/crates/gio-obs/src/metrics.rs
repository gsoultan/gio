//! Counters, gauges and histograms.
//!
//! ```
//! use gio_obs::metrics::{Counter, Histogram, Registry};
//! use std::time::Duration;
//!
//! let mut registry = Registry::new();
//! let puts = registry.counter("gio_requests_total", "Requests.", &[("op", "put")]);
//! let time = registry.histogram("gio_request_seconds", "Time per request.", &[]);
//!
//! puts.add(1);
//! time.observe(Duration::from_micros(300));
//!
//! let mut page = String::new();
//! registry.write(&mut page);
//! assert!(page.contains("gio_requests_total{op=\"put\"} 1\n"));
//! ```

use std::cell::Cell;
use std::fmt::Write;
use std::sync::Arc;
use std::sync::atomic::{AtomicI64, AtomicU64, AtomicUsize, Ordering::Relaxed};
use std::time::Duration;

/// Cores that count without sharing a cache line. With more threads than this,
/// some share.
const LANES: usize = 32;

/// This thread's lane.
fn lane() -> usize {
    static NEXT: AtomicUsize = AtomicUsize::new(0);
    thread_local! {
        static LANE: Cell<usize> = const { Cell::new(usize::MAX) };
    }
    let pick = |lane: &Cell<usize>| {
        if lane.get() == usize::MAX {
            lane.set(NEXT.fetch_add(1, Relaxed) & (LANES - 1));
        }
        lane.get()
    };
    // While a thread is being taken down it has no lane of its own.
    LANE.try_with(pick).unwrap_or(0)
}

/// Its own pair of cache lines, because processors fetch them in pairs.
#[derive(Debug, Default)]
#[repr(align(128))]
struct Lane<T>(T);

/// A number that only grows. Every core adds to its own copy.
#[derive(Debug, Default)]
pub struct Counter {
    lanes: [Lane<AtomicU64>; LANES],
}

impl Counter {
    /// Adds `n`.
    #[inline]
    pub fn add(&self, n: u64) {
        if let Some(lane) = self.lanes.get(lane()) {
            lane.0.fetch_add(n, Relaxed);
        }
    }

    /// The total.
    #[must_use]
    pub fn get(&self) -> u64 {
        self.lanes.iter().fold(0, |sum, lane| sum.wrapping_add(lane.0.load(Relaxed)))
    }
}

/// A number that goes up and down.
#[derive(Debug, Default)]
pub struct Gauge(AtomicI64);

impl Gauge {
    /// Sets it.
    pub fn set(&self, value: i64) {
        self.0.store(value, Relaxed);
    }

    /// Adds `n`, which may be negative.
    pub fn add(&self, n: i64) {
        self.0.fetch_add(n, Relaxed);
    }

    /// The value.
    #[must_use]
    pub fn get(&self) -> i64 {
        self.0.load(Relaxed)
    }
}

/// The upper ends of the histogram's buckets, in microseconds, with the text
/// Prometheus gets. From one page read to a slow multi-gigabyte upload.
const BUCKETS: [(u64, &str); 18] = [
    (50, "0.00005"),
    (100, "0.0001"),
    (250, "0.00025"),
    (500, "0.0005"),
    (1_000, "0.001"),
    (2_500, "0.0025"),
    (5_000, "0.005"),
    (10_000, "0.01"),
    (25_000, "0.025"),
    (50_000, "0.05"),
    (100_000, "0.1"),
    (250_000, "0.25"),
    (500_000, "0.5"),
    (1_000_000, "1"),
    (2_500_000, "2.5"),
    (5_000_000, "5"),
    (10_000_000, "10"),
    (60_000_000, "60"),
];

#[derive(Debug, Default)]
struct Times {
    /// One per bucket. What is above the last is only in `count`.
    buckets: [AtomicU64; BUCKETS.len()],
    count: AtomicU64,
    nanos: AtomicU64,
}

/// How long things took.
#[derive(Debug, Default)]
pub struct Histogram {
    lanes: [Lane<Times>; LANES],
}

impl Histogram {
    /// Adds one time.
    #[inline]
    pub fn observe(&self, time: Duration) {
        let nanos = u64::try_from(time.as_nanos()).unwrap_or(u64::MAX);
        let Some(Lane(times)) = self.lanes.get(lane()) else { return };
        let bucket = BUCKETS.partition_point(|(end, _)| end.saturating_mul(1000) < nanos);
        if let Some(bucket) = times.buckets.get(bucket) {
            bucket.fetch_add(1, Relaxed);
        }
        times.nanos.fetch_add(nanos, Relaxed);
        times.count.fetch_add(1, Relaxed);
    }

    /// How many times were added.
    #[must_use]
    pub fn count(&self) -> u64 {
        self.sum(|times| &times.count)
    }

    fn sum(&self, part: impl Fn(&Times) -> &AtomicU64) -> u64 {
        self.lanes.iter().fold(0, |sum, lane| sum.wrapping_add(part(&lane.0).load(Relaxed)))
    }
}

#[derive(Debug)]
enum Metric {
    Counter(Arc<Counter>),
    Gauge(Arc<Gauge>),
    Histogram(Arc<Histogram>),
}

#[derive(Debug)]
struct Family {
    name: &'static str,
    help: &'static str,
    /// Labels as Prometheus wants them, without the braces, and the metric.
    metrics: Vec<(String, Metric)>,
}

/// The metrics of one process.
#[derive(Debug, Default)]
pub struct Registry {
    families: Vec<Family>,
}

impl Registry {
    /// An empty registry.
    #[must_use]
    pub fn new() -> Self {
        Self::default()
    }

    fn register(&mut self, name: &'static str, help: &'static str, labels: &[(&str, &str)], metric: Metric) {
        let mut text = String::new();
        for (name, value) in labels {
            if !text.is_empty() {
                text.push(',');
            }
            text.push_str(name);
            text.push_str("=\"");
            for c in value.chars() {
                match c {
                    '\\' => text.push_str("\\\\"),
                    '"' => text.push_str("\\\""),
                    '\n' => text.push_str("\\n"),
                    c => text.push(c),
                }
            }
            text.push('"');
        }
        match self.families.iter_mut().find(|family| family.name == name) {
            Some(family) => family.metrics.push((text, metric)),
            None => self.families.push(Family { name, help, metrics: vec![(text, metric)] }),
        }
    }

    /// Adds a counter. Metrics with the same name must be of the same kind and
    /// differ in their labels.
    pub fn counter(
        &mut self,
        name: &'static str,
        help: &'static str,
        labels: &[(&str, &str)],
    ) -> Arc<Counter> {
        let metric = Arc::<Counter>::default();
        self.register(name, help, labels, Metric::Counter(metric.clone()));
        metric
    }

    /// Adds a gauge.
    pub fn gauge(&mut self, name: &'static str, help: &'static str, labels: &[(&str, &str)]) -> Arc<Gauge> {
        let metric = Arc::<Gauge>::default();
        self.register(name, help, labels, Metric::Gauge(metric.clone()));
        metric
    }

    /// Adds a histogram of times. Its name should end in `_seconds`.
    pub fn histogram(
        &mut self,
        name: &'static str,
        help: &'static str,
        labels: &[(&str, &str)],
    ) -> Arc<Histogram> {
        let metric = Arc::<Histogram>::default();
        self.register(name, help, labels, Metric::Histogram(metric.clone()));
        metric
    }

    /// Appends every metric to `out` in the Prometheus text format, version
    /// 0.0.4. Reuse `out` between scrapes to reuse its memory.
    pub fn write(&self, out: &mut String) {
        for Family { name, help, metrics } in &self.families {
            let kind = match metrics.first() {
                Some((_, Metric::Counter(_))) => "counter",
                Some((_, Metric::Gauge(_))) => "gauge",
                Some((_, Metric::Histogram(_))) => "histogram",
                None => continue,
            };
            // Writing to a String cannot fail.
            let _ = writeln!(out, "# HELP {name} {help}\n# TYPE {name} {kind}");
            for (labels, metric) in metrics {
                let (open, close) = if labels.is_empty() { ("", "") } else { ("{", "}") };
                let _ = match metric {
                    Metric::Counter(c) => writeln!(out, "{name}{open}{labels}{close} {}", c.get()),
                    Metric::Gauge(g) => writeln!(out, "{name}{open}{labels}{close} {}", g.get()),
                    Metric::Histogram(h) => write_histogram(out, name, labels, h),
                };
            }
        }
    }
}

fn write_histogram(out: &mut String, name: &str, labels: &str, times: &Histogram) -> std::fmt::Result {
    let comma = if labels.is_empty() { "" } else { "," };
    let (open, close) = if labels.is_empty() { ("", "") } else { ("{", "}") };
    // Read first: a time added meanwhile may then be in a bucket and not in the
    // count, which `max` below evens out.
    let count = times.count();
    let nanos = times.sum(|times| &times.nanos);
    let mut below = 0u64;
    for (i, (_, end)) in BUCKETS.iter().enumerate() {
        below = below.wrapping_add(times.sum(|times| times.buckets.get(i).unwrap_or(&times.count)));
        writeln!(out, "{name}_bucket{{{labels}{comma}le=\"{end}\"}} {below}")?;
    }
    let count = count.max(below);
    writeln!(out, "{name}_bucket{{{labels}{comma}le=\"+Inf\"}} {count}")?;
    let (seconds, rest) = (nanos / 1_000_000_000, nanos % 1_000_000_000);
    writeln!(out, "{name}_sum{open}{labels}{close} {seconds}.{rest:09}")?;
    writeln!(out, "{name}_count{open}{labels}{close} {count}")
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn page() {
        let mut registry = Registry::new();
        let get = registry.counter("gio_requests_total", "Requests.", &[("op", "get"), ("code", "200")]);
        let open = registry.gauge("gio_connections", "Open connections.", &[]);
        let odd = registry.counter("gio_requests_total", "Requests.", &[("op", "a\"b\\c\nd")]);
        get.add(2);
        get.add(3);
        odd.add(1);
        open.set(5);
        open.add(-7);
        let mut page = String::new();
        registry.write(&mut page);
        assert_eq!(
            page,
            "# HELP gio_requests_total Requests.\n\
             # TYPE gio_requests_total counter\n\
             gio_requests_total{op=\"get\",code=\"200\"} 5\n\
             gio_requests_total{op=\"a\\\"b\\\\c\\nd\"} 1\n\
             # HELP gio_connections Open connections.\n\
             # TYPE gio_connections gauge\n\
             gio_connections -2\n"
        );
    }

    #[test]
    fn histogram_buckets() {
        let mut registry = Registry::new();
        let time = registry.histogram("t_seconds", "Time.", &[("op", "put")]);
        for micros in [1, 50, 51, 1_000_000, 61_000_000] {
            time.observe(Duration::from_micros(micros));
        }
        let mut page = String::new();
        registry.write(&mut page);
        for line in [
            "t_seconds_bucket{op=\"put\",le=\"0.00005\"} 2",
            "t_seconds_bucket{op=\"put\",le=\"0.0001\"} 3",
            "t_seconds_bucket{op=\"put\",le=\"0.5\"} 3",
            "t_seconds_bucket{op=\"put\",le=\"1\"} 4",
            "t_seconds_bucket{op=\"put\",le=\"60\"} 4",
            "t_seconds_bucket{op=\"put\",le=\"+Inf\"} 5",
            "t_seconds_sum{op=\"put\"} 62.000102000",
            "t_seconds_count{op=\"put\"} 5",
        ] {
            assert!(page.lines().any(|l| l == line), "{line} is not in\n{page}");
        }
        time.observe(Duration::MAX);
        assert_eq!(time.count(), 6);
    }

    #[test]
    fn bucket_labels_match_their_numbers() {
        for (micros, text) in BUCKETS {
            assert_eq!(text.parse::<f64>().unwrap(), micros as f64 / 1e6);
        }
        assert!(BUCKETS.is_sorted());
    }

    #[test]
    fn counts_from_every_thread() {
        let counter = Counter::default();
        let (threads, each) = (LANES + 8, if cfg!(miri) { 10 } else { 10_000 });
        std::thread::scope(|scope| {
            for _ in 0..threads {
                scope.spawn(|| (0..each).for_each(|_| counter.add(1)));
            }
        });
        assert_eq!(counter.get(), threads as u64 * each);
    }
}
