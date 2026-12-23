//! Command-line flags, read the way the Go server reads its own: `--name
//! value`, `--name=value`, one dash or two, and `--name` alone for a switch.
//!
//! ```
//! use gio_obs::flags::Flags;
//!
//! # fn main() -> Result<(), gio_obs::flags::FlagError> {
//! let mut flags = Flags::new("gio-node");
//! flags.value("addr", ":9000", "listen address");
//! flags.value("cores", "0", "cores to use; 0 is all");
//! flags.switch("v", "log every request");
//!
//! let args = ["--addr=127.0.0.1:80", "-v"].map(String::from);
//! let flags = flags.parse(args)?;
//! assert_eq!(flags.text("addr"), "127.0.0.1:80");
//! assert_eq!(flags.get::<usize>("cores")?, 0);
//! assert!(flags.is_on("v"));
//! # Ok(())
//! # }
//! ```

use std::fmt::{self, Write};
use std::str::FromStr;
use std::time::Duration;

#[derive(Debug)]
struct Flag {
    name: &'static str,
    value: String,
    help: &'static str,
    switch: bool,
}

/// The flags a command takes.
#[derive(Debug)]
pub struct Flags {
    command: &'static str,
    flags: Vec<Flag>,
}

/// What is wrong with the command line, as a message for its author.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum FlagError {
    /// `--help` was given; the text to print.
    Help(String),
    /// The command line is wrong.
    Usage(String),
}

impl fmt::Display for FlagError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        let (Self::Help(text) | Self::Usage(text)) = self;
        f.write_str(text)
    }
}

impl std::error::Error for FlagError {}

impl Flags {
    /// Starts the list for `command`.
    #[must_use]
    pub fn new(command: &'static str) -> Self {
        Self { command, flags: Vec::new() }
    }

    /// Adds a flag that takes a value.
    pub fn value(&mut self, name: &'static str, default: &str, help: &'static str) {
        self.flags.push(Flag { name, value: default.to_owned(), help, switch: false });
    }

    /// Adds a flag that is off unless given.
    pub fn switch(&mut self, name: &'static str, help: &'static str) {
        self.flags.push(Flag { name, value: "false".to_owned(), help, switch: true });
    }

    /// Reads the arguments, without the program's name.
    ///
    /// # Errors
    ///
    /// Fails if a flag is unknown or has no value, and if anything else than
    /// flags is there.
    pub fn parse(mut self, args: impl IntoIterator<Item = String>) -> Result<Parsed, FlagError> {
        let mut args = args.into_iter();
        while let Some(arg) = args.next() {
            let word =
                arg.strip_prefix("--").or_else(|| arg.strip_prefix('-')).filter(|word| !word.is_empty());
            let Some(word) = word else {
                return Err(FlagError::Usage(format!("unexpected argument {arg:?}")));
            };
            let (name, value) = match word.split_once('=') {
                Some((name, value)) => (name, Some(value.to_owned())),
                None => (word, None),
            };
            let Some(flag) = self.flags.iter_mut().find(|flag| flag.name == name) else {
                return Err(match name {
                    "help" | "h" => FlagError::Help(self.help()),
                    _ => FlagError::Usage(format!("unknown flag --{name}; --help lists them")),
                });
            };
            let value = match value {
                Some(value) if flag.switch && !matches!(value.as_str(), "true" | "false") => {
                    return Err(FlagError::Usage(format!("--{name} is true or false, not {value:?}")));
                }
                Some(value) => value,
                None if flag.switch => "true".to_owned(),
                None => args.next().ok_or_else(|| FlagError::Usage(format!("--{name} needs a value")))?,
            };
            flag.value = value;
        }
        Ok(Parsed { flags: self.flags })
    }

    fn help(&self) -> String {
        let mut out = format!("usage: {} [flags]\n", self.command);
        for Flag { name, value, help, switch } in &self.flags {
            // Writing to a String cannot fail.
            let _ = match (switch, value.as_str()) {
                (true, _) | (false, "") => write!(out, "\n  --{name}\n        {help}"),
                (false, value) => write!(out, "\n  --{name} (default {value})\n        {help}"),
            };
        }
        out.push('\n');
        out
    }
}

/// The values of the flags.
#[derive(Debug)]
pub struct Parsed {
    flags: Vec<Flag>,
}

impl Parsed {
    /// A flag's text. Empty for a flag that was never added.
    #[must_use]
    pub fn text(&self, name: &str) -> &str {
        self.flags.iter().find(|flag| flag.name == name).map_or("", |flag| &flag.value)
    }

    /// Whether a switch is on.
    #[must_use]
    pub fn is_on(&self, name: &str) -> bool {
        self.text(name) == "true"
    }

