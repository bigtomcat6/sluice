// SPDX-License-Identifier: Apache-2.0
//! Per-route health: EWMA scoring inputs and the circuit breaker.
//!
//! All fields are atomics. The request path never takes a lock. The breaker
//! states and their shape are stable so a snapshot can be persisted and
//! restored:
//!
//! * `closed` — normal traffic.
//! * `open` — excluded until `open_until_ms`; every request fails over to
//!   another route.
//! * `half_open` — exactly one probe is allowed. The probe is claimed with a
//!   single `compare_exchange` on the circuit state, so concurrent requests
//!   cannot both probe. The breaker is only *recovered* (closed) after the
//!   probe completes successfully; any other outcome re-opens it. A probe that
//!   is dropped without an observation also re-opens, because recovery requires
//!   a complete success.
//!
//! Rate limits open the breaker immediately. A known quota exhaustion does not
//! touch the breaker; it sets a local cooling deadline instead.

use std::sync::atomic::{AtomicI64, AtomicU32, AtomicU64, Ordering};
use std::sync::Arc;

use crate::ewma;

// Positive values are open deadlines; negative values hold a probe claim
// plus a pending cooldown extension (state - PROBING). The extension can
// change while a probe runs, but only its owner may clear the claim bit.
const CLOSED: i64 = 0;
const PROBING: i64 = i64::MIN;

/// Breaker and cooldown tuning. Cooldowns are bounded by `max_cooldown_ms`.
#[derive(Clone, Copy, Debug)]
pub struct BreakerSettings {
    pub failure_threshold: u32,
    pub cooldown_ms: u64,
    pub max_cooldown_ms: u64,
    pub rate_limit_cooldown_ms: u64,
    /// Cap for a valid `Retry-After` header, so an upstream cannot pin a route
    /// for an unbounded time.
    pub retry_after_cap_ms: u64,
    /// Simultaneous upstream failures inside this window count as one breaker
    /// failure. Per-request telemetry still records every attempt.
    pub failure_collapse_ms: u64,
    pub quota_cooldown_ms: u64,
}

impl Default for BreakerSettings {
    fn default() -> Self {
        Self {
            failure_threshold: 5,
            cooldown_ms: 30_000,
            max_cooldown_ms: 300_000,
            rate_limit_cooldown_ms: 15_000,
            retry_after_cap_ms: 60_000,
            failure_collapse_ms: 3_000,
            quota_cooldown_ms: 60_000,
        }
    }
}

/// Health-relevant classification of one terminal attempt.
///
/// Classification policy (which upstream outcome maps to which flag) belongs to
/// the selector; the state machine only consumes the result.
#[derive(Clone, Copy, Debug, Default)]
pub struct Observation {
    /// This attempt contributes a 0/1 sample to the success EWMA.
    pub success_sample: bool,
    /// The attempt is a complete success.
    pub success: bool,
    /// An upstream fault that counts toward the consecutive-failure breaker.
    pub upstream_fault: bool,
    /// A rate limit, which opens the breaker immediately.
    pub rate_limited: bool,
    /// A known quota exhaustion, which cools the route without opening it.
    pub quota_exhausted: bool,
}

/// The result of asking a breaker whether an attempt may start.
pub enum Begin {
    /// The attempt may proceed. `Some(guard)` means this attempt is the single
    /// half-open probe and must report a complete result.
    Allowed(Option<ProbeGuard>),
    /// The route is excluded right now.
    Excluded,
}

/// Claims the single half-open probe slot. Dropping it without a resolution
/// re-opens the breaker: recovery requires a complete success.
pub struct ProbeGuard {
    stats: Arc<CandidateStats>,
    cfg: BreakerSettings,
    previous_deadline: i64,
    resolved: bool,
}

impl ProbeGuard {
    /// Consume the guard without recording an outcome, leaving the breaker
    /// half-open for the next request. Used when an attempt never reached the
    /// upstream for a reason unrelated to its health (for example a metering
    /// failure before dispatch).
    pub fn release(self) {
        let previous = self.previous_deadline;
        self.resolve(previous, now_or_zero());
    }

