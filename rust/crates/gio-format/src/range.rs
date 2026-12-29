//! The `Range` header.

use crate::text::number;

/// What a request wants of a file.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Range {
    /// All of it.
    Whole,
    /// The bytes from `start` up to, but not including, `end`.
    Part {
        /// The first byte.
        start: u64,
        /// One past the last.
        end: u64,
    },
    /// Bytes that are not there, or nothing that makes sense.
    Unsatisfiable,
}

/// Reads the value of a `Range` header for a file of `size` bytes. `None`
/// means that there is no such header. Asking for several ranges gets the
/// whole file, which HTTP allows.
#[must_use]
pub fn parse(header: Option<&str>, size: u64) -> Range {
    let Some(header) = header else { return Range::Whole };
    let Some(range) = header.trim_ascii().strip_prefix("bytes=") else { return Range::Unsatisfiable };
    if range.contains(',') {
        return Range::Whole;
    }
    part(range.trim_ascii().as_bytes(), size)
        .filter(|(start, end)| start < end)
        .map_or(Range::Unsatisfiable, |(start, end)| Range::Part { start, end })
}

/// Reads a `Range` header as the blob API does, which knows only `first-last`
/// and `first-`. Nothing is returned for anything else: it is a mistake then, and
/// not to be answered with the whole blob.
#[must_use]
pub fn parse_strict(header: Option<&str>, size: u64) -> Option<Range> {
    let Some(header) = header else { return Some(Range::Whole) };
    let range = header.strip_prefix("bytes=")?.as_bytes();
    if range.first() == Some(&b'-') {
        return None;
    }
    let (start, end) = part(range, u64::MAX)?;
    let end = end.min(size);
    Some(if start < end { Range::Part { start, end } } else { Range::Unsatisfiable })
}

fn part(range: &[u8], size: u64) -> Option<(u64, u64)> {
    let dash = range.iter().position(|c| *c == b'-')?;
    let (first, last) = (range.get(..dash)?, range.get(dash.checked_add(1)?..)?);
    Some(match (first, last) {
        ([], last) => (size.saturating_sub(number(last)?), size),
        (first, []) => (number(first)?, size),
        (first, last) => {
            let (first, last) = (number(first)?, number(last)?);
            if last < first {
                return None;
            }
            (first, last.saturating_add(1).min(size))
        }
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn strict_ranges() {
        let part = |start, end| Some(Range::Part { start, end });
        for (header, want) in [
            ("bytes=0-0", part(0, 1)),
            ("bytes=3-", part(3, 10)),
            ("bytes=3-99", part(3, 10)),
            ("bytes=10-", Some(Range::Unsatisfiable)),
            ("bytes=10-12", Some(Range::Unsatisfiable)),
            ("bytes=-3", None),
            ("bytes=3-2", None),
            ("bytes=0-1,3-4", None),
            ("bytes=", None),
            ("bytes=a-", None),
            ("items=0-1", None),
            ("", None),
        ] {
            assert_eq!(parse_strict(Some(header), 10), want, "{header}");
        }
        assert_eq!(parse_strict(None, 0), Some(Range::Whole));
        assert_eq!(parse_strict(Some("bytes=0-"), 0), Some(Range::Unsatisfiable));
    }

    #[test]
    fn ranges() {
        let part = |start, end| Range::Part { start, end };
        for (header, want) in [
            ("bytes=0-0", part(0, 1)),
            ("bytes=2-5", part(2, 6)),
            ("bytes=2-", part(2, 10)),
            ("bytes=9-100", part(9, 10)),
            ("bytes=0-18446744073709551615", part(0, 10)),
            ("bytes=-3", part(7, 10)),
            ("bytes=-30", part(0, 10)),
            ("bytes= 2-5 ", part(2, 6)),
            ("bytes=0-1,3-4", Range::Whole),
            ("bytes=10-", Range::Unsatisfiable),
            ("bytes=10-12", Range::Unsatisfiable),
            ("bytes=5-2", Range::Unsatisfiable),
            ("bytes=-0", Range::Unsatisfiable),
            ("bytes=-", Range::Unsatisfiable),
            ("bytes=", Range::Unsatisfiable),
            ("bytes=x-3", Range::Unsatisfiable),
            ("bytes=3--4", Range::Unsatisfiable),
            ("bytes=-18446744073709551616", Range::Unsatisfiable),
            ("chunks=1-2", Range::Unsatisfiable),
            ("", Range::Unsatisfiable),
        ] {
            assert_eq!(parse(Some(header), 10), want, "{header}");
        }
        assert_eq!(parse(None, 10), Range::Whole);
        assert_eq!(parse(Some("bytes=0-"), 0), Range::Unsatisfiable);
    }
}
