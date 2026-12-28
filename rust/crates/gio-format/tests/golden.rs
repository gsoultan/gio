//! The files the Go engine wrote, and the same properties for arbitrary
//! shards.

use core::num::{NonZeroU8, NonZeroU64};

use gio_crypto::{HmacKey, Sha256, crc32c};
use gio_format::{Corrupt, FOOTER, Footer, Tail, Verifier, auth};
use gio_test::data::{hex, path, text, vectors};
use gio_test::prop::{Gen, check};
use gio_types::hex::decode;

#[test]
fn footers_match_go() {
    for line in vectors("footer.txt") {
        let n = |at: usize| line[at].parse::<u64>().unwrap();
        let footer = Footer {
            data: NonZeroU8::new(n(0) as u8).unwrap(),
            parity: n(1) as u8,
            index: n(2) as u8,
            block: NonZeroU64::new(n(3)).unwrap(),
            size: n(4),
            md5: decode(line[5].as_bytes()).unwrap(),
        };
        assert_eq!(footer.file_size(), Some(n(6)));
        assert_eq!(hex(&footer.encode()), line[7]);
        assert_eq!(Footer::decode(&footer.encode()), Ok(footer));
    }
}

#[test]
fn signatures_match_go() {
    for line in vectors("auth.txt") {
        let [secret, method, path, time, header] = &line[..] else { panic!("{line:?}") };
        let key = HmacKey::new(secret.as_bytes());
        let time = time.parse().unwrap();
        assert_eq!(auth::sign(&key, method, path, time).as_str(), header);
        assert!(auth::verify(&key, method, path, header, time));
    }
}

fn verify(file: &[u8], index: u8, pieces: &[&[u8]]) -> Result<Footer, Corrupt> {
    let mut tail = Tail::new();
    pieces.iter().for_each(|piece| tail.push(piece));
    assert_eq!(tail.file_size(), file.len() as u64);
    let footer = tail.footer(index)?;
    let mut verifier = Verifier::new(footer);
    for piece in pieces {
        verifier.push(piece)?;
    }
    verifier.finish()?;
    Ok(footer)
}

/// Every shard file the Go engine wrote passes, in one piece or in many.
#[test]
fn golden_shards_pass() {
    let index = text("golden/index.txt");
    let mut shards = 0;
    let (mut file, mut blob) = (Vec::new(), Vec::<(String, String)>::new());
    for line in index.lines() {
        let words: Vec<_> = line.split_whitespace().collect();
        let options =
            words.iter().filter_map(|w| w.split_once('=')).map(|(k, v)| (k.to_owned(), v.to_owned()));
        match words.first() {
            Some(&"blob") => {
                blob = options.collect();
                let name = &blob.iter().find(|(k, _)| k == "file").unwrap().1;
                // Of large blobs only the hashes are kept.
                file = if name == "-" {
                    Vec::new()
                } else {
                    std::fs::read(path(&format!("golden/{name}"))).unwrap()
                };
            }
            Some(&"shard") if !file.is_empty() => {
                let options: Vec<_> = options.collect();
                let size: usize = options[0].1.parse().unwrap();
                let shard: Vec<u8> = file.drain(..size).collect();
                assert_eq!(hex(&Sha256::digest(&shard)), options[1].1);
                let number = words[1].parse().unwrap();
                let footer = verify(&shard, number, &[&shard]).unwrap();
                assert_eq!(verify(&shard, number, &shard.chunks(7).collect::<Vec<_>>()), Ok(footer));
                let want = |key: &str| blob.iter().find(|(k, _)| k == key).unwrap().1.clone();
                assert_eq!(footer.data.to_string(), want("data"));
                assert_eq!(footer.parity.to_string(), want("parity"));
                assert_eq!(footer.block.to_string(), want("block"));
                assert_eq!(footer.size.to_string(), want("len"));
                assert_eq!(hex(&footer.md5), want("md5"));
                assert_eq!(footer.encode()[..], shard[shard.len() - FOOTER..]);
                shards += 1;
            }
            _ => {}
        }
    }
    assert!(shards > 50, "only {shards} golden shards");
}

/// A shard file with random contents.
#[allow(clippy::unwrap_used, clippy::arithmetic_side_effects)]
fn shard(g: &mut Gen) -> (Footer, Vec<u8>) {
    let footer = Footer {
        data: NonZeroU8::new(1 + g.below(20) as u8).unwrap(),
        parity: g.below(8) as u8,
        index: 0,
        block: NonZeroU64::new(1 + g.size(3000) as u64).unwrap(),
        size: g.size(5000) as u64,
        md5: [g.below(256) as u8; 16],
    };
    let footer = Footer { index: g.below(footer.shards().into()) as u8, ..footer };
    let mut file = Vec::new();
    for block in 0..footer.blocks() {
        assert_eq!(footer.chunk_offset(block), Some(file.len() as u64));
        let bytes: Vec<u8> = (0..footer.shard_len(block)).map(|_| g.u64() as u8).collect();
        file.extend_from_slice(&crc32c(&bytes).to_be_bytes());
        file.extend_from_slice(&bytes);
    }
    file.extend_from_slice(&footer.encode());
    assert_eq!(footer.file_size(), Some(file.len() as u64));
    (footer, file)
}

#[test]
fn damage_is_found() {
    check("damage_is_found", 300, |g| {
        let (footer, file) = shard(g);
        assert_eq!(verify(&file, footer.index, &g.split(&file)), Ok(footer));
        assert_eq!(verify(&file, footer.index.wrapping_add(1), &[&file]), Err(Corrupt));
        let mut damaged = file.clone();
        g.damage(&mut damaged);
        if damaged != file {
            assert_eq!(verify(&damaged, footer.index, &g.split(&damaged)), Err(Corrupt));
        }
        // The footer is right and the file ends early, or goes on.
        let mut verifier = Verifier::new(footer);
        let cut = g.below(file.len());
        assert_eq!(verifier.push(&file[..cut]), Ok(()));
        assert_eq!(verifier.finish(), Err(Corrupt));
        verifier.push(&file[cut..]).unwrap();
        verifier.finish().unwrap();
        assert_eq!(verifier.push(b"x"), Err(Corrupt));
    });
}

/// A footer with a right checksum can still claim anything.
#[test]
fn absurd_footers_do_no_harm() {
    check("absurd_footers", 500, |g| {
        let mut bytes = [0; FOOTER];
        for word in bytes.chunks_mut(8) {
            word.copy_from_slice(&g.u64().to_le_bytes());
        }
        bytes[..5].copy_from_slice(b"GIOS\x01");
        if g.below(2) == 0 {
            bytes[8] &= 0x7f;
            bytes[16] &= 0x7f;
        }
        let crc = crc32c(&bytes[..60]).to_be_bytes();
        bytes[60..].copy_from_slice(&crc);
        let Ok(footer) = Footer::decode(&bytes) else { return };
        assert!(u16::from(footer.index) < footer.shards());
        let _ =
            (footer.blocks(), footer.file_size(), footer.chunk_offset(g.u64()), footer.shard_len(g.u64()));
        let mut tail = Tail::new();
        tail.push(&bytes);
        assert_eq!(tail.footer(footer.index).is_ok(), footer.size == 0);
        let mut verifier = Verifier::new(footer);
        let _ = verifier.push(&bytes);
        let _ = verifier.finish();
    });
}