    fn resolve(mut self, next: i64, now: i64) {
        self.resolved = true;
        self.finish_claim(next, now);
    }

    fn finish_claim(&self, next: i64, now: i64) {
        let mut state = self.stats.state.load(Ordering::SeqCst);
        loop {
            debug_assert!(state < 0, "a live probe owns the claim");
            let pending = state - PROBING;
            let target = if next == CLOSED && pending <= now {
                CLOSED
            } else {
                next.max(pending)
            };
            match self.stats.state.compare_exchange(
                state,
                target,
                Ordering::SeqCst,
                Ordering::SeqCst,
            ) {
                Ok(_) => {
                    if target == CLOSED {
                        self.stats.opens.store(0, Ordering::SeqCst);
                    } else if next > self.previous_deadline {
                        self.stats.opens.fetch_add(1, Ordering::SeqCst);
                    }
                    return;
                }
                Err(current) => state = current,
            }
        }
    }
}

impl Drop for ProbeGuard {
    fn drop(&mut self) {
        if self.resolved {
            return;
        }
        // No complete observation: the probe did not prove health. Re-open
        // instead of clearing the claim, so a dropped probe never releases a
        // half-open slot.
        let now = now_or_zero();
        self.finish_claim(cooldown_deadline(now, self.cfg.cooldown_ms, self.cfg), now);
    }
}

impl std::fmt::Debug for ProbeGuard {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("ProbeGuard").finish()
    }
}

/// Atomic health record for one route identity.
#[derive(Debug)]
pub struct CandidateStats {
    success: AtomicU64,
    latency_ms: AtomicU64,
    cost_micros: AtomicU64,
    alpha: AtomicU64,
    consecutive_failures: AtomicU32,
    last_failure_ms: AtomicI64,
    state: AtomicI64,
    opens: AtomicU64,
    requests: AtomicU64,
    failures: AtomicU64,
    quota_until_ms: AtomicI64,
}

/// Persisted health values for [`CandidateStats::restore`].
#[derive(Clone, Copy, Debug)]
pub struct RestoreState<'a> {
    pub success_ewma: f64,
    pub latency_ewma_ms: f64,
    pub cost_ewma_micros: f64,
    pub consecutive_failures: u32,
    /// Snapshot label: `closed`, `open` or `half_open`.
    pub breaker_state: &'a str,
    pub open_until_ms: i64,
    pub requests: u64,
    pub failures: u64,
}

impl CandidateStats {
    /// A cold route: neutral success, no latency or cost evidence.
    pub fn cold() -> Self {
        Self::from_restore(None, BreakerSettings::default(), now_or_zero())
    }

    pub fn cold_with(alpha: f64) -> Self {
        let stats = Self::cold();
        stats.set_alpha(alpha);
        stats
    }

    pub fn restore(row: RestoreState<'_>, cfg: BreakerSettings, now: i64) -> Self {
        Self::from_restore(Some(row), cfg, now)
    }

