//! Deterministic fixtures for the existing-only built-in Core handoff.
//!
//! Every fixture is in memory: no manager socket, running Core, App, install,
//! release key, Keychain item or network call exists. The real
//! `update::core_switch` transition is compiled directly and driven through its
//! narrow [`Handoff`] seam so the order, arguments and fail-closed outcomes are
//! visible without touching a native instance. A `Given` queue under each call
//! makes the bounded waiter, the stop-guard settlement race, an intervening
//! target/revision mutation and a wrong returned Core deterministic.

#[path = "../src/update/core_switch.rs"]
mod core_switch;

use core_switch::{
    run, Candidate, CandidateFacts, CoreFacts, Handoff, Instance, Launch, Observed, Outcome,
    PrepareError, Preserved, Running, Settlement, Source, Staged, Started, StepError, StopError,
    StopReceipt, Target, Viability, IDLE_MS, MAX_IDLE_RECHECKS, MAX_PIN_RECHECKS,
    MAX_PREPARE_RETRIES, MAX_SETTLE_RECHECKS,
};
use std::cell::RefCell;

#[derive(Clone, Debug, PartialEq, Eq)]
enum Call {
    Sample,
    Pause,
    Stop(Target),
    Settle(String),
    Prepare(u64),
    Staged,
    Configure(u64, Launch),
    Start(u64, Candidate),
}

/// One ordered answer queue. Once empty, `default` repeats, so a stable
/// observation is expressible without enumerating every recheck.
#[derive(Clone)]
struct Given<T> {
    answers: RefCell<Vec<T>>,
    default: T,
}

impl<T: Clone> Given<T> {
    fn queued(default: T, answers: Vec<T>) -> Self {
        Self {
            answers: RefCell::new(answers),
            default,
        }
    }

    fn next(&self) -> T {
        let mut answers = self.answers.borrow_mut();
        if answers.is_empty() {
            self.default.clone()
        } else {
            answers.remove(0)
        }
    }
}

struct Fake {
    sample: Given<Result<Observed, StepError>>,
    stop: Result<StopReceipt, StopError>,
    settle: Given<Result<Settlement, StopError>>,
    prepare: Given<Result<Candidate, PrepareError>>,
    staged: Given<Result<Staged, StepError>>,
    configure: Result<Staged, StepError>,
    start: Result<Started, StepError>,
    calls: RefCell<Vec<Call>>,
}

impl Fake {
    fn ready() -> Self {
        let stage = Staged {
            revision: 9,
            target: Some(pinned_launch()),
            candidate: Some(prepared_facts()),
            blocked: false,
            core: None,
        };
        let configured = Staged {
            revision: 10,
            target: Some(intended_launch()),
            candidate: Some(prepared_facts()),
            blocked: false,
            core: None,
        };
        Self {
            sample: Given::queued(Ok(observation(idle_bundled())), Vec::new()),
            stop: Ok(StopReceipt {
                operation: "22222222222222222222222222222222".into(),
                revision: 8,
            }),
            settle: Given::queued(Ok(pinned_settlement(Some(8))), Vec::new()),
            prepare: Given::queued(Ok(prepared_candidate()), Vec::new()),
            staged: Given::queued(Ok(stage), Vec::new()),
            configure: Ok(configured),
            start: Ok(started()),
            calls: RefCell::new(Vec::new()),
        }
    }

    fn samples(mut self, answers: Vec<Result<Observed, StepError>>) -> Self {
        self.sample = Given::queued(self.sample.default.clone(), answers);
        self
    }

    fn settles(mut self, answers: Vec<Result<Option<u64>, StopError>>) -> Self {
        self.settle = Given::queued(
            self.settle.default,
            answers
                .into_iter()
                .map(|answer| answer.map(pinned_settlement))
                .collect(),
        );
        self
    }

    fn prepares(mut self, answers: Vec<Result<Candidate, PrepareError>>) -> Self {
        self.prepare = Given::queued(self.prepare.default.clone(), answers);
        self
    }

    fn stages(mut self, answers: Vec<Result<Staged, StepError>>) -> Self {
        self.staged = Given::queued(self.staged.default.clone(), answers);
        self
    }

    fn repeat_samples(mut self, answer: Result<Observed, StepError>) -> Self {
        self.sample = Given::queued(answer, Vec::new());
        self
    }

