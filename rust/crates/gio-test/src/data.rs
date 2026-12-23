//! Reproducible bytes and the files under `testdata/engine`.

use std::path::PathBuf;

/// SplitMix64, the generator `testdata/engine/README.md` describes.
#[derive(Clone, Debug)]
pub struct SplitMix(pub u64);

impl SplitMix {
    /// The next 64 random bits.
    pub fn next_u64(&mut self) -> u64 {
        self.0 = self.0.wrapping_add(0x9E37_79B9_7F4A_7C15);
        let z = self.0;
        let z = (z ^ (z >> 30)).wrapping_mul(0xBF58_476D_1CE4_E5B9);
        let z = (z ^ (z >> 27)).wrapping_mul(0x94D0_49BB_1331_11EB);
        z ^ (z >> 31)
    }
}

/// The bytes the test data calls `seed=S len=N`.
#[must_use]
pub fn bytes(seed: u64, len: usize) -> Vec<u8> {
    let mut random = SplitMix(seed);
    let mut out = Vec::with_capacity(len + 8);
    while out.len() < len {
        out.extend_from_slice(&random.next_u64().to_le_bytes());
    }
    out.truncate(len);
    out
}

/// The path of a file under `testdata/engine`.
#[must_use]
pub fn path(name: &str) -> PathBuf {
    [env!("CARGO_MANIFEST_DIR"), "../../../testdata/engine", name].iter().collect()
}

/// A text file under `testdata/engine`.
///
/// # Panics
///
/// Panics if it cannot be read.
#[must_use]
pub fn text(name: &str) -> String {
    let path = path(name);
    std::fs::read_to_string(&path).unwrap_or_else(|err| panic!("{}: {err}", path.display()))
}

/// The lines of a vector file, split into words, without its comments.
///
/// # Panics
///
/// Panics if it cannot be read or holds no lines.
#[must_use]
pub fn vectors(name: &str) -> Vec<Vec<String>> {
    let lines: Vec<Vec<String>> = text(&format!("vectors/{name}"))
        .lines()
        .filter(|line| !line.starts_with('#') && !line.is_empty())
        .map(|line| line.split_whitespace().map(str::to_owned).collect())
        .collect();
    assert!(!lines.is_empty(), "{name} holds no vectors");
    lines
}

/// Bytes as lower-case hex.
#[must_use]
pub fn hex(bytes: &[u8]) -> String {
    bytes.iter().map(|byte| format!("{byte:02x}")).collect()
}