    fn from_restore(row: Option<RestoreState<'_>>, cfg: BreakerSettings, now: i64) -> Self {
        let stats = Self {
            success: AtomicU64::new(f64::to_bits(1.0)),
            latency_ms: AtomicU64::new(0.0_f64.to_bits()),
            cost_micros: AtomicU64::new(0.0_f64.to_bits()),
            alpha: AtomicU64::new(0.2_f64.to_bits()),
            consecutive_failures: AtomicU32::new(0),
            last_failure_ms: AtomicI64::new(0),
            state: AtomicI64::new(CLOSED),
            opens: AtomicU64::new(0),
            requests: AtomicU64::new(0),
            failures: AtomicU64::new(0),
            quota_until_ms: AtomicI64::new(0),
        };
        let Some(row) = row else {
            return stats;
        };
        stats
            .success
            .store(row.success_ewma.to_bits(), Ordering::SeqCst);
        stats
            .latency_ms
            .store(row.latency_ewma_ms.to_bits(), Ordering::SeqCst);
        stats
            .cost_micros
            .store(row.cost_ewma_micros.to_bits(), Ordering::SeqCst);
        stats
            .consecutive_failures
            .store(row.consecutive_failures, Ordering::SeqCst);
        stats.requests.store(row.requests, Ordering::SeqCst);
        stats.failures.store(row.failures, Ordering::SeqCst);
        // A crash during a half-open probe is not a recovery: restore it as an
        // open breaker with a fresh cooldown so the next request probes.
        match row.breaker_state {
            "open" => stats
                .state
                .store(row.open_until_ms.max(1), Ordering::SeqCst),
            "half_open" => stats.state.store(
                row.open_until_ms.max(deadline(now, cfg.cooldown_ms)),
                Ordering::SeqCst,
            ),
            _ => {}
        }
        stats
    }

    pub fn consecutive_failures(&self) -> u32 {
        self.consecutive_failures.load(Ordering::SeqCst)
    }

    pub fn success_ewma(&self) -> f64 {
        f64::from_bits(self.success.load(Ordering::SeqCst))
    }

    pub fn latency_ewma_ms(&self) -> f64 {
        f64::from_bits(self.latency_ms.load(Ordering::SeqCst))
    }

    pub fn cost_ewma_micros(&self) -> f64 {
        f64::from_bits(self.cost_micros.load(Ordering::SeqCst))
    }

    pub fn requests(&self) -> u64 {
        self.requests.load(Ordering::SeqCst)
    }

    pub fn failures(&self) -> u64 {
        self.failures.load(Ordering::SeqCst)
    }

