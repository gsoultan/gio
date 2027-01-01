use gio_erasure::{Cluster, Engine, Transport, each, rank};
use gio_format::Indexes;
use gio_store::Scratch;
use gio_types::Error;

use crate::heal::{Progress, add};
use crate::ids::Ids;
use crate::lines::Lines;
use crate::references::References;

/// Blobs looked at before requests get their turn.
const TURN: u32 = 64;

/// What there is to do.
pub(crate) struct Found {
    /// Blobs to repair: those that lost more than one shard, or all, then those
    /// that lost one, and then those that only have shards in the wrong places.
    pub(crate) damaged: [Ids; 3],
    /// Blobs that nothing refers to.
    pub(crate) garbage: Ids,
    pub(crate) scratch: Scratch,
}

/// A node, as far as its listing was read.
struct Holder<S> {
    /// None if it is down.
    lines: Option<Lines<S>>,
    /// The shards it has of the blob that is looked at.
    has: Indexes,
}

/// Compares what the nodes have with what is referred to. A node whose listing
/// fails is down from there on: nothing is concluded from what it did not list.
/// Garbage is what was written before `cutoff` only, because nothing refers to a
/// blob yet while it is being stored.
pub(crate) async fn scan<T: Transport>(
    engine: &Engine<T>,
    cluster: &Cluster<T::Node>,
    references: &mut References,
    cutoff: u64,
    mut found: Found,
    progress: &Progress,
) -> Result<Found, Error> {
    let nodes = || cluster.members.iter().map(|_| Holder { lines: None, has: Indexes::default() });
    let mut holders: Vec<Holder<T::Source>> = nodes().collect();
    each(cluster.members.iter().zip(&mut holders), |(member, holder)| async move {
        if let Ok(source) = engine.transport().list(&member.node).await {
            holder.lines = Lines::new(source).await.ok();
        }
    })
    .await;
    references.advance().await?;
    let mut order = Vec::new();
    let mut turn = 0u32;
    loop {
        turn = turn.wrapping_add(1);
        if turn.is_multiple_of(TURN) {
            kinetio::yield_now().await;
        }
        for (holder, node) in holders.iter().zip(&progress.nodes) {
            node.down.set(holder.lines.is_none());
        }
        let heads = holders.iter().filter_map(|holder| holder.lines.as_ref()?.head());
        let Some(blob) = heads.map(|entry| entry.name.blob).chain(references.head()).min() else {
            return Ok(found);
        };
        let (mut total, mut newest) = (0u16, 0u64);
        for holder in &mut holders {
            holder.has = Indexes::default();
            while let Some(lines) = &mut holder.lines
                && let Some(entry) = lines.head_of(blob)
            {
                holder.has.insert(entry.name.index);
                (total, newest) = (total.max(entry.name.total), newest.max(entry.modified));
                if lines.advance().await.is_err() {
                    holder.lines = None;
                }
            }
        }
        if references.head() != Some(blob) {
            if newest < cutoff && found.garbage.push(blob) {
                found.garbage.flush(&mut found.scratch).await?;
            }
            continue;
        }
        references.advance().await?;
        add(&progress.blobs, 1);
        for (holder, node) in holders.iter().zip(&progress.nodes) {
            add(&node.blobs, (!holder.has.is_empty()).into());
        }
        let active = cluster.members.iter().enumerate().filter(|(_, member)| member.active);
        rank(blob, active.map(|(number, member)| (number, &*member.name)), &mut order);
        if let Some(class) = damage(&holders, &order, total)
            && let Some(ids) = found.damaged.get_mut(class)
        {
            add(&progress.waiting, 1);
            if ids.push(blob) {
                ids.flush(&mut found.scratch).await?;
            }
        }
    }
}

/// Which class of [`Found::damaged`] a blob belongs to, unless everything that
/// can be is as it should.
fn damage<S>(holders: &[Holder<S>], order: &[(u64, usize)], total: u16) -> Option<usize> {
    if total == 0 {
        return Some(0);
    }
    let mut wrong =
        holders.iter().flat_map(|holder| holder.has.iter()).any(|index| u16::from(index) >= total);
    let mut lost = 0u16;
    let targets = order.iter().cycle().map(|(_, number)| holders.get(*number));
    for (index, target) in (0..=u8::MAX).zip(targets).take(total.into()) {
        let count = holders.iter().filter(|holder| holder.has.contains(index)).count();
        lost = lost.saturating_add((count == 0).into());
        // One that belongs on a node that is down has to wait.
        let target = target.filter(|target| target.lines.is_some());
        wrong |= target.is_some_and(|target| count != 1 || !target.has.contains(index));
    }
    wrong.then_some(match lost {
        0 => 2,
        1 => 1,
        _ => 0,
    })
}

impl Found {
    pub(crate) fn new(scratch: Scratch) -> Self {
        Self { damaged: Default::default(), garbage: Ids::default(), scratch }
    }
}
