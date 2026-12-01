//! The one existing-only handoff from a running built-in Core to the Core that
//! ships with the verified new App image.
//!
//! This module exposes no Tauri command, IPC, HTTP route or launcher. Its only
//! caller is the verified post-restart controller (`update.rs`'s existing-only
//! `finish_core` gate), after the executing-image proof has advanced the intent
//! to `activated`. Nothing here can authorize an update, restart a stopped Core
//! or choose a custom/remote instance.
//!
//! One fresh activation runs one waiter. The first running sample pins the
//! exact instance, launch target and manager eligibility. While that Core is
//! active, has not been continuously idle for [`IDLE_MS`], or the manager read
//! is transiently occupied ([`Observed::Busy`]), the waiter only re-reads at
//! [`RECHECK_PACE`]. The wait is bounded by [`MAX_IDLE_RECHECKS`], so a one-shot
//! activation can never leave the UI in `waiting_idle` forever. A changed
//! identity, launch target or eligibility ends the waiter as
//! [`Outcome::Unchanged`] instead of adopting the new state. Once the pinned
//! Core is eligible and idle the waiter performs at most one non-force stop,
//! waits for that exact stop's guard to clear, runs at most one native
//! preparation (plus a bounded definite pre-acceptance retry) and starts exactly
//! the prepared target once. It never retries the stop, replays an uncertain
//! acknowledgement, sends a signal or falls back to a second operation.
//!
//! The adapter in `update.rs` uses the existing native entries:
//!
//! - Sample: `CoreManager::proof_snapshot` plus one read-only
//!   `capture_contract_target`/`control::lifecycle_get` pair for the verified
//!   Core's own `active_*` and `idle_ms` facts. A stable `verified` Core becomes
//!   [`Observed::Running`] with its launch source; only the built-in source is
//!   eligible to stop. A proof admission that is only busy, timed out or
//!   superseded by the diagnostic heartbeat is [`Observed::Busy`]; an unreadable
//!   or unverified Core is preserved.
//!   `Runtime::current_app_build` compared with the observed Core build supplies
//!   [`Running::already_target`]. The same App build compared with the manager
//!   build and the manager's prepared candidate supplies
//!   [`Running::viability`].
//! - Stop: `CoreManager::submit_stop_observed` with the sampled revision,
//!   instance and launch target, followed by
//!   `CoreManager::wait_stop_receipt_within` for that exact operation ID. This
//!   is the existing C8 non-force stop; there is no force, signal or
//!   replacement request.
//! - Settle: one read-only status recheck carrying the same accepted stop
//!   operation. A manager-owned Core records its completed stop receipt before
//!   its manual-stop guard and worker reservation clear. The waiter re-reads
//!   until that exact intent is gone and the same completed stop receipt is
//!   still visible. The settled status revision authorizes preparation only
//!   if the same status still names the pinned launch target. No second stop
//!   is ever submitted.
//! - Prepare: `Runtime::prepare_candidate(Some(&Revision))`, which owns the #92
//!   stale-manager replacement and #187 `manager_idle` rule. It re-reads the
//!   manager status and this App's build, so a prepared candidate is reused only
//!   after that fresh revalidation. Never submit a raw `prepare_candidate`
//!   request from the controller. A definite pre-acceptance `transaction_busy`
//!   refusal (the transport never returned a reply, or the manager's own frozen
//!   error reply refuses the request without a result) may be re-read and retried
//!   a bounded number of times. Any uncertain acknowledgement is terminal so
//!   no command is replayed.
//! - Stage: one read-only status read before configure. It must show the exact
//!   prepared candidate at the prepare revision, the exact launch target pinned
//!   before the stop (same config, state, source and candidate), no running or
//!   unverified Core and no open command. The waiter never adopts a newer
//!   revision or overwrites an operator's target change.
//! - Configure/start: when the prepared candidate differs from the pinned one,
//!   `Runtime::configure_target_confirmed` re-points the same pinned launch
//!   target at it and must return the full intended target at a newer revision.
//!   `Runtime::start_confirmed` then performs the existing start of exactly that
//!   prepared target; [`Outcome::Updated`] requires the returned status to
//!   name the full intended target, the exact prepared build and status, and
//!   the running Core of that build.
//!
//! A stopped Core, any other/external instance and an unverified identity are
//! returned as [`Outcome::Unchanged`] without any mutation. So are a custom or
//! unrecognized launch source, an already-current Core and a manager whose
//! readiness cannot be proven. A failed sample, stop, settlement, preparation
//! or start, a revision race or an unusable candidate is [`Outcome::Failed`].
//! Fixed outcomes and their [`Preserved`] reason keep the controller from
//! exposing transport details or inventing a retry.
//!
//! The selective legacy path stops the Core only when the existing manager
//! proof says the exact eligible candidate/path is viable:
//!
//! - the resident manager is exactly this App's build, so the post-stop #92
//!   preparation cannot need the stale-manager replacement #187 protects; or
//! - the manager already holds this App's exact prepared candidate, which the
//!   native preparation reuses before its stale-manager check.
//!
//! A stale manager without such a candidate is never stopped: after the stop
//! the manager would protect the now-unverified Core (#187) and preparation
//! would fail, stranding it. A genuinely verified reuse is the one case where
//! the candidate revision may equal the settled stop revision; a fresh native
//! preparation must still advance it.

