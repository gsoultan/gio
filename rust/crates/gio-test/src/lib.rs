//! What gio's own tests are written with: reproducible data, property tests,
//! benchmarks, an allocation counter and the engine contract.
//!
//! Only tests and benchmarks may depend on this crate.

pub mod alloc;
pub mod bench;
pub mod contract;
pub mod data;
pub mod prop;
