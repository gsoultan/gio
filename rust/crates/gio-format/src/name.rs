use gio_types::BlobId;

use crate::text::{Text, number};

/// The largest number of shards a footer can name: 255 of data and 255 of
/// parity.
pub const MAX_TOTAL: u16 = 510;

/// The longest line of a listing.
pub const MAX_LINE: usize = 84;

/// Which shard a file holds. Its name on disk is
/// `<blob>.<index>.<total>`, in a directory named after the first two digits
/// of the blob.
#[derive(Clone, Copy, Debug, PartialEq, Eq, PartialOrd, Ord)]
pub struct ShardName {
    /// The blob.
    pub blob: BlobId,
    /// The shard's place in the stripe, from zero.
    pub index: u8,
    /// Data and parity shards of the blob together.
    pub total: u16,
}

impl ShardName {
    /// The file name.
    #[must_use]
    pub fn file_name(&self) -> Text<40> {
        let mut out = Text::new();
        self.write(&mut out);
        out
    }

    /// The directory and file name: `ab/abcd....0.3`.
    #[must_use]
    pub fn path(&self) -> Text<43> {
        let mut out = Text::new();
        out.push(self.blob.hex().as_str().as_bytes().get(..2).unwrap_or_default());
        out.push(b"/");
        self.write(&mut out);
        out
    }

    fn write<const N: usize>(&self, out: &mut Text<N>) {
        out.push(self.blob.hex().as_str().as_bytes());
        out.push(b".");
        out.push_number(self.index.into());
        out.push(b".");
        out.push_number(self.total.into());
    }

    /// Reads a file name. `None` for files that are not shards.
    #[must_use]
    pub fn parse(name: &[u8]) -> Option<Self> {
        let (blob, rest) = name.split_first_chunk::<32>()?;
        // Another spelling of the same id would be a file no request finds.
        if blob.iter().any(u8::is_ascii_uppercase) {
            return None;
        }
        let mut parts = rest.split(|c| *c == b'.');
        let (Some([]), Some(index), Some(total), None) =
            (parts.next(), parts.next(), parts.next(), parts.next())
        else {
            return None;
        };
        Some(Self {
            blob: BlobId::parse(blob)?,
            index: u8::try_from(number(index)?).ok()?,
            total: u16::try_from(number(total)?).ok().filter(|total| *total <= MAX_TOTAL)?,
        })
    }
}

/// The name of a file that is still being written: `<blob>.<number>`. It is
/// never one of a [`ShardName`].
#[must_use]
pub fn temporary_name(blob: BlobId, number: u64) -> Text<53> {
    let mut out = Text::new();
    out.push(blob.hex().as_str().as_bytes());
    out.push(b".");
    out.push_number(number);
    out
}

/// One shard in a node's listing.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Entry {
    /// Which shard.
    pub name: ShardName,
    /// The file's length.
    pub size: u64,
    /// When it was written, in seconds since 1970.
    pub modified: u64,
}

impl Entry {
    /// The entry as a line: `<blob> <index> <total> <size> <modified>`.
    #[must_use]
    pub fn line(&self) -> Text<MAX_LINE> {
        let mut out = Text::new();
        out.push(self.name.blob.hex().as_str().as_bytes());
        for n in [self.name.index.into(), self.name.total.into(), self.size, self.modified] {
            out.push(b" ");
            out.push_number(n);
        }
        out.push(b"\n");
        out
    }

    /// Reads such a line, without its end.
    #[must_use]
    pub fn parse(line: &[u8]) -> Option<Self> {
        let mut fields = line.split(|c| *c == b' ');
        let blob = BlobId::parse(fields.next()?)?;
        let index = u8::try_from(number(fields.next()?)?).ok()?;
        let total = u16::try_from(number(fields.next()?)?).ok().filter(|total| *total <= MAX_TOTAL)?;
        let (size, modified) = (number(fields.next()?)?, number(fields.next()?)?);
        fields.next().is_none().then_some(Self { name: ShardName { blob, index, total }, size, modified })
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    const BLOB: &str = "d3928f764c3adfbc4bbbb211b0e7430c";

    #[test]
    fn names_round_trip() {
        for (index, total) in [(0, 1), (2, 3), (255, 510)] {
            let name = ShardName { blob: BLOB.parse().unwrap(), index, total };
            let text = format!("{BLOB}.{index}.{total}");
            assert_eq!(name.file_name().as_str(), text);
            assert_eq!(name.path().as_str(), format!("d3/{text}"));
            assert_eq!(ShardName::parse(text.as_bytes()), Some(name));
        }
    }

    #[test]
    fn other_files_are_not_shards() {
        let upper = BLOB.to_uppercase();
        for bad in [
            "",
            ".",
            "..",
            BLOB,
            &format!("{BLOB}."),
            &format!("{BLOB}.0"),
            &format!("{BLOB}.0."),
            &format!("{BLOB}.0.3."),
            &format!("{BLOB}.0.3.1"),
            &format!("{BLOB}..3"),
            &format!("{BLOB}x.0.3"),
            &format!("{BLOB}.00.3"),
            &format!("{BLOB}.256.300"),
            &format!("{BLOB}.0.511"),
            &format!("{BLOB}.-1.3"),
            &format!("{upper}.0.3"),
            &format!("g{}.0.3", &BLOB[1..]),
            "é3928f764c3adfbc4bbbb211b0e7430c.0.3",
        ] {
            assert_eq!(ShardName::parse(bad.as_bytes()), None, "{bad}");
        }
    }

    #[test]
    fn temporary_names() {
        let name = temporary_name(BLOB.parse().unwrap(), u64::MAX);
        assert_eq!(name.as_str(), format!("{BLOB}.{}", u64::MAX));
        assert_eq!(ShardName::parse(name.as_bytes()), None);
    }

    #[test]
    fn the_longest_line_fits() {
        let name = ShardName { blob: BLOB.parse().unwrap(), index: 255, total: 510 };
        let entry = Entry { name, size: u64::MAX, modified: u64::MAX };
        assert_eq!(entry.line().as_str(), format!("{BLOB} 255 510 {0} {0}\n", u64::MAX));
        let entry = Entry { name, size: 64, modified: 0 };
        assert_eq!(entry.line().as_str(), format!("{BLOB} 255 510 64 0\n"));
    }

    #[test]
    fn lines_are_read_back() {
        let name = ShardName { blob: BLOB.parse().unwrap(), index: 2, total: 3 };
        let entry = Entry { name, size: 1 << 40, modified: 1_800_000_000 };
        let line = entry.line();
        assert_eq!(Entry::parse(line.as_str().trim_end().as_bytes()), Some(entry));
        for bad in [
            "",
            BLOB,
            &format!("{BLOB} 2 3 4"),
            &format!("{BLOB} 2 3 4 5 6"),
            &format!("{BLOB} 2 3 4 5\n"),
            &format!("{BLOB} 2  3 4 5"),
            &format!("{BLOB} 256 300 4 5"),
            &format!("{BLOB} 2 511 4 5"),
            &format!("{BLOB} 2 3 4 -5"),
            &format!("{BLOB}0 2 3 4 5"),
        ] {
            assert_eq!(Entry::parse(bad.as_bytes()), None, "{bad:?}");
        }
    }
}
