//! Coding against the shards that the Go engine wrote, and random layouts
//! against themselves.
#![allow(clippy::unwrap_used, clippy::indexing_slicing, clippy::arithmetic_side_effects)]

use std::num::NonZeroU8;

use gio_format::FOOTER;
use gio_gf::{Coder, Decoder, Mismatch};
use gio_test::data::golden;
use gio_test::prop::check;

fn coder(data: u8, parity: u8) -> Coder {
    Coder::new(NonZeroU8::new(data).unwrap(), parity).unwrap()
}

/// Calls `each` with every way to pick `count` of the numbers below `of`.
fn choices(of: u8, count: usize, picked: &mut Vec<u8>, each: &mut impl FnMut(&[u8])) {
    if picked.len() == count {
        return each(picked);
    }
    for next in picked.last().map_or(0, |last| last + 1)..of {
        picked.push(next);
        choices(of, count, picked, each);
        picked.pop();
    }
}

/// The blocks of a shard file, without their checksums.
fn blocks(file: &[u8], block: usize, data: u8) -> impl Iterator<Item = &[u8]> {
    let body = &file[..file.len() - FOOTER];
    body.chunks(4 + block.div_ceil(data.into())).map(|chunk| &chunk[4..])
}

/// The Go engine's parity, and its data from what is left when any shards that
/// may be lost are.
#[test]
#[cfg_attr(miri, ignore = "takes hours there; any_layout_survives_any_loss runs the same code")]
fn golden_blobs_are_rebuilt_from_any_shards() {
    let (mut rebuilt, mut decoder) = (0, Decoder::new());
    for blob in golden().iter().filter(|blob| !blob.shards.is_empty() && blob.data > 1) {
        let (data, total) = (usize::from(blob.data), blob.data + blob.parity);
        let coder = coder(blob.data, blob.parity);
        for (n, content) in blob.content.chunks(blob.block).enumerate() {
            let want: Vec<Vec<u8>> = blob
                .shards
                .iter()
                .map(|file| blocks(file, blob.block, blob.data).nth(n).unwrap().to_vec())
                .collect();
            let mut padded = content.to_vec();
            padded.resize(want[0].len() * data, 0);
            assert!(want[..data].concat() == padded, "{}", blob.name);

            let mut made = want.clone();
            made[data..].iter_mut().for_each(|shard| shard.fill(0xee));
            coder.encode(&mut made, 0).unwrap();
            assert!(made == want, "{}: parity of block {n}", blob.name);

            choices(total, data, &mut Vec::new(), &mut |have| {
                decoder.prepare(&coder, have.iter().copied()).unwrap();
                for index in 0..blob.data {
                    let sources = have.iter().map(|from| &want[usize::from(*from)][..]);
                    let mut out = vec![0; want[0].len()];
                    decoder.shard(index, sources, &mut out).unwrap();
                    assert!(out == want[usize::from(index)], "{}: shard {index} from {have:?}", blob.name);
                    rebuilt += 1;
                }
            });
        }
    }
    assert!(rebuilt > 1000, "{rebuilt}");
}

#[test]
fn any_layout_survives_any_loss() {
    check("layouts", if cfg!(miri) { 100 } else { 300 }, |g| {
        let most = *g.pick(&[15, 15, 15, 199]);
        let data = 1 + g.size(most);
        let parity = g.size((256 - data).min(16));
        let (coder, len, skip) = (coder(data as u8, parity as u8), g.size(300), g.below(9));
        let mut shards: Vec<Vec<u8>> =
            (0..data + parity).map(|_| (0..skip + len).map(|_| g.below(256) as u8).collect()).collect();
        let before = shards.clone();
        coder.encode(&mut shards, skip).unwrap();
        for (n, (after, before)) in shards.iter().zip(&before).enumerate() {
            let kept = if n < data { skip + len } else { skip };
            assert_eq!(after[..kept], before[..kept]);
        }
        // Any order, and any part of the shards.
        let mut have: Vec<u8> = (0..data + parity).map(|n| n as u8).collect();
        for n in 0..have.len() {
            let other = g.below(have.len());
            have.swap(n, other);
        }
        have.truncate(data);
        let mut decoder = Decoder::new();
        decoder.prepare(&coder, have.iter().copied()).unwrap();
        let start = skip + g.size(len);
        let index = g.below(data);
        let mut out = vec![0; skip + len - start];
        let sources = have.iter().map(|from| &shards[usize::from(*from)][start..]);
        decoder.shard(index as u8, sources, &mut out).unwrap();
        assert_eq!(out, shards[index][start..]);
        // And any parity shard from those with the data.
        if parity > 0 {
            let n = g.below(parity);
            let sources = shards[..data].iter().map(|shard| &shard[start..]);
            coder.parity_shard(n as u8, sources, &mut out).unwrap();
            assert_eq!(out, shards[data + n][start..]);
        }
    });
}

#[test]
fn what_does_not_fit_is_refused() {
    let one = NonZeroU8::MIN;
    assert!(Coder::new(one, 255).is_some());
    // Inverting a matrix of 255 rows takes Miri more than an hour.
    if !cfg!(miri) {
        assert!(Coder::new(NonZeroU8::MAX, 1).is_some());
    }
    assert!(Coder::new(NonZeroU8::MAX, 2).is_none());

    let coder = coder(2, 1);
    assert_eq!(coder.encode(&mut [[0; 4]; 2], 0), Err(Mismatch));
    assert_eq!(coder.encode(&mut [[0; 4]; 4], 0), Err(Mismatch));
    assert_eq!(coder.encode(&mut [vec![0; 4], vec![0; 3], vec![0; 4]], 0), Err(Mismatch));
    assert_eq!(coder.encode(&mut [vec![0; 4], vec![0; 4], vec![0; 3]], 0), Err(Mismatch));
    assert_eq!(coder.encode(&mut [[0; 4]; 3], 9), Ok(()));

    let mut decoder = Decoder::new();
    let source = [0; 4];
    let sources = || [&source[..]; 2].into_iter();
    assert_eq!(coder.parity_shard(0, sources(), &mut [0; 4]), Ok(()));
    assert_eq!(coder.parity_shard(1, sources(), &mut [0; 4]), Err(Mismatch));
    assert_eq!(coder.parity_shard(0, sources(), &mut [0; 5]), Err(Mismatch));
    assert_eq!(coder.parity_shard(0, sources().take(1), &mut [0; 4]), Err(Mismatch));
    assert_eq!(decoder.shard(0, sources(), &mut [0; 4]), Err(Mismatch));
    for bad in [&[0][..], &[0, 0], &[0, 1, 2], &[0, 3], &[]] {
        assert_eq!(decoder.prepare(&coder, bad.iter().copied()), Err(Mismatch), "{bad:?}");
        assert_eq!(decoder.shard(0, sources(), &mut [0; 4]), Err(Mismatch));
    }
    decoder.prepare(&coder, [2, 1].into_iter()).unwrap();
    assert_eq!(decoder.shard(2, sources(), &mut [0; 4]), Err(Mismatch));
    assert_eq!(decoder.shard(0, sources(), &mut [0; 5]), Err(Mismatch));
    assert_eq!(decoder.shard(0, sources(), &mut [0; 4]), Ok(()));
}
