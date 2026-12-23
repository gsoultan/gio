//! Speed of the records: `cargo bench -p gio-codec`.

use gio_codec::{Reader, begin_record, read_record};
use gio_test::bench::run;
use std::hint::black_box;

fn main() {
    let mut out = vec![0; 8192];
    for size in [16, 256, 4096] {
        let value = vec![0x5a; size];
        let mut len = 0;
        run(&format!("write, {size}-byte value"), size, || {
            let mut record = begin_record(&mut out, 1)?;
            record.u64(black_box(7))?;
            record.varint(black_box(1_700_000_000))?;
            record.bytes(black_box(&value))?;
            len = record.finish()?;
            Ok::<_, gio_codec::Full>(())
        });
        run(&format!("read, {size}-byte value"), size, || {
            let (record, _) = read_record(black_box(out.get(..len)?), 8192).ok()?;
            let mut fields = Reader::new(record.payload);
            Some((fields.u64().ok()?, fields.varint().ok()?, fields.bytes(8192).ok()?.len()))
        });
    }
}
