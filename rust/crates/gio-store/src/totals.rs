use std::sync::atomic::{AtomicBool, AtomicU64, Ordering::*};

use gio_format::MAX_TOTAL;

const WORDS: usize = (MAX_TOTAL as usize).div_ceil(64);

/// The numbers of shards per blob that this node has files of.
///
/// A file's name ends in that number, and requests do not give it. Listing the
/// directory to find the name takes longer the more shards there are. A
/// deployment only ever uses a few numbers, though, so with these at hand the
/// file is found by trying them.
#[derive(Debug, Default)]
pub(crate) struct Totals {
    bits: [AtomicU64; WORDS],
    complete: AtomicBool,
}

impl Totals {
    fn place(total: u16) -> (usize, u64) {
        // Zero is never a total, and MAX_TOTAL wraps to its place.
        let at = usize::from(total % MAX_TOTAL);
        (at / 64, 1 << (at % 64))
    }

    /// There are, or will be, files with this number.
    pub(crate) fn add(&self, total: u16) {
        let (word, bit) = Self::place(total);
        if let Some(word) = self.bits.get(word)
            && word.load(Acquire) & bit == 0
        {
            word.fetch_or(bit, AcqRel);
        }
    }

    /// Every file on the disk has been seen.
    pub(crate) fn set_complete(&self) {
        self.complete.store(true, Release);
    }

    /// Whether a number that is not here has no files.
    pub(crate) fn is_complete(&self) -> bool {
        self.complete.load(Acquire)
    }

    /// The numbers, with `first` in front if it is among them.
    pub(crate) fn iter(&self, first: u16) -> impl Iterator<Item = u16> {
        let has = |total: u16| {
            let (word, bit) = Self::place(total);
            self.bits.get(word).is_some_and(|word| word.load(Acquire) & bit != 0)
        };
        let first = Some(first).filter(|first| *first != 0 && has(*first));
        first.into_iter().chain((1..=MAX_TOTAL).filter(move |total| Some(*total) != first && has(*total)))
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn remembers_totals() {
        let totals = Totals::default();
        assert_eq!(totals.iter(3).count(), 0);
        for total in [6, 3, 1, 510, 509, 64, 3] {
            totals.add(total);
        }
        assert_eq!(totals.iter(0).collect::<Vec<_>>(), [1, 3, 6, 64, 509, 510]);
        assert_eq!(totals.iter(6).collect::<Vec<_>>(), [6, 1, 3, 64, 509, 510]);
        assert_eq!(totals.iter(7).collect::<Vec<_>>(), [1, 3, 6, 64, 509, 510]);
        assert!(!totals.is_complete());
        totals.set_complete();
        assert!(totals.is_complete());
    }
}
