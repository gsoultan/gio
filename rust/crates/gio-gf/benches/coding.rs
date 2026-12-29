//! Speed of the coder: `cargo bench -p gio-gf`.
#![allow(clippy::unwrap_used, clippy::arithmetic_side_effects, clippy::indexing_slicing)]

use std::num::NonZeroU8;

use gio_gf::{Coder, Decoder, path};
use gio_test::bench::run;
use gio_test::data::bytes;

fn main() {
    println!("using {}", path());
    for (data, parity) in [(2, 1), (4, 2), (8, 4), (12, 4)] {
        let coder = Coder::new(NonZeroU8::new(data).unwrap(), parity).unwrap();
        for block in [128 << 10, 1 << 20] {
            let len = block / usize::from(data);
            let mut shards: Vec<_> = (0..data + parity).map(|n| bytes(n.into(), len)).collect();
            run(&format!("encode {data}+{parity}, {block} bytes"), block, || {
                coder.encode(&mut shards, 0).unwrap()
            });
            let mut decoder = Decoder::new();
            let mut out = vec![0; len];
            run(&format!("rebuild one of {data}+{parity}, {block} bytes"), block, || {
                decoder.prepare(&coder, 1..=data).unwrap();
                decoder.shard(0, shards[1..=usize::from(data)].iter().map(|s| &s[..]), &mut out).unwrap();
            });
        }
        run(&format!("prepare {data}+{parity}"), 0, || Decoder::new().prepare(&coder, 1..=data));
    }
}
