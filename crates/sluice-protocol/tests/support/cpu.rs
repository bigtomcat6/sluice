// SPDX-License-Identifier: Apache-2.0
//! Thread CPU time through the local OS clock, without a new dependency.
//!
//! Wall-clock elapsed time is not CPU time: it includes scheduler waits and is
//! the wrong signal for a codec microbenchmark. `CLOCK_THREAD_CPUTIME_ID` is
//! available on the Unix targets this workspace tests. Other targets return
//! `None`; the report prints `NA` instead of relabelling wall time.

#[cfg(all(
    unix,
    target_pointer_width = "64",
    any(target_os = "macos", target_os = "linux")
))]
mod imp {
    #[repr(C)]
    struct Timespec {
        seconds: i64,
        nanoseconds: i64,
    }

    // macOS (`_CLOCK_THREAD_CPUTIME_ID`) and glibc use different numbers.
    #[cfg(target_os = "macos")]
    const CLOCK_THREAD_CPUTIME_ID: i32 = 16;
    #[cfg(target_os = "linux")]
    const CLOCK_THREAD_CPUTIME_ID: i32 = 3;

    unsafe extern "C" {
        fn clock_gettime(clock_id: i32, time: *mut Timespec) -> i32;
    }

    pub fn thread_cpu_ns() -> Option<u128> {
        let mut time = Timespec {
            seconds: 0,
            nanoseconds: 0,
        };
        // SAFETY: `time` points to a writable `Timespec` for the duration of
        // the call and the clock id is a documented thread CPU clock.
        let status = unsafe { clock_gettime(CLOCK_THREAD_CPUTIME_ID, &mut time) };
        if status != 0 || time.nanoseconds < 0 || time.seconds < 0 {
            return None;
        }
        Some(
            (time.seconds as u128)
                .saturating_mul(1_000_000_000)
                .saturating_add(time.nanoseconds as u128),
        )
    }
}

#[cfg(not(all(
    unix,
    target_pointer_width = "64",
    any(target_os = "macos", target_os = "linux")
)))]
mod imp {
    pub fn thread_cpu_ns() -> Option<u128> {
        None
    }
}

#[allow(unused_imports)]
pub use imp::thread_cpu_ns;