    pub fn breaker_state(&self) -> &'static str {
        state_label(self.state.load(Ordering::SeqCst))
    }

    /// Open deadline, or the pending cooldown behind a half-open probe. Closed
    /// reports zero.
    pub fn open_until_ms(&self) -> i64 {
        let state = self.state.load(Ordering::SeqCst);
        if state < 0 {
            state - PROBING
        } else {
            state
        }
    }

    /// Breaker label and open deadline from one atomic load, so a persisted
    /// snapshot can never mix two states.
    pub fn snapshot_state(&self) -> (&'static str, i64) {
        let state = self.state.load(Ordering::SeqCst);
        let label = state_label(state);
        let deadline = if state < 0 { state - PROBING } else { state };
        (label, deadline)
    }

    pub fn cooling_until_ms(&self) -> i64 {
        self.quota_until_ms.load(Ordering::SeqCst)
    }

    /// Whether a new attempt may start without claiming the probe.
    pub fn available(&self, now: i64) -> bool {
        if self.quota_until_ms.load(Ordering::SeqCst) > now {
            return false;
        }
        match self.state.load(Ordering::SeqCst) {
            CLOSED => true,
            claimed if claimed < 0 => false,
            deadline => now >= deadline,
        }
    }

    /// Claim an attempt slot, atomically taking the half-open probe if the
    /// breaker is half-open (or just became half-open).
    pub fn begin(self: &Arc<Self>, now: i64, cfg: BreakerSettings) -> Begin {
        if self.quota_until_ms.load(Ordering::SeqCst) > now {
            return Begin::Excluded;
        }
        loop {
            let state = self.state.load(Ordering::SeqCst);
            match state {
                CLOSED => return Begin::Allowed(None),
                claimed if claimed < 0 => return Begin::Excluded,
                deadline if now < deadline => return Begin::Excluded,
                _ => {}
            }
            if self
                .state
                .compare_exchange(state, PROBING, Ordering::SeqCst, Ordering::SeqCst)
                .is_ok()
            {
                return Begin::Allowed(Some(ProbeGuard {
                    stats: Arc::clone(self),
                    cfg,
                    previous_deadline: state,
                    resolved: false,
                }));
            }
        }
    }

    /// Record one terminal attempt. Only the owned guard can resolve a probe.
    #[allow(clippy::too_many_arguments)]
    pub fn observe(
        &self,
        observation: Observation,
        latency_ms: Option<f64>,
        cost_micros: Option<f64>,
        probe: Option<ProbeGuard>,
        retry_after_ms: Option<u64>,
        cfg: BreakerSettings,
        now: i64,
    ) {
        self.requests.fetch_add(1, Ordering::SeqCst);
        let alpha = f64::from_bits(self.alpha.load(Ordering::Relaxed));
        let success = observation.success;
        if observation.success_sample {
            ewma::update(&self.success, if success { 1.0 } else { 0.0 }, alpha, false);
        }

        if success {
            self.consecutive_failures.store(0, Ordering::SeqCst);
            if let Some(latency) = latency_ms {
                ewma::update(&self.latency_ms, latency.max(0.0), alpha, true);
            }
            if let Some(cost) = cost_micros {
                ewma::update(&self.cost_micros, cost.max(0.0), alpha, true);
            }
            // Success from an already in-flight request is not a probe. Only
            // recovery starts a new success-rate history after an outage.
            if let Some(probe) = probe {
                probe
                    .stats
                    .success
                    .store(1.0_f64.to_bits(), Ordering::SeqCst);
                probe.resolve(CLOSED, now);
            }
            return;
        }

        if observation.quota_exhausted {
            // Known exhaustion: exclude locally for a bounded cooldown. This is
            // cooling state, not a provider quota ledger. It is shared across
            // aliases of the same upstream identity, so a definitive rejection
            // immediately invalidates that route's affinity everywhere.
            self.quota_until_ms
                .fetch_max(deadline(now, cfg.quota_cooldown_ms), Ordering::SeqCst);
            if let Some(probe) = probe {
                probe.resolve(cooldown_deadline(now, cfg.cooldown_ms, cfg), now);
            }
            return;
        }

        if observation.rate_limited {
            // A valid Retry-After wins over the default cooldown but is capped
            // by the operator setting, so a hostile header cannot pin the route.
            // A later observation may only *extend* an open deadline; it must
            // never replace a half-open probe claim with a shorter cooldown or
            // admit a second probe.
            let cooldown = retry_after_cooldown(
                retry_after_ms,
                cfg.rate_limit_cooldown_ms,
                cfg.retry_after_cap_ms,
            );
            self.open_for(cooldown_deadline(now, cooldown, cfg), probe, now);
            return;
        }

        if observation.upstream_fault {
            self.failures.fetch_add(1, Ordering::SeqCst);
            // A burst of simultaneous stream disconnects is one upstream outage,
            // not N independent failures. Per-request telemetry still counts
            // every attempt; only the breaker's consecutive counter collapses.
            // `fetch_max` makes the window monotonic under concurrent arrivals
            // even when their wall-clock observations are out of order.
            let last = self.last_failure_ms.fetch_max(now.max(1), Ordering::SeqCst);
            // Compare monotonically: concurrent observations may arrive out of
            // order, so an earlier timestamp from the same burst must still
            // collapse instead of counting a second outage. The marker only
            // moves forward (`fetch_max`).
            let collapsed = cfg.failure_collapse_ms != 0
                && last != 0
                && last.abs_diff(now.max(1)) <= cfg.failure_collapse_ms;
            let consecutive = if collapsed {
                self.consecutive_failures.load(Ordering::SeqCst).max(1)
            } else {
                self.consecutive_failures.fetch_add(1, Ordering::SeqCst) + 1
            };
            if probe.is_some() || consecutive >= cfg.failure_threshold.max(1) {
                let cooldown = exponential_cooldown(self.opens.load(Ordering::SeqCst), cfg);
                self.open_for(cooldown_deadline(now, cooldown, cfg), probe, now);
            }
            return;
        }

        // Client errors, content blocks and disconnects do not change breaker
        // health. A probe that ended this way still re-opens: recovery needs a
        // complete success.
        if let Some(probe) = probe {
            probe.resolve(cooldown_deadline(now, cfg.cooldown_ms, cfg), now);
        }
    }

    /// Open (or extend) the breaker to at least `now + cooldown`. A deadline
    /// only ever moves later: a concurrent later Retry-After wins, an earlier
    /// one cannot shorten an existing outage, and a half-open probe slot is
    /// never released to let a second probe in.
    fn open_for(&self, target: i64, probe: Option<ProbeGuard>, now: i64) {
        if let Some(probe) = probe {
            probe.resolve(target, now);
            return;
        }
        loop {
            let state = self.state.load(Ordering::SeqCst);
            let next = if state < 0 { PROBING + target } else { target };
            if state >= next {
                return;
            }
            if self
                .state
                .compare_exchange(state, next, Ordering::SeqCst, Ordering::SeqCst)
                .is_ok()
            {
                if state == CLOSED {
                    self.opens.fetch_add(1, Ordering::SeqCst);
                }
                return;
            }
        }
    }

    pub fn set_alpha(&self, alpha: f64) {
        let alpha = if alpha.is_finite() {
            alpha.clamp(0.01, 1.0)
        } else {
            0.2
        };
        self.alpha.store(alpha.to_bits(), Ordering::Relaxed);
    }
}