    fn repeat_settles(mut self, answer: Result<Option<u64>, StopError>) -> Self {
        self.settle = Given::queued(answer.map(pinned_settlement), Vec::new());
        self
    }

    fn repeat_prepares(mut self, answer: Result<Candidate, PrepareError>) -> Self {
        self.prepare = Given::queued(answer, Vec::new());
        self
    }

    fn calls(&self) -> Vec<Call> {
        self.calls.borrow().clone()
    }

    fn record(&self, call: Call) {
        self.calls.borrow_mut().push(call);
    }
}

impl Handoff for Fake {
    fn sample(&self) -> Result<Observed, StepError> {
        self.record(Call::Sample);
        self.sample.next()
    }

    fn stop(&self, target: Target) -> Result<StopReceipt, StopError> {
        self.record(Call::Stop(target));
        self.stop.clone()
    }

    fn settle(&self, receipt: &StopReceipt) -> Result<Settlement, StopError> {
        self.record(Call::Settle(receipt.operation.clone()));
        self.settle.next()
    }

    fn prepare(&self, revision: u64) -> Result<Candidate, PrepareError> {
        self.record(Call::Prepare(revision));
        self.prepare.next()
    }

    fn staged(&self) -> Result<Staged, StepError> {
        self.record(Call::Staged);
        self.staged.next()
    }

    fn configure(&self, revision: u64, target: Launch) -> Result<Staged, StepError> {
        self.record(Call::Configure(revision, target));
        self.configure.clone()
    }

    fn start(&self, revision: u64, candidate: &Candidate) -> Result<Started, StepError> {
        self.record(Call::Start(revision, candidate.clone()));
        self.start.clone()
    }

    fn pause(&self) {
        self.record(Call::Pause);
    }
}

fn instance() -> Instance {
    Instance {
        pid: 123,
        started_at: 1_700_000_000_000,
    }
}

fn pinned_launch() -> Launch {
    Launch {
        config: "/tmp/router-config.toml".into(),
        state: "/tmp/router-state".into(),
        source: Source::Bundled,
        candidate_id: "candidate-0".into(),
    }
}

fn pinned_settlement(revision: Option<u64>) -> Settlement {
    Settlement {
        revision,
        target: Some(pinned_launch()),
    }
}

fn intended_launch() -> Launch {
    Launch {
        candidate_id: "candidate-1".into(),
        ..pinned_launch()
    }
}

fn prepared_candidate() -> Candidate {
    Candidate {
        id: "candidate-1".into(),
        revision: 9,
        build: "build-1".into(),
        state: "prepared".into(),
    }
}

fn prepared_facts() -> CandidateFacts {
    CandidateFacts {
        id: "candidate-1".into(),
        build: "build-1".into(),
        state: "prepared".into(),
    }
}

fn configured_facts() -> CandidateFacts {
    prepared_facts()
}

fn started() -> Started {
    Started {
        revision: 11,
        target: Some(intended_launch()),
        candidate: Some(configured_facts()),
        core: Some(CoreFacts {
            build: "build-1".into(),
        }),
    }
}

fn idle_bundled() -> Running {
    Running {
        revision: 7,
        instance: instance(),
        launch: pinned_launch(),
        already_target: false,
        busy: false,
        active: false,
        idle_ms: IDLE_MS,
        viability: Viability::Manager,
    }
}

fn observation(running: Running) -> Observed {
    Observed::Running(running)
}

fn prepared(candidate_id: &str) -> Viability {
    Viability::Prepared {
        candidate_id: candidate_id.into(),
    }
}

fn target() -> Target {
    Target {
        revision: 7,
        instance: instance(),
        launch: pinned_launch(),
    }
}

fn updated_calls() -> Vec<Call> {
    vec![
        Call::Sample,
        Call::Stop(target()),
        Call::Settle("22222222222222222222222222222222".into()),
        Call::Prepare(8),
        Call::Staged,
        Call::Configure(9, intended_launch()),
        Call::Start(10, prepared_candidate()),
    ]
}

