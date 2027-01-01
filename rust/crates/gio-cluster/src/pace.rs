use std::sync::atomic::{AtomicU64, Ordering::Relaxed};
use std::time::{Duration, Instant};

use gio_obs::metrics::Counter;

/// What an operation costs besides the bytes it moves, in bytes that the disk
/// could have moved meanwhile. Without it, a great many small blobs would pass
/// for little work.
const OPERATION: u64 = 64 << 10;

/// For how long after a request a node is taken to be busy.
const BUSY: u64 = 200_000_000;

/// Shorter naps, in nanoseconds, cost more than they give.
const NAP: u64 = 1_000_000;

/// The longest that one operation may take, in nanoseconds: a minute.
const LONGEST: u64 = 60_000_000_000;

/// Keeps work in the background from getting in the way of a node's requests.
/// While there are some, it goes on at a limited rate; when there are none, as
/// fast as it can. Every core and everything in the background shares one.
#[derive(Debug)]
pub struct Pace {
    /// Bytes per second; zero is without limit.
    rate: u64,
    started: Counter,
    ended: Counter,
    /// What the times below count from, in nanoseconds.
    origin: Instant,
    /// How many requests had ended when that was looked at, and when there were
    /// more than the time before.
    seen: AtomicU64,
    active: AtomicU64,
    /// When the work so far would have been done at that rate.
    due: AtomicU64,
}

/// A request that is under way until this is dropped.
#[derive(Debug)]
pub struct Request<'a>(&'a Pace);

impl Drop for Request<'_> {
    fn drop(&mut self) {
        self.0.ended.add(1);
    }
}

impl Pace {
    /// At most `rate` bytes per second while there are requests, or any number if
    /// that is zero.
    #[must_use]
    pub fn new(rate: u64) -> Self {
        Self {
            rate,
            started: Counter::default(),
            ended: Counter::default(),
            origin: Instant::now(),
            seen: AtomicU64::new(0),
            active: AtomicU64::new(0),
            due: AtomicU64::new(0),
        }
    }

    /// Call it when a request starts, and drop what it returns at its end.
    #[must_use]
    pub fn request(&self) -> Request<'_> {
        self.started.add(1);
        Request(self)
    }

    /// Returns when `bytes` more may be moved.
    pub async fn take(&self, bytes: u64) {
        let now = self.now();
        if self.rate == 0 || !self.is_busy(now) {
            kinetio::yield_now().await;
            return;
        }
        let cost = u128::from(bytes.saturating_add(OPERATION)).saturating_mul(1_000_000_000);
        let cost = cost.checked_div(self.rate.into()).and_then(|cost| u64::try_from(cost).ok());
        let cost = cost.unwrap_or(LONGEST).min(LONGEST);
        // Time that was not used is not saved up: that would allow a burst later.
        self.due.fetch_max(now, Relaxed);
        let due = self.due.fetch_add(cost, Relaxed).saturating_add(cost);
        match due.saturating_sub(now) {
            ..NAP => kinetio::yield_now().await,
            wait => kinetio::time::sleep(Duration::from_nanos(wait)).await,
        }
    }

    fn now(&self) -> u64 {
        // That is enough for 584 years.
        u64::try_from(self.origin.elapsed().as_nanos()).unwrap_or(u64::MAX)
    }

    fn is_busy(&self, now: u64) -> bool {
        // In this order, a request that starts or ends meanwhile is seen.
        let ended = self.ended.get();
        if self.started.get() != ended || self.seen.load(Relaxed) != ended {
            self.seen.store(ended, Relaxed);
            self.active.store(now.max(1), Relaxed);
            return true;
        }
        let active = self.active.load(Relaxed);
        active > 0 && now.saturating_sub(active) < BUSY
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn work_slows_down_while_there_are_requests() {
        kinetio::block_on(async {
            let time = async |pace: &Pace| {
                let started = Instant::now();
                for _ in 0..50 {
                    pace.take(64 << 10).await;
                }
                started.elapsed()
            };
            let busy = Duration::from_millis(95)..Duration::from_secs(2);
            let idle = ..Duration::from_millis(50);
            let pace = Pace::new(64 << 20);
            assert!(idle.contains(&time(&pace).await));
            // 100 times 64 KiB, at 1024 of them per second.
            let request = pace.request();
            assert!(busy.contains(&time(&pace).await));
            drop(request);
            assert!(busy.contains(&time(&pace).await));
            kinetio::time::sleep(Duration::from_nanos(BUSY)).await;
            assert!(idle.contains(&time(&pace).await));
            // One that came and went.
            drop(pace.request());
            assert!(busy.contains(&time(&pace).await));

            let pace = Pace::new(0);
            let _request = pace.request();
            assert!(idle.contains(&time(&pace).await));
        });
    }
}
