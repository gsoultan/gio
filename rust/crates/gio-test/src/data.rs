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

/// A blob the Go engine stored, from `testdata/engine/golden`.
#[derive(Clone, Debug)]
pub struct Golden {
    /// What to call it in messages.
    pub name: String,
    /// How many shards hold its data.
    pub data: u8,
    /// How many shards are parity.
    pub parity: u8,
    /// The size of the pieces that were coded.
    pub block: usize,
    /// The bytes that were stored.
    pub content: Vec<u8>,
    /// Their MD5, in hex.
    pub md5: String,
    /// The SHA-256 of each shard file, in hex.
    pub hashes: Vec<String>,
    /// The shard files, except of large blobs.
    pub shards: Vec<Vec<u8>>,
}

/// Every blob in `testdata/engine/golden`.
///
/// # Panics
///
/// Panics if the files cannot be read or understood.
#[must_use]
pub fn golden() -> Vec<Golden> {
    let index = text("golden/index.txt");
    let mut blobs: Vec<Golden> = Vec::new();
    let mut file = Vec::new();
    for line in index.lines() {
        let words: Vec<_> = line.split_whitespace().collect();
        let option = |key: &str| {
            let found = words.iter().filter_map(|word| word.split_once('=')).find(|(k, _)| *k == key);
            found.unwrap_or_else(|| panic!("no {key} in {line:?}")).1
        };
        let number = |key: &str| option(key).parse::<usize>().unwrap();
        match words.first() {
            Some(&"blob") => {
                file = match option("file") {
                    "-" => Vec::new(),
                    name => std::fs::read(path(&format!("golden/{name}"))).unwrap(),
                };
                blobs.push(Golden {
                    name: words[1].to_owned(),
                    data: number("data") as u8,
                    parity: number("parity") as u8,
                    block: number("block"),
                    content: bytes(number("seed") as u64, number("len")),
                    md5: option("md5").to_owned(),
                    hashes: Vec::new(),
                    shards: Vec::new(),
                });
            }
            Some(&"shard") => {
                let blob = blobs.last_mut().unwrap();
                blob.hashes.push(option("sha256").to_owned());
                if !file.is_empty() {
                    blob.shards.push(file.drain(..number("size")).collect());
                }
            }
            _ => {}
        }
    }
    assert!(!blobs.is_empty(), "no golden blobs");
    blobs
}
