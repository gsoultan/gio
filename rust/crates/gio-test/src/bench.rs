//! Timing small pieces of code.
//!
//! Each measurement runs in batches of about a millisecond. The fastest batch
//! is reported, because everything else on the machine can only slow one down.

use std::hint::black_box;
use std::time::{Duration, Instant};

/// Runs `work` and prints its speed. `bytes` is how much one call processes;
/// with zero only the time is printed. Returns nanoseconds per call.
pub fn run<T>(name: &str, bytes: usize, mut work: impl FnMut() -> T) -> f64 {
    let mut batch = |calls: u64| {
        let start = Instant::now();
        for _ in 0..calls {
            black_box(work());
        }
        start.elapsed()
    };
    let mut calls = 1;
    while batch(calls) < Duration::from_millis(1) {
        calls *= 2;
    }
    let started = Instant::now();
    let mut best = Duration::MAX;
    while started.elapsed() < Duration::from_millis(300) {
        best = best.min(batch(calls));
    }
    let nanos = best.as_nanos() as f64 / calls as f64;
    if bytes == 0 {
        println!("{name:<36} {nanos:>12.1} ns");
    } else {
        println!("{name:<36} {nanos:>12.1} ns {:>9.2} GB/s", bytes as f64 / nanos);
    }
    nanos
}