#[test]
fn stopped_unverified_unsupported_external_and_ineligible_instances_are_preserved() {
    let cases = [
        (Observed::Stopped, Preserved::Stopped),
        (Observed::Unverified, Preserved::Unverified),
        (Observed::Unsupported, Preserved::Unsupported),
        (Observed::External, Preserved::External),
        (
            observation(Running {
                launch: Launch {
                    source: Source::Custom,
                    ..pinned_launch()
                },
                ..idle_bundled()
            }),
            Preserved::Custom,
        ),
        (
            observation(Running {
                launch: Launch {
                    source: Source::Other,
                    ..pinned_launch()
                },
                ..idle_bundled()
            }),
            Preserved::Unsupported,
        ),
        (
            observation(Running {
                already_target: true,
                ..idle_bundled()
            }),
            Preserved::AlreadyTarget,
        ),
        (
            observation(Running {
                viability: Viability::Stale,
                ..idle_bundled()
            }),
            Preserved::StaleManager,
        ),
        (
            observation(Running {
                viability: Viability::Unknown,
                ..idle_bundled()
            }),
            Preserved::Unverified,
        ),
    ];
    for (observed, reason) in cases {
        let fake = Fake::ready().samples(vec![Ok(observed.clone())]);
        assert_eq!(
            run(&fake),
            Outcome::Unchanged(reason),
            "observed {observed:?}"
        );
        assert_eq!(fake.calls(), vec![Call::Sample], "observed {observed:?}");
    }
}

#[test]
fn a_stale_or_unprepared_manager_is_never_stopped_even_when_the_core_is_idle() {
    for viability in [Viability::Stale, Viability::Unknown] {
        let fake = Fake::ready().samples(vec![Ok(observation(Running {
            viability,
            ..idle_bundled()
        }))]);
        assert!(matches!(run(&fake), Outcome::Unchanged(_)));
        assert_eq!(fake.calls(), vec![Call::Sample]);
    }
}

#[test]
fn an_active_core_is_rechecked_and_stopped_once_after_it_becomes_idle() {
    let fake = Fake::ready().samples(vec![
        Ok(observation(Running {
            active: true,
            idle_ms: 0,
            ..idle_bundled()
        })),
        Ok(observation(idle_bundled())),
    ]);
    assert_eq!(run(&fake), Outcome::Updated);
    let calls = fake.calls();
    assert_eq!(&calls[..3], &[Call::Sample, Call::Pause, Call::Sample]);
    assert_eq!(&calls[3..], &updated_calls()[1..]);
    assert_eq!(
        calls
            .iter()
            .filter(|call| matches!(call, Call::Stop(_)))
            .count(),
        1
    );
}

#[test]
fn a_busy_manager_is_retried_read_only_until_both_samples_pin_the_core() {
    let fake = Fake::ready().samples(vec![
        Ok(Observed::Busy),
        Ok(Observed::Busy),
        Ok(observation(idle_bundled())),
    ]);
    assert_eq!(run(&fake), Outcome::Updated);
    let calls = fake.calls();
    assert_eq!(
        &calls[..5],
        &[
            Call::Sample,
            Call::Pause,
            Call::Sample,
            Call::Pause,
            Call::Sample
        ]
    );
    assert_eq!(&calls[5..], &updated_calls()[1..]);
}

#[test]
fn a_busy_pinned_core_is_rechecked_until_the_same_core_reports_unbusy() {
    // A pinned Core that is otherwise idle but still has a manager transaction
    // or a transiently occupied manager read must never be stopped or replaced
    // by the new sample; only one clean recheck of the same instance may stop.
    let fake = Fake::ready().samples(vec![
        Ok(observation(Running {
            busy: true,
            ..idle_bundled()
        })),
        Ok(Observed::Busy),
        Ok(observation(idle_bundled())),
    ]);
    assert_eq!(run(&fake), Outcome::Updated);
    let calls = fake.calls();
    assert_eq!(
        &calls[..6],
        &[
            Call::Sample,
            Call::Pause,
            Call::Sample,
            Call::Pause,
            Call::Sample,
            Call::Stop(target()),
        ]
    );
    assert_eq!(&calls[6..], &updated_calls()[2..]);
    assert_eq!(
        calls
            .iter()
            .filter(|call| matches!(call, Call::Stop(_)))
            .count(),
        1
    );
}

#[test]
fn a_core_that_never_becomes_idle_is_preserved_without_a_stop() {
    let fake = Fake::ready().repeat_samples(Ok(observation(Running {
        active: true,
        idle_ms: 0,
        ..idle_bundled()
    })));
    assert_eq!(run(&fake), Outcome::Unchanged(Preserved::Busy));
    let calls = fake.calls();
    let samples = calls.iter().filter(|call| *call == &Call::Sample).count();
    let pauses = calls.iter().filter(|call| *call == &Call::Pause).count();
    assert_eq!(samples, usize::try_from(MAX_IDLE_RECHECKS).unwrap() + 1);
    assert_eq!(pauses, usize::try_from(MAX_IDLE_RECHECKS).unwrap());
    assert!(!calls.iter().any(|call| matches!(call, Call::Stop(_))));
}

