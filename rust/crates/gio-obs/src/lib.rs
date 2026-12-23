//! What gio shows its operators: metrics in the Prometheus text format, log
//! lines, and command-line flags.
//!
//! Counting, timing and logging do not allocate. Registering metrics, reading
//! flags and writing the metrics page do; none of them is on a request's path.

#![forbid(unsafe_code)]

pub mod flags;
pub mod log;
pub mod metrics;