fn state_label(state: i64) -> &'static str {
    match state {
        CLOSED => "closed",
        claimed if claimed < 0 => "half_open",
        _ => "open",
    }
}

/// Resolve an already-parsed `Retry-After` value (milliseconds) into a
/// cooldown. A header wins over the default but is capped; zero is clamped to
/// the minimal cooldown.
pub fn retry_after_cooldown(
    retry_after_ms: Option<u64>,
    default_cooldown_ms: u64,
    cap_ms: u64,
) -> u64 {
    retry_after_ms
        .map(|ms| ms.clamp(1, cap_ms.max(1)))
        .unwrap_or(default_cooldown_ms)
}

fn cooldown_deadline(now: i64, cooldown: u64, cfg: BreakerSettings) -> i64 {
    deadline(now, cooldown.clamp(1, cfg.max_cooldown_ms.max(1)))
}

fn deadline(now: i64, duration_ms: u64) -> i64 {
    now.saturating_add(i64::try_from(duration_ms).unwrap_or(i64::MAX))
        .max(1)
}

fn exponential_cooldown(opens: u64, cfg: BreakerSettings) -> u64 {
    let factor = 1u64 << opens.min(4);
    cfg.cooldown_ms.saturating_mul(factor)
}

fn now_or_zero() -> i64 {
    std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .map(|duration| duration.as_millis() as i64)
        .unwrap_or(0)
}

#[cfg(test)]
mod tests {
    use super::*;

    fn cfg() -> BreakerSettings {
        BreakerSettings {
            failure_threshold: 3,
            cooldown_ms: 1_000,
            max_cooldown_ms: 8_000,
            rate_limit_cooldown_ms: 500,
            quota_cooldown_ms: 2_000,
            retry_after_cap_ms: 60_000,
            failure_collapse_ms: 0,
        }
    }

    const SUCCESS: Observation = Observation {
        success_sample: true,
        success: true,
        upstream_fault: false,
        rate_limited: false,
        quota_exhausted: false,
    };
    const RETRYABLE: Observation = Observation {
        success_sample: true,
        success: false,
        upstream_fault: true,
        rate_limited: false,
        quota_exhausted: false,
    };
    const RATE_LIMITED: Observation = Observation {
        success_sample: false,
        success: false,
        upstream_fault: false,
        rate_limited: true,
        quota_exhausted: false,
    };
    const QUOTA: Observation = Observation {
        success_sample: false,
        success: false,
        upstream_fault: false,
        rate_limited: false,
        quota_exhausted: true,
    };
    const CLIENT_ERROR: Observation = Observation {
        success_sample: false,
        success: false,
        upstream_fault: false,
        rate_limited: false,
        quota_exhausted: false,
    };

