//! Runs `testdata/engine/engine.contract`, the behaviour every engine must
//! have, in Go and in Rust.
//!
//! `erasure.contract` is parsed too. Its runner is among the tests of
//! gio-erasure.

use std::collections::HashMap;
use std::io::{self, Read};

use gio_types::{BlobId, BlobInfo, Error};

use crate::data;

/// An engine as the contract sees it. An asynchronous engine blocks on its
/// calls here.
pub trait Engine {
    /// Stores everything `source` returns.
    ///
    /// # Errors
    ///
    /// Fails if the source does, and then stores nothing.
    fn put(&mut self, id: BlobId, source: &mut dyn Read) -> Result<BlobInfo, Error>;

    /// Reads `len` bytes from `offset`, or fewer at the end of the blob; `None`
    /// reads all of the rest.
    ///
    /// # Errors
    ///
    /// Fails if the blob does not exist or cannot be read.
    fn get(&mut self, id: BlobId, offset: u64, len: Option<u64>) -> Result<Vec<u8>, Error>;

    /// Deletes the blob, if it exists.
    ///
    /// # Errors
    ///
    /// Fails if the disk does.
    fn delete(&mut self, id: BlobId) -> Result<(), Error>;

    /// The blob's size and MD5.
    ///
    /// # Errors
    ///
    /// Fails if the blob does not exist.
    fn stat(&mut self, id: BlobId) -> Result<BlobInfo, Error>;
}

/// One line of a contract.
#[derive(Debug)]
pub struct Step {
    /// The line's number, from 1.
    pub line: usize,
    /// Whether the step must return an error.
    pub fails: bool,
    /// What to do.
    pub op: String,
    /// The blob it is about.
    pub blob: Option<String>,
    options: HashMap<String, String>,
}

impl Step {
    /// The text given for an option.
    #[must_use]
    pub fn text(&self, name: &str) -> Option<&str> {
        self.options.get(name).map(String::as_str)
    }

    /// The number given for an option.
    ///
    /// # Panics
    ///
    /// Panics if it is not a number.
    #[must_use]
    pub fn number(&self, name: &str) -> Option<u64> {
        let text = self.options.get(name)?;
        Some(text.parse().unwrap_or_else(|_| panic!("line {}: {name}={text} is not a number", self.line)))
    }
}

/// A named list of steps that starts with an empty engine.
#[derive(Debug)]
pub struct Case {
    /// The name.
    pub name: String,
    /// The steps.
    pub steps: Vec<Step>,
}

/// Reads a contract file.
///
/// # Panics
///
/// Panics if it is malformed.
#[must_use]
pub fn parse(text: &str) -> Vec<Case> {
    let mut cases: Vec<Case> = Vec::new();
    for (line, content) in (1..).zip(text.lines()) {
        let content = content.trim();
        if content.is_empty() || content.starts_with('#') {
            continue;
        }
        if let Some(name) = content.strip_prefix("case ") {
            cases.push(Case { name: name.to_owned(), steps: Vec::new() });
            continue;
        }
        let (fails, content) = match content.strip_prefix("fails ") {
            Some(rest) => (true, rest),
            None => (false, content),
        };
        let (options, words): (Vec<_>, Vec<_>) = content.split_whitespace().partition(|w| w.contains('='));
        let (op, blob) = match words[..] {
            [op] => (op, None),
            [op, blob] => (op, Some(blob.to_owned())),
            _ => panic!("line {line}: a step is an operation and at most one blob"),
        };
        let options = options.iter().filter_map(|option| option.split_once('='));
        let step = Step {
            line,
            fails,
            op: op.to_owned(),
            blob,
            options: options.map(|(name, value)| (name.to_owned(), value.to_owned())).collect(),
        };
        cases
            .last_mut()
            .unwrap_or_else(|| panic!("line {line}: step before the first case"))
            .steps
            .push(step);
    }
    cases
}

/// Returns some bytes, then an error if there is one.
struct Source<'a> {
    bytes: &'a [u8],
    then: Option<io::ErrorKind>,
}

impl Read for Source<'_> {
    fn read(&mut self, out: &mut [u8]) -> io::Result<usize> {
        match (self.bytes.read(out)?, self.then) {
            (0, Some(kind)) if !out.is_empty() => Err(kind.into()),
            (n, _) => Ok(n),
        }
    }
}

/// Runs the contract every engine meets. `open` makes an empty engine.
///
/// # Panics
///
/// Panics at the first step that does something else than the contract says.
pub fn run<E: Engine>(mut open: impl FnMut() -> E) {
    let cases = parse(&data::text("engine.contract"));
    assert!(!cases.is_empty(), "the contract holds no cases");
    for case in cases {
        let mut engine = open();
        let mut blobs = HashMap::new();
        for step in &case.steps {
            let at = format!("engine.contract:{} ({})", step.line, case.name);
            let name = step.blob.clone().unwrap_or_else(|| panic!("{at}: no blob"));
            let next = BlobId(data::bytes(blobs.len() as u64, 16).try_into().expect("sixteen bytes"));
            let (id, content) = blobs.entry(name).or_insert_with(|| (next, Vec::new()));
            let result = run_step(&mut engine, step, *id, content, &at);
            assert_eq!(result.is_err(), step.fails, "{at}: {} returned {result:?}", step.op);
        }
    }
}

/// Runs one step of `engine.contract`, or one of `erasure.contract` that is
/// about the engine alone. `content` is what the blob was stored with.
///
/// # Errors
///
/// Fails if the engine does.
///
/// # Panics
///
/// Panics if the engine does something else than the step says. `at` is where
/// the step is, for the message.
pub fn run_step(
    engine: &mut impl Engine,
    step: &Step,
    id: BlobId,
    content: &mut Vec<u8>,
    at: &str,
) -> Result<(), Error> {
    let check = |info: BlobInfo| {
        if let Some(len) = step.number("len") {
            assert_eq!(info.size, len, "{at}: size");
        }
        if let Some(md5) = step.options.get("md5") {
            assert_eq!(&data::hex(&info.md5), md5, "{at}: MD5");
        }
    };
    match step.op.as_str() {
        "put" => {
            let bytes =
                data::bytes(step.number("seed").unwrap_or(0), step.number("len").unwrap_or(0) as usize);
            let mut source = Source { bytes: &bytes, then: None };
            for (option, kind) in
                [("break-at", io::ErrorKind::Other), ("cut-at", io::ErrorKind::UnexpectedEof)]
            {
                if let Some(end) = step.number(option) {
                    source = Source { bytes: &bytes[..end as usize], then: Some(kind) };
                }
            }
            check(engine.put(id, &mut source)?);
            *content = bytes;
        }
        "get" => {
            let (offset, len) = (step.number("off").unwrap_or(0), step.number("n"));
            let got = engine.get(id, offset, len)?;
            let rest = &content[offset as usize..];
            let want = &rest[..rest.len().min(len.unwrap_or(u64::MAX) as usize)];
            // Not assert_eq: it would print megabytes.
            assert!(got == want, "{at}: read {} bytes that are not the {} expected", got.len(), want.len());
        }
        "stat" => check(engine.stat(id)?),
        "delete" => engine.delete(id)?,
        "missing" => {
            assert_eq!(engine.get(id, 0, None), Err(Error::NotFound), "{at}: get");
            assert_eq!(engine.stat(id), Err(Error::NotFound), "{at}: stat");
        }
        other => panic!("{at}: unknown operation {other}"),
    }
    Ok(())
}
