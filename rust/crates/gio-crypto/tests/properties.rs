//! Properties of the hashes, and that none of them allocates.

use gio_crypto::{HmacKey, Md5, Sha256, crc32c, crc32c_append};
use gio_test::alloc::{Counting, count};
use gio_test::prop::check;

#[global_allocator]
static ALLOC: Counting = Counting;

#[test]
fn pieces_hash_like_the_whole() {
    check("pieces", 500, |g| {
        let data = g.bytes(1000);
        let (mut sha, mut md5, mut crc) = (Sha256::new(), Md5::new(), 0);
        let key = HmacKey::new(&g.bytes(100));
        let mut mac = key.start();
        for piece in g.split(&data) {
            sha.update(piece);
            md5.update(piece);
            mac.update(piece);
            crc = crc32c_append(crc, piece);
        }
        assert_eq!(sha.finish(), Sha256::digest(&data));
        assert_eq!(md5.finish(), Md5::digest(&data));
        assert_eq!(mac.finish(), key.sign(&data));
        assert_eq!(crc, crc32c(&data));
    });
}

/// RFC 2104, written out.
#[test]
fn hmac_is_two_hashes() {
    check("hmac", 300, |g| {
        let (key, message) = (g.bytes(200), g.bytes(300));
        let mut block = if key.len() > 64 { Sha256::digest(&key).to_vec() } else { key.clone() };
        block.resize(64, 0);
        let pad = |byte: u8| block.iter().map(|k| k ^ byte).collect::<Vec<u8>>();
        let inner = Sha256::digest(&[pad(0x36), message.clone()].concat());
        let outer = Sha256::digest(&[pad(0x5c), inner.to_vec()].concat());
        assert_eq!(HmacKey::new(&key).sign(&message), outer);
    });
}

#[test]
fn nothing_allocates() {
    let data = vec![7; if cfg!(miri) { 200 } else { 100_000 }];
    let (allocations, _) = count(|| {
        let key = HmacKey::new(&data);
        (Sha256::digest(&data), Md5::digest(&data), crc32c(&data), key.sign(&data))
    });
    assert_eq!(allocations, 0);
}