    /// A flag as a number, an address or anything else that can be read from
    /// text.
    ///
    /// # Errors
    ///
    /// Fails if the text is not one.
    pub fn get<T: FromStr>(&self, name: &str) -> Result<T, FlagError> {
        let text = self.text(name);
        text.parse().map_err(|_| FlagError::Usage(format!("--{name}: {text:?} is not valid")))
    }

    /// A flag as a time, written like in Go: `300ms`, `1.5s`, `1h30m`, or `0`.
    ///
    /// # Errors
    ///
    /// Fails if the text is not a time.
    pub fn duration(&self, name: &str) -> Result<Duration, FlagError> {
        let text = self.text(name);
        duration(text).ok_or_else(|| {
            FlagError::Usage(format!("--{name}: {text:?} is not a time such as 300ms, 10s or 1h30m"))
        })
    }
}

fn duration(mut text: &str) -> Option<Duration> {
    if text == "0" {
        return Some(Duration::ZERO);
    }
    let mut nanos = 0u64;
    if text.is_empty() {
        return None;
    }
    while !text.is_empty() {
        let digits = text.find(|c: char| !c.is_ascii_digit() && c != '.')?;
        let (number, rest) = text.split_at_checked(digits)?;
        let letters = rest.find(|c: char| c.is_ascii_digit() || c == '.').unwrap_or(rest.len());
        let (unit, rest) = rest.split_at_checked(letters)?;
        let unit: u64 = match unit {
            "ns" => 1,
            "us" | "µs" => 1_000,
            "ms" => 1_000_000,
            "s" => 1_000_000_000,
            "m" => 60_000_000_000,
            "h" => 3_600_000_000_000,
            _ => return None,
        };
        let (whole, mut fraction) = number.split_once('.').unwrap_or((number, ""));
        if whole.is_empty() && fraction.is_empty() {
            return None;
        }
        let whole: u64 = if whole.is_empty() { 0 } else { whole.parse().ok()? };
        nanos = nanos.checked_add(whole.checked_mul(unit)?)?;
        let mut place = unit;
        while let Some((digit, rest)) = fraction.split_at_checked(1) {
            place /= 10;
            nanos = nanos.checked_add(digit.parse::<u64>().ok()?.checked_mul(place)?)?;
            fraction = rest;
        }
        text = rest;
    }
    Some(Duration::from_nanos(nanos))
}

#[cfg(test)]
mod tests {
    use super::*;

    fn parse(args: &[&str]) -> Result<Parsed, FlagError> {
        let mut flags = Flags::new("test");
        flags.value("addr", ":9000", "listen address");
        flags.value("wait", "1m", "how long to wait");
        flags.value("file", "", "a file");
        flags.switch("v", "say more");
        flags.parse(args.iter().map(|arg| (*arg).to_owned()))
    }

    #[test]
    fn every_form() {
        let flags = parse(&["--addr", "a", "-wait=2s", "--v", "--file", "--v"]).unwrap();
        assert_eq!((flags.text("addr"), flags.text("wait"), flags.text("file")), ("a", "2s", "--v"));
        assert!(flags.is_on("v"));
        assert_eq!(flags.duration("wait"), Ok(Duration::from_secs(2)));
        let flags = parse(&["-v=false", "--file=a=b"]).unwrap();
        assert_eq!((flags.text("addr"), flags.text("file")), (":9000", "a=b"));
        assert!(!flags.is_on("v"));
        assert!(flags.get::<u16>("addr").is_err());
    }

    #[test]
    fn mistakes() {
        for args in [&["--nope"][..], &["--addr"], &["word"], &["--"], &["-"], &["--v=maybe"], &["--=x"]] {
            assert!(matches!(parse(args), Err(FlagError::Usage(_))), "{args:?}");
        }
        let Err(FlagError::Help(help)) = parse(&["--help"]) else { panic!("no help") };
        assert!(help.contains("--addr (default :9000)\n        listen address"), "{help}");
    }

    #[test]
    fn durations() {
        for (text, nanos) in [
            ("0", 0),
            ("0s", 0),
            ("300ms", 300_000_000),
            ("1.5s", 1_500_000_000),
            (".5s", 500_000_000),
            ("1h30m", 5_400_000_000_000),
            ("2us3ns", 2_003),
            ("2µs", 2_000),
        ] {
            assert_eq!(duration(text), Some(Duration::from_nanos(nanos)), "{text}");
        }
        for text in ["", "1", "s", ".s", "1.2.3s", "1x", "-1s", "1 s", "99999999999h", "1s ", "é"] {
            assert_eq!(duration(text), None, "{text}");
        }
    }
}
