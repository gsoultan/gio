//! Log lines of `key=value` pairs, like the Go server writes.
//!
//! ```
//! use gio_obs::log::{Level, Logger};
//!
//! let log = Logger::stderr(Level::Info);
//! log.info("shard stored").field("blob", "00ff").field("bytes", 4096);
//! // time=2026-12-23T17:32:35.120Z level=INFO msg="shard stored" blob=00ff bytes=4096
//! ```
//!
//! A line is written when its last field is added and the statement ends. It is
//! built in a fixed buffer and written with one call, so lines of different
//! threads do not mix. Anything that could break out of a value, such as a line
//! break in a file name a client chose, is escaped.

use std::fmt::{self, Display, Write as _};
use std::io::{self, Write as _};
use std::time::{Duration, SystemTime, UNIX_EPOCH};

/// The longest line, in bytes. A longer one is cut and ends in `...`.
pub const MAX_LINE: usize = 2048;

const CUT: &[u8] = b"...\n";

/// How much a line matters.
#[derive(Clone, Copy, Debug, PartialEq, Eq, PartialOrd, Ord)]
pub enum Level {
    /// Every request.
    Debug,
    /// Starts, stops and other milestones.
    Info,
    /// Something failed and was handled.
    Warn,
    /// Something failed and an operator should look.
    Error,
}

impl Level {
    const fn name(self) -> &'static str {
        match self {
            Self::Debug => "DEBUG",
            Self::Info => "INFO",
            Self::Warn => "WARN",
            Self::Error => "ERROR",
        }
    }
}

/// Where lines go, and which.
#[derive(Clone, Copy, Debug)]
pub struct Logger {
    level: Level,
    write: Sink,
}

type Sink = fn(&[u8]);

impl Logger {
    /// Writes lines of at least `level` to standard error. A line that cannot
    /// be written is lost.
    #[must_use]
    pub fn stderr(level: Level) -> Self {
        Self::new(level, |line| {
            let _ = io::stderr().lock().write_all(line);
        })
    }

    /// Passes lines of at least `level` to `write`, each with its line break.
    #[must_use]
    pub fn new(level: Level, write: Sink) -> Self {
        Self { level, write }
    }

    /// Starts a line.
    #[must_use = "the line is written when it is dropped"]
    pub fn line(&self, level: Level, message: &str) -> Line {
        if level < self.level {
            return Line(None);
        }
        let mut text = Text { bytes: [0; MAX_LINE], len: 0, cut: false };
        let now = SystemTime::now().duration_since(UNIX_EPOCH).unwrap_or(Duration::ZERO);
        // Text cuts what does not fit and never fails.
        let _ = write!(text, "time={} level={}", Utc(now), level.name());
        Line(Some((text, self.write))).field("msg", message)
    }

    /// Starts a line about a request.
    pub fn debug(&self, message: &str) -> Line {
        self.line(Level::Debug, message)
    }

    /// Starts a line about a milestone.
    pub fn info(&self, message: &str) -> Line {
        self.line(Level::Info, message)
    }

    /// Starts a line about a failure that was handled.
    pub fn warn(&self, message: &str) -> Line {
        self.line(Level::Warn, message)
    }

    /// Starts a line about a failure an operator should look at.
    pub fn error(&self, message: &str) -> Line {
        self.line(Level::Error, message)
    }
}

/// A line being built. Dropping it writes it.
pub struct Line(Option<(Text, Sink)>);

impl Line {
    /// Adds a pair. `key` must be a plain word. Never pass a secret.
    pub fn field(mut self, key: &str, value: impl Display) -> Self {
        if let Some((text, _)) = &mut self.0 {
            let _ = write!(text, " {key}=");
            // Quotes are needed only if a character is, and that is known only
            // once the value is written. So write it plain, and again if so.
            let start = text.len;
            let mut plain = Plain { text, ok: true, empty: true };
            let _ = write!(plain, "{value}");
            if !plain.ok || plain.empty {
                if !text.cut {
                    text.len = start;
                }
                let _ = text.write_char('"');
                let _ = write!(Quoted(text), "{value}");
                let _ = text.write_char('"');
            }
        }
        self
    }
}

