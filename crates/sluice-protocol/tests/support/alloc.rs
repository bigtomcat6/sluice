// SPDX-License-Identifier: Apache-2.0
//! Deterministic allocation accounting for the conversion-cost tests.
//!
//! The counters are thread-local, so a test that runs next to the harness
//! counts only the allocations of its own thread. The default system allocator
//! still serves every request; this wrapper only records requested sizes.
//!
//! Two byte metrics are recorded for the same run:
//!
//! - `bytes`: the requested size of every successful `alloc`/`alloc_zeroed`
//!   plus the full `new_size` of every successful `realloc`, including
//!   same-size and shrinking reallocations. This is a stable call-volume bound.
//! - `growth_bytes`: the same `alloc`/`alloc_zeroed` sizes, but a `realloc`
//!   contributes only its positive growth (`new_size - old_size`); shrinking
//!   and same-size reallocations contribute zero.
//!
//! Neither is live heap size or allocator usable size. `count` is the number of
//! allocating operations; `alloc_count` and `realloc_count` split it by kind.
//!
//! A separate [`start_live`] scope samples the net bytes still allocated on the
//! measuring thread. It is used only for retained-state tests: allocations made
//! before the scope are not counted, and frees of those older allocations are
//! clamped at zero. Sampling at quiescent points (after every downstream frame
//! has been consumed) reports retained memory, not transient output buffers.

use std::alloc::{GlobalAlloc, Layout, System};
use std::cell::Cell;

thread_local! {
    static ENABLED: Cell<bool> = const { Cell::new(false) };
    static BYTES: Cell<u64> = const { Cell::new(0) };
    static GROWTH_BYTES: Cell<u64> = const { Cell::new(0) };
    static COUNT: Cell<u64> = const { Cell::new(0) };
    static ALLOC_COUNT: Cell<u64> = const { Cell::new(0) };
    static REALLOC_COUNT: Cell<u64> = const { Cell::new(0) };
    static HISTOGRAM: Cell<[u64; HISTOGRAM_BUCKETS.len()]> =
        const { Cell::new([0; HISTOGRAM_BUCKETS.len()]) };
    static SIZES: Cell<[(usize, u64); 48]> = const { Cell::new([(0, 0); 48]) };
    static LIVE_ENABLED: Cell<bool> = const { Cell::new(false) };
    static LIVE_BYTES: Cell<u64> = const { Cell::new(0) };
    static RETAINED_PEAK: Cell<u64> = const { Cell::new(0) };
}

/// Upper bound of each allocation-size bucket, in requested bytes.
pub const HISTOGRAM_BUCKETS: [usize; 17] = [
    8,
    16,
    24,
    32,
    48,
    64,
    96,
    128,
    192,
    256,
    384,
    512,
    768,
    1024,
    4096,
    16384,
    usize::MAX,
];

pub struct CountingAlloc;

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct AllocStats {
    /// `alloc`/`alloc_zeroed` sizes plus every full realloc `new_size`.
    pub bytes: u64,
    /// `alloc`/`alloc_zeroed` sizes plus only positive realloc growth.
    pub growth_bytes: u64,
    /// Every successful allocating operation.
    pub count: u64,
    pub alloc_count: u64,
    pub realloc_count: u64,
}

impl std::ops::AddAssign for AllocStats {
    fn add_assign(&mut self, other: Self) {
        self.bytes = self.bytes.saturating_add(other.bytes);
        self.growth_bytes = self.growth_bytes.saturating_add(other.growth_bytes);
        self.count = self.count.saturating_add(other.count);
        self.alloc_count = self.alloc_count.saturating_add(other.alloc_count);
        self.realloc_count = self.realloc_count.saturating_add(other.realloc_count);
    }
}

fn record(size: usize, growth: usize, live_delta: i64, realloc: bool) {
    let _ = LIVE_ENABLED.try_with(|enabled| {
        if enabled.get() {
            LIVE_BYTES.with(|bytes| {
                let current = bytes.get();
                bytes.set(if live_delta >= 0 {
                    current.saturating_add(live_delta as u64)
                } else {
                    current.saturating_sub(live_delta.unsigned_abs())
                });
            });
        }
    });
    let _ = ENABLED.try_with(|enabled| {
        if enabled.get() {
            BYTES.with(|bytes| bytes.set(bytes.get().saturating_add(size as u64)));
            GROWTH_BYTES.with(|bytes| bytes.set(bytes.get().saturating_add(growth as u64)));
            COUNT.with(|count| count.set(count.get() + 1));
            if realloc {
                REALLOC_COUNT.with(|count| count.set(count.get() + 1));
            } else {
                ALLOC_COUNT.with(|count| count.set(count.get() + 1));
            }
            HISTOGRAM.with(|histogram| {
                let index = sizes_index(size);
                let mut counts = histogram.get();
                counts[index] = counts[index].saturating_add(1);
                histogram.set(counts);
            });
            SIZES.with(|sizes| {
                let mut table = sizes.get();
                for slot in &mut table {
                    if slot.0 == size {
                        slot.1 += 1;
                        sizes.set(table);
                        return;
                    }
                    if slot.0 == 0 {
                        *slot = (size, 1);
                        sizes.set(table);
                        return;
                    }
                }
            });
        }
    });
}

fn record_alloc(size: usize) {
    record(size, size, size as i64, false);
}

fn record_realloc(old_size: usize, new_size: usize) {
    record(
        new_size,
        new_size.saturating_sub(old_size),
        new_size as i64 - old_size as i64,
        true,
    );
}