#[test]
fn a_never_yielding_manager_before_a_pin_is_preserved_without_mutation() {
    let fake = Fake::ready().repeat_samples(Ok(Observed::Busy));
    assert_eq!(run(&fake), Outcome::Unchanged(Preserved::Busy));
    let calls = fake.calls();
    assert_eq!(
        calls.iter().filter(|call| *call == &Call::Sample).count(),
        usize::try_from(MAX_PIN_RECHECKS).unwrap() + 1
    );
    // Repeated read-only contention is reported as unchanged, never as a
    // fabricated transition failure.
    assert!(!calls.iter().any(|call| matches!(call, Call::Stop(_))));
}

#[test]
fn an_unchanged_instance_that_keeps_rechecking_never_stops() {
    // A non-idle sample whose recheck reports a changed instance is preserved
    // instead of adopting the new process.
    let fake = Fake::ready().samples(vec![
        Ok(observation(Running {
            active: true,
            idle_ms: 0,
            ..idle_bundled()
        })),
        Ok(observation(Running {
            instance: Instance {
                pid: 124,
                ..instance()
            },
            ..idle_bundled()
        })),
    ]);
    assert_eq!(run(&fake), Outcome::Unchanged(Preserved::Changed));
    assert_eq!(fake.calls(), vec![Call::Sample, Call::Pause, Call::Sample]);
}

#[test]
fn a_changed_launch_target_or_eligibility_during_the_wait_is_preserved() {
    for (next, reason) in [
        (
            Running {
                launch: Launch {
                    config: "/tmp/other-config.toml".into(),
                    ..pinned_launch()
                },
                ..idle_bundled()
            },
            Preserved::Changed,
        ),
        (
            Running {
                launch: Launch {
                    state: "/tmp/other-state".into(),
                    ..pinned_launch()
                },
                ..idle_bundled()
            },
            Preserved::Changed,
        ),
        (
            Running {
                launch: intended_launch(),
                ..idle_bundled()
            },
            Preserved::Changed,
        ),
        (
            Running {
                viability: Viability::Stale,
                ..idle_bundled()
            },
            Preserved::StaleManager,
        ),
        (
            Running {
                already_target: true,
                ..idle_bundled()
            },
            Preserved::AlreadyTarget,
        ),
    ] {
        let fake = Fake::ready().samples(vec![
            Ok(observation(Running {
                active: true,
                idle_ms: 0,
                ..idle_bundled()
            })),
            Ok(observation(next.clone())),
        ]);
        assert_eq!(run(&fake), Outcome::Unchanged(reason), "{next:?}");
        assert_eq!(
            fake.calls(),
            vec![Call::Sample, Call::Pause, Call::Sample],
            "{next:?}"
        );
    }
}

#[test]
fn a_stopped_core_during_the_wait_is_preserved() {
    let fake = Fake::ready().samples(vec![
        Ok(observation(Running {
            active: true,
            idle_ms: 0,
            ..idle_bundled()
        })),
        Ok(Observed::Stopped),
    ]);
    assert_eq!(run(&fake), Outcome::Unchanged(Preserved::Stopped));
    assert_eq!(fake.calls(), vec![Call::Sample, Call::Pause, Call::Sample]);
}

#[test]
fn an_idle_bundled_core_stops_settles_prepares_and_starts_exactly_once_in_order() {
    let fake = Fake::ready();
    assert_eq!(run(&fake), Outcome::Updated);
    assert_eq!(fake.calls(), updated_calls());
}

