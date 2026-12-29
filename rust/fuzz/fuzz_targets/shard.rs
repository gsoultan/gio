//! Reads arbitrary bytes as a shard file, a file name, a path and a range.
//! What is read must write back to the same bytes, and a footer whose checksum
//! was made right must do no harm whatever it claims.
#![no_main]

use gio_crypto::crc32c;
use gio_format::range::Range;
use gio_format::{FOOTER, Footer, ShardName, Tail, Verifier, range, route};
use libfuzzer_sys::fuzz_target;

fuzz_target!(|data: &[u8]| {
    if let Some(name) = ShardName::parse(data) {
        assert_eq!(name.file_name().as_bytes(), data);
    }
    if let Ok(text) = std::str::from_utf8(data) {
        let _ = route::parse(text);
        if let Range::Part { start, end } = range::parse(Some(text), 1000) {
            assert!(start < end && end <= 1000);
        }
    }
    let Some((body, footer)) = data.split_last_chunk::<FOOTER>() else { return };
    let mut footer = *footer;
    let crc = crc32c(&footer[..60]).to_be_bytes();
    footer[60..].copy_from_slice(&crc);
    let Ok(parsed) = Footer::decode(&footer) else { return };
    let mut tail = Tail::new();
    let mut verifier = Verifier::new(parsed);
    let mut right = true;
    for piece in body.chunks(11).chain([&footer[..]]) {
        tail.push(piece);
        right = right && verifier.push(piece).is_ok();
    }
    if right && verifier.finish().is_ok() {
        assert_eq!(tail.footer(parsed.index), Ok(parsed));
    }
});
