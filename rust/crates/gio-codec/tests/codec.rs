//! Round trips, damage, and that nothing allocates.

#![allow(clippy::unwrap_used)] // Tests; the lint only knows #[test] functions.

use gio_codec::{Full, HEADER, Invalid, MAX_VARINT, Reader, RecordError, Writer, begin_record, read_record};
use gio_test::alloc::{Counting, count};
use gio_test::data::hex;
use gio_test::prop::check;

#[global_allocator]
static ALLOC: Counting = Counting;

fn varint(value: u64) -> Vec<u8> {
    let mut out = [0; MAX_VARINT];
    let mut writer = Writer::new(&mut out);
    writer.varint(value).unwrap();
    writer.written().to_vec()
}

#[test]
fn varints_at_every_edge() {
    assert_eq!(varint(0), [0]);
    assert_eq!(varint(127), [0x7f]);
    assert_eq!(varint(128), [0x80, 1]);
    assert_eq!(varint(300), [0xac, 2]);
    assert_eq!(varint(u64::MAX), [255, 255, 255, 255, 255, 255, 255, 255, 255, 1]);
    for bits in 0..64 {
        for value in [1u64 << bits, (1 << bits) - 1] {
            let bytes = varint(value);
            let mut reader = Reader::new(&bytes);
            assert_eq!(reader.varint(), Ok(value));
            assert_eq!(reader.finish(), Ok(()));
        }
    }
}

#[test]
fn varints_have_one_encoding() {
    for bad in [
        &[][..],
        &[0x80],
        &[0x80, 0],                                                    // zero in two bytes
        &[0xff, 0x80, 0],                                              // 127 in three
        &[255, 255, 255, 255, 255, 255, 255, 255, 255, 2],             // 65 bits
        &[255, 255, 255, 255, 255, 255, 255, 255, 255, 0x81, 0],       // eleven bytes
        &[128, 128, 128, 128, 128, 128, 128, 128, 128, 128, 128, 128], // no end
    ] {
        assert_eq!(Reader::new(bad).varint(), Err(Invalid), "{bad:?}");
    }
}

/// The format on disk. If this fails, old data can no longer be read.
#[test]
fn format_is_fixed() {
    let mut out = [0; 64];
    let mut record = begin_record(&mut out, 7).unwrap();
    record.u8(1).unwrap();
    record.u32(2).unwrap();
    record.u64(3).unwrap();
    record.varint(300).unwrap();
    record.bytes(b"key").unwrap();
    let len = record.finish().unwrap();
    assert_eq!(hex(&out[4..len]), "0000001307010000000200000000000000 03ac02036b6579".replace(' ', ""));
    assert_eq!(out[..4], gio_crypto::crc32c(&out[4..len]).to_be_bytes());
}

#[test]
fn a_field_that_does_not_fit_changes_nothing() {
    let mut out = [0; 5];
    let mut writer = Writer::new(&mut out);
    writer.u8(9).unwrap();
    assert_eq!(writer.bytes(b"long"), Err(Full));
    assert_eq!(writer.u64(1), Err(Full));
    assert_eq!(writer.varint(u64::MAX), Err(Full));
    assert_eq!(writer.len(), 1);
    writer.bytes(b"abc").unwrap();
    assert_eq!(writer.u8(0), Err(Full));
    assert_eq!(out, [9, 3, b'a', b'b', b'c']);
    assert!(begin_record(&mut [0; HEADER - 1], 1).is_err());
}

#[derive(Debug, PartialEq)]
enum Field {
    Byte(u8),
    Four(u32),
    Eight(u64),
    Varint(u64),
    Bytes(Vec<u8>),
}