use std::{path::PathBuf, time::Duration};

/// The existing Core's continuous-idle requirement before a non-force stop.
pub(crate) const IDLE_MS: u64 = 30_000;

/// The bounded pace between read-only rechecks. One fresh activation runs one
/// waiter; it never tight-loops the manager or the Core control API.
#[cfg_attr(test, allow(dead_code))]
pub(crate) const RECHECK_PACE: Duration = Duration::from_secs(1);

/// The bounded number of read-only idle/occupation rechecks. At the production
/// pace this is roughly five minutes; a Core that stays active longer is
/// preserved as [`Preserved::Busy`] so a one-shot activation cannot report
/// `waiting_idle` forever.
pub(crate) const MAX_IDLE_RECHECKS: u32 = 300;

/// The bounded number of read-only checks before any instance is pinned. A
/// transiently occupied manager read is retried; this only stops a manager
/// that never yields a verified observation.
pub(crate) const MAX_PIN_RECHECKS: u32 = 8;

/// The maximum read-only checks while the manager settles an already accepted
/// stop. The normal manager clears its manual-stop binding within one
/// reconciliation tick; this bound only fails closed on a stuck manager.
pub(crate) const MAX_SETTLE_RECHECKS: u32 = 40;

/// The maximum definite pre-acceptance `transaction_busy` retries of the one
/// native preparation. Every retry is preceded by a fresh read-only check.
pub(crate) const MAX_PREPARE_RETRIES: u32 = 8;

/// The exact process instance sampled before the stop.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) struct Instance {
    pub(crate) pid: u32,
    pub(crate) started_at: u64,
}

/// The sampled launch target's source. Anything other than `bundled` is
/// preserved; `Other` also covers a source string this GUI does not recognize.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) enum Source {
    Bundled,
    Custom,
    Other,
}

impl Source {
    #[cfg_attr(test, allow(dead_code))]
    pub(crate) fn as_str(self) -> &'static str {
        match self {
            Self::Bundled => "bundled",
            Self::Custom => "custom",
            Self::Other => "other",
        }
    }
}

/// The exact launch target observed before the stop. The candidate ID is part
/// of the pin: an intervening configure of another candidate is an operator
/// change and is never overwritten.
#[derive(Clone, Debug, PartialEq, Eq)]
pub(crate) struct Launch {
    pub(crate) config: PathBuf,
    pub(crate) state: PathBuf,
    pub(crate) source: Source,
    pub(crate) candidate_id: String,
}

/// The existing manager proof that a post-stop native preparation can succeed.
/// This is read-only: the sample derives it from the authenticated manager
/// status and this App's own build, before any stop is issued.
#[derive(Clone, Debug, PartialEq, Eq)]
pub(crate) enum Viability {
    /// The resident manager is exactly this App's build, so preparation cannot
    /// need the stale-manager replacement that #187 protects.
    Manager,
    /// The manager already holds this App's exact prepared candidate, which
    /// native preparation reuses before its stale-manager check.
    Prepared { candidate_id: String },
    /// The manager is another build and holds no exact prepared candidate. A
    /// post-stop preparation would fail and leave the Core stopped.
    Stale,
    /// The manager's readiness cannot be proven from the existing facts.
    Unknown,
}