#[test]
fn the_stop_guard_cleanup_race_uses_the_same_receipt_and_settled_revision() {
    // The manager first reports its completed receipt while the stop intent is
    // still present; the settled revision then moves preparation forward.
    let fake = Fake::ready()
        .settles(vec![Ok(None), Ok(None), Ok(Some(11))])
        .prepares(vec![Ok(Candidate {
            revision: 12,
            ..prepared_candidate()
        })])
        .stages(vec![Ok(Staged {
            revision: 12,
            ..staged_status()
        })]);
    let mut fake = fake;
    fake.configure = Ok(Staged {
        revision: 13,
        ..configured_status()
    });
    fake.start = Ok(Started {
        revision: 14,
        ..started()
    });
    assert_eq!(run(&fake), Outcome::Updated);
    let calls = fake.calls();
    let op = "22222222222222222222222222222222";
    assert_eq!(
        &calls[..11],
        &[
            Call::Sample,
            Call::Stop(target()),
            Call::Settle(op.into()),
            Call::Pause,
            Call::Settle(op.into()),
            Call::Pause,
            Call::Settle(op.into()),
            Call::Prepare(11),
            Call::Staged,
            Call::Configure(12, intended_launch()),
            Call::Start(
                13,
                Candidate {
                    revision: 12,
                    ..prepared_candidate()
                }
            ),
        ]
    );
    assert_eq!(
        calls
            .iter()
            .filter(|call| matches!(call, Call::Stop(_)))
            .count(),
        1
    );
}

#[test]
fn a_stuck_stop_guard_fails_closed_without_a_second_stop() {
    let fake = Fake::ready().repeat_settles(Ok(None));
    assert_eq!(run(&fake), Outcome::Failed);
    let calls = fake.calls();
    assert_eq!(
        calls
            .iter()
            .filter(|call| matches!(call, Call::Stop(_)))
            .count(),
        1
    );
    assert_eq!(
        calls
            .iter()
            .filter(|call| matches!(call, Call::Settle(_)))
            .count(),
        usize::try_from(MAX_SETTLE_RECHECKS).unwrap()
    );
    assert!(!calls.iter().any(|call| matches!(call, Call::Prepare(_))));
}

#[test]
fn a_settled_revision_that_regresses_from_the_receipt_fails_closed() {
    for settled in [7, 6] {
        let fake = Fake::ready().settles(vec![Ok(Some(settled))]);
        assert_eq!(run(&fake), Outcome::Failed, "settled {settled}");
        assert!(!fake
            .calls()
            .iter()
            .any(|call| matches!(call, Call::Prepare(_))));
    }
}

#[test]
fn a_changed_or_unknown_settled_launch_target_blocks_preparation_even_on_busy_retry() {
    for launch in [
        Some(Launch {
            config: "/tmp/operator-config.toml".into(),
            ..pinned_launch()
        }),
        Some(Launch {
            state: "/tmp/operator-state".into(),
            ..pinned_launch()
        }),
        Some(Launch {
            source: Source::Custom,
            ..pinned_launch()
        }),
        Some(intended_launch()),
        None,
    ] {
        for after_busy in [false, true] {
            let mut fake = Fake::ready();
            let mut reads = Vec::new();
            if after_busy {
                reads.push(Ok(pinned_settlement(Some(8))));
                fake = fake.prepares(vec![Err(PrepareError::Busy)]);
            }
            // A different GUI edited the target; the old completed stop
            // receipt is still present at this newer, otherwise settled revision.
            reads.push(Ok(Settlement {
                revision: Some(9),
                target: launch.clone(),
            }));
            fake.settle = Given::queued(fake.settle.default, reads);

            let outcome = run(&fake);
            let effects: Vec<_> = fake
                .calls()
                .into_iter()
                .filter(|call| {
                    matches!(
                        call,
                        Call::Stop(_) | Call::Prepare(_) | Call::Configure(..) | Call::Start(..)
                    )
                })
                .collect();
            let mut expected = vec![Call::Stop(target())];
            if after_busy {
                expected.push(Call::Prepare(8));
            }
            assert_eq!(
                effects, expected,
                "target {launch:?}, after busy {after_busy}"
            );
            assert_eq!(outcome, Outcome::Failed);
        }
    }
}

#[test]
fn a_definite_pre_acceptance_busy_preparation_is_re_read_and_retried() {
    let fake = Fake::ready().prepares(vec![Err(PrepareError::Busy), Ok(prepared_candidate())]);
    assert_eq!(run(&fake), Outcome::Updated);
    let calls = fake.calls();
    assert_eq!(
        &calls[..7],
        &[
            Call::Sample,
            Call::Stop(target()),
            Call::Settle("22222222222222222222222222222222".into()),
            Call::Prepare(8),
            Call::Pause,
            Call::Settle("22222222222222222222222222222222".into()),
            Call::Prepare(8),
        ]
    );
    assert_eq!(&calls[7..], &updated_calls()[4..]);
}

