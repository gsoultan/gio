//! What the format costs per request.

use core::num::{NonZeroU8, NonZeroU64};
use std::hint::black_box;

use gio_crypto::{HmacKey, crc32c};
use gio_format::{Footer, ShardName, Verifier, auth, route};
use gio_test::bench::run;

fn main() {
    let footer = Footer {
        data: NonZeroU8::MIN,
        parity: 2,
        index: 1,
        block: NonZeroU64::new(1 << 20).unwrap_or(NonZeroU64::MIN),
        size: 1 << 20,
        md5: [7; 16],
    };
    let bytes = footer.encode();
    run("footer decode", 0, || Footer::decode(black_box(&bytes)));
    let shard = vec![3u8; 1 << 20];
    let file = [&crc32c(&shard).to_be_bytes()[..], &shard, &bytes].concat();
    run("verify a 1 MiB shard", file.len(), || {
        let mut verifier = Verifier::new(black_box(footer));
        file.chunks(64 << 10).try_for_each(|piece| verifier.push(piece))
    });
    let path = "/_gio/v1/shard/d3928f764c3adfbc4bbbb211b0e7430c/2";
    run("route", 0, || route::parse(black_box(path)));
    let name = b"d3928f764c3adfbc4bbbb211b0e7430c.2.3";
    run("file name, both ways", 0, || ShardName::parse(black_box(name)).map(|name| name.path()));
    let key = HmacKey::new(&[5; 44]);
    let signed = auth::sign(&key, "GET", path, 1_700_000_000);
    run("check a signature", 0, || {
        auth::verify(&key, "GET", black_box(path), signed.as_str(), 1_700_000_000)
    });
}