impl Drop for Line {
    fn drop(&mut self) {
        if let Some((text, write)) = &mut self.0 {
            write(text.finish());
        }
    }
}

struct Text {
    bytes: [u8; MAX_LINE],
    len: usize,
    cut: bool,
}

impl Text {
    fn finish(&mut self) -> &[u8] {
        let end: &[u8] = if self.cut { CUT } else { b"\n" };
        for (to, from) in self.bytes.iter_mut().skip(self.len).zip(end) {
            *to = *from;
        }
        self.bytes.get(..self.len.saturating_add(end.len())).unwrap_or(&self.bytes)
    }
}

impl fmt::Write for Text {
    fn write_str(&mut self, text: &str) -> fmt::Result {
        if self.cut {
            return Ok(());
        }
        let room = MAX_LINE.saturating_sub(CUT.len()).saturating_sub(self.len);
        let mut take = text.len();
        if take > room {
            self.cut = true;
            take = (0..=room).rev().find(|end| text.is_char_boundary(*end)).unwrap_or(0);
        }
        for (to, from) in self.bytes.iter_mut().skip(self.len).zip(text.as_bytes().iter().take(take)) {
            *to = *from;
        }
        self.len = self.len.saturating_add(take);
        Ok(())
    }
}

/// Writes text through until a character needs quotes.
struct Plain<'a> {
    text: &'a mut Text,
    ok: bool,
    empty: bool,
}

impl fmt::Write for Plain<'_> {
    fn write_str(&mut self, text: &str) -> fmt::Result {
        self.empty &= text.is_empty();
        self.ok &= text.chars().all(|c| c > ' ' && c != '"' && c != '=' && c != '\\' && !special(c));
        if self.ok { self.text.write_str(text) } else { Err(fmt::Error) }
    }
}

/// Characters that move the cursor, hide text or are not text.
fn special(c: char) -> bool {
    c.is_control()
        || matches!(c, '\u{200b}'..='\u{200f}' | '\u{2028}'..='\u{202e}' | '\u{2060}'..='\u{206f}' | '\u{feff}')
}

/// Escapes what must not appear between quotes.
struct Quoted<'a>(&'a mut Text);

impl fmt::Write for Quoted<'_> {
    fn write_str(&mut self, text: &str) -> fmt::Result {
        for c in text.chars() {
            match c {
                '"' => self.0.write_str("\\\"")?,
                '\\' => self.0.write_str("\\\\")?,
                '\n' => self.0.write_str("\\n")?,
                '\r' => self.0.write_str("\\r")?,
                '\t' => self.0.write_str("\\t")?,
                c if special(c) => write!(self.0, "\\u{{{:x}}}", u32::from(c))?,
                c => self.0.write_char(c)?,
            }
        }
        Ok(())
    }
}

/// Time since 1970 as `2026-12-23T17:32:35.120Z`.
struct Utc(Duration);

impl Display for Utc {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        let seconds = self.0.as_secs();
        let (year, month, day) = date(seconds / 86_400);
        let (hour, minute, second) = (seconds / 3600 % 24, seconds / 60 % 60, seconds % 60);
        let millis = self.0.subsec_millis();
        write!(f, "{year:04}-{month:02}-{day:02}T{hour:02}:{minute:02}:{second:02}.{millis:03}Z")
    }
}