#[test]
fn a_busy_preparation_is_bounded_and_never_retried_without_a_fresh_read() {
    let fake = Fake::ready().repeat_prepares(Err(PrepareError::Busy));
    assert_eq!(run(&fake), Outcome::Failed);
    let calls = fake.calls();
    let prepares = calls
        .iter()
        .filter(|call| matches!(call, Call::Prepare(_)))
        .count();
    assert_eq!(prepares, usize::try_from(MAX_PREPARE_RETRIES).unwrap() + 1);
    // Every retry is preceded by another read of the same settled receipt.
    for window in calls.windows(2) {
        if let [Call::Pause, Call::Settle(_)] = window {
            continue;
        }
        if matches!(window[1], Call::Prepare(_)) && !matches!(window[0], Call::Settle(_)) {
            // The first prepare follows the initial settle, all others a retry
            // settle; no retry skips its read.
            assert!(matches!(window[0], Call::Settle(_)));
        }
    }
    assert!(!calls.iter().any(|call| matches!(call, Call::Staged)));
}

#[test]
fn a_prepare_busy_whose_stop_guard_vanishes_fails_closed() {
    let fake = Fake::ready()
        .prepares(vec![Err(PrepareError::Busy)])
        .settles(vec![Ok(Some(8)), Ok(None)]);
    assert_eq!(run(&fake), Outcome::Failed);
    assert!(!fake.calls().iter().any(|call| matches!(call, Call::Staged)));
}

#[test]
fn an_uncertain_preparation_is_terminal() {
    let fake = Fake::ready().prepares(vec![Err(PrepareError::Failed)]);
    assert_eq!(run(&fake), Outcome::Failed);
    assert_eq!(
        fake.calls(),
        vec![
            Call::Sample,
            Call::Stop(target()),
            Call::Settle("22222222222222222222222222222222".into()),
            Call::Prepare(8),
        ]
    );
}

#[test]
fn an_already_prepared_exact_candidate_is_reused_without_requiring_a_revision_advance() {
    let fake = Fake::ready()
        .samples(vec![Ok(observation(Running {
            viability: prepared("candidate-1"),
            ..idle_bundled()
        }))])
        .prepares(vec![Ok(Candidate {
            revision: 8,
            ..prepared_candidate()
        })])
        .settles(vec![Ok(Some(8))])
        .stages(vec![Ok(Staged {
            revision: 8,
            ..staged_status()
        })]);
    assert_eq!(run(&fake), Outcome::Updated);
    let calls = fake.calls();
    assert_eq!(
        &calls[..7],
        &[
            Call::Sample,
            Call::Stop(target()),
            Call::Settle("22222222222222222222222222222222".into()),
            Call::Prepare(8),
            Call::Staged,
            Call::Configure(8, intended_launch()),
            Call::Start(
                10,
                Candidate {
                    revision: 8,
                    ..prepared_candidate()
                }
            ),
        ]
    );
    assert_eq!(calls.len(), 7);
}

#[test]
fn a_reused_candidate_must_match_the_exact_candidate_the_sample_proved() {
    let fake = Fake::ready()
        .samples(vec![Ok(observation(Running {
            viability: prepared("candidate-1"),
            ..idle_bundled()
        }))])
        .prepares(vec![Ok(Candidate {
            revision: 8,
            id: "candidate-2".into(),
            ..prepared_candidate()
        })])
        .settles(vec![Ok(Some(8))]);
    assert_eq!(run(&fake), Outcome::Failed);
    assert!(!fake
        .calls()
        .iter()
        .any(|call| matches!(call, Call::Staged | Call::Start(..))));
}

#[test]
fn a_candidate_that_does_not_advance_without_a_sampled_reuse_fails_before_start() {
    let fake = Fake::ready().prepares(vec![Ok(Candidate {
        revision: 8,
        ..prepared_candidate()
    })]);
    assert_eq!(run(&fake), Outcome::Failed);
    assert!(!fake
        .calls()
        .iter()
        .any(|call| matches!(call, Call::Staged | Call::Start(..))));
}

#[test]
fn a_candidate_without_a_valid_prepared_build_or_state_fails_closed() {
    for candidate in [
        Candidate {
            build: String::new(),
            ..prepared_candidate()
        },
        Candidate {
            state: "stale".into(),
            ..prepared_candidate()
        },
    ] {
        let fake = Fake::ready().prepares(vec![Ok(candidate)]);
        assert_eq!(run(&fake), Outcome::Failed);
        assert!(!fake
            .calls()
            .iter()
            .any(|call| matches!(call, Call::Staged | Call::Start(..))));
    }
}

