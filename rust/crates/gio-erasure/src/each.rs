use std::future::poll_fn;
use std::pin::pin;
use std::task::Poll;

/// How many are done at the same time. They are part of the caller's future,
/// which so needs no memory of its own for them.
const WIDTH: usize = 8;

/// Does `work` on every item, eight at a time, and waits for all. None of it
/// runs on if this is dropped.
pub async fn each<I: Iterator, F: Future<Output = ()>>(items: I, work: impl Fn(I::Item) -> F) {
    let mut futures = items.map(work).fuse();
    let mut a = pin!(futures.next());
    let mut b = pin!(futures.next());
    let mut c = pin!(futures.next());
    let mut d = pin!(futures.next());
    let mut e = pin!(futures.next());
    let mut f = pin!(futures.next());
    let mut g = pin!(futures.next());
    let mut h = pin!(futures.next());
    poll_fn(|cx| {
        let slots: [_; WIDTH] = [&mut a, &mut b, &mut c, &mut d, &mut e, &mut f, &mut g, &mut h];
        let mut waiting = false;
        for slot in slots {
            while let Some(future) = slot.as_mut().as_pin_mut() {
                if future.poll(cx).is_pending() {
                    waiting = true;
                    break;
                }
                // The next one takes its place.
                slot.set(futures.next());
            }
        }
        if waiting { Poll::Pending } else { Poll::Ready(()) }
    })
    .await;
}

#[cfg(test)]
mod tests {
    #![allow(clippy::unwrap_used, clippy::arithmetic_side_effects)]
    use super::*;
    use std::cell::Cell;
    use std::time::Duration;

    #[test]
    fn all_are_done_and_some_together() {
        kinetio::Runtime::new().unwrap().block_on(async {
            for count in [0, 1, 7, 8, 9, 40] {
                let mut items = vec![0; count];
                let (now, most) = (Cell::new(0), Cell::new(0));
                let (now, most) = (&now, &most);
                each(items.iter_mut().enumerate(), |(n, item)| async move {
                    now.set(now.get() + 1);
                    most.set(most.get().max(now.get()));
                    if n % 3 > 0 {
                        kinetio::time::sleep(Duration::from_millis(n as u64 % 5)).await;
                    }
                    now.set(now.get() - 1);
                    *item += 1;
                })
                .await;
                assert!(items.iter().all(|item| *item == 1), "{items:?}");
                assert!((count.min(3)..=WIDTH).contains(&most.get()) || count < 3, "{}", most.get());
            }
        });
    }
}