/// The date `days` after 1970-01-01, in the Gregorian calendar. Counting years
/// from March puts the leap day last, which leaves no special cases (Howard
/// Hinnant's `civil_from_days`).
// `Duration` holds at most 2^64 seconds, so none of these numbers comes near
// the limits of u64, and no divisor is zero.
#[allow(clippy::arithmetic_side_effects)]
const fn date(days: u64) -> (u64, u64, u64) {
    let days = days + 719_468; // since 0000-03-01
    let (era, day) = (days / 146_097, days % 146_097);
    let year = (day - day / 1460 + day / 36_524 - day / 146_096) / 365;
    let day = day - (365 * year + year / 4 - year / 100);
    let month = (5 * day + 2) / 153; // 0 is March
    let first = (153 * month + 2) / 5;
    let (month, next) = if month < 10 { (month + 3, 0) } else { (month - 9, 1) };
    (era * 400 + year + next, month, day - first + 1)
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::cell::RefCell;

    thread_local! {
        static LINES: RefCell<Vec<String>> = const { RefCell::new(Vec::new()) };
    }

    /// The line `write` logs, without its time.
    fn logged(write: impl Fn(&Logger)) -> String {
        write(&Logger::new(Level::Info, |line| {
            let line = String::from_utf8(line.to_vec()).unwrap();
            LINES.with_borrow_mut(|lines| lines.push(line));
        }));
        LINES.with_borrow_mut(|lines| {
            assert!(lines.len() <= 1);
            lines.pop().map_or(String::new(), |line| line.split_once(' ').unwrap().1.to_owned())
        })
    }

    #[test]
    fn fields() {
        let line = logged(|log| {
            log.info("shard stored").field("blob", "00ff").field("bytes", 4096).field("name", "a b");
        });
        assert_eq!(line, "level=INFO msg=\"shard stored\" blob=00ff bytes=4096 name=\"a b\"\n");
        assert_eq!(logged(|log| drop(log.error("x").field("empty", ""))), "level=ERROR msg=x empty=\"\"\n");
        assert_eq!(logged(|log| drop(log.debug("hidden"))), "");
    }

    #[test]
    fn a_value_cannot_forge_a_line() {
        let line = logged(|log| {
            log.warn("bad key").field("key", "a\nlevel=ERROR msg=\"x\" \\ \u{1b}[2J \u{202e}é");
        });
        let want = r#"level=WARN msg="bad key" key="a\nlevel=ERROR msg=\"x\" \\ \u{1b}[2J \u{202e}é""#;
        assert_eq!(line, format!("{want}\n"));
    }

    #[test]
    fn long_lines_are_cut() {
        for text in ["x".repeat(5000), "é".repeat(5000), "\n".repeat(5000), format!("{} y", "x".repeat(5000))]
        {
            let mut full = String::new();
            let line = logged(|log| drop(log.info("m").field("v", &text).field("after", 1)));
            full.push_str(&line);
            assert!(full.ends_with("...\n"), "{full}");
            assert!(full.len() <= MAX_LINE);
            assert_eq!(full.matches('\n').count(), 1);
        }
    }

    #[test]
    fn dates() {
        let text = |seconds, millis: u32| Utc(Duration::new(seconds, millis * 1_000_000)).to_string();
        assert_eq!(text(0, 0), "1970-01-01T00:00:00.000Z");
        assert_eq!(text(951_782_399, 999), "2000-02-28T23:59:59.999Z");
        assert_eq!(text(951_782_400, 0), "2000-02-29T00:00:00.000Z");
        assert_eq!(text(1_798_047_155, 120), "2026-12-23T17:32:35.120Z");
        assert_eq!(text(4_107_542_400, 0), "2100-03-01T00:00:00.000Z");
        // Every day for 800 years follows the one before.
        let mut last = date(0);
        for days in 1..if cfg!(miri) { 800 } else { 292_194 } {
            let next = date(days);
            let (year, month, day) = last;
            assert!(
                next == (year, month, day + 1)
                    || (next == (year, month + 1, 1) && day >= 28)
                    || (next == (year + 1, 1, 1) && (month, day) == (12, 31)),
                "{last:?} then {next:?}"
            );
            last = next;
        }
    }
}