#[test]
fn an_intervening_revision_change_is_never_adopted_for_configure_or_start() {
    let fake = Fake::ready().stages(vec![Ok(Staged {
        revision: 12,
        ..staged_status()
    })]);
    assert_eq!(run(&fake), Outcome::Failed);
    let calls = fake.calls();
    assert!(!calls.iter().any(|call| matches!(call, Call::Configure(..))));
    assert!(!calls.iter().any(|call| matches!(call, Call::Start(..))));
}

#[test]
fn an_intervening_operator_target_change_is_never_overwritten() {
    // Any target other than the exact one pinned before the stop is somebody
    // else's edit; the handoff never configures over it or starts anything.
    for operator in [
        Launch {
            config: "/tmp/operator-config.toml".into(),
            ..pinned_launch()
        },
        Launch {
            state: "/tmp/operator-state".into(),
            ..pinned_launch()
        },
        Launch {
            candidate_id: "candidate-operator".into(),
            ..pinned_launch()
        },
        intended_launch(),
    ] {
        let fake = Fake::ready().stages(vec![Ok(Staged {
            target: Some(operator.clone()),
            ..staged_status()
        })]);
        assert_eq!(run(&fake), Outcome::Failed, "{operator:?}");
        let calls = fake.calls();
        assert!(
            !calls.iter().any(|call| matches!(call, Call::Configure(..))),
            "{operator:?}"
        );
        assert!(
            !calls.iter().any(|call| matches!(call, Call::Start(..))),
            "{operator:?}"
        );
    }
}

#[test]
fn a_staged_status_that_is_blocked_or_already_running_fails_before_configure() {
    for staged in [
        Staged {
            blocked: true,
            ..staged_status()
        },
        Staged {
            core: Some(CoreFacts {
                build: "old-build".into(),
            }),
            ..staged_status()
        },
        Staged {
            candidate: None,
            ..staged_status()
        },
        Staged {
            candidate: Some(CandidateFacts {
                build: "other-build".into(),
                ..prepared_facts()
            }),
            ..staged_status()
        },
    ] {
        let fake = Fake::ready().stages(vec![Ok(staged.clone())]);
        assert_eq!(run(&fake), Outcome::Failed, "{staged:?}");
        assert!(
            !fake
                .calls()
                .iter()
                .any(|call| matches!(call, Call::Configure(..) | Call::Start(..))),
            "{staged:?}"
        );
    }
}

#[test]
fn a_configure_that_does_not_confirm_the_intended_target_at_a_newer_revision_never_starts() {
    for configured in [
        Staged {
            revision: 9,
            ..configured_status()
        },
        Staged {
            target: Some(Launch {
                config: "/tmp/other-config.toml".into(),
                candidate_id: "candidate-1".into(),
                ..pinned_launch()
            }),
            ..configured_status()
        },
        Staged {
            blocked: true,
            ..configured_status()
        },
    ] {
        let mut fake = Fake::ready();
        fake.configure = Ok(configured.clone());
        assert_eq!(run(&fake), Outcome::Failed, "{configured:?}");
        assert!(
            !fake
                .calls()
                .iter()
                .any(|call| matches!(call, Call::Start(..))),
            "{configured:?}"
        );
    }
}

#[test]
fn a_wrong_returned_core_or_candidate_is_never_reported_updated() {
    for started in [
        Started {
            core: Some(CoreFacts {
                build: "build-2".into(),
            }),
            ..started()
        },
        Started {
            core: None,
            ..started()
        },
        Started {
            candidate: Some(CandidateFacts {
                build: "build-2".into(),
                ..configured_facts()
            }),
            ..started()
        },
        Started {
            candidate: Some(CandidateFacts {
                state: "verified".into(),
                ..configured_facts()
            }),
            ..started()
        },
        Started {
            candidate: None,
            ..started()
        },
        Started {
            target: Some(pinned_launch()),
            ..started()
        },
        Started {
            target: Some(Launch {
                config: "/tmp/operator-config.toml".into(),
                ..intended_launch()
            }),
            ..started()
        },
        Started {
            revision: 10,
            ..started()
        },
    ] {
        let fake = Fake::ready();
        let mut fake = fake;
        fake.start = Ok(started.clone());
        assert_eq!(run(&fake), Outcome::Failed, "{started:?}");
        assert_eq!(
            fake.calls()
                .iter()
                .filter(|call| matches!(call, Call::Start(..)))
                .count(),
            1,
            "{started:?}"
        );
    }
}