/// A verified running Core and the facts needed to decide whether it may be
/// replaced. `busy` means a manual stop or an active manager transaction;
/// `active` means the Core still reports request/mutation/completion work.
#[derive(Clone, Debug, PartialEq, Eq)]
pub(crate) struct Running {
    pub(crate) revision: u64,
    pub(crate) instance: Instance,
    pub(crate) launch: Launch,
    /// The running Core already reports the new App's build; nothing to switch.
    pub(crate) already_target: bool,
    pub(crate) busy: bool,
    pub(crate) active: bool,
    pub(crate) idle_ms: u64,
    pub(crate) viability: Viability,
}

/// The one observation this handoff may act on.
#[derive(Clone, Debug, PartialEq, Eq)]
pub(crate) enum Observed {
    /// No Core runs. A stopped instance is preserved, never started.
    Stopped,
    /// A verified running Core, with its launch target, idle facts and the
    /// existing manager proof about a post-stop preparation.
    Running(Running),
    /// The manager read was transiently occupied. No instance was observed,
    /// so the waiter re-reads at [`RECHECK_PACE`] instead of ending the handoff.
    Busy,
    /// The manager cannot verify the running instance. Never touched.
    Unverified,
    /// The current App build or launch source cannot be proven. Never touched.
    Unsupported,
    /// A verified external/remote instance that this manager does not own.
    /// The native adapter cannot distinguish this from an unclaimed managed
    /// Core, so it reports `Unverified`; this variant keeps the controller
    /// vocabulary explicit for the fixture.
    #[allow(dead_code)]
    External,
}

/// The exact sampled instance and launch target a stop may target.
#[derive(Clone, Debug, PartialEq, Eq)]
pub(crate) struct Target {
    pub(crate) revision: u64,
    pub(crate) instance: Instance,
    pub(crate) launch: Launch,
}

/// The exact accepted C8 stop. The operation ID is opaque and non-sensitive;
/// only that same receipt may be queried while its manual-stop guard clears.
#[derive(Clone, Debug, PartialEq, Eq)]
pub(crate) struct StopReceipt {
    pub(crate) operation: String,
    pub(crate) revision: u64,
}

/// The launch target and optional settled revision from the same status read.
#[derive(Clone)]
pub(crate) struct Settlement {
    pub(crate) revision: Option<u64>,
    pub(crate) target: Option<Launch>,
}

/// The candidate produced by the native #92 preparation path. `revision` is
/// the manager status revision prepare returned, the only revision a later
/// configure/start may use. `build` and `state` are the exact prepared facts
/// the started status must return.
#[derive(Clone, Debug, PartialEq, Eq)]
pub(crate) struct Candidate {
    pub(crate) id: String,
    pub(crate) revision: u64,
    pub(crate) build: String,
    pub(crate) state: String,
}

/// The exact candidate facts carried by a staged or started manager status.
#[derive(Clone, Debug, PartialEq, Eq)]
pub(crate) struct CandidateFacts {
    pub(crate) id: String,
    pub(crate) build: String,
    pub(crate) state: String,
}

impl Candidate {
    fn facts(&self) -> CandidateFacts {
        CandidateFacts {
            id: self.id.clone(),
            build: self.build.clone(),
            state: self.state.clone(),
        }
    }
}

/// The running Core's exact build, used to prove the start returned that Core.
#[derive(Clone, Debug, PartialEq, Eq)]
pub(crate) struct CoreFacts {
    pub(crate) build: String,
}

/// One read-only projection of the manager status after the stop and prepare.
#[derive(Clone, Debug, PartialEq, Eq)]
pub(crate) struct Staged {
    pub(crate) revision: u64,
    pub(crate) target: Option<Launch>,
    pub(crate) candidate: Option<CandidateFacts>,
    /// A manual stop, job or non-terminal command still occupies the manager.
    pub(crate) blocked: bool,
    /// Any running/unverified Core; a stopped configured target has no identity.
    pub(crate) core: Option<CoreFacts>,
}

/// The manager status returned by the exact start.
#[derive(Clone, Debug, PartialEq, Eq)]
pub(crate) struct Started {
    pub(crate) revision: u64,
    pub(crate) target: Option<Launch>,
    pub(crate) candidate: Option<CandidateFacts>,
    pub(crate) core: Option<CoreFacts>,
}

