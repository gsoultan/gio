//! Ids, flags and log values from arbitrary text.
#![no_main]

use gio_obs::flags::Flags;
use gio_obs::log::{Level, Logger, MAX_LINE};
use gio_types::BlobId;
use libfuzzer_sys::fuzz_target;

fuzz_target!(|text: &str| {
    if let Some(id) = BlobId::parse(text.as_bytes()) {
        assert_eq!(id.to_string(), text.to_ascii_lowercase());
    }

    let mut flags = Flags::new("fuzz");
    flags.value("a", "1s", "a time");
    flags.switch("b", "a switch");
    if let Ok(flags) = flags.parse(text.split('\n').map(str::to_owned)) {
        let _ = flags.duration("a");
        let _ = flags.get::<u32>("a");
    }

    let log = Logger::new(Level::Info, |line| {
        let line = std::str::from_utf8(line).unwrap();
        assert!(line.len() <= MAX_LINE);
        // Whatever the value holds, it is one line.
        assert_eq!(line.find(|c: char| c.is_control()), Some(line.len() - 1));
    });
    log.info(text).field("value", text).field("after", 1);
});
