use std::cell::RefCell;
use std::fmt;
use std::fs::File;
use std::io::{self, Read};
use std::str::FromStr;

use crate::hex;

/// Identifies a blob. The gateway picks a random one before it writes, and
/// never uses it again.
#[derive(Clone, Copy, PartialEq, Eq, PartialOrd, Ord, Hash)]
pub struct BlobId(pub [u8; 16]);

impl BlobId {
    /// A new random id, from the operating system's secure random numbers.
    ///
    /// # Errors
    ///
    /// Fails if the system's random device cannot be read.
    pub fn random() -> io::Result<Self> {
        // Every core keeps the device open, so later calls are one read. This is
        // as fast as the getrandom system call, which safe Rust cannot make.
        thread_local! {
            static DEVICE: RefCell<Option<File>> = const { RefCell::new(None) };
        }
        let read = |device: &RefCell<Option<File>>| {
            let mut device = device.try_borrow_mut().map_err(|_| io::ErrorKind::ResourceBusy)?;
            let device = match &mut *device {
                Some(device) => device,
                none => none.insert(File::open("/dev/urandom")?),
            };
            let mut id = [0; 16];
            loop {
                match device.read(&mut id) {
                    // The device never returns less for so few bytes.
                    Ok(16) => return Ok(Self(id)),
                    Ok(_) => return Err(io::ErrorKind::UnexpectedEof.into()),
                    Err(err) if err.kind() == io::ErrorKind::Interrupted => {}
                    Err(err) => return Err(err),
                }
            }
        };
        DEVICE.try_with(read).unwrap_or_else(|_| Err(io::ErrorKind::Other.into()))
    }

    /// Reads the 32 hex digits of an id.
    #[must_use]
    pub fn parse(text: &[u8]) -> Option<Self> {
        hex::decode(text).map(Self)
    }

    /// The id as 32 lower-case hex digits.
    #[must_use]
    pub fn hex(&self) -> HexId {
        let mut digits = [0; 32];
        hex::encode(&self.0, &mut digits);
        HexId(digits)
    }
}

/// The 32 hex digits of a [`BlobId`].
#[derive(Clone, Copy, PartialEq, Eq)]
pub struct HexId([u8; 32]);

impl HexId {
    /// The digits.
    #[must_use]
    pub fn as_str(&self) -> &str {
        // Never empty: `BlobId::hex` writes only ASCII digits.
        str::from_utf8(&self.0).unwrap_or_default()
    }
}

impl fmt::Display for BlobId {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(self.hex().as_str())
    }
}

impl fmt::Debug for BlobId {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        fmt::Display::fmt(self, f)
    }
}

/// The text was not 32 hex digits.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct InvalidId;

impl fmt::Display for InvalidId {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str("a blob id is 32 hex digits")
    }
}

impl std::error::Error for InvalidId {}

impl FromStr for BlobId {
    type Err = InvalidId;

    fn from_str(text: &str) -> Result<Self, InvalidId> {
        Self::parse(text.as_bytes()).ok_or(InvalidId)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn text_round_trip() {
        let text = "00ff10a53c7e9b1d2f4a6c8e0b3d5f71";
        let id: BlobId = text.parse().unwrap();
        assert_eq!(id.to_string(), text);
        assert_eq!(id.hex().as_str(), text);
        assert_eq!(text.to_uppercase().parse(), Ok(id));
        for bad in ["", "00", &text[1..], &format!("{text}0"), &text.replace('5', "/")] {
            assert_eq!(bad.parse::<BlobId>(), Err(InvalidId), "{bad}");
        }
    }

    #[test]
    #[cfg_attr(miri, ignore = "reads a device")]
    fn random_ids_differ() {
        let mut ids: Vec<_> = (0..1000).map(|_| BlobId::random().unwrap()).collect();
        ids.sort();
        ids.dedup();
        assert_eq!(ids.len(), 1000);
    }
}
