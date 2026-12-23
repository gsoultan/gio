//! What runs for every request does not allocate.

use std::time::Duration;

use gio_obs::log::{Level, Logger};
use gio_obs::metrics::Registry;
use gio_test::alloc::{Counting, count};

#[global_allocator]
static ALLOC: Counting = Counting;

#[test]
fn counting_and_logging() {
    let mut registry = Registry::new();
    let counter = registry.counter("a_total", "A.", &[]);
    let gauge = registry.gauge("b", "B.", &[]);
    let histogram = registry.histogram("c_seconds", "C.", &[]);
    let log = Logger::new(Level::Debug, |line| assert!(line.ends_with(b"\n")));
    let (allocations, ()) = count(|| {
        counter.add(1);
        gauge.add(1);
        histogram.observe(Duration::from_millis(3));
        log.debug("request").field("path", "/bucket/a key").field("status", 200).field("bytes", u64::MAX);
    });
    assert_eq!(allocations, 0);
}

#[test]
fn a_second_scrape() {
    let mut registry = Registry::new();
    for op in ["get", "put", "delete"] {
        registry.counter("ops_total", "Ops.", &[("op", op)]).add(5);
        registry.histogram("op_seconds", "Time.", &[("op", op)]).observe(Duration::from_millis(3));
    }
    let mut page = String::new();
    registry.write(&mut page);
    page.clear();
    let (allocations, ()) = count(|| registry.write(&mut page));
    assert_eq!(allocations, 0);
}