/// Why a running Core was preserved without a stop. Every variant is a fixed,
/// non-sensitive fact; none carries a path, token or manager reply.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) enum Preserved {
    /// No Core runs; a stopped instance is never started here.
    Stopped,
    /// The manager or the App build cannot prove the exact instance.
    Unverified,
    /// The current App build, source or launch target is unsupported.
    Unsupported,
    /// A verified external/remote instance is not this manager's to replace.
    External,
    /// A custom (or otherwise non-built-in) launch source is preserved.
    Custom,
    /// The Core already reports the new App's build.
    AlreadyTarget,
    /// The Core stayed active, or the manager stayed occupied before or after
    /// pinning, for the whole bounded read-only wait; nothing was stopped.
    Busy,
    /// A stale manager without this App's exact prepared candidate would be
    /// protected by #187 after the stop and could not prepare.
    StaleManager,
    /// The sampled instance, launch target or manager eligibility changed while
    /// the waiter was re-reading it.
    Changed,
}

/// The fixed result the controller maps onto its Core status. [`Updated`](Self::Updated)
/// and [`Unchanged`](Self::Unchanged) become `CoreResult`; [`Failed`](Self::Failed)
/// becomes that Core state. There is no one-shot "waiting idle" result: the
/// fresh-activation waiter waits in place and is bounded.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) enum Outcome {
    /// The prepared target started; the old instance was stopped exactly once.
    Updated,
    /// A stopped/custom/remote/unknown/already-current/changed/busy instance
    /// is preserved.
    Unchanged(Preserved),
    /// A sample, stop, settlement, preparation, start or revision race failed
    /// closed.
    Failed,
}

/// A fixed, non-sensitive step failure. Implementations must not expose paths,
/// tokens, manager replies or transport detail through this type.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) struct StepError;

/// A fixed stop result. `Changed` means the read-only pre-stop confirmation no
/// longer matched, so no stop request was submitted.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) enum StopError {
    Changed,
    Failed,
}

/// A fixed preparation result. `Busy` is only a definite pre-acceptance
/// `transaction_busy`: no command was accepted, so one fresh read and one
/// bounded retry are safe. An uncertain acknowledgement or any revision
/// refusal is `Failed` and is never replayed.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) enum PrepareError {
    Busy,
    Failed,
}

/// The narrow seam the controller implements with the existing native APIs
/// described in the module documentation.
pub(crate) trait Handoff {
    /// One read-only sample of the current manager/Core facts.
    fn sample(&self) -> Result<Observed, StepError>;

    /// Confirm `target` is still current without mutating anything, then submit
    /// the existing non-force stop for exactly that revision/instance/launch
    /// target, wait for that operation's exact stop receipt, and return it.
    /// `Changed` returns before any stop was submitted.
    fn stop(&self, target: Target) -> Result<StopReceipt, StopError>;

    /// One read-only status check returning the launch target and, only if the
    /// exact completed stop receipt is present and its guard has cleared, the
    /// settled revision from that same status.
    fn settle(&self, receipt: &StopReceipt) -> Result<Settlement, StopError>;

    /// Run one native #92 preparation attempt at `revision`.
    fn prepare(&self, revision: u64) -> Result<Candidate, PrepareError>;

    /// One read-only manager status projection before configure/start.
    fn staged(&self) -> Result<Staged, StepError>;

    /// Configure the unchanged launch target to exactly `target` at the
    /// confirmed `revision`, then return that configure status.
    fn configure(&self, revision: u64, target: Launch) -> Result<Staged, StepError>;

    /// Start exactly `candidate` at the confirmed `revision` and return the
    /// exact start status.
    fn start(&self, revision: u64, candidate: &Candidate) -> Result<Started, StepError>;

    /// Wait one bounded pace before the next read-only recheck.
    fn pause(&self);
}

#[derive(Clone)]
struct Pin {
    instance: Instance,
    launch: Launch,
    viability: Viability,
}

