//! Lower-case hexadecimal, without allocating.

const DIGITS: &[u8; 16] = b"0123456789abcdef";

const fn digit(nibble: u8) -> u8 {
    // The mask keeps the index in range.
    #[allow(clippy::indexing_slicing)]
    DIGITS[(nibble & 0xf) as usize]
}

const fn value(digit: u8) -> Option<u8> {
    match digit {
        b'0'..=b'9' => Some(digit.wrapping_sub(b'0')),
        b'a'..=b'f' => Some(digit.wrapping_sub(b'a').wrapping_add(10)),
        b'A'..=b'F' => Some(digit.wrapping_sub(b'A').wrapping_add(10)),
        _ => None,
    }
}

/// Writes `bytes` to `out` as hex. Returns the digits written, or `None` if
/// `out` is shorter than twice `bytes`.
pub fn encode<'a>(bytes: &[u8], out: &'a mut [u8]) -> Option<&'a str> {
    let out = out.get_mut(..bytes.len().checked_mul(2)?)?;
    for (pair, byte) in out.as_chunks_mut::<2>().0.iter_mut().zip(bytes) {
        *pair = [digit(byte >> 4), digit(*byte)];
    }
    core::str::from_utf8(out).ok()
}

/// Reads exactly `N` bytes from `2 * N` digits of either case.
#[must_use]
pub fn decode<const N: usize>(text: &[u8]) -> Option<[u8; N]> {
    let (pairs, rest) = text.as_chunks::<2>();
    if pairs.len() != N || !rest.is_empty() {
        return None;
    }
    let mut out = [0; N];
    for (byte, [high, low]) in out.iter_mut().zip(pairs) {
        *byte = value(*high)? << 4 | value(*low)?;
    }
    Some(out)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn encodes_and_decodes() {
        let mut out = [0; 9];
        assert_eq!(encode(&[0x00, 0x9f, 0xff], &mut out), Some("009fff"));
        assert_eq!(encode(&[], &mut out), Some(""));
        assert_eq!(encode(&[0; 5], &mut out), None);
        assert_eq!(decode(b"009fff"), Some([0x00, 0x9f, 0xff]));
        assert_eq!(decode(b"009FfF"), Some([0x00, 0x9f, 0xff]));
        assert_eq!(decode::<0>(b""), Some([]));
    }

    #[test]
    fn refuses_what_is_not_hex() {
        for bad in ["009ff", "009fff0", "009fff00", "", "00 fff", "g09fff", "0x9fff", "é9ff"] {
            assert_eq!(decode::<3>(bad.as_bytes()), None, "{bad}");
        }
    }
}
