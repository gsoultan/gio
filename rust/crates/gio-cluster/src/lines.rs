use gio_erasure::Source;
use gio_format::{Entry, MAX_LINE};
use gio_types::{BlobId, Error};

/// How much of a listing is read at a time.
const PIECE: usize = 64 << 10;

/// The listing of a node's shards, line by line.
pub(crate) struct Lines<S> {
    source: S,
    buffer: Vec<u8>,
    at: usize,
    head: Option<Entry>,
}

impl<S: Source> Lines<S> {
    /// Starts to read.
    pub(crate) async fn new(source: S) -> Result<Self, Error> {
        let mut lines = Self { source, buffer: Vec::with_capacity(PIECE), at: 0, head: None };
        lines.advance().await?;
        Ok(lines)
    }

    /// The shard to look at now; none after the last.
    pub(crate) fn head(&self) -> Option<&Entry> {
        self.head.as_ref()
    }

    /// The shard to look at now, if it is one of `blob`.
    pub(crate) fn head_of(&self, blob: BlobId) -> Option<Entry> {
        self.head.filter(|entry| entry.name.blob == blob)
    }

    /// Goes on to the next. Fails if the listing is cut off, or is not one: what
    /// it does not have would pass for lost.
    pub(crate) async fn advance(&mut self) -> Result<(), Error> {
        loop {
            let rest = self.buffer.get(self.at..).unwrap_or_default();
            let end = rest.iter().take(MAX_LINE).position(|byte| *byte == b'\n');
            if let Some((line, end)) = end.and_then(|end| Some((rest.get(..end)?, end))) {
                let entry = Entry::parse(line).ok_or(Error::Corrupt)?;
                if self.head.is_some_and(|head| head.name.blob > entry.name.blob) {
                    return Err(Error::Corrupt);
                }
                self.at = self.at.saturating_add(end).saturating_add(1);
                self.head = Some(entry);
                return Ok(());
            }
            if rest.len() >= MAX_LINE {
                return Err(Error::Corrupt);
            }
            self.buffer.drain(..self.at);
            self.at = 0;
            if self.source.read(&mut self.buffer).await? == 0 {
                self.head = None;
                return if self.buffer.is_empty() { Ok(()) } else { Err(Error::Corrupt) };
            }
        }
    }
}

#[cfg(test)]
mod tests {
    #![allow(clippy::unwrap_used)]
    use super::*;

    /// Returns its pieces one by one, and fails after the last if so told.
    struct Pieces(Vec<&'static str>, bool);

    impl Source for Pieces {
        async fn read(&mut self, out: &mut Vec<u8>) -> Result<usize, Error> {
            if self.0.is_empty() {
                return if self.1 { Err(Error::Corrupt) } else { Ok(0) };
            }
            let piece = self.0.remove(0);
            out.extend_from_slice(piece.as_bytes());
            Ok(piece.len())
        }
    }

    fn read(pieces: &[&'static str], fails: bool) -> Result<Vec<u8>, Error> {
        kinetio::block_on(async {
            let mut lines = Lines::new(Pieces(pieces.to_vec(), fails)).await?;
            let mut out = Vec::new();
            while let Some(entry) = lines.head() {
                out.push(entry.name.index);
                lines.advance().await?;
            }
            Ok(out)
        })
    }

    const A: &str = "a0000000000000000000000000000000 1 3 64 9\n";
    const B: &str = "b0000000000000000000000000000000 2 3 64 9\n";

    #[test]
    fn listings() {
        assert_eq!(read(&[], false), Ok(vec![]));
        assert_eq!(read(&[A, B], false), Ok(vec![1, 2]));
        assert_eq!(
            read(&["a00000000000000", "00000000000000000 1 3 6", "4 9\n", A, B], false),
            Ok(vec![1, 1, 2])
        );
        for (bad, fails) in [
            // Cut off, with and without notice.
            (&[A, B][..], true),
            (&[A, "b0000000000000000"], false),
            (&["a0000000000000000000000000000000 1 3 64 9"], false),
            // Not in order, or something else.
            (&[B, A], false),
            (&["<html>\n"], false),
            (&["\n"], false),
            (&["a0000000000000000000000000000000 1 3 64 9\r\n"], false),
            (
                &[
                    "0123456789012345678901234567890123456789012345678901234567890123456789012345678901234567890",
                ],
                false,
            ),
        ] {
            assert_eq!(read(bad, fails), Err(Error::Corrupt), "{bad:?}");
        }
    }
}