/// Run the one fresh-activation waiter. See [`Handoff`] for the native calls
/// the controller must supply and the module documentation for the gates.
pub(crate) fn run<H: Handoff + ?Sized>(handoff: &H) -> Outcome {
    // A manager read may be occupied before any instance is observed. Those
    // are read-only retries, never a reason to stop or adopt later state.
    let mut pin_retries = 0;
    let mut running = loop {
        match handoff.sample() {
            Ok(Observed::Running(running)) => break running,
            Ok(Observed::Busy) if pin_retries < MAX_PIN_RECHECKS => {
                pin_retries += 1;
                handoff.pause();
            }
            // No instance was ever pinned; the manager stayed occupied for the
            // whole bounded read-only retry. Nothing was changed, so this is
            // reported as preserved rather than as a step failure.
            Ok(Observed::Busy) => return Outcome::Unchanged(Preserved::Busy),
            Ok(other) => return preserved(other),
            Err(StepError) => return Outcome::Failed,
        }
    };
    let pin = match pin(&running) {
        Ok(pin) => pin,
        Err(outcome) => return outcome,
    };
    let mut idle_rechecks = 0;
    loop {
        if let Some(outcome) = changed(&running, &pin) {
            return outcome;
        }
        if !running.busy && !running.active && running.idle_ms >= IDLE_MS {
            break;
        }
        if idle_rechecks >= MAX_IDLE_RECHECKS {
            return Outcome::Unchanged(Preserved::Busy);
        }
        idle_rechecks += 1;
        handoff.pause();
        running = match handoff.sample() {
            Ok(Observed::Running(next)) => next,
            // The pinned Core was not observed; keep waiting and re-read.
            Ok(Observed::Busy) => continue,
            Ok(other) => return preserved(other),
            Err(StepError) => return Outcome::Failed,
        };
    }

    let target = Target {
        revision: running.revision,
        instance: running.instance,
        launch: running.launch,
    };
    let receipt = match handoff.stop(target.clone()) {
        Ok(receipt) if receipt.revision > target.revision => receipt,
        Ok(_) => return Outcome::Failed,
        Err(StopError::Changed) => return Outcome::Unchanged(Preserved::Changed),
        Err(StopError::Failed) => return Outcome::Failed,
    };
    let mut revision = match settle(handoff, &receipt, &pin.launch) {
        Ok(revision) => revision,
        Err(outcome) => return outcome,
    };
    let reusable = match &pin.viability {
        Viability::Prepared { candidate_id } => Some(candidate_id.clone()),
        _ => None,
    };
    let mut retries = 0;
    let candidate = loop {
        match handoff.prepare(revision) {
            Ok(candidate) => break candidate,
            Err(PrepareError::Busy) if retries < MAX_PREPARE_RETRIES => {
                retries += 1;
                handoff.pause();
                // Every retry needs the same stop proof and pinned launch
                // target at the newly read settled revision.
                match settled_revision(handoff, &receipt, &pin.launch) {
                    Ok(Some(settled)) => revision = settled,
                    _ => return Outcome::Failed,
                }
            }
            Err(PrepareError::Busy) | Err(PrepareError::Failed) => return Outcome::Failed,
        }
    };
    if candidate.build.is_empty() || !matches!(candidate.state.as_str(), "prepared" | "verified") {
        return Outcome::Failed;
    }
    let advanced = candidate.revision > revision;
    // The native preparation re-validates the exact App build before it returns
    // an existing candidate. Equality is therefore a genuine reuse, but only
    // for the exact candidate the read-only sample already proved.
    let reused =
        candidate.revision == revision && reusable.as_deref() == Some(candidate.id.as_str());
    if !advanced && !reused {
        return Outcome::Failed;
    }

    let intended = Launch {
        config: pin.launch.config.clone(),
        state: pin.launch.state.clone(),
        source: Source::Bundled,
        candidate_id: candidate.id.clone(),
    };
    let before = match handoff.staged() {
        Ok(staged) => staged,
        Err(StepError) => return Outcome::Failed,
    };
    // The pre-configure state must be exactly the pinned launch target at the
    // prepare revision, with no Core and no open command. A newer revision or
    // any operator edit is preserved, never adopted or overwritten.
    if !staged_before(&before, &pin, &candidate) {
        return Outcome::Failed;
    }
    // Preparation never changes the launch target. When the prepared candidate
    // is not the pinned one, one configure points that same config/state/source
    // at it and must confirm the full intended target. Only that confirmed
    // status revision (never an unrelated latest read) authorizes the start.
    let start_revision = if before.target.as_ref() == Some(&intended) {
        before.revision
    } else {
        let after = match handoff.configure(before.revision, intended.clone()) {
            Ok(staged) => staged,
            Err(StepError) => return Outcome::Failed,
        };
        if after.revision <= before.revision || !staged_after(&after, &intended, &candidate) {
            return Outcome::Failed;
        }
        after.revision
    };
    let started = match handoff.start(start_revision, &candidate) {
        Ok(started) => started,
        Err(StepError) => return Outcome::Failed,
    };
    if !started_matches(&started, &intended, &candidate, start_revision) {
        return Outcome::Failed;
    }
    Outcome::Updated
}

