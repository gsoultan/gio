/// Which shards of a blob there are.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct Indexes([u64; 4]);

impl Indexes {
    /// Adds a shard.
    pub fn insert(&mut self, index: u8) {
        if let Some(word) = self.0.get_mut(usize::from(index / 64)) {
            *word |= 1 << (index % 64);
        }
    }

    /// Whether a shard is among them.
    #[must_use]
    pub fn contains(self, index: u8) -> bool {
        self.0.get(usize::from(index / 64)).is_some_and(|word| word >> (index % 64) & 1 == 1)
    }

    /// Whether there are none.
    #[must_use]
    pub fn is_empty(self) -> bool {
        self == Self::default()
    }

    /// The indexes, from the lowest.
    pub fn iter(self) -> impl Iterator<Item = u8> {
        (0..=u8::MAX).filter(move |index| self.contains(*index))
    }

    /// Reads the list that a node answers with: `[0,3]`.
    #[must_use]
    pub fn parse(list: &[u8]) -> Option<Self> {
        let list = list.trim_ascii().strip_prefix(b"[")?.strip_suffix(b"]")?.trim_ascii();
        let mut found = Self::default();
        if list.is_empty() {
            return Some(found);
        }
        for number in list.split(|byte| *byte == b',') {
            let digits = number.trim_ascii();
            if digits.is_empty() || digits.len() > 3 {
                return None;
            }
            let value = digits.iter().try_fold(0u16, |value, digit| {
                let digit = digit.checked_sub(b'0').filter(|digit| *digit < 10)?;
                value.checked_mul(10)?.checked_add(digit.into())
            });
            found.insert(u8::try_from(value?).ok()?);
        }
        Some(found)
    }
}

#[cfg(test)]
mod tests {
    #![allow(clippy::unwrap_used)]
    use super::*;

    #[test]
    fn reads_lists() {
        let list = |text: &str| Some(Indexes::parse(text.as_bytes())?.iter().collect::<Vec<_>>());
        assert_eq!(list("[]\n"), Some(vec![]));
        assert_eq!(list("[ 3, 0,255 ]"), Some(vec![0, 3, 255]));
        for bad in ["", "[", "]", "0", "[256]", "[1,]", "[,]", "[-1]", "[a]", "[0001]", "[99999999999]"] {
            assert_eq!(list(bad), None, "{bad}");
        }
        let some = Indexes::parse(b"[3,64]").unwrap();
        assert!(some.contains(64) && !some.contains(0) && !some.is_empty());
        assert!(Indexes::default().is_empty());
    }
}
