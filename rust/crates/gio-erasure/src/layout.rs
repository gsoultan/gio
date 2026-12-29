use std::cmp::Reverse;
use std::num::NonZeroU8;

use gio_crypto::Sha256;
use gio_types::BlobId;

/// Copies of a small blob, if there are as many nodes.
const COPIES: usize = 3;

/// How many shards a block becomes.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Layout {
    /// Shards that hold the data.
    pub data: NonZeroU8,
    /// Shards computed from them. That many may be lost.
    pub parity: u8,
}

impl Layout {
    /// One shard, on one node.
    pub const SINGLE: Self = Self { data: NonZeroU8::MIN, parity: 0 };

    /// The layout of a new blob on `nodes` nodes, if large ones should get this
    /// one. With fewer nodes than shards, it shrinks to fit.
    #[must_use]
    pub fn on(self, nodes: usize, small: bool) -> Self {
        if nodes <= 1 {
            return Self::SINGLE;
        }
        // All of these are at most what this layout has, so they fit a byte.
        let byte = |n: usize| u8::try_from(n).unwrap_or(u8::MAX);
        if small {
            return Self { data: NonZeroU8::MIN, parity: byte(COPIES.min(nodes).saturating_sub(1)) };
        }
        let total = self.shards().min(nodes);
        let parity = usize::from(self.parity).min(total / 2);
        let data = NonZeroU8::new(byte(total.saturating_sub(parity))).unwrap_or(NonZeroU8::MIN);
        Self { data, parity: byte(parity) }
    }

    /// Data and parity shards together.
    #[must_use]
    pub fn shards(self) -> usize {
        usize::from(self.data.get()).saturating_add(self.parity.into())
    }

    /// How many shards have to be stored for a write to succeed: more than half,
    /// and never fewer than hold the data.
    #[must_use]
    pub fn quorum(self) -> usize {
        let data = usize::from(self.data.get());
        if self.parity == 0 { data } else { data.max((self.shards() / 2).saturating_add(1)) }
    }
}

/// Puts the nodes in the order in which `blob`'s shards go to them, by
/// rendezvous hashing: shard `i` belongs on the `i`th, starting over after the
/// last. Adding or removing a node moves only the shards whose place it changes.
///
/// `out` gets, for each node, its score and its number in `names`, in place of
/// what it held.
pub fn rank<'a>(blob: BlobId, names: impl Iterator<Item = (usize, &'a str)>, out: &mut Vec<(u64, usize)>) {
    out.clear();
    let mut start = Sha256::new();
    start.update(&blob.0);
    for (number, name) in names {
        let mut hash = start.clone();
        hash.update(name.as_bytes());
        let score = hash.finish().first_chunk().map_or(0, |first| u64::from_be_bytes(*first));
        out.push((score, number));
    }
    // Equal scores take two hashes that start with the same eight bytes. Should
    // it happen, the Go engine puts the lower name first, and so does this if
    // the names are given in order.
    out.sort_unstable_by_key(|(score, number)| (Reverse(*score), *number));
}

#[cfg(test)]
mod tests {
    #![allow(clippy::unwrap_used, clippy::indexing_slicing)]
    use super::*;
    use gio_test::data::vectors;

    #[test]
    fn layouts_match_go() {
        for line in vectors("layout.txt") {
            let n = |at: usize| line[at].parse::<usize>().unwrap();
            let want = Layout { data: NonZeroU8::new(n(0) as u8).unwrap(), parity: n(1) as u8 };
            let got = want.on(n(2), line[3] == "true");
            let got = (usize::from(got.data.get()), usize::from(got.parity), got.quorum());
            assert_eq!(got, (n(4), n(5), n(6)), "{line:?}");
        }
    }

    #[test]
    fn ranks_match_go() {
        let mut order = Vec::new();
        for line in vectors("rank.txt") {
            let names: Vec<_> = line[1].split(',').collect();
            rank(BlobId::parse(line[0].as_bytes()).unwrap(), names.iter().copied().enumerate(), &mut order);
            let got: Vec<_> = order.iter().map(|(_, number)| names[*number]).collect();
            assert_eq!(got.join(","), line[2]);
        }
    }
}
