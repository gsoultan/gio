use std::cell::Cell;
use std::pin::Pin;
use std::rc::Rc;
use std::task::{Context, Poll, Waker};

use gio_crypto::Md5;

/// Less than this is hashed at once.
const LITTLE: usize = 32 << 10;

/// How much of each blob is hashed before others get their turn.
const ROUND: usize = 64 << 10;

/// Hashes the blobs that a core is storing, as many together as wait for it.
///
/// MD5 is the most expensive part of storing a blob, and there is no faster way
/// to compute one, but eight at a time take little longer than one. Clones are
/// the same hasher.
#[derive(Clone, Default)]
pub struct Hasher(Rc<Queue>);

#[derive(Default)]
struct Queue {
    /// Taken out and put back by whoever works with them. That never waits in
    /// between, so nobody finds them gone.
    slots: Cell<Vec<Slot>>,
    /// The slot whose task does the work for all.
    driver: Cell<Option<usize>>,
    /// Where the next round starts, so that all get their turn.
    first: Cell<usize>,
}

/// A place in the queue. Its memory serves the next blob.
#[derive(Default)]
struct Slot {
    state: State,
    md5: Md5,
    pieces: Vec<Vec<u8>>,
    /// The next byte to hash: of which piece, and where in it.
    piece: usize,
    at: usize,
    /// How many bytes at the start of each piece are not part of the blob.
    skip: usize,
    waker: Option<Waker>,
}

#[derive(Clone, Copy, Default, PartialEq, Eq)]
enum State {
    #[default]
    Free,
    Waiting,
    Done,
}

impl Hasher {
    /// Adds the pieces to `md5`, each without its first `skip` bytes. If this is
    /// dropped before it is done, the pieces are gone.
    pub async fn update(&self, md5: &mut Md5, pieces: &mut [Vec<u8>], skip: usize) {
        let size = pieces.iter().fold(0, |size: usize, piece| size.saturating_add(piece.len()));
        if size < LITTLE {
            for piece in pieces {
                md5.update(piece.get(skip..).unwrap_or_default());
            }
            return;
        }
        let queue = &*self.0;
        let number = queue.with(|slots| {
            let free = slots.iter().position(|slot| slot.state == State::Free);
            let number = free.unwrap_or(slots.len());
            if free.is_none() {
                slots.push(Slot::default());
            }
            if let Some(slot) = slots.get_mut(number) {
                slot.pieces.extend(pieces.iter_mut().map(std::mem::take));
                (slot.state, slot.md5) = (State::Waiting, std::mem::take(md5));
                (slot.piece, slot.at, slot.skip) = (0, skip, skip);
            }
            number
        });
        let turn = Turn { queue, number };
        Wait(&turn).await;
        queue.with(|slots| {
            if let Some(slot) = slots.get_mut(number) {
                *md5 = std::mem::take(&mut slot.md5);
                pieces.iter_mut().zip(slot.pieces.drain(..)).for_each(|(to, from)| *to = from);
            }
        });
    }
}

impl Queue {
    fn with<R>(&self, work: impl FnOnce(&mut Vec<Slot>) -> R) -> R {
        let mut slots = self.slots.take();
        let result = work(&mut slots);
        self.slots.set(slots);
        result
    }

    /// Has another task do the work, if there is any.
    fn pass_on(&self) {
        let next = self.with(|slots| {
            let next = slots.iter().position(|slot| slot.state == State::Waiting)?;
            Some((next, slots.get(next).and_then(|slot| slot.waker.clone())))
        });
        self.driver.set(next.as_ref().map(|(number, _)| *number));
        // One without a waker was not polled yet, and will be.
        if let Some((_, Some(waker))) = next {
            waker.wake();
        }
    }
}

/// The next bytes to hash.
fn part(pieces: &[Vec<u8>], piece: usize, at: usize) -> &[u8] {
    let rest = pieces.get(piece).and_then(|piece| piece.get(at..)).unwrap_or_default();
    rest.get(..ROUND).unwrap_or(rest)
}

impl Slot {
    /// Goes on after the part that was hashed.
    fn advance(&mut self) {
        self.at = self.at.saturating_add(part(&self.pieces, self.piece, self.at).len());
        while let Some(piece) = self.pieces.get(self.piece) {
            if self.at < piece.len() {
                return;
            }
            (self.piece, self.at) = (self.piece.saturating_add(1), self.skip);
        }
        self.state = State::Done;
        if let Some(waker) = self.waker.take() {
            waker.wake();
        }
    }
}

