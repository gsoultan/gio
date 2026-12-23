//! The hashes gio needs: SHA-256 and HMAC to sign internal requests, MD5 for
//! S3 ETags, and CRC-32C for stored data.
//!
//! Nothing here allocates or panics. The fastest path the processor has is
//! picked at run time. The only `unsafe` code is the call into a path after
//! checking that the processor has it, and an empty instruction in MD5 that
//! keeps additions in order.

#![deny(unsafe_code)]

mod block;
mod hmac;
mod md5;
mod secret;
pub mod sha256;

pub use bytesum::{crc32c, crc32c_append, crc32c_combine};
pub use hmac::{Hmac, HmacKey};
pub use md5::Md5;
pub use secret::{equal, wipe};
pub use sha256::Sha256;