fn preserved(observed: Observed) -> Outcome {
    match observed {
        Observed::Stopped => Outcome::Unchanged(Preserved::Stopped),
        Observed::Unverified => Outcome::Unchanged(Preserved::Unverified),
        Observed::Unsupported => Outcome::Unchanged(Preserved::Unsupported),
        Observed::External => Outcome::Unchanged(Preserved::External),
        Observed::Running(_) | Observed::Busy => Outcome::Failed,
    }
}

fn pin(running: &Running) -> Result<Pin, Outcome> {
    match running.launch.source {
        Source::Custom => return Err(Outcome::Unchanged(Preserved::Custom)),
        Source::Bundled => {}
        Source::Other => return Err(Outcome::Unchanged(Preserved::Unsupported)),
    }
    if running.already_target {
        return Err(Outcome::Unchanged(Preserved::AlreadyTarget));
    }
    match &running.viability {
        Viability::Stale => Err(Outcome::Unchanged(Preserved::StaleManager)),
        Viability::Unknown => Err(Outcome::Unchanged(Preserved::Unverified)),
        Viability::Manager | Viability::Prepared { .. } => Ok(Pin {
            instance: running.instance,
            launch: running.launch.clone(),
            viability: running.viability.clone(),
        }),
    }
}

/// A recheck may only wait while the original instance, launch target and
/// eligibility are unchanged. Anything else is preserved, never adopted.
fn changed(running: &Running, pin: &Pin) -> Option<Outcome> {
    match running.launch.source {
        Source::Custom => return Some(Outcome::Unchanged(Preserved::Custom)),
        Source::Bundled => {}
        Source::Other => return Some(Outcome::Unchanged(Preserved::Unsupported)),
    }
    if running.instance != pin.instance
        || running.launch.config != pin.launch.config
        || running.launch.state != pin.launch.state
        || running.launch.candidate_id != pin.launch.candidate_id
    {
        return Some(Outcome::Unchanged(Preserved::Changed));
    }
    if running.already_target {
        return Some(Outcome::Unchanged(Preserved::AlreadyTarget));
    }
    if running.viability != pin.viability {
        return Some(Outcome::Unchanged(match running.viability {
            Viability::Stale => Preserved::StaleManager,
            Viability::Unknown => Preserved::Unverified,
            _ => Preserved::Changed,
        }));
    }
    None
}

/// Wait for the exact accepted stop's manual-stop guard to clear, then return
/// the settled status revision. Every recheck carries the same operation so
/// no other receipt can stand in for this stop.
fn settle<H: Handoff + ?Sized>(
    handoff: &H,
    receipt: &StopReceipt,
    launch: &Launch,
) -> Result<u64, Outcome> {
    for _ in 0..MAX_SETTLE_RECHECKS {
        match settled_revision(handoff, receipt, launch)? {
            Some(settled) => return Ok(settled),
            None => handoff.pause(),
        }
    }
    Err(Outcome::Failed)
}

fn settled_revision<H: Handoff + ?Sized>(
    handoff: &H,
    receipt: &StopReceipt,
    launch: &Launch,
) -> Result<Option<u64>, Outcome> {
    let observed = handoff.settle(receipt).map_err(|_| Outcome::Failed)?;
    // A completed stop receipt can remain visible after an operator edit.
    if observed.target.as_ref() != Some(launch)
        || observed
            .revision
            .is_some_and(|revision| revision < receipt.revision)
    {
        return Err(Outcome::Failed);
    }
    Ok(observed.revision)
}

fn staged_before(staged: &Staged, pin: &Pin, candidate: &Candidate) -> bool {
    let facts = candidate.facts();
    staged.revision == candidate.revision
        && !staged.blocked
        && staged.core.is_none()
        && staged.candidate.as_ref() == Some(&facts)
        && staged.target.as_ref() == Some(&pin.launch)
}

fn staged_after(staged: &Staged, intended: &Launch, candidate: &Candidate) -> bool {
    let facts = candidate.facts();
    staged.target.as_ref() == Some(intended)
        && staged.candidate.as_ref() == Some(&facts)
        && !staged.blocked
        && staged.core.is_none()
}

fn started_matches(
    started: &Started,
    intended: &Launch,
    candidate: &Candidate,
    revision: u64,
) -> bool {
    let facts = candidate.facts();
    started.revision > revision
        && started.target.as_ref() == Some(intended)
        && started.candidate.as_ref() == Some(&facts)
        && started
            .core
            .as_ref()
            .is_some_and(|core| core.build == candidate.build)
}
