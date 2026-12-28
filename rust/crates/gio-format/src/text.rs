use core::fmt;

/// Up to `N` ASCII characters, kept in place.
#[derive(Clone, Copy)]
pub struct Text<const N: usize> {
    bytes: [u8; N],
    len: usize,
}

impl<const N: usize> Text<N> {
    pub(crate) const fn new() -> Self {
        Self { bytes: [0; N], len: 0 }
    }

    /// Appends ASCII. The types here are as long as their longest text, so
    /// nothing is ever cut off.
    pub(crate) fn push(&mut self, ascii: &[u8]) {
        for (to, from) in self.bytes.iter_mut().skip(self.len).zip(ascii) {
            *to = *from;
            self.len = self.len.saturating_add(1);
        }
    }

    pub(crate) fn push_number(&mut self, mut n: u64) {
        let mut digits = [0; 20];
        let mut start = digits.len();
        for (at, digit) in digits.iter_mut().enumerate().rev() {
            // A remainder below ten fits.
            *digit = b'0' | (n % 10) as u8;
            start = at;
            n /= 10;
            if n == 0 {
                break;
            }
        }
        self.push(digits.get(start..).unwrap_or_default());
    }

    /// The characters.
    #[must_use]
    pub fn as_str(&self) -> &str {
        // Never empty for want of UTF-8: only ASCII is pushed.
        str::from_utf8(self.as_bytes()).unwrap_or_default()
    }

    /// The characters as bytes.
    #[must_use]
    pub fn as_bytes(&self) -> &[u8] {
        self.bytes.get(..self.len).unwrap_or_default()
    }
}

impl<const N: usize> AsRef<std::path::Path> for Text<N> {
    fn as_ref(&self) -> &std::path::Path {
        self.as_str().as_ref()
    }
}

impl<const N: usize> fmt::Display for Text<N> {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(self.as_str())
    }
}

impl<const N: usize> fmt::Debug for Text<N> {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        fmt::Debug::fmt(self.as_str(), f)
    }
}

/// Reads a decimal number the way it is written here: digits only, without
/// zeros in front.
pub(crate) fn number(text: &[u8]) -> Option<u64> {
    if text.is_empty() || (text.len() > 1 && text.first() == Some(&b'0')) {
        return None;
    }
    text.iter().try_fold(0u64, |n, c| {
        let digit = c.wrapping_sub(b'0');
        if digit > 9 {
            return None;
        }
        n.checked_mul(10)?.checked_add(u64::from(digit))
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn numbers_round_trip() {
        for n in [0, 1, 9, 10, 255, 1 << 40, u64::MAX] {
            let mut text = Text::<20>::new();
            text.push_number(n);
            assert_eq!(text.as_str(), n.to_string());
            assert_eq!(number(text.as_bytes()), Some(n));
        }
        for bad in ["", "00", "01", "+1", "-1", " 1", "1 ", "1x", "18446744073709551616"] {
            assert_eq!(number(bad.as_bytes()), None, "{bad}");
        }
    }
}
