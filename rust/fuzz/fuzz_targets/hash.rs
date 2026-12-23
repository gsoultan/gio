//! Hashing in pieces gives the same as hashing at once.
#![no_main]

use gio_crypto::{HmacKey, Md5, Sha256};
use libfuzzer_sys::fuzz_target;

fuzz_target!(|input: (Vec<u8>, u16, u16)| {
    let (data, a, b) = input;
    let a = a as usize % (data.len() + 1);
    let b = a + b as usize % (data.len() - a + 1);
    let (mut sha, mut md5) = (Sha256::new(), Md5::new());
    let key = HmacKey::new(&data[..a]);
    let mut mac = key.start();
    for piece in [&data[..a], &data[a..b], &data[b..]] {
        sha.update(piece);
        md5.update(piece);
        mac.update(piece);
    }
    assert_eq!(sha.finish(), Sha256::digest(&data));
    assert_eq!(md5.finish(), Md5::digest(&data));
    assert_eq!(mac.finish(), key.sign(&data));
});