    #[test]
    fn opens_after_consecutive_failures_and_recovers_only_on_complete_success() {
        let stats = Arc::new(CandidateStats::cold());
        let cfg = cfg();
        for _ in 0..2 {
            stats.observe(RETRYABLE, None, None, None, None, cfg, 0);
        }
        assert_eq!(stats.breaker_state(), "closed");
        stats.observe(RETRYABLE, None, None, None, None, cfg, 0);
        assert_eq!(stats.breaker_state(), "open");
        assert!(!stats.available(999));

        // Before the cooldown no probe is allowed.
        assert!(matches!(stats.begin(999, cfg), Begin::Excluded));
        // At the cooldown exactly one probe is claimed.
        let probe = match stats.begin(1_000, cfg) {
            Begin::Allowed(Some(probe)) => probe,
            other => panic!(
                "expected one probe, got {:?}",
                matches!(other, Begin::Allowed(_))
            ),
        };
        assert!(matches!(stats.begin(1_000, cfg), Begin::Excluded));
        // A failed probe re-opens.
        stats.observe(RETRYABLE, None, None, Some(probe), None, cfg, 1_001);
        assert_eq!(stats.breaker_state(), "open");
        assert!(
            !stats.available(3_000),
            "a failed probe restarts the cooldown timer"
        );
        assert!(stats.available(3_001));

        // A later successful probe closes the breaker.
        let probe = match stats.begin(9_000, cfg) {
            Begin::Allowed(Some(probe)) => probe,
            _ => panic!("expected a probe"),
        };
        stats.observe(
            SUCCESS,
            Some(12.0),
            Some(3.0),
            Some(probe),
            None,
            cfg,
            9_001,
        );
        assert_eq!(stats.breaker_state(), "closed");
        assert!(stats.available(9_002));
        assert!(stats.success_ewma() > 0.9);
    }

    #[test]
    fn rate_limit_opens_immediately_and_quota_only_cools() {
        let stats = Arc::new(CandidateStats::cold());
        let cfg = cfg();
        stats.observe(RATE_LIMITED, None, None, None, None, cfg, 0);
        assert_eq!(stats.breaker_state(), "open");
        assert!(stats.available(cfg.rate_limit_cooldown_ms as i64));

        let stats = Arc::new(CandidateStats::cold());
        stats.observe(QUOTA, None, None, None, None, cfg, 0);
        assert_eq!(
            stats.breaker_state(),
            "closed",
            "quota is not a breaker fault"
        );
        assert!(!stats.available(1_999));
        assert!(stats.available(2_000));
    }

    #[test]
    fn success_from_before_open_cannot_release_the_half_open_probe() {
        let stats = Arc::new(CandidateStats::cold());
        let cfg = cfg();
        stats.observe(RATE_LIMITED, None, None, None, None, cfg, 0);
        let Begin::Allowed(Some(probe)) = stats.begin(500, cfg) else {
            panic!("expected one probe");
        };
        stats.observe(SUCCESS, None, None, None, None, cfg, 501);
        assert!(matches!(stats.begin(501, cfg), Begin::Excluded));
        stats.observe(SUCCESS, None, None, Some(probe), None, cfg, 502);
        assert!(matches!(stats.begin(502, cfg), Begin::Allowed(None)));
    }

    #[test]
    fn abandoned_probe_reopens_and_leaves_no_recovery() {
        let stats = Arc::new(CandidateStats::cold());
        let cfg = cfg();
        stats.observe(RETRYABLE, None, None, None, None, cfg, 0);
        stats.observe(RETRYABLE, None, None, None, None, cfg, 0);
        stats.observe(RETRYABLE, None, None, None, None, cfg, 0);
        let probe = match stats.begin(1_000, cfg) {
            Begin::Allowed(Some(probe)) => probe,
            _ => panic!("expected a probe"),
        };
        drop(probe);
        assert_eq!(stats.breaker_state(), "open");
    }

