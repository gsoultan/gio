//! Loses arbitrary shards of an arbitrary blob, and the requests of the blob API
//! from arbitrary text. What was lost must come back, and nothing may panic.
#![no_main]

use std::num::NonZeroU8;

use gio_format::range::Range;
use gio_format::{Indexes, range};
use gio_gf::{Coder, Decoder};
use libfuzzer_sys::fuzz_target;

fuzz_target!(|input: (u8, u8, Vec<u8>, &[u8])| {
    let (data, parity, have, content) = input;
    if let Some(found) = Indexes::parse(content) {
        assert!(found.iter().is_sorted());
    }
    if let Ok(text) = std::str::from_utf8(content)
        && let Some(Range::Part { start, end }) = range::parse_strict(Some(text), 1000)
    {
        assert!(start < end && end <= 1000);
    }
    let Some(coder) = NonZeroU8::new(data % 17).and_then(|data| Coder::new(data, parity % 17)) else { return };
    let width = usize::from(coder.data().get());
    let size = content.len() / width;
    let mut shards: Vec<Vec<u8>> = (0..width).map(|n| content[n * size..][..size].to_vec()).collect();
    shards.resize(width + usize::from(coder.parity()), vec![0; size]);
    coder.encode(&mut shards, 0).unwrap();
    let mut decoder = Decoder::new();
    if decoder.prepare(&coder, have.iter().copied()).is_ok() {
        let mut out = vec![0; size];
        for index in 0..coder.data().get() {
            let sources = have.iter().map(|n| &shards[usize::from(*n)][..]);
            decoder.shard(index, sources, &mut out).unwrap();
            assert_eq!(out, shards[usize::from(index)]);
        }
    }
});