#[test]
fn records_round_trip() {
    check("records", 1000, |g| {
        let fields: Vec<Field> = (0..g.size(12))
            .map(|_| match g.below(5) {
                0 => Field::Byte(g.u64() as u8),
                1 => Field::Four(g.u64() as u32),
                2 => Field::Eight(g.u64()),
                3 => Field::Varint(g.u64()),
                _ => Field::Bytes(g.bytes(300)),
            })
            .collect();
        let mut out = vec![0; 8192];
        let mut record = begin_record(&mut out, g.u64() as u8).unwrap();
        for field in &fields {
            match field {
                Field::Byte(v) => record.u8(*v),
                Field::Four(v) => record.u32(*v),
                Field::Eight(v) => record.u64(*v),
                Field::Varint(v) => record.varint(*v),
                Field::Bytes(v) => record.bytes(v),
            }
            .unwrap();
        }
        let len = record.finish().unwrap();
        let (record, rest) = read_record(&out, 8192).unwrap();
        assert_eq!(rest.len(), out.len() - len);
        let mut reader = Reader::new(record.payload);
        for field in &fields {
            let read = match field {
                Field::Byte(_) => Field::Byte(reader.u8().unwrap()),
                Field::Four(_) => Field::Four(reader.u32().unwrap()),
                Field::Eight(_) => Field::Eight(reader.u64().unwrap()),
                Field::Varint(_) => Field::Varint(reader.varint().unwrap()),
                Field::Bytes(_) => Field::Bytes(reader.bytes(300).unwrap().to_vec()),
            };
            assert_eq!(&read, field);
        }
        assert_eq!(reader.finish(), Ok(()));

        // Cut anywhere, it is incomplete, never wrong.
        let cut = g.below(len);
        assert_eq!(read_record(&out[..cut], 8192), Err(RecordError::Incomplete));
    });
}

/// CRC-32C finds every change of up to three bits, and of any 32 in a row.
#[test]
fn damage_is_found() {
    check("damage", 2000, |g| {
        let payload = g.bytes(200);
        let mut out = vec![0; payload.len() + HEADER];
        let mut record = begin_record(&mut out, 1).unwrap();
        record.raw(&payload).unwrap();
        record.finish().unwrap();
        for _ in 0..=g.below(3) {
            let at = g.below(out.len());
            out[at] ^= 1 << g.below(8);
        }
        if let Ok((record, _)) = read_record(&out, 1000) {
            // The flips undid each other.
            assert_eq!(record.payload, payload);
        }
    });
}

#[test]
fn any_bytes_are_safe_to_read() {
    check("garbage", 3000, |g| {
        let bytes = g.bytes(100);
        let _ = read_record(&bytes, g.size(200));
        let mut reader = Reader::new(&bytes);
        for _ in 0..20 {
            let before = reader.rest().len();
            let result = match g.below(6) {
                0 => reader.u8().map(|_| ()),
                1 => reader.u32().map(|_| ()),
                2 => reader.u64().map(|_| ()),
                3 => reader.varint().map(|_| ()),
                4 => reader.bytes(g.size(100)).map(|_| ()),
                _ => reader.raw(g.u64() as usize).map(|_| ()),
            };
            assert!(reader.rest().len() <= before);
            if result.is_err() {
                break;
            }
        }
    });
}

#[test]
fn a_huge_length_is_refused_at_once() {
    let mut bytes = [0xff; 20];
    assert_eq!(read_record(&bytes, 1 << 20), Err(RecordError::Corrupt));
    bytes[..10].copy_from_slice(&varint(u64::MAX));
    assert_eq!(Reader::new(&bytes).bytes(usize::MAX), Err(Invalid));
}

#[test]
fn nothing_allocates() {
    let mut out = [0; 256];
    let (allocations, sum) = count(|| {
        let mut record = begin_record(&mut out, 1).unwrap();
        record.varint(12345).unwrap();
        record.bytes(b"some/object/key").unwrap();
        record.finish().unwrap();
        let (record, _) = read_record(&out, 200).unwrap();
        let mut reader = Reader::new(record.payload);
        reader.varint().unwrap() + reader.bytes(100).unwrap().len() as u64
    });
    assert_eq!((allocations, sum), (0, 12360));
}
