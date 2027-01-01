use gio_store::{Scratch, Store};
use gio_types::{BlobId, Error};

use crate::ids::Ids;

/// The blobs that the metadata refers to: as they come, and then in the order of
/// their ids. The same one may come more than once.
pub struct References {
    /// By the first byte of their ids.
    parts: Vec<Ids>,
    scratch: Scratch,
    /// The part that is being read, sorted, and how much of it was.
    sorted: Vec<u8>,
    at: usize,
    next: usize,
    /// The one to look at now.
    head: Option<BlobId>,
}

impl References {
    /// None yet. What is too much for the memory goes to the disk of `store`.
    #[must_use]
    pub fn new(store: &Store) -> Self {
        Self {
            parts: (0..=u8::MAX).map(|_| Ids::default()).collect(),
            scratch: store.scratch(),
            sorted: Vec::new(),
            at: 0,
            next: 0,
            head: None,
        }
    }

    /// Adds the blobs whose ids are in `bytes`, one after another.
    ///
    /// # Errors
    ///
    /// Fails if that is not a whole number of ids, or if the disk fails.
    pub async fn add(&mut self, bytes: &[u8]) -> Result<(), Error> {
        let (ids, rest) = bytes.as_chunks();
        if !rest.is_empty() {
            return Err(Error::Corrupt);
        }
        for id in ids.iter().map(|id| BlobId(*id)) {
            let [first, ..] = id.0;
            let part = self.parts.get_mut(usize::from(first)).ok_or(Error::Corrupt)?;
            if part.push(id) {
                part.flush(&mut self.scratch).await?;
            }
        }
        Ok(())
    }

    /// The one to look at now; none after the last, and before the first call of
    /// [`References::advance`].
    pub(crate) fn head(&self) -> Option<BlobId> {
        self.head
    }

    /// Goes on to the next one that is different.
    pub(crate) async fn advance(&mut self) -> Result<(), Error> {
        loop {
            let id = self.sorted.get(self.at..).and_then(|rest| rest.first_chunk()).map(|id| BlobId(*id));
            if let Some(id) = id {
                self.at = self.at.saturating_add(id.0.len());
                if Some(id) != self.head {
                    self.head = Some(id);
                    return Ok(());
                }
                continue;
            }
            let Some(part) = self.parts.get_mut(self.next) else {
                self.head = None;
                return Ok(());
            };
            self.next = self.next.saturating_add(1);
            let mut part_ids = std::mem::take(&mut self.sorted);
            part.take_all(&self.scratch, &mut part_ids).await?;
            self.at = 0;
            self.sorted = if part_ids.is_empty() {
                part_ids
            } else {
                // Not on the core, which has requests to answer.
                kinetio::spawn_blocking(move || {
                    part_ids.as_chunks_mut::<16>().0.sort_unstable();
                    part_ids
                })
                .await
            };
        }
    }
}