    #[test]
    fn an_incomplete_probe_success_does_not_close_the_breaker() {
        let stats = Arc::new(CandidateStats::cold());
        let cfg = cfg();
        stats.observe(RATE_LIMITED, None, None, None, None, cfg, 0);
        let Begin::Allowed(Some(probe)) = stats.begin(500, cfg) else {
            panic!("expected one probe");
        };
        // A streamed success that did not complete (client disconnect/truncation)
        // must not recover the route.
        stats.observe(
            Observation {
                success_sample: true,
                success: false,
                ..Observation::default()
            },
            None,
            None,
            Some(probe),
            None,
            cfg,
            501,
        );
        assert_eq!(stats.breaker_state(), "open");
    }

    #[test]
    fn simultaneous_upstream_failures_collapse_to_one_breaker_failure() {
        let stats = Arc::new(CandidateStats::cold());
        let cfg = BreakerSettings {
            failure_threshold: 2,
            failure_collapse_ms: 3_000,
            ..cfg()
        };
        // Ten concurrent stream disconnects inside the window count as one.
        // A barrier makes the arrival order overlap deterministically.
        let barrier = Arc::new(std::sync::Barrier::new(10));
        let mut threads = Vec::new();
        for index in 0..10 {
            let stats = Arc::clone(&stats);
            let barrier = Arc::clone(&barrier);
            threads.push(std::thread::spawn(move || {
                barrier.wait();
                // Slightly different wall-clock observations emulate real
                // concurrent completions; arrival order is unspecified.
                stats.observe(RETRYABLE, None, None, None, None, cfg, 1_000 + index * 100);
            }));
        }
        for thread in threads {
            thread.join().unwrap();
        }
        assert_eq!(stats.consecutive_failures(), 1);
        assert_eq!(stats.requests(), 10, "per-request telemetry is kept");
        assert_eq!(stats.failures(), 10);
        assert_eq!(stats.breaker_state(), "closed");
        // A failure after the window is a genuinely new outage.
        stats.observe(RETRYABLE, None, None, None, None, cfg, 5_000);
        assert_eq!(stats.consecutive_failures(), 2);
        assert_eq!(stats.breaker_state(), "open");
    }

    #[test]
    fn a_later_retry_after_extends_the_cooldown_without_releasing_the_probe() {
        let cfg = BreakerSettings {
            rate_limit_cooldown_ms: 1_000,
            retry_after_cap_ms: 60_000,
            max_cooldown_ms: 60_000,
            ..cfg()
        };
        let stats = Arc::new(CandidateStats::cold());
        stats.observe(RATE_LIMITED, None, None, None, Some(2_000), cfg, 0);
        assert!(!stats.available(1_999));
        // A later applicable Retry-After moves the deadline out.
        stats.observe(RATE_LIMITED, None, None, None, Some(10_000), cfg, 100);
        assert!(!stats.available(10_099));
        assert!(stats.available(10_100));
        // An earlier one cannot shorten it.
        stats.observe(RATE_LIMITED, None, None, None, Some(100), cfg, 200);
        assert!(!stats.available(10_050));

        // Claim the single probe at the current deadline.
        let probe = match stats.begin(10_100, cfg) {
            Begin::Allowed(Some(probe)) => probe,
            _ => panic!("expected one half-open probe"),
        };
        assert!(matches!(stats.begin(10_100, cfg), Begin::Excluded));
        // Another in-flight request reports a later Retry-After while the
        // probe is running. It must extend the open deadline, not clear the
        // claim or admit a second probe.
        stats.observe(RATE_LIMITED, None, None, None, Some(20_000), cfg, 10_101);
        assert!(matches!(stats.begin(10_102, cfg), Begin::Excluded));
        assert!(matches!(stats.begin(30_100, cfg), Begin::Excluded));
        assert!(
            !stats.available(30_101),
            "expiry must not displace a live probe"
        );
        assert!(matches!(stats.begin(30_101, cfg), Begin::Excluded));
        // The probe's success must not close a cooldown extended behind it.
        stats.observe(SUCCESS, None, None, Some(probe), None, cfg, 10_103);
        assert_eq!(stats.breaker_state(), "open");
        assert!(stats.available(30_101));
        assert!(matches!(stats.begin(30_101, cfg), Begin::Allowed(Some(_))));
    }

