//! A thread-local cap for one codec call's serialized output.
//!
//! The FFI boundary needs a hard output bound while a body is being written,
//! not after an unbounded `Vec` already exists. A caller opens one budget
//! around a complete translation; every byte the JSON writer emits is charged
//! to it. Once the cap is reached the writer stops and the guard reports the
//! overflow, so the caller can return a typed too-large outcome and drop the
//! partial bytes. Ordinary library callers never open a budget and keep the
//! unbounded `usize::MAX` default.

use std::cell::Cell;

thread_local! {
    static LIMIT: Cell<usize> = const { Cell::new(usize::MAX) };
    static USED: Cell<usize> = const { Cell::new(0) };
    static EXCEEDED: Cell<bool> = const { Cell::new(false) };
}

/// One active output budget. Dropping it restores the previous limit, which
/// keeps a nested or panicking call from leaking the cap to its caller.
pub struct OutputBudget {
    previous_limit: usize,
    previous_used: usize,
    previous_exceeded: bool,
}

/// Open a budget of `limit` bytes for the current thread.
pub fn limit_output(limit: usize) -> OutputBudget {
    let (previous_limit, previous_used, previous_exceeded) = LIMIT.with(|cell| {
        let previous = (cell.get(), USED.with(Cell::get), EXCEEDED.with(Cell::get));
        cell.set(limit);
        USED.with(|used| used.set(0));
        EXCEEDED.with(|exceeded| exceeded.set(false));
        previous
    });
    OutputBudget {
        previous_limit,
        previous_used,
        previous_exceeded,
    }
}

impl OutputBudget {
    /// Reports that at least one write was refused because the cap was hit.
    pub fn exceeded(&self) -> bool {
        EXCEEDED.with(Cell::get)
    }
}

impl Drop for OutputBudget {
    fn drop(&mut self) {
        LIMIT.with(|cell| cell.set(self.previous_limit));
        USED.with(|used| used.set(self.previous_used));
        EXCEEDED.with(|exceeded| exceeded.set(self.previous_exceeded));
    }
}

/// Charge `bytes` to the active budget. A refusal stops the current value and
/// every later one from being written.
pub(crate) fn take(bytes: usize) -> bool {
    if EXCEEDED.with(Cell::get) {
        return false;
    }
    let limit = LIMIT.with(Cell::get);
    if limit == usize::MAX {
        return true;
    }
    let used = USED.with(Cell::get);
    match used.checked_add(bytes) {
        Some(next) if next <= limit => {
            USED.with(|cell| cell.set(next));
            true
        }
        _ => {
            EXCEEDED.with(|cell| cell.set(true));
            false
        }
    }
}
