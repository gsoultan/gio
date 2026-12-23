//! Reads arbitrary bytes as a record and as fields. What is read must write
//! back to the same bytes.
#![no_main]

use gio_codec::{Reader, Writer, begin_record, read_record};
use libfuzzer_sys::fuzz_target;

fuzz_target!(|data: &[u8]| {
    let mut out = vec![0; data.len() + 32];
    if let Ok((record, rest)) = read_record(data, 1 << 16) {
        let mut again = begin_record(&mut out, record.version).unwrap();
        again.raw(record.payload).unwrap();
        let len = again.finish().unwrap();
        assert_eq!(out[..len], data[..data.len() - rest.len()]);
    }
    // The first byte of each step picks the field to read.
    let mut reader = Reader::new(data);
    let mut writer = Writer::new(&mut out);
    while let Ok(kind) = reader.u8() {
        writer.u8(kind).unwrap();
        let written = match kind % 5 {
            0 => reader.u32().map(|v| writer.u32(v)),
            1 => reader.u64().map(|v| writer.u64(v)),
            2 => reader.varint().map(|v| writer.varint(v)),
            3 => reader.bytes(1000).map(|v| writer.bytes(v)),
            _ => reader.raw(kind as usize / 5).map(|v| writer.raw(v)),
        };
        match written {
            Ok(result) => result.unwrap(),
            Err(_) => return,
        }
        assert_eq!(writer.written(), &data[..data.len() - reader.rest().len()]);
    }
});
