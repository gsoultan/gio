//! Handling keys and signatures.

use core::hint::black_box;

/// Overwrites `bytes` with zeros. The compiler is told that the zeros are
/// looked at, so it does not drop the writes to memory that is about to go.
pub fn wipe<T: Default>(bytes: &mut [T]) {
    bytes.fill_with(T::default);
    black_box(bytes);
}

/// Whether two signatures are equal. The time this takes depends on their
/// lengths only, so it does not tell an attacker how many bytes were right.
#[must_use]
pub fn equal(a: &[u8], b: &[u8]) -> bool {
    if a.len() != b.len() {
        return false;
    }
    let different = a.iter().zip(b).fold(0, |acc, (a, b)| black_box(acc | (a ^ b)));
    different == 0
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn compares() {
        assert!(equal(b"", b""));
        assert!(equal(b"abc", b"abc"));
        assert!(!equal(b"abc", b"abd"));
        assert!(!equal(b"xbc", b"abc"));
        assert!(!equal(b"abc", b"ab"));
    }

    #[test]
    fn wipes() {
        let mut key = [7u32; 5];
        wipe(&mut key);
        assert_eq!(key, [0; 5]);
    }
}