fn record_free(size: usize) {
    let _ = LIVE_ENABLED.try_with(|enabled| {
        if enabled.get() {
            LIVE_BYTES.with(|bytes| bytes.set(bytes.get().saturating_sub(size as u64)));
        }
    });
}

fn sizes_index(size: usize) -> usize {
    HISTOGRAM_BUCKETS
        .iter()
        .position(|bucket| size <= *bucket)
        .unwrap_or(HISTOGRAM_BUCKETS.len() - 1)
}

unsafe impl GlobalAlloc for CountingAlloc {
    unsafe fn alloc(&self, layout: Layout) -> *mut u8 {
        let ptr = unsafe { System.alloc(layout) };
        if !ptr.is_null() {
            record_alloc(layout.size());
        }
        ptr
    }

    unsafe fn alloc_zeroed(&self, layout: Layout) -> *mut u8 {
        let ptr = unsafe { System.alloc_zeroed(layout) };
        if !ptr.is_null() {
            record_alloc(layout.size());
        }
        ptr
    }

    unsafe fn dealloc(&self, ptr: *mut u8, layout: Layout) {
        record_free(layout.size());
        unsafe { System.dealloc(ptr, layout) };
    }

    unsafe fn realloc(&self, ptr: *mut u8, layout: Layout, new_size: usize) -> *mut u8 {
        let out = unsafe { System.realloc(ptr, layout, new_size) };
        if !out.is_null() {
            record_realloc(layout.size(), new_size);
        }
        out
    }
}

struct CaptureGuard;

impl Drop for CaptureGuard {
    fn drop(&mut self) {
        let _ = ENABLED.try_with(|enabled| enabled.set(false));
    }
}

/// Current counters without resetting capture or changing its state.
///
/// This is used by code that needs a before/after window inside an already
/// enabled [`measure`] scope, such as the retained-append probe in the library
/// unit tests. When accounting is disabled the cells are stale but unchanged,
/// so a window around an unmeasured call still observes a zero delta.
pub fn snapshot() -> AllocStats {
    AllocStats {
        bytes: BYTES.with(Cell::get),
        growth_bytes: GROWTH_BYTES.with(Cell::get),
        count: COUNT.with(Cell::get),
        alloc_count: ALLOC_COUNT.with(Cell::get),
        realloc_count: REALLOC_COUNT.with(Cell::get),
    }
}

/// Run one closure with allocation accounting enabled on this thread.
pub fn measure<T>(f: impl FnOnce() -> T) -> (T, AllocStats) {
    let already = ENABLED.with(Cell::get);
    assert!(!already, "allocation measurement must not nest");
    BYTES.with(|bytes| bytes.set(0));
    GROWTH_BYTES.with(|bytes| bytes.set(0));
    COUNT.with(|count| count.set(0));
    ALLOC_COUNT.with(|count| count.set(0));
    REALLOC_COUNT.with(|count| count.set(0));
    HISTOGRAM.with(|histogram| histogram.set([0; HISTOGRAM_BUCKETS.len()]));
    SIZES.with(|sizes| sizes.set([(0, 0); 48]));
    ENABLED.with(|enabled| enabled.set(true));
    let guard = CaptureGuard;
    let value = f();
    drop(guard);
    let stats = AllocStats {
        bytes: BYTES.with(Cell::get),
        growth_bytes: GROWTH_BYTES.with(Cell::get),
        count: COUNT.with(Cell::get),
        alloc_count: ALLOC_COUNT.with(Cell::get),
        realloc_count: REALLOC_COUNT.with(Cell::get),
    };
    (value, stats)
}

pub struct LiveGuard;

impl Drop for LiveGuard {
    fn drop(&mut self) {
        let _ = LIVE_ENABLED.try_with(|enabled| enabled.set(false));
    }
}

impl LiveGuard {
    /// Record the net bytes currently retained on this thread and return it.
    ///
    /// Call this only at quiescent points after every transient output frame
    /// has been dropped. The returned value is the growth relative to
    /// [`start_live`], not the process's total heap.
    pub fn sample(&self) -> u64 {
        let current = LIVE_BYTES.with(Cell::get);
        RETAINED_PEAK.with(|peak| peak.set(peak.get().max(current)));
        current
    }

    /// Largest value seen by [`LiveGuard::sample`] since the scope started.
    pub fn peak(&self) -> u64 {
        RETAINED_PEAK.with(Cell::get)
    }
}

/// Start recording net retained allocation growth on this thread.
///
/// Nested scopes are rejected, matching [`measure`]. The guard disables live
/// accounting when dropped; values already sampled stay readable through the
/// guard only.
pub fn start_live() -> LiveGuard {
    let already = LIVE_ENABLED.with(Cell::get);
    assert!(!already, "live measurement must not nest");
    LIVE_BYTES.with(|bytes| bytes.set(0));
    RETAINED_PEAK.with(|peak| peak.set(0));
    LIVE_ENABLED.with(|enabled| enabled.set(true));
    LiveGuard
}

/// Allocation counts by requested-size bucket for the last [`measure`].
pub fn histogram() -> [u64; HISTOGRAM_BUCKETS.len()] {
    HISTOGRAM.with(Cell::get)
}

/// Exact requested sizes for the last [`measure`], largest counts first.
pub fn sizes() -> Vec<(usize, u64)> {
    let mut sizes = SIZES.with(Cell::get).to_vec();
    sizes.retain(|(size, count)| *size != 0 && *count != 0);
    sizes.sort_by_key(|&(_, count)| std::cmp::Reverse(count));
    sizes
}