#[test]
fn a_failed_sample_never_reaches_stop_or_prepare() {
    let fake = Fake::ready().samples(vec![Err(StepError)]);
    assert_eq!(run(&fake), Outcome::Failed);
    assert_eq!(fake.calls(), vec![Call::Sample]);
}

#[test]
fn a_failed_stop_never_settles_prepares_or_starts() {
    let mut fake = Fake::ready();
    fake.stop = Err(StopError::Failed);
    assert_eq!(run(&fake), Outcome::Failed);
    assert_eq!(fake.calls(), vec![Call::Sample, Call::Stop(target())]);
}

#[test]
fn a_changed_identity_or_revision_preserves_the_core_without_settling_or_preparing() {
    let mut fake = Fake::ready();
    fake.stop = Err(StopError::Changed);
    assert_eq!(run(&fake), Outcome::Unchanged(Preserved::Changed));
    assert_eq!(fake.calls(), vec![Call::Sample, Call::Stop(target())]);
}

#[test]
fn a_non_advancing_stop_revision_is_a_race_and_never_settles_or_prepares() {
    for revision in [7, 6] {
        let mut fake = Fake::ready();
        fake.stop = Ok(StopReceipt {
            revision,
            ..StopReceipt {
                operation: "22222222222222222222222222222222".into(),
                revision: 8,
            }
        });
        assert_eq!(run(&fake), Outcome::Failed, "stop returned {revision}");
        assert_eq!(
            fake.calls(),
            vec![Call::Sample, Call::Stop(target())],
            "stop returned {revision}"
        );
    }
}

#[test]
fn a_failed_prepare_never_stages_or_starts() {
    let fake = Fake::ready().prepares(vec![Err(PrepareError::Failed)]);
    assert_eq!(run(&fake), Outcome::Failed);
    assert!(!fake
        .calls()
        .iter()
        .any(|call| matches!(call, Call::Staged | Call::Start(..))));
}

#[test]
fn a_regressing_candidate_revision_fails_before_staging_or_start() {
    for revision in [8, 7] {
        let fake = Fake::ready().prepares(vec![Ok(Candidate {
            revision,
            ..prepared_candidate()
        })]);
        assert_eq!(run(&fake), Outcome::Failed, "candidate revision {revision}");
        assert!(
            !fake
                .calls()
                .iter()
                .any(|call| matches!(call, Call::Staged | Call::Start(..))),
            "candidate revision {revision}"
        );
    }
}

#[test]
fn a_failed_start_is_terminal_and_is_not_retried() {
    let mut fake = Fake::ready();
    fake.start = Err(StepError);
    assert_eq!(run(&fake), Outcome::Failed);
    let calls = fake.calls();
    assert_eq!(
        calls
            .iter()
            .filter(|call| matches!(call, Call::Start(..)))
            .count(),
        1
    );
    assert_eq!(
        calls
            .iter()
            .filter(|call| matches!(call, Call::Stop(_)))
            .count(),
        1
    );
}

#[test]
fn the_exact_idle_boundary_is_eligible() {
    let fake = Fake::ready().samples(vec![Ok(observation(Running {
        idle_ms: IDLE_MS,
        ..idle_bundled()
    }))]);
    assert_eq!(run(&fake), Outcome::Updated);
}

#[test]
fn a_fresh_activation_never_returns_a_one_shot_waiting_idle() {
    // The same call keeps waiting through active and busy observations and
    // only ends on a real outcome; there is no `WaitingIdle` variant left.
    let fake = Fake::ready().samples(vec![
        Ok(Observed::Busy),
        Ok(observation(Running {
            active: true,
            idle_ms: 0,
            ..idle_bundled()
        })),
        Ok(observation(idle_bundled())),
    ]);
    assert_eq!(run(&fake), Outcome::Updated);
}

fn staged_status() -> Staged {
    Staged {
        revision: 9,
        target: Some(pinned_launch()),
        candidate: Some(prepared_facts()),
        blocked: false,
        core: None,
    }
}

fn configured_status() -> Staged {
    Staged {
        revision: 10,
        target: Some(intended_launch()),
        candidate: Some(configured_facts()),
        blocked: false,
        core: None,
    }
}
