//! Speed of the hashes: `cargo bench -p gio-crypto`.

use gio_crypto::{HmacKey, Md5, Sha256, crc32c, sha256};
use gio_test::bench::run;
use std::hint::black_box;

fn main() {
    println!("SHA-256 uses the {} path", sha256::path());
    for size in [64, 4 << 10, 1 << 20] {
        let data = vec![0x5a; size];
        run(&format!("SHA-256, {size} bytes"), size, || Sha256::digest(black_box(&data)));
        run(&format!("MD5, {size} bytes"), size, || Md5::digest(black_box(&data)));
        run(&format!("CRC-32C, {size} bytes"), size, || crc32c(black_box(&data)));
    }
    let key = HmacKey::new(&[1; 32]);
    let message = b"PUT\n/_gio/v1/blob/00ff10a53c7e9b1d2f4a6c8e0b3d5f71\n1700000000";
    run("HMAC of a request", 0, || key.sign(black_box(message)));
}