/// Hashes a part of each of the blobs whose turn it is, from slot `first` on.
/// Returns where the next round starts.
fn round(slots: &mut [Slot], first: usize) -> usize {
    let (before, after) = slots.split_at_mut(first.min(slots.len()));
    let numbered = after.iter_mut().zip(first..).chain(before.iter_mut().zip(0..));
    let mut waiting = numbered.filter(|(slot, _)| slot.state == State::Waiting);
    let mut some = [const { None }; Md5::AT_ONCE];
    some.iter_mut().zip(&mut waiting).for_each(|(place, slot)| *place = Some(slot));
    Md5::update_all(some.iter_mut().flatten().map(|(slot, _)| {
        let Slot { md5, pieces, piece, at, .. } = &mut **slot;
        (md5, part(pieces, *piece, *at))
    }));
    let mut next = 0;
    for (slot, number) in some.into_iter().flatten() {
        slot.advance();
        next = number.saturating_add(1);
    }
    next
}

/// A blob in the queue. It leaves when this is dropped, also if its request is
/// gone before the work is done.
struct Turn<'a> {
    queue: &'a Queue,
    number: usize,
}

impl Drop for Turn<'_> {
    fn drop(&mut self) {
        self.queue.with(|slots| {
            if let Some(slot) = slots.get_mut(self.number) {
                slot.pieces.clear();
                (slot.state, slot.waker) = (State::Free, None);
            }
        });
        if self.queue.driver.get() == Some(self.number) {
            self.queue.pass_on();
        }
    }
}

/// Waits until the blob is hashed, and does the work for all if nobody else
/// does.
struct Wait<'a>(&'a Turn<'a>);

impl Future for Wait<'_> {
    type Output = ();

    fn poll(self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<()> {
        let Turn { queue, number } = *self.0;
        let driver = queue.driver.get();
        let state = queue.with(|slots| {
            if driver == Some(number) {
                queue.first.set(round(slots, queue.first.get()));
            }
            let Some(slot) = slots.get_mut(number) else { return State::Done };
            if slot.state == State::Waiting && !slot.waker.as_ref().is_some_and(|w| w.will_wake(cx.waker())) {
                slot.waker = Some(cx.waker().clone());
            }
            slot.state
        });
        if state != State::Waiting {
            return Poll::Ready(());
        }
        if driver.is_none() {
            queue.driver.set(Some(number));
        }
        if queue.driver.get() == Some(number) {
            // First after the tasks that are ready now: more blobs may come.
            cx.waker().wake_by_ref();
        }
        Poll::Pending
    }
}

#[cfg(test)]
mod tests {
    #![allow(clippy::unwrap_used, clippy::indexing_slicing, clippy::arithmetic_side_effects)]
    use super::*;
    use gio_test::prop::check;
    use kinetio::time::timeout;
    use std::time::Duration;

    /// Any number of blobs at once get the right hashes, whichever requests
    /// give up in between.
    #[test]
    fn hashes_are_right_whoever_leaves() {
        check("hasher", 60, |g| {
            let blobs: Vec<(Vec<Vec<Vec<u8>>>, bool)> = (0..1 + g.below(20))
                .map(|_| {
                    let seed = g.u64();
                    let piece = |n| {
                        gio_test::data::bytes(seed ^ n, 4 + (seed.rotate_left(n as u32) % 90_000) as usize)
                    };
                    let rounds =
                        (0..3).map(|round| (0..g.below(5) as u64).map(|n| piece(8 * round + n)).collect());
                    (rounds.collect(), g.below(4) == 0)
                })
                .collect();
            kinetio::block_on(async move {
                let hasher = Hasher::default();
                let mut tasks = Vec::new();
                for (rounds, leaves) in blobs {
                    let hasher = hasher.clone();
                    tasks.push(kinetio::spawn(async move {
                        let (mut md5, mut want) = (Md5::new(), Md5::new());
                        for mut pieces in rounds {
                            let before = pieces.clone();
                            before.iter().for_each(|piece| want.update(&piece[4..]));
                            let work = hasher.update(&mut md5, &mut pieces, 4);
                            if leaves {
                                let _ = timeout(Duration::from_micros(100), work).await;
                                return;
                            }
                            work.await;
                            assert_eq!(pieces, before);
                        }
                        assert_eq!(md5.finish(), want.finish());
                    }));
                }
                for task in tasks {
                    timeout(Duration::from_secs(20), task).await.unwrap().unwrap();
                }
                assert!(hasher.0.driver.get().is_none());
            });
        });
    }
}
