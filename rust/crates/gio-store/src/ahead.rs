use kinetio::fs::File;

/// How much of a file is written to the disk at a time while more arrives.
/// Shorter files are not worth it.
const STEP: u64 = 1 << 20;

/// Has a file that grows written to the disk all the while. Flushing it in the
/// end then takes little time, and the disk does not stand still before that.
#[derive(Debug, Default)]
pub(crate) struct Ahead {
    started: u64,
}

impl Ahead {
    /// Called when `file` holds `size` bytes.
    pub(crate) async fn grown(&mut self, file: &File, size: u64) {
        let more = size.saturating_sub(self.started);
        if more >= STEP {
            let length = u32::try_from(more).unwrap_or(u32::MAX);
            // Only advice: the flush in the end reports what goes wrong.
            let _ = file.start_sync(self.started, length).await;
            self.started = self.started.saturating_add(length.into());
        }
    }
}
