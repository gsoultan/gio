use core::fmt;

/// The most bytes a varint takes.
pub const MAX_VARINT: usize = 10;

/// The buffer has no room for the field.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Full;

impl fmt::Display for Full {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str("the buffer is full")
    }
}

impl core::error::Error for Full {}

/// The bytes are not the field that was expected.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Invalid;

impl fmt::Display for Invalid {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str("malformed field")
    }
}

impl core::error::Error for Invalid {}

/// Writes fields into a buffer. A field that does not fit changes nothing.
#[derive(Debug)]
pub struct Writer<'a> {
    out: &'a mut [u8],
    len: usize,
}

impl<'a> Writer<'a> {
    /// Starts at the front of `out`.
    pub fn new(out: &'a mut [u8]) -> Self {
        Self { out, len: 0 }
    }

    /// Bytes written so far.
    #[must_use]
    pub fn len(&self) -> usize {
        self.len
    }

    /// Whether nothing was written yet.
    #[must_use]
    pub fn is_empty(&self) -> bool {
        self.len == 0
    }

    /// The bytes written so far.
    #[must_use]
    pub fn written(&self) -> &[u8] {
        self.out.get(..self.len).unwrap_or_default()
    }

    /// Writes `bytes` as they are. The reader must know how many there are.
    ///
    /// # Errors
    ///
    /// Fails if they do not fit.
    pub fn raw(&mut self, bytes: &[u8]) -> Result<(), Full> {
        let end = self.len.checked_add(bytes.len()).ok_or(Full)?;
        self.out.get_mut(self.len..end).ok_or(Full)?.copy_from_slice(bytes);
        self.len = end;
        Ok(())
    }

    /// Writes one byte.
    ///
    /// # Errors
    ///
    /// Fails if it does not fit.
    pub fn u8(&mut self, value: u8) -> Result<(), Full> {
        self.raw(&[value])
    }

    /// Writes four bytes, big endian.
    ///
    /// # Errors
    ///
    /// Fails if they do not fit.
    pub fn u32(&mut self, value: u32) -> Result<(), Full> {
        self.raw(&value.to_be_bytes())
    }

    /// Writes eight bytes, big endian, so that encoded numbers sort like the
    /// numbers do.
    ///
    /// # Errors
    ///
    /// Fails if they do not fit.
    pub fn u64(&mut self, value: u64) -> Result<(), Full> {
        self.raw(&value.to_be_bytes())
    }

    /// Writes a number seven bits at a time, lowest first: one byte below 128,
    /// ten at most.
    ///
    /// # Errors
    ///
    /// Fails if it does not fit.
    pub fn varint(&mut self, mut value: u64) -> Result<(), Full> {
        let mut bytes = [0; MAX_VARINT];
        let mut len = 0usize;
        for byte in &mut bytes {
            len = len.wrapping_add(1);
            *byte = value as u8 & 0x7f;
            value >>= 7;
            if value == 0 {
                break;
            }
            *byte |= 0x80;
        }
        self.raw(bytes.get(..len).unwrap_or_default())
    }

    /// Writes the length of `bytes` as a varint, then the bytes.
    ///
    /// # Errors
    ///
    /// Fails if they do not fit.
    pub fn bytes(&mut self, bytes: &[u8]) -> Result<(), Full> {
        let before = self.len;
        self.varint(bytes.len() as u64)?;
        self.raw(bytes).inspect_err(|_| self.len = before)
    }
}

/// Reads fields from the front of a slice. After an error, what is left is
/// unspecified.
#[derive(Clone, Debug)]
pub struct Reader<'a> {
    rest: &'a [u8],
}

impl<'a> Reader<'a> {
    /// Starts at the front of `bytes`.
    #[must_use]
    pub fn new(bytes: &'a [u8]) -> Self {
        Self { rest: bytes }
    }

    /// What has not been read yet.
    #[must_use]
    pub fn rest(&self) -> &'a [u8] {
        self.rest
    }

    /// Reads `len` bytes.
    ///
    /// # Errors
    ///
    /// Fails if there are fewer.
    pub fn raw(&mut self, len: usize) -> Result<&'a [u8], Invalid> {
        let (field, rest) = self.rest.split_at_checked(len).ok_or(Invalid)?;
        self.rest = rest;
        Ok(field)
    }

    fn array<const N: usize>(&mut self) -> Result<[u8; N], Invalid> {
        let (field, rest) = self.rest.split_first_chunk().ok_or(Invalid)?;
        self.rest = rest;
        Ok(*field)
    }

    /// Reads one byte.
    ///
    /// # Errors
    ///
    /// Fails if there is none.
    pub fn u8(&mut self) -> Result<u8, Invalid> {
        self.array().map(u8::from_be_bytes)
    }

    /// Reads four bytes, big endian.
    ///
    /// # Errors
    ///
    /// Fails if there are fewer.
    pub fn u32(&mut self) -> Result<u32, Invalid> {
        self.array().map(u32::from_be_bytes)
    }

    /// Reads eight bytes, big endian.
    ///
    /// # Errors
    ///
    /// Fails if there are fewer.
    pub fn u64(&mut self) -> Result<u64, Invalid> {
        self.array().map(u64::from_be_bytes)
    }

    /// Reads a number written by [`Writer::varint`].
    ///
    /// # Errors
    ///
    /// Fails if it is cut short, does not fit in 64 bits, or is written with
    /// more bytes than it needs. Every number so has one encoding only, and
    /// equal records have equal bytes.
    pub fn varint(&mut self) -> Result<u64, Invalid> {
        let mut value = 0;
        for shift in (0..64).step_by(7) {
            let byte = self.u8()?;
            let bits = u64::from(byte & 0x7f);
            // The tenth byte has room for one bit.
            if shift == 63 && bits > 1 {
                return Err(Invalid);
            }
            value |= bits << shift;
            if byte & 0x80 == 0 {
                return if byte == 0 && shift > 0 { Err(Invalid) } else { Ok(value) };
            }
        }
        Err(Invalid)
    }

    /// Reads bytes written by [`Writer::bytes`].
    ///
    /// # Errors
    ///
    /// Fails if there are more than `max`, or fewer than the length says.
    pub fn bytes(&mut self, max: usize) -> Result<&'a [u8], Invalid> {
        let len = usize::try_from(self.varint()?).map_err(|_| Invalid)?;
        if len > max { Err(Invalid) } else { self.raw(len) }
    }

    /// Checks that everything was read.
    ///
    /// # Errors
    ///
    /// Fails if bytes are left.
    pub fn finish(self) -> Result<(), Invalid> {
        if self.rest.is_empty() { Ok(()) } else { Err(Invalid) }
    }
}
