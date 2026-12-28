//! Counting heap allocations, to test that a path makes none.
//!
//! ```
//! #[global_allocator]
//! static ALLOC: gio_test::alloc::Counting = gio_test::alloc::Counting;
//!
//! let (count, sum) = gio_test::alloc::count(|| 1 + 1);
//! assert_eq!((count, sum), (0, 2));
//! ```

use std::alloc::{GlobalAlloc, Layout, System};
use std::cell::Cell;
use std::sync::atomic::{AtomicU64, Ordering::Relaxed};

static TOTAL: AtomicU64 = AtomicU64::new(0);

thread_local! {
    static COUNT: Cell<u64> = const { Cell::new(0) };
}

/// The system allocator, counting the calls each thread makes.
pub struct Counting;

fn add_one() {
    TOTAL.fetch_add(1, Relaxed);
    // Not available while a thread is being taken down, which no test measures.
    let _ = COUNT.try_with(|count| count.set(count.get() + 1));
}

// SAFETY: every call goes to `System` unchanged. Counting touches only integers
// that need no allocation and no destructor.
unsafe impl GlobalAlloc for Counting {
    unsafe fn alloc(&self, layout: Layout) -> *mut u8 {
        add_one();
        // SAFETY: the caller keeps `alloc`'s contract, which is `System`'s.
        unsafe { System.alloc(layout) }
    }

    unsafe fn alloc_zeroed(&self, layout: Layout) -> *mut u8 {
        add_one();
        // SAFETY: as above.
        unsafe { System.alloc_zeroed(layout) }
    }

    unsafe fn realloc(&self, ptr: *mut u8, layout: Layout, size: usize) -> *mut u8 {
        add_one();
        // SAFETY: as above; `ptr` came from `System`, like every pointer here.
        unsafe { System.realloc(ptr, layout, size) }
    }

    unsafe fn dealloc(&self, ptr: *mut u8, layout: Layout) {
        // SAFETY: as above.
        unsafe { System.dealloc(ptr, layout) }
    }
}

/// How often the whole process has allocated, to compare before and after work
/// that spans threads. Needs [`Counting`] as the global allocator.
pub fn total() -> u64 {
    TOTAL.load(Relaxed)
}

/// Runs `work` and returns how often it allocated on this thread. Needs
/// [`Counting`] as the global allocator.
///
/// # Panics
///
/// Panics if [`Counting`] is not the global allocator, because the count would
/// always be zero.
pub fn count<T>(work: impl FnOnce() -> T) -> (u64, T) {
    let read = || COUNT.with(Cell::get);
    let before = read();
    drop(std::hint::black_box(Box::new(0u8)));
    assert_ne!(read(), before, "gio_test::alloc::Counting is not the global allocator");
    let before = read();
    let result = work();
    (read() - before, result)
}