    #[test]
    fn valid_retry_after_wins_over_default_and_is_capped() {
        let cfg = BreakerSettings {
            rate_limit_cooldown_ms: 500,
            retry_after_cap_ms: 2_000,
            max_cooldown_ms: 60_000,
            ..cfg()
        };
        let stats = Arc::new(CandidateStats::cold());
        stats.observe(RATE_LIMITED, None, None, None, Some(1_500), cfg, 0);
        assert!(!stats.available(1_499));
        assert!(stats.available(1_500), "the header delay is used");

        let capped = Arc::new(CandidateStats::cold());
        capped.observe(RATE_LIMITED, None, None, None, Some(999_000), cfg, 0);
        assert!(!capped.available(1_999));
        assert!(capped.available(2_000), "the configured cap is enforced");

        let default = Arc::new(CandidateStats::cold());
        default.observe(RATE_LIMITED, None, None, None, None, cfg, 0);
        assert!(!default.available(499));
        assert!(
            default.available(500),
            "without a header the default applies"
        );
    }

    #[test]
    fn retry_after_is_clamped_to_the_configured_cap() {
        assert_eq!(retry_after_cooldown(None, 500, 2_000), 500);
        assert_eq!(retry_after_cooldown(Some(0), 500, 2_000), 1);
        assert_eq!(retry_after_cooldown(Some(1_500), 500, 2_000), 1_500);
        assert_eq!(retry_after_cooldown(Some(999_000), 500, 2_000), 2_000);
    }

    #[test]
    fn snapshot_round_trip_preserves_ewma_and_open_state() {
        let stats = CandidateStats::cold();
        let cfg = cfg();
        stats.observe(SUCCESS, Some(40.0), Some(7.0), None, None, cfg, 0);
        stats.observe(RETRYABLE, None, None, None, None, cfg, 1);
        stats.observe(RETRYABLE, None, None, None, None, cfg, 2);
        stats.observe(RETRYABLE, None, None, None, None, cfg, 3);
        assert_eq!(stats.breaker_state(), "open");

        let restored = CandidateStats::restore(
            RestoreState {
                success_ewma: stats.success_ewma(),
                latency_ewma_ms: stats.latency_ewma_ms(),
                cost_ewma_micros: stats.cost_ewma_micros(),
                consecutive_failures: stats.consecutive_failures(),
                breaker_state: stats.breaker_state(),
                open_until_ms: stats.open_until_ms(),
                requests: stats.requests(),
                failures: stats.failures(),
            },
            cfg,
            10_000,
        );
        assert_eq!(restored.breaker_state(), "open");
        assert!((restored.success_ewma() - stats.success_ewma()).abs() < 1e-9);
        assert!((restored.latency_ewma_ms() - 40.0).abs() < 1e-9);
        assert_eq!(restored.requests(), 4);
        assert_eq!(restored.failures(), 3);
    }

    #[test]
    fn a_probe_dropped_after_client_error_style_outcome_reopens() {
        let stats = Arc::new(CandidateStats::cold());
        let cfg = cfg();
        stats.observe(RATE_LIMITED, None, None, None, None, cfg, 0);
        let Begin::Allowed(Some(probe)) = stats.begin(500, cfg) else {
            panic!("expected one probe");
        };
        stats.observe(CLIENT_ERROR, None, None, Some(probe), None, cfg, 501);
        assert_eq!(stats.breaker_state(), "open");
        assert!(!stats.available(1_500));
        assert!(stats.available(1_501));
    }
}
