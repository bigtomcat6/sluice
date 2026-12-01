package supervisor

import (
	"errors"
	"fmt"
	"math"

	"sluice/internal/lifecycle"
)

// State is the durable automatic transaction state. The names are the approved
// lifecycle vocabulary; none of them implies an automatic Core resurrection.
type State string

const (
	StateWaitingIdle   State = "waiting_idle"
	StateStopRequested State = "stop_requested"
	StateStarting      State = "starting"
	StateVerifying     State = "verifying"
	StateCompleted     State = "completed"
	StateFailed        State = "failed"
	StateRestoring     State = "restoring"
	StateRestored      State = "restored"
	StateCancelled     State = "cancelled"

	JobKindIdleRestart = "idle_restart"
)

var (
	// ErrStaleEvent reports a wrong operation, identity or revision.
	ErrStaleEvent = errors.New("supervisor stale event")
	// ErrEventInvalid reports a structurally invalid event.
	ErrEventInvalid = errors.New("supervisor invalid event")
	// ErrTransactionBusy reports an incompatible committed transaction.
	ErrTransactionBusy = errors.New("supervisor transaction busy")
	// ErrUnsafeRecovery reports evidence that cannot authorize a start.
	ErrUnsafeRecovery = errors.New("supervisor unsafe recovery")
	// ErrForceUnavailable reports a fenced or non-current force attempt.
	ErrForceUnavailable = errors.New("supervisor force unavailable")
	// ErrReceiptConflict reports an ID reused with a different request digest or
	// across incompatible command ownership.
	ErrReceiptConflict = errors.New("supervisor receipt conflict")
)

// EffectKind names one external intent. Reduce only returns an intent; the
// future host must persist the returned Journal first and then execute it. A
// reducer never starts, signals, verifies or activates anything itself.
type EffectKind string

const (
	EffectStopIfIdle        EffectKind = "stop_if_idle"
	EffectStartCandidate    EffectKind = "start_candidate"
	EffectVerifyCandidate   EffectKind = "verify_candidate"
	EffectActivateCandidate EffectKind = "activate_candidate"
	EffectRestorePrevious   EffectKind = "restore_previous"
)

// CoreIdleStopMinSeconds is the fixed approved natural-idle window.
const CoreIdleStopMinSeconds int64 = 30

// Explicit failure evidence values. Unknown values never authorize recovery.
const (
	ActivationNotActivated = "not_activated"
	ActivationUnknown      = "unknown"

	LaunchNotStarted = "not_started"
	LaunchExited     = "exited"
	LaunchRunning    = "running"
	LaunchUnknown    = "unknown"
)

// Effect is a typed, durable-state-authorized external intent.
type Effect struct {
	Kind                  EffectKind
	OperationID           lifecycle.OperationID
	Target                TargetRecord
	Identity              lifecycle.Identity
	LaunchFingerprint     string
	ActivationOperationID lifecycle.OperationID
	ConfigPath            string
	StateDir              string
	MinIdleSeconds        int64
}

// Event is one closed reducer input. Concrete types are the only accepted
// events; there is no untyped payload map or generic mutation event.
type Event interface{ eventKind() EventKind }

// EventKind identifies a reducer input. It is also the crash-matrix key.
type EventKind string

const (
	EventScheduleIdle      EventKind = "schedule_idle"
	EventCancelIdle        EventKind = "cancel_idle"
	EventStopAttempt       EventKind = "stop_attempt"
	EventStopBusy          EventKind = "stop_busy"
	EventCommandAcceptance EventKind = "command_acceptance"
	EventSetAutoPolicy     EventKind = "set_auto_policy"
	EventManualStop        EventKind = "manual_stop"
	EventManualStopEnded   EventKind = "manual_stop_ended"
	EventAbortRestart      EventKind = "abort_restart"
	EventRecordCommand     EventKind = "record_command"
	EventAbortExecution    EventKind = "abort_execution"
	EventConfigureTarget   EventKind = "configure_target"
	EventReservation       EventKind = "reservation"
	EventForceAccept       EventKind = "force_accept"
	EventForceTerminal     EventKind = "force_terminal"
	EventRecoverManager    EventKind = "recover_manager"
	EventRecoveryExit      EventKind = "recovery_exit"
	EventSourceExited      EventKind = "source_exited"
	EventTargetLaunched    EventKind = "target_launched"
	EventActivationAttempt EventKind = "activation_attempt"
	EventTargetVerified    EventKind = "target_verified"
	EventTargetActivated   EventKind = "target_activated"
	EventTargetFailed      EventKind = "target_failed"
	EventRestoreCompleted  EventKind = "restore_completed"
	EventRestoreFailed     EventKind = "restore_failed"
	EventJobFailed         EventKind = "job_failed"
	EventCandidatePrepared EventKind = "candidate_prepared"
	EventPauseJob          EventKind = "pause_job"
	EventRestoreLaunch     EventKind = "restore_launch"
	EventRestoreBound      EventKind = "restore_bound"
)

// ScheduleIdleEvent durably records a new automatic update intent. Candidate
// replacement inside an existing waiting job is explicit and must name the same
// operation.
type ScheduleIdleEvent struct {
	OperationID        lifecycle.OperationID
	ExpectedRevision   lifecycle.Revision
	Source             SourceRecord
	Target             TargetRecord
	LaunchTarget       *lifecycle.LaunchTarget
	PreviousVersion    *TargetRecord
	ReplaceOperationID *lifecycle.OperationID
}

func (ScheduleIdleEvent) eventKind() EventKind                   { return EventScheduleIdle }
func (e ScheduleIdleEvent) expectedRevision() lifecycle.Revision { return e.ExpectedRevision }

// CancelIdleEvent cancels only the exact waiting operation and records that the
// candidate was skipped by the user.
type CancelIdleEvent struct {
	OperationID      lifecycle.OperationID
	ExpectedRevision lifecycle.Revision
}

func (CancelIdleEvent) eventKind() EventKind                   { return EventCancelIdle }
func (e CancelIdleEvent) expectedRevision() lifecycle.Revision { return e.ExpectedRevision }

// StopAttemptEvent is persisted before the host calls Core stop-if-idle. The
// returned stop intent is executable only after this state is saved.
type StopAttemptEvent struct {
	OperationID      lifecycle.OperationID
	ExpectedRevision lifecycle.Revision
}

func (StopAttemptEvent) eventKind() EventKind                   { return EventStopAttempt }
func (e StopAttemptEvent) expectedRevision() lifecycle.Revision { return e.ExpectedRevision }

// StopBusyEvent records a 409 core_not_idle result and returns to waiting.
type StopBusyEvent struct {
	OperationID      lifecycle.OperationID
	ExpectedRevision lifecycle.Revision
	Result           lifecycle.StopResult
}

func (StopBusyEvent) eventKind() EventKind                   { return EventStopBusy }
func (e StopBusyEvent) expectedRevision() lifecycle.Revision { return e.ExpectedRevision }

// CommandAcceptanceEvent atomically applies one typed command intent and stores
// its accepted receipt under one new revision. A retained identical ID/digest is
// neutral even when the supplied revision is stale.
type CommandAcceptanceEvent struct {
	ExpectedRevision lifecycle.Revision
	Receipt          lifecycle.CommandReceipt
	Intent           Event
}

func (CommandAcceptanceEvent) eventKind() EventKind                   { return EventCommandAcceptance }
func (e CommandAcceptanceEvent) expectedRevision() lifecycle.Revision { return e.ExpectedRevision }

// SetAutoPolicyEvent is a no-op when the policy already has the requested value
// and no waiting job must be cancelled.
type SetAutoPolicyEvent struct {
	ExpectedRevision lifecycle.Revision
	Enabled          bool
}

func (SetAutoPolicyEvent) eventKind() EventKind                   { return EventSetAutoPolicy }
func (e SetAutoPolicyEvent) expectedRevision() lifecycle.Revision { return e.ExpectedRevision }

// ManualStopEvent gives an explicit user stop or restart source-stop precedence
// over an uncommitted waiting automatic job.
type ManualStopEvent struct {
	OperationID      lifecycle.OperationID
	ExpectedRevision lifecycle.Revision
	Kind             string
	Identity         lifecycle.Identity
	ConfigPath       string
	StateDir         string
	Command          lifecycle.CommandReceipt
	CandidateID      string
	LaunchTarget     *lifecycle.LaunchTarget
	PreviousVersion  *TargetRecord
}

func (ManualStopEvent) eventKind() EventKind                   { return EventManualStop }
func (e ManualStopEvent) expectedRevision() lifecycle.Revision { return e.ExpectedRevision }

// ManualStopEndedEvent records that the same live instance exited. It clears the
// diagnostic binding but never starts a replacement. For a manual restart it may
// atomically publish the approved successor candidate for the same paths at the
// stopped boundary, so path protection remains on A until B is actually safe to
// launch.
type ManualStopEndedEvent struct {
	OperationID      lifecycle.OperationID
	ExpectedRevision lifecycle.Revision
	Identity         lifecycle.Identity
	NextTarget       *lifecycle.LaunchTarget
}

func (ManualStopEndedEvent) eventKind() EventKind                   { return EventManualStopEnded }
func (e ManualStopEndedEvent) expectedRevision() lifecycle.Revision { return e.ExpectedRevision }

// AbortRestartEvent durably stops the continuation of a manual restart's source
// stop. It is sticky and never re-authorizes the old start.
type AbortRestartEvent struct {
	OperationID      lifecycle.OperationID
	ExpectedRevision lifecycle.Revision
	ResultCode       string
}

func (AbortRestartEvent) eventKind() EventKind                   { return EventAbortRestart }
func (e AbortRestartEvent) expectedRevision() lifecycle.Revision { return e.ExpectedRevision }

// RecordCommandEvent stores a bounded command receipt. Identical ID/digest is a
// no-op; a changed digest is rejected.
type RecordCommandEvent struct {
	ExpectedRevision lifecycle.Revision
	Receipt          lifecycle.CommandReceipt
}

func (RecordCommandEvent) eventKind() EventKind                   { return EventRecordCommand }
func (e RecordCommandEvent) expectedRevision() lifecycle.Revision { return e.ExpectedRevision }

// AbortExecutionEvent conservatively terminates a reserved external work
// intent that survived a manager restart. It never replays the work.
type AbortExecutionEvent struct {
	ExpectedRevision lifecycle.Revision
	OperationID      lifecycle.OperationID
	ResultCode       string
}

func (AbortExecutionEvent) eventKind() EventKind                   { return EventAbortExecution }
func (e AbortExecutionEvent) expectedRevision() lifecycle.Revision { return e.ExpectedRevision }

// ConfigureTargetEvent changes the approved launch target only when no
// incompatible job or manual stop owns the lifecycle. It is always wrapped in
// CommandAcceptanceEvent so the target change and its receipt share one
// revision.
type ConfigureTargetEvent struct {
	ExpectedRevision lifecycle.Revision
	LaunchTarget     lifecycle.LaunchTarget
}

func (ConfigureTargetEvent) eventKind() EventKind                   { return EventConfigureTarget }
func (e ConfigureTargetEvent) expectedRevision() lifecycle.Revision { return e.ExpectedRevision }

// ReservationEvent durably records a bounded non-target command intent such as
// a tool run, handoff or explicit start. The external effect runs only after
// this journal revision is durable.
type ReservationEvent struct {
	ExpectedRevision lifecycle.Revision
	OperationID      lifecycle.OperationID
	Kind             string
	ToolKind         string
	CandidateID      string
	ConfigPath       string
	StateDir         string
	SourceApp        string
}

func (ReservationEvent) eventKind() EventKind                   { return EventReservation }
func (e ReservationEvent) expectedRevision() lifecycle.Revision { return e.ExpectedRevision }

// ForceAcceptEvent is the only force intent input. It atomically records the
// receipt and aborts a pending manual restart continuation.
type ForceAcceptEvent struct {
	OperationID      lifecycle.OperationID
	StopOperationID  lifecycle.OperationID
	ExpectedRevision lifecycle.Revision
	ExpectedCore     lifecycle.Identity
	RequestDigest    string
}

func (ForceAcceptEvent) eventKind() EventKind                   { return EventForceAccept }
func (e ForceAcceptEvent) expectedRevision() lifecycle.Revision { return e.ExpectedRevision }

// ForceTerminalEvent writes a terminal force result. NotSent is true only for a
// terminated pre-signal failure; it never restores ownership or restart intent.
type ForceTerminalEvent struct {
	ExpectedRevision lifecycle.Revision
	StopOperationID  lifecycle.OperationID
	Receipt          lifecycle.CommandReceipt
	NotSent          bool
}

func (ForceTerminalEvent) eventKind() EventKind                   { return EventForceTerminal }
func (e ForceTerminalEvent) expectedRevision() lifecycle.Revision { return e.ExpectedRevision }

// RecoverManagerEvent is the new-manager reconciliation point. It permanently
// fences force ownership even when a not_sent proof survived on disk.
type RecoverManagerEvent struct {
	ExpectedRevision lifecycle.Revision
}

func (RecoverManagerEvent) eventKind() EventKind                   { return EventRecoverManager }
func (e RecoverManagerEvent) expectedRevision() lifecycle.Revision { return e.ExpectedRevision }

// RecoveryExitEvent is the only event that may authorize an automatic start
// from stop_requested. It requires the exact clean automatic receipt and all
// release evidence; a manual receipt is never accepted.
type RecoveryExitEvent struct {
	ExpectedRevision lifecycle.Revision
	Receipt          lifecycle.ExitReceipt
	LocksReleased    bool
	PortReleased     bool
	ForeignOwner     bool
}

func (RecoveryExitEvent) eventKind() EventKind                   { return EventRecoveryExit }
func (e RecoveryExitEvent) expectedRevision() lifecycle.Revision { return e.ExpectedRevision }

// SourceExitedEvent reports an unexpected or user-caused exit while waiting. It
// only cancels; it never grants a start.
type SourceExitedEvent struct {
	ExpectedRevision lifecycle.Revision
}

func (SourceExitedEvent) eventKind() EventKind                   { return EventSourceExited }
func (e SourceExitedEvent) expectedRevision() lifecycle.Revision { return e.ExpectedRevision }

// TargetLaunchedEvent records the exact new process identity and fingerprint.
type TargetLaunchedEvent struct {
	ExpectedRevision  lifecycle.Revision
	Identity          lifecycle.Identity
	LaunchFingerprint string
}

func (TargetLaunchedEvent) eventKind() EventKind                   { return EventTargetLaunched }
func (e TargetLaunchedEvent) expectedRevision() lifecycle.Revision { return e.ExpectedRevision }

// ActivationAttemptEvent is persisted before the activation effect. After it
// is durable, target exit alone never proves nonactivation.
type ActivationAttemptEvent struct {
	ExpectedRevision lifecycle.Revision
	OperationID      lifecycle.OperationID
}

func (ActivationAttemptEvent) eventKind() EventKind                   { return EventActivationAttempt }
func (e ActivationAttemptEvent) expectedRevision() lifecycle.Revision { return e.ExpectedRevision }

// TargetVerifiedEvent is the candidate verification boundary before activation.
type TargetVerifiedEvent struct {
	ExpectedRevision lifecycle.Revision
}

func (TargetVerifiedEvent) eventKind() EventKind                   { return EventTargetVerified }
func (e TargetVerifiedEvent) expectedRevision() lifecycle.Revision { return e.ExpectedRevision }

// TargetActivatedEvent records the irreversible activation boundary. Reconciled
// marks a completion recovered from the candidate's activation operation ID.
type TargetActivatedEvent struct {
	ExpectedRevision      lifecycle.Revision
	Identity              lifecycle.Identity
	ActivationOperationID lifecycle.OperationID
	Reconciled            bool
}

func (TargetActivatedEvent) eventKind() EventKind                   { return EventTargetActivated }
func (e TargetActivatedEvent) expectedRevision() lifecycle.Revision { return e.ExpectedRevision }

// TargetFailureEvidence is explicit host-observed evidence. A journal's
// activation=false or a running process is never sufficient by itself.
type TargetFailureEvidence struct {
	Activation              string              // not_activated / unknown
	Launch                  string              // not_started / exited / running / unknown
	TargetIdentity          *lifecycle.Identity // exact observed instance when exited
	TargetLaunchFingerprint string              // must equal the frozen fingerprint
	SourceExited            bool                // old source already exited
	LocksReleased           bool
	PortReleased            bool
	ForeignOwner            bool
}

// TargetFailedEvent records a start or verification failure. RestoreCompatible
// is the host's verified pre-activation compatibility result, and Evidence is
// required before any restore effect.
type TargetFailedEvent struct {
	ExpectedRevision  lifecycle.Revision
	ResultCode        string
	RestoreCompatible bool
	Evidence          TargetFailureEvidence
}

func (TargetFailedEvent) eventKind() EventKind                   { return EventTargetFailed }
func (e TargetFailedEvent) expectedRevision() lifecycle.Revision { return e.ExpectedRevision }

// RestoreCompletedEvent records the one successful previous-version restore.
type RestoreCompletedEvent struct {
	ExpectedRevision lifecycle.Revision
}

func (RestoreCompletedEvent) eventKind() EventKind                   { return EventRestoreCompleted }
func (e RestoreCompletedEvent) expectedRevision() lifecycle.Revision { return e.ExpectedRevision }

// RestoreFailedEvent is terminal; no version ping-pong follows.
type RestoreFailedEvent struct {
	ExpectedRevision lifecycle.Revision
}

func (RestoreFailedEvent) eventKind() EventKind                   { return EventRestoreFailed }
func (e RestoreFailedEvent) expectedRevision() lifecycle.Revision { return e.ExpectedRevision }

// PauseJobEvent records a nonterminal reason without releasing the transaction.
type PauseJobEvent struct {
	ExpectedRevision lifecycle.Revision
	ResultCode       string
}

func (PauseJobEvent) eventKind() EventKind                   { return EventPauseJob }
func (e PauseJobEvent) expectedRevision() lifecycle.Revision { return e.ExpectedRevision }

// RestoreLaunchEvent is persisted before the single automatic restore launch.
type RestoreLaunchEvent struct {
	ExpectedRevision lifecycle.Revision
	OperationID      lifecycle.OperationID
}

func (RestoreLaunchEvent) eventKind() EventKind                   { return EventRestoreLaunch }
func (e RestoreLaunchEvent) expectedRevision() lifecycle.Revision { return e.ExpectedRevision }

// RestoreBoundEvent records the exact restore candidate identity learned from
// its verified lifecycle projection.
type RestoreBoundEvent struct {
	ExpectedRevision  lifecycle.Revision
	Identity          lifecycle.Identity
	LaunchFingerprint string
}

func (RestoreBoundEvent) eventKind() EventKind                   { return EventRestoreBound }
func (e RestoreBoundEvent) expectedRevision() lifecycle.Revision { return e.ExpectedRevision }

// JobFailedEvent is an explicit terminal failure without a restore attempt.
type JobFailedEvent struct {
	ExpectedRevision lifecycle.Revision
	ResultCode       string
}

// CandidatePreparedEvent records one verified prepared runtime version. It is
// the durable result of prepare_candidate and carries no argv.
type CandidatePreparedEvent struct {
	ExpectedRevision lifecycle.Revision
	Candidate        CandidateRecord
}

func (CandidatePreparedEvent) eventKind() EventKind                   { return EventCandidatePrepared }
func (e CandidatePreparedEvent) expectedRevision() lifecycle.Revision { return e.ExpectedRevision }

func (JobFailedEvent) eventKind() EventKind                   { return EventJobFailed }
func (e JobFailedEvent) expectedRevision() lifecycle.Revision { return e.ExpectedRevision }

type revisionedEvent interface {
	expectedRevision() lifecycle.Revision
}

// Reduce applies one typed event to a validated journal and returns the next
// durable state plus external intents. It performs no I/O and executes no
// effect. The caller must persist the returned Journal before any effect.
func Reduce(current Journal, event Event) (Journal, []Effect, error) {
	if err := current.Validate(); err != nil {
		return current, nil, fmt.Errorf("%w", ErrEventInvalid)
	}
	if event == nil {
		return current, nil, fmt.Errorf("%w", ErrEventInvalid)
	}
	if replay, handled, err := retainedReplay(current, event); handled {
		return replay, nil, err
	}
	revisioned, ok := event.(revisionedEvent)
	if !ok || revisioned.expectedRevision() != current.Revision {
		return current, nil, fmt.Errorf("%w", ErrStaleEvent)
	}
	next := cloneJournal(current)
	candidateRevision, overflow := advanceRevision(current.Revision)
	effects, changed, err := applyEvent(&next, event, candidateRevision)
	if err != nil {
		return current, nil, err
	}
	if !changed {
		return cloneJournal(current), nil, nil
	}
	if overflow {
		return current, nil, fmt.Errorf("%w", ErrRevisionOverflow)
	}
	next.Revision = candidateRevision
	retainBoundedReceipts(&next)
	if err := next.Validate(); err != nil {
		return current, nil, fmt.Errorf("%w", ErrEventInvalid)
	}
	return next, effects, nil
}

func applyEvent(journal *Journal, event Event, candidateRevision lifecycle.Revision) ([]Effect, bool, error) {
	switch event := event.(type) {
	case ScheduleIdleEvent:
		effects, changed, err := applySchedule(journal, event)
		return effects, changed, err
	case CancelIdleEvent:
		return applyCancel(journal, event)
	case StopAttemptEvent:
		return applyStopAttempt(journal, event)
	case StopBusyEvent:
		return applyStopBusy(journal, event)
	case CommandAcceptanceEvent:
		return applyCommandAcceptance(journal, event, candidateRevision)
	case ConfigureTargetEvent:
		return applyConfigureTarget(journal, event)
	case ReservationEvent:
		return applyReservation(journal, event)
	case SetAutoPolicyEvent:
		return applyAutoPolicy(journal, event)
	case ManualStopEvent:
		return applyManualStop(journal, event)
	case ManualStopEndedEvent:
		return applyManualStopEnded(journal, event)
	case AbortRestartEvent:
		return applyAbortRestart(journal, event)
	case RecordCommandEvent:
		return applyRecordCommand(journal, event)
	case AbortExecutionEvent:
		return applyAbortExecution(journal, event)
	case ForceAcceptEvent:
		return applyForceAccept(journal, event, candidateRevision)
	case ForceTerminalEvent:
		return applyForceTerminal(journal, event)
	case RecoverManagerEvent:
		return applyRecoverManager(journal, event)
	case RecoveryExitEvent:
		return applyRecoveryExit(journal, event)
	case SourceExitedEvent:
		return applySourceExited(journal, event)
	case TargetLaunchedEvent:
		return applyTargetLaunched(journal, event)
	case ActivationAttemptEvent:
		return applyActivationAttempt(journal, event)
	case TargetVerifiedEvent:
		return applyTargetVerified(journal, event)
	case TargetActivatedEvent:
		return applyTargetActivated(journal, event)
	case TargetFailedEvent:
		return applyTargetFailed(journal, event)
	case RestoreCompletedEvent:
		return applyRestoreCompleted(journal, event)
	case RestoreFailedEvent:
		return applyRestoreFailed(journal, event)
	case PauseJobEvent:
		return applyPauseJob(journal, event)
	case RestoreLaunchEvent:
		return applyRestoreLaunch(journal, event)
	case RestoreBoundEvent:
		return applyRestoreBound(journal, event)
	case JobFailedEvent:
		return applyJobFailed(journal, event)
	case CandidatePreparedEvent:
		return applyCandidatePrepared(journal, event)
	case AcceptCoordinationEvent:
		return applyAcceptCoordination(journal, event, candidateRevision)
	case ClaimHandoffEvent:
		return applyClaimHandoff(journal, event)
	case FinishCoordinationEvent:
		return applyFinishCoordination(journal, event, candidateRevision)
	case AbandonCoordinationEvent:
		return applyAbandonCoordination(journal, event, candidateRevision)
	default:
		return nil, false, fmt.Errorf("%w", ErrEventInvalid)
	}
}

func retainedReplay(current Journal, event Event) (Journal, bool, error) {
	if replay, handled, err := retainedCoordinationReplay(current, event); handled {
		return replay, true, err
	}
	switch event := event.(type) {
	case CommandAcceptanceEvent:
		receipt, found, err := lookupRetained(current, event.Receipt.ID)
		if err != nil {
			return current, true, err
		}
		if found {
			if receipt.RequestDigest != event.Receipt.RequestDigest {
				return current, true, fmt.Errorf("%w", ErrReceiptConflict)
			}
			return cloneJournal(current), true, nil
		}
	case ForceAcceptEvent:
		if event.OperationID == event.StopOperationID {
			return current, false, nil
		}
		receipt, found, err := lookupRetained(current, event.OperationID)
		if err != nil {
			return current, true, err
		}
		if found {
			if receipt.RequestDigest != event.RequestDigest {
				return current, true, fmt.Errorf("%w", ErrReceiptConflict)
			}
			return cloneJournal(current), true, nil
		}
	case RecordCommandEvent:
		receipt, found, err := lookupRetained(current, event.Receipt.ID)
		if err != nil {
			return current, true, err
		}
		if found {
			if receipt.RequestDigest != event.Receipt.RequestDigest {
				return current, true, fmt.Errorf("%w", ErrReceiptConflict)
			}
			if receipt == event.Receipt {
				return cloneJournal(current), true, nil
			}
		}
	case ForceTerminalEvent:
		if current.ManualStop != nil && current.ManualStop.ForceAttempt != nil &&
			current.ManualStop.ForceAttempt.Receipt.ID == event.Receipt.ID {
			attempt := current.ManualStop.ForceAttempt
			if attempt.Receipt.RequestDigest != event.Receipt.RequestDigest {
				return current, true, fmt.Errorf("%w", ErrReceiptConflict)
			}
			if attempt.Receipt == event.Receipt && attempt.NotSent == event.NotSent {
				return cloneJournal(current), true, nil
			}
		}
	}
	return current, false, nil
}

func lookupRetained(journal Journal, id lifecycle.OperationID) (lifecycle.CommandReceipt, bool, error) {
	var found lifecycle.CommandReceipt
	have := false
	consider := func(receipt lifecycle.CommandReceipt) error {
		if !have {
			found, have = receipt, true
			return nil
		}
		if found.RequestDigest != receipt.RequestDigest {
			return fmt.Errorf("%w", ErrReceiptConflict)
		}
		return nil
	}
	for _, receipt := range journal.RecentCommands {
		if receipt.ID == id {
			if err := consider(receipt); err != nil {
				return lifecycle.CommandReceipt{}, false, err
			}
		}
	}
	if journal.ManualStop != nil {
		if journal.ManualStop.Command.ID == id {
			if err := consider(journal.ManualStop.Command); err != nil {
				return lifecycle.CommandReceipt{}, false, err
			}
		}
		if journal.ManualStop.ForceAttempt != nil && journal.ManualStop.ForceAttempt.Receipt.ID == id {
			if err := consider(journal.ManualStop.ForceAttempt.Receipt); err != nil {
				return lifecycle.CommandReceipt{}, false, err
			}
		}
	}
	return found, have, nil
}

func applyStopAttempt(journal *Journal, event StopAttemptEvent) ([]Effect, bool, error) {
	if _, err := lifecycle.ParseOperationID(event.OperationID.String()); err != nil {
		return nil, false, fmt.Errorf("%w", ErrEventInvalid)
	}
	job := journal.Job
	if job == nil || job.OperationID != event.OperationID {
		return nil, false, fmt.Errorf("%w", ErrStaleEvent)
	}
	switch job.State {
	case StateWaitingIdle:
		job.State = StateStopRequested
	case StateStopRequested:
		return nil, false, nil
	default:
		return nil, false, fmt.Errorf("%w", ErrStaleEvent)
	}
	effect := Effect{
		Kind:              EffectStopIfIdle,
		OperationID:       job.OperationID,
		Target:            job.Target,
		Identity:          job.Source.Identity,
		LaunchFingerprint: job.Source.LaunchFingerprint,
		ConfigPath:        job.Source.ConfigPath,
		StateDir:          job.Source.StateDir,
		MinIdleSeconds:    CoreIdleStopMinSeconds,
	}
	return []Effect{effect}, true, nil
}

func applyStopBusy(journal *Journal, event StopBusyEvent) ([]Effect, bool, error) {
	job := journal.Job
	if job == nil || job.OperationID != event.OperationID ||
		event.Result.OperationID != event.OperationID ||
		event.Result.State != lifecycle.StopStateNotIdle {
		return nil, false, fmt.Errorf("%w", ErrEventInvalid)
	}
	switch job.State {
	case StateStopRequested:
		job.State = StateWaitingIdle
		return nil, true, nil
	case StateWaitingIdle:
		return nil, false, nil
	default:
		return nil, false, fmt.Errorf("%w", ErrStaleEvent)
	}
}

func applyCommandAcceptance(journal *Journal, event CommandAcceptanceEvent, candidateRevision lifecycle.Revision) ([]Effect, bool, error) {
	if event.Receipt.Validate() != nil ||
		(event.Receipt.State != lifecycle.CommandStateAccepted && event.Receipt.State != lifecycle.CommandCompleted) ||
		event.Intent == nil {
		return nil, false, fmt.Errorf("%w", ErrEventInvalid)
	}
	revisioned, ok := event.Intent.(revisionedEvent)
	if !ok || revisioned.expectedRevision() != journal.Revision {
		return nil, false, fmt.Errorf("%w", ErrStaleEvent)
	}
	switch event.Intent.(type) {
	case ScheduleIdleEvent, CancelIdleEvent, SetAutoPolicyEvent, ManualStopEvent, StopAttemptEvent, ConfigureTargetEvent, ReservationEvent:
	default:
		return nil, false, fmt.Errorf("%w", ErrEventInvalid)
	}
	if manualEvent, ok := event.Intent.(ManualStopEvent); ok {
		if event.Receipt.ID != manualEvent.OperationID ||
			event.Receipt.RequestDigest != manualEvent.Command.RequestDigest {
			return nil, false, fmt.Errorf("%w", ErrReceiptConflict)
		}
	}
	effects, _, err := applyEvent(journal, event.Intent, candidateRevision)
	if err != nil {
		return nil, false, err
	}
	if journal.Execution != nil && journal.Execution.RequestDigest == "" {
		journal.Execution.RequestDigest = event.Receipt.RequestDigest
	}
	receipt := event.Receipt
	receipt.AcceptedRevision = candidateRevision
	if _, ok := event.Intent.(ManualStopEvent); ok && journal.ManualStop != nil {
		journal.ManualStop.Command = receipt
	}
	journal.RecentCommands = upsertReceipt(journal.RecentCommands, receipt)
	return effects, true, nil
}

func applyConfigureTarget(journal *Journal, event ConfigureTargetEvent) ([]Effect, bool, error) {
	if event.LaunchTarget.Validate() != nil ||
		!absolutePath(event.LaunchTarget.ConfigPath) || !absolutePath(event.LaunchTarget.StateDir) {
		return nil, false, fmt.Errorf("%w", ErrEventInvalid)
	}
	if journal.ManualStop != nil || journal.Execution != nil || journal.Job != nil && !isTerminalJob(journal.Job.State) {
		return nil, false, fmt.Errorf("%w", ErrTransactionBusy)
	}
	if journal.LaunchTarget != nil && *journal.LaunchTarget == event.LaunchTarget {
		return nil, false, nil
	}
	target := event.LaunchTarget
	journal.LaunchTarget = &target
	return nil, true, nil
}

func applyReservation(journal *Journal, event ReservationEvent) ([]Effect, bool, error) {
	switch event.Kind {
	case lifecycle.MethodRunTool, lifecycle.MethodHandoffManager, lifecycle.MethodStart, lifecycle.MethodRestartNow, lifecycle.MethodPrepareCandidate:
	default:
		return nil, false, fmt.Errorf("%w", ErrEventInvalid)
	}
	if event.Kind == lifecycle.MethodPrepareCandidate {
		if event.CandidateID != "" || event.ToolKind != "" || event.ConfigPath != "" || event.StateDir != "" ||
			!absolutePath(event.SourceApp) {
			return nil, false, fmt.Errorf("%w", ErrEventInvalid)
		}
	} else if !boundedToken(event.CandidateID, 256) || event.SourceApp != "" {
		return nil, false, fmt.Errorf("%w", ErrEventInvalid)
	}
	if journal.ManualStop != nil || journal.Execution != nil || journal.Job != nil && !isTerminalJob(journal.Job.State) {
		return nil, false, fmt.Errorf("%w", ErrTransactionBusy)
	}
	if journal.Execution != nil {
		return nil, false, fmt.Errorf("%w", ErrTransactionBusy)
	}
	if (event.ConfigPath == "") != (event.StateDir == "") ||
		(event.ConfigPath != "" && (!absolutePath(event.ConfigPath) || !absolutePath(event.StateDir))) {
		return nil, false, fmt.Errorf("%w", ErrEventInvalid)
	}
	journal.Execution = &ExecutionIntent{
		OperationID: event.OperationID,
		Kind:        event.Kind,
		ToolKind:    event.ToolKind,
		CandidateID: event.CandidateID,
		ConfigPath:  event.ConfigPath,
		StateDir:    event.StateDir,
		SourceApp:   event.SourceApp,
	}
	return nil, true, nil
}

func applySchedule(journal *Journal, event ScheduleIdleEvent) ([]Effect, bool, error) {
	if _, err := lifecycle.ParseOperationID(event.OperationID.String()); err != nil ||
		event.Source.Validate() != nil || event.Target.Validate() != nil {
		return nil, false, fmt.Errorf("%w", ErrEventInvalid)
	}
	if !event.Source.Build.Official() || !event.Target.Build.Official() || !event.Target.AutoEligible {
		return nil, false, fmt.Errorf("%w", ErrEventInvalid)
	}
	if event.LaunchTarget != nil && event.LaunchTarget.Validate() != nil {
		return nil, false, fmt.Errorf("%w", ErrEventInvalid)
	}
	if event.PreviousVersion != nil && event.PreviousVersion.Validate() != nil {
		return nil, false, fmt.Errorf("%w", ErrEventInvalid)
	}
	if event.ReplaceOperationID != nil {
		if _, err := lifecycle.ParseOperationID(event.ReplaceOperationID.String()); err != nil {
			return nil, false, fmt.Errorf("%w", ErrEventInvalid)
		}
	}

	if journal.Job != nil {
		if journal.Job.OperationID == event.OperationID {
			if journal.Job.Source != event.Source {
				return nil, false, fmt.Errorf("%w", ErrTargetChanged)
			}
			switch journal.Job.State {
			case StateWaitingIdle:
				if journal.Job.Target == event.Target {
					if event.LaunchTarget != nil && !launchTargetsEqual(journal.LaunchTarget, event.LaunchTarget) {
						return nil, false, fmt.Errorf("%w", ErrTargetChanged)
					}
					if event.PreviousVersion != nil && !targetPointersEqual(journal.PreviousVersion, event.PreviousVersion) {
						return nil, false, fmt.Errorf("%w", ErrTargetChanged)
					}
					return nil, false, nil
				}
				if event.ReplaceOperationID == nil || *event.ReplaceOperationID != event.OperationID {
					return nil, false, fmt.Errorf("%w", ErrTargetChanged)
				}
				journal.Job.Target = event.Target
				if event.LaunchTarget != nil {
					journal.LaunchTarget = cloneLaunchTarget(event.LaunchTarget)
				}
				if event.PreviousVersion != nil {
					journal.PreviousVersion = cloneTargetPointer(event.PreviousVersion)
				}
				return nil, true, nil
			case StateCompleted, StateFailed, StateRestored, StateCancelled:
				return nil, false, nil
			default:
				return nil, false, fmt.Errorf("%w", ErrTransactionBusy)
			}
		}
		if !isTerminalJob(journal.Job.State) {
			return nil, false, fmt.Errorf("%w", ErrTransactionBusy)
		}
		if journal.ManualStop != nil {
			return nil, false, fmt.Errorf("%w", ErrTransactionBusy)
		}
	} else if journal.ManualStop != nil {
		return nil, false, fmt.Errorf("%w", ErrTransactionBusy)
	}

	journal.Job = &Job{
		OperationID: event.OperationID,
		Kind:        JobKindIdleRestart,
		State:       StateWaitingIdle,
		Source:      event.Source,
		Target:      event.Target,
	}
	if event.PreviousVersion != nil {
		journal.PreviousVersion = cloneTargetPointer(event.PreviousVersion)
	}
	if event.LaunchTarget != nil {
		journal.LaunchTarget = cloneLaunchTarget(event.LaunchTarget)
	}
	return nil, true, nil
}

func applyCancel(journal *Journal, event CancelIdleEvent) ([]Effect, bool, error) {
	job := journal.Job
	if job == nil || job.OperationID != event.OperationID {
		return nil, false, fmt.Errorf("%w", ErrStaleEvent)
	}
	switch job.State {
	case StateWaitingIdle:
	case StateCompleted, StateFailed, StateRestored, StateCancelled:
		return nil, false, fmt.Errorf("%w", ErrStaleEvent)
	default:
		return nil, false, fmt.Errorf("%w", ErrTransactionBusy)
	}
	job.State = StateCancelled
	journal.SkippedCandidates = appendSkipped(journal.SkippedCandidates, job.Target.CandidateID)
	return nil, true, nil
}

func applyAutoPolicy(journal *Journal, event SetAutoPolicyEvent) ([]Effect, bool, error) {
	changed := journal.AutoPolicy.Enabled != event.Enabled
	journal.AutoPolicy.Enabled = event.Enabled
	if !event.Enabled && journal.Job != nil && journal.Job.State == StateWaitingIdle {
		journal.Job.State = StateCancelled
		changed = true
	}
	return nil, changed, nil
}

func applyManualStop(journal *Journal, event ManualStopEvent) ([]Effect, bool, error) {
	if _, err := lifecycle.ParseOperationID(event.OperationID.String()); err != nil ||
		event.Identity.Validate() != nil ||
		(event.Kind != lifecycle.MethodStop && event.Kind != lifecycle.MethodRestartNow) ||
		event.Command.Validate() != nil || event.Command.ID != event.OperationID ||
		event.Command.State != lifecycle.CommandStateAccepted ||
		(event.LaunchTarget != nil && event.LaunchTarget.Validate() != nil) ||
		(event.PreviousVersion != nil && event.PreviousVersion.Validate() != nil) {
		return nil, false, fmt.Errorf("%w", ErrEventInvalid)
	}
	if journal.ManualStop != nil {
		return nil, false, fmt.Errorf("%w", ErrTransactionBusy)
	}
	if journal.Job != nil {
		switch journal.Job.State {
		case StateWaitingIdle:
			if event.Identity != journal.Job.Source.Identity {
				return nil, false, fmt.Errorf("%w", ErrStaleEvent)
			}
			journal.Job.State = StateCancelled
		case StateCompleted, StateFailed, StateRestored, StateCancelled:
		default:
			return nil, false, fmt.Errorf("%w", ErrTransactionBusy)
		}
	}

	configPath, stateDir := event.ConfigPath, event.StateDir
	if configPath == "" || stateDir == "" {
		launchTarget := journal.LaunchTarget
		if event.LaunchTarget != nil {
			launchTarget = event.LaunchTarget
		}
		if launchTarget != nil {
			if configPath == "" {
				configPath = launchTarget.ConfigPath
			}
			if stateDir == "" {
				stateDir = launchTarget.StateDir
			}
		}
		if journal.Job != nil {
			if configPath == "" {
				configPath = journal.Job.Source.ConfigPath
			}
			if stateDir == "" {
				stateDir = journal.Job.Source.StateDir
			}
		}
	}
	if !absolutePath(configPath) || !absolutePath(stateDir) {
		return nil, false, fmt.Errorf("%w", ErrEventInvalid)
	}
	journal.ManualStop = &ManualStop{
		OperationID: event.OperationID,
		Kind:        event.Kind,
		Core:        event.Identity,
		ConfigPath:  configPath,
		StateDir:    stateDir,
		Command:     event.Command,
	}
	if event.Kind == lifecycle.MethodRestartNow {
		journal.Execution = &ExecutionIntent{
			OperationID:   event.OperationID,
			Kind:          lifecycle.MethodRestartNow,
			RequestDigest: event.Command.RequestDigest,
			CandidateID:   event.CandidateID,
			ConfigPath:    configPath,
			StateDir:      stateDir,
		}
	}
	if event.LaunchTarget != nil {
		journal.LaunchTarget = cloneLaunchTarget(event.LaunchTarget)
	}
	if event.PreviousVersion != nil {
		journal.PreviousVersion = cloneTargetPointer(event.PreviousVersion)
	}
	return nil, true, nil
}

func applyManualStopEnded(journal *Journal, event ManualStopEndedEvent) ([]Effect, bool, error) {
	manual := journal.ManualStop
	if manual == nil || manual.OperationID != event.OperationID {
		return nil, false, fmt.Errorf("%w", ErrStaleEvent)
	}
	if event.Identity.PID != 0 || event.Identity.StartedAt != 0 {
		if event.Identity.Validate() != nil || event.Identity != manual.Core {
			return nil, false, fmt.Errorf("%w", ErrStaleEvent)
		}
	}
	if event.NextTarget != nil {
		if manual.Kind != lifecycle.MethodRestartNow || journal.Execution == nil ||
			journal.Execution.Kind != lifecycle.MethodRestartNow ||
			journal.Execution.OperationID != event.OperationID ||
			event.NextTarget.Validate() != nil ||
			event.NextTarget.ConfigPath != manual.ConfigPath ||
			event.NextTarget.StateDir != manual.StateDir ||
			event.NextTarget.CandidateID != journal.Execution.CandidateID {
			return nil, false, fmt.Errorf("%w", ErrStaleEvent)
		}
	}
	reconcileUnfinishedForce(manual, journal)
	journal.ManualStop = nil
	if event.NextTarget != nil {
		journal.LaunchTarget = cloneLaunchTarget(event.NextTarget)
	}
	return nil, true, nil
}

func applyAbortRestart(journal *Journal, event AbortRestartEvent) ([]Effect, bool, error) {
	manual := journal.ManualStop
	if manual == nil || manual.OperationID != event.OperationID || manual.Kind != lifecycle.MethodRestartNow {
		return nil, false, fmt.Errorf("%w", ErrStaleEvent)
	}
	if event.ResultCode != "" && !boundedToken(event.ResultCode, 128) {
		return nil, false, fmt.Errorf("%w", ErrEventInvalid)
	}
	resultCode := lifecycle.ResultCoreRestartAborted
	if event.ResultCode == "core_restart_timeout" {
		resultCode = event.ResultCode
	}
	if !abortRestartContinuation(manual, journal, resultCode) {
		return nil, false, nil
	}
	return nil, true, nil
}

func applyRecordCommand(journal *Journal, event RecordCommandEvent) ([]Effect, bool, error) {
	if event.Receipt.Validate() != nil {
		return nil, false, fmt.Errorf("%w", ErrEventInvalid)
	}
	changed := false
	for _, existing := range journal.RecentCommands {
		if existing.ID != event.Receipt.ID {
			continue
		}
		if existing.RequestDigest != event.Receipt.RequestDigest {
			return nil, false, fmt.Errorf("%w", ErrEventInvalid)
		}
		if existing == event.Receipt {
			break
		}
		journal.RecentCommands = replaceReceipt(journal.RecentCommands, event.Receipt)
		changed = true
		break
	}
	if !changed {
		found := false
		for _, existing := range journal.RecentCommands {
			if existing.ID == event.Receipt.ID {
				found = true
				break
			}
		}
		if !found {
			journal.RecentCommands = appendReceipt(journal.RecentCommands, event.Receipt)
			changed = true
		}
	}
	if journal.ManualStop != nil && journal.ManualStop.Command.ID == event.Receipt.ID {
		if journal.ManualStop.Command != event.Receipt {
			journal.ManualStop.Command = event.Receipt
			changed = true
		}
	}
	if journal.Execution != nil && !journal.Execution.Unknown && journal.Execution.OperationID == event.Receipt.ID &&
		(event.Receipt.State == lifecycle.CommandCompleted || event.Receipt.State == lifecycle.CommandFailed) {
		if journal.Execution.Coordination != nil {
			return nil, false, fmt.Errorf("%w", ErrEventInvalid)
		}
		if event.Receipt.State == lifecycle.CommandFailed && journal.Execution.Kind == lifecycle.MethodRestartNow &&
			journal.ManualStop != nil && journal.ManualStop.OperationID == journal.Execution.OperationID {
			abortRestartContinuation(journal.ManualStop, journal, "")
		}
		journal.Execution = nil
		changed = true
	}
	return nil, changed, nil
}

func applyAbortExecution(journal *Journal, event AbortExecutionEvent) ([]Effect, bool, error) {
	execution := journal.Execution
	if execution == nil || execution.OperationID != event.OperationID {
		return nil, false, fmt.Errorf("%w", ErrStaleEvent)
	}
	if event.ResultCode == "" || !boundedToken(event.ResultCode, 128) {
		return nil, false, fmt.Errorf("%w", ErrEventInvalid)
	}
	receipt := lifecycle.CommandReceipt{
		ID:            execution.OperationID,
		RequestDigest: execution.RequestDigest,
		State:         lifecycle.CommandFailed,
		ResultCode:    event.ResultCode,
	}
	for _, existing := range journal.RecentCommands {
		if existing.ID == execution.OperationID {
			receipt = existing
			receipt.State = lifecycle.CommandFailed
			receipt.ResultCode = event.ResultCode
			break
		}
	}
	if receipt.RequestDigest == "" {
		return nil, false, fmt.Errorf("%w", ErrEventInvalid)
	}
	journal.RecentCommands = upsertReceipt(journal.RecentCommands, receipt)
	if journal.ManualStop != nil && journal.ManualStop.OperationID == execution.OperationID {
		if journal.ManualStop.Kind == lifecycle.MethodRestartNow {
			abortRestartContinuation(journal.ManualStop, journal, "")
		} else {
			journal.ManualStop.Command = receipt
		}
	}
	executionCopy := *execution
	executionCopy.Unknown = true
	journal.Execution = &executionCopy
	return nil, true, nil
}

func applyForceAccept(journal *Journal, event ForceAcceptEvent, candidateRevision lifecycle.Revision) ([]Effect, bool, error) {
	if _, err := lifecycle.ParseOperationID(event.OperationID.String()); err != nil ||
		event.OperationID == event.StopOperationID ||
		event.ExpectedCore.Validate() != nil ||
		!sha256Digest(event.RequestDigest) {
		return nil, false, fmt.Errorf("%w", ErrEventInvalid)
	}
	manual := journal.ManualStop
	if manual == nil || manual.OperationID != event.StopOperationID || manual.Core != event.ExpectedCore {
		return nil, false, fmt.Errorf("%w", ErrStaleEvent)
	}
	if manual.Recovered {
		return nil, false, fmt.Errorf("%w", ErrForceUnavailable)
	}
	if manual.ForceAttempt != nil {
		attempt := manual.ForceAttempt
		if attempt.Receipt.State == lifecycle.CommandStateAccepted ||
			!attempt.NotSent ||
			attempt.Receipt.State != lifecycle.CommandFailed {
			return nil, false, fmt.Errorf("%w", ErrForceUnavailable)
		}
	}
	if journal.Job != nil && !isTerminalJob(journal.Job.State) {
		return nil, false, fmt.Errorf("%w", ErrTransactionBusy)
	}
	receipt := lifecycle.CommandReceipt{
		ID:               event.OperationID,
		RequestDigest:    event.RequestDigest,
		AcceptedRevision: candidateRevision,
		State:            lifecycle.CommandStateAccepted,
	}
	manual.ForceAttempt = &ForceAttempt{Receipt: receipt, NotSent: false}
	abortRestartContinuation(manual, journal, "")
	journal.RecentCommands = upsertReceipt(journal.RecentCommands, receipt)
	return nil, true, nil
}

func applyForceTerminal(journal *Journal, event ForceTerminalEvent) ([]Effect, bool, error) {
	if event.Receipt.Validate() != nil {
		return nil, false, fmt.Errorf("%w", ErrEventInvalid)
	}
	manual := journal.ManualStop
	if manual == nil || manual.OperationID != event.StopOperationID {
		return nil, false, fmt.Errorf("%w", ErrStaleEvent)
	}
	attempt := manual.ForceAttempt
	if attempt == nil || attempt.Receipt.ID != event.Receipt.ID || attempt.Receipt.RequestDigest != event.Receipt.RequestDigest {
		return nil, false, fmt.Errorf("%w", ErrStaleEvent)
	}
	if event.Receipt.State != lifecycle.CommandCompleted && event.Receipt.State != lifecycle.CommandFailed {
		return nil, false, fmt.Errorf("%w", ErrEventInvalid)
	}
	if event.NotSent {
		if event.Receipt.State != lifecycle.CommandFailed || event.Receipt.ResultCode == lifecycle.ResultCoreForceSent {
			return nil, false, fmt.Errorf("%w", ErrEventInvalid)
		}
	}
	if event.Receipt.State == lifecycle.CommandCompleted && event.Receipt.ResultCode != lifecycle.ResultCoreForceSent {
		return nil, false, fmt.Errorf("%w", ErrEventInvalid)
	}
	if attempt.Receipt.State == lifecycle.CommandCompleted || attempt.Receipt.State == lifecycle.CommandFailed {
		if attempt.Receipt == event.Receipt && attempt.NotSent == event.NotSent {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("%w", ErrForceUnavailable)
	}
	if attempt.NotSent && !event.NotSent {
		return nil, false, fmt.Errorf("%w", ErrEventInvalid)
	}
	manual.ForceAttempt = &ForceAttempt{Receipt: event.Receipt, NotSent: event.NotSent}
	journal.RecentCommands = upsertReceipt(journal.RecentCommands, event.Receipt)
	return nil, true, nil
}

func applyRecoverManager(journal *Journal, event RecoverManagerEvent) ([]Effect, bool, error) {
	manual := journal.ManualStop
	if manual == nil {
		return nil, false, nil
	}
	changed := false
	if !manual.Recovered {
		manual.Recovered = true
		changed = true
	}
	if abortRestartContinuation(manual, journal, "") {
		changed = true
	}
	if manual.ForceAttempt != nil && manual.ForceAttempt.Receipt.State == lifecycle.CommandStateAccepted {
		receipt := manual.ForceAttempt.Receipt
		receipt.State = lifecycle.CommandFailed
		receipt.ResultCode = lifecycle.ResultCoreForceOutcomeUnknown
		manual.ForceAttempt = &ForceAttempt{Receipt: receipt, NotSent: false}
		journal.RecentCommands = upsertReceipt(journal.RecentCommands, receipt)
		changed = true
	}
	return nil, changed, nil
}

func applyRecoveryExit(journal *Journal, event RecoveryExitEvent) ([]Effect, bool, error) {
	job := journal.Job
	if job == nil || job.State != StateStopRequested {
		return nil, false, fmt.Errorf("%w", ErrStaleEvent)
	}
	if event.Receipt.OperationID == "" {
		return nil, false, nil
	}
	if !validExitReceipt(event.Receipt) || event.Receipt.Mode != lifecycle.ExitModeMaintenance ||
		event.Receipt.OperationID != job.OperationID ||
		event.Receipt.Identity != job.Source.Identity ||
		event.Receipt.Build != job.Source.Build ||
		event.Receipt.LaunchFingerprint != job.Source.LaunchFingerprint {
		return nil, false, fmt.Errorf("%w", ErrUnsafeRecovery)
	}
	if !event.LocksReleased || !event.PortReleased || event.ForeignOwner {
		return nil, false, nil
	}
	job.State = StateStarting
	effect := Effect{
		Kind:        EffectStartCandidate,
		OperationID: job.OperationID,
		Target:      job.Target,
		ConfigPath:  job.Source.ConfigPath,
		StateDir:    job.Source.StateDir,
	}
	return []Effect{effect}, true, nil
}

func applySourceExited(journal *Journal, event SourceExitedEvent) ([]Effect, bool, error) {
	job := journal.Job
	if job == nil || job.State != StateWaitingIdle {
		return nil, false, fmt.Errorf("%w", ErrStaleEvent)
	}
	job.State = StateCancelled
	return nil, true, nil
}

func applyTargetLaunched(journal *Journal, event TargetLaunchedEvent) ([]Effect, bool, error) {
	if event.Identity.Validate() != nil || !boundedToken(event.LaunchFingerprint, 256) {
		return nil, false, fmt.Errorf("%w", ErrEventInvalid)
	}
	job := journal.Job
	if job == nil {
		return nil, false, fmt.Errorf("%w", ErrStaleEvent)
	}
	if event.LaunchFingerprint != job.Target.LaunchFingerprint {
		return nil, false, nil
	}
	switch job.State {
	case StateStarting:
		if job.TargetIdentity != nil {
			if *job.TargetIdentity != event.Identity || job.TargetLaunchFingerprint != event.LaunchFingerprint {
				return nil, false, fmt.Errorf("%w", ErrStaleEvent)
			}
			return nil, false, nil
		}
	case StateVerifying, StateCompleted:
		if job.TargetIdentity == nil || *job.TargetIdentity != event.Identity || job.TargetLaunchFingerprint != event.LaunchFingerprint {
			return nil, false, fmt.Errorf("%w", ErrStaleEvent)
		}
		return nil, false, nil
	default:
		return nil, false, fmt.Errorf("%w", ErrStaleEvent)
	}
	identity := event.Identity
	job.TargetIdentity = &identity
	job.TargetLaunchFingerprint = event.LaunchFingerprint
	effect := Effect{
		Kind:              EffectVerifyCandidate,
		OperationID:       job.OperationID,
		Target:            job.Target,
		Identity:          identity,
		LaunchFingerprint: event.LaunchFingerprint,
		ConfigPath:        job.Source.ConfigPath,
		StateDir:          job.Source.StateDir,
	}
	return []Effect{effect}, true, nil
}

func applyActivationAttempt(journal *Journal, event ActivationAttemptEvent) ([]Effect, bool, error) {
	job := journal.Job
	if job == nil || job.OperationID != event.OperationID || job.State != StateVerifying ||
		job.Activation.Reached || job.TargetIdentity == nil || job.TargetLaunchFingerprint == "" {
		return nil, false, fmt.Errorf("%w", ErrStaleEvent)
	}
	if job.ActivationAttempted == nil {
		job.ActivationAttempted = boolPointer(true)
		return nil, true, nil
	}
	if *job.ActivationAttempted {
		return nil, false, nil
	}
	job.ActivationAttempted = boolPointer(true)
	return nil, true, nil
}

func applyTargetVerified(journal *Journal, event TargetVerifiedEvent) ([]Effect, bool, error) {
	job := journal.Job
	if job == nil {
		return nil, false, fmt.Errorf("%w", ErrStaleEvent)
	}
	if job.TargetLaunchFingerprint != job.Target.LaunchFingerprint {
		return nil, false, nil
	}
	switch job.State {
	case StateStarting:
		if job.TargetIdentity == nil {
			return nil, false, fmt.Errorf("%w", ErrStaleEvent)
		}
		job.State = StateVerifying
		if job.ActivationAttempted == nil {
			job.ActivationAttempted = boolPointer(false)
		}
		effect := Effect{
			Kind:                  EffectActivateCandidate,
			OperationID:           job.OperationID,
			Target:                job.Target,
			Identity:              *job.TargetIdentity,
			LaunchFingerprint:     job.TargetLaunchFingerprint,
			ActivationOperationID: job.OperationID,
			ConfigPath:            job.Source.ConfigPath,
			StateDir:              job.Source.StateDir,
		}
		return []Effect{effect}, true, nil
	case StateVerifying:
		return nil, false, nil
	default:
		return nil, false, fmt.Errorf("%w", ErrStaleEvent)
	}
}

func applyTargetActivated(journal *Journal, event TargetActivatedEvent) ([]Effect, bool, error) {
	if event.Identity.Validate() != nil {
		return nil, false, fmt.Errorf("%w", ErrEventInvalid)
	}
	if _, err := lifecycle.ParseOperationID(event.ActivationOperationID.String()); err != nil {
		return nil, false, fmt.Errorf("%w", ErrEventInvalid)
	}
	job := journal.Job
	if job == nil {
		return nil, false, fmt.Errorf("%w", ErrStaleEvent)
	}
	if job.TargetLaunchFingerprint != job.Target.LaunchFingerprint {
		return nil, false, nil
	}
	if job.State == StateCompleted {
		if job.Activation.OperationID != nil && *job.Activation.OperationID == event.ActivationOperationID {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("%w", ErrStaleEvent)
	}
	if job.State != StateVerifying || job.TargetIdentity == nil || *job.TargetIdentity != event.Identity ||
		event.ActivationOperationID != job.OperationID {
		return nil, false, fmt.Errorf("%w", ErrStaleEvent)
	}
	job.State = StateCompleted
	job.ResultCode = ""
	job.ActivationAttempted = boolPointer(true)
	job.Activation = ActivationBoundary{Reached: true, OperationID: operationIDPointer(event.ActivationOperationID)}
	journal.LaunchTarget = &lifecycle.LaunchTarget{
		ConfigPath:  job.Source.ConfigPath,
		StateDir:    job.Source.StateDir,
		Source:      job.Target.Source,
		CandidateID: job.Target.CandidateID,
	}
	return nil, true, nil
}

func applyTargetFailed(journal *Journal, event TargetFailedEvent) ([]Effect, bool, error) {
	if event.ResultCode != "" && !boundedToken(event.ResultCode, 128) {
		return nil, false, fmt.Errorf("%w", ErrEventInvalid)
	}
	job := journal.Job
	if job == nil || isTerminalJob(job.State) || job.Activation.Reached {
		return nil, false, fmt.Errorf("%w", ErrStaleEvent)
	}
	if job.State == StateRestoring {
		job.State = StateFailed
		job.ResultCode = event.ResultCode
		return nil, true, nil
	}
	switch job.State {
	case StateStopRequested:
		if event.RestoreCompatible {
			// No exact RecoveryExit proof has authorized the start phase yet.
			return nil, false, nil
		}
	case StateStarting, StateVerifying:
	default:
		return nil, false, fmt.Errorf("%w", ErrStaleEvent)
	}
	switch event.Evidence.Activation {
	case ActivationUnknown:
		// An activation may have succeeded; neither failure nor restore is safe.
		return nil, false, nil
	case ActivationNotActivated:
		if job.State == StateVerifying &&
			(job.ActivationAttempted == nil || *job.ActivationAttempted) {
			// A persisted/legacy activation attempt makes a later process exit
			// insufficient proof that business admission never opened.
			return nil, false, fmt.Errorf("%w", ErrEventInvalid)
		}
	default:
		return nil, false, fmt.Errorf("%w", ErrEventInvalid)
	}
	if !event.RestoreCompatible {
		job.State = StateFailed
		job.ResultCode = event.ResultCode
		return nil, true, nil
	}
	if journal.PreviousVersion == nil || job.RestoreAttempted {
		job.State = StateFailed
		job.ResultCode = event.ResultCode
		return nil, true, nil
	}
	if !safeRestoreEvidence(job, event.Evidence) {
		return nil, false, nil
	}
	job.State = StateRestoring
	job.RestoreAttempted = true
	job.RestoreLaunchAttempted = boolPointer(false)
	job.ResultCode = event.ResultCode
	effect := Effect{
		Kind:        EffectRestorePrevious,
		OperationID: job.OperationID,
		Target:      *journal.PreviousVersion,
		ConfigPath:  job.Source.ConfigPath,
		StateDir:    job.Source.StateDir,
	}
	return []Effect{effect}, true, nil
}

func safeRestoreEvidence(job *Job, evidence TargetFailureEvidence) bool {
	if !evidence.SourceExited || !evidence.LocksReleased || !evidence.PortReleased || evidence.ForeignOwner {
		return false
	}
	switch evidence.Launch {
	case LaunchNotStarted:
		return job.TargetIdentity == nil && job.TargetLaunchFingerprint == "" &&
			evidence.TargetIdentity == nil && evidence.TargetLaunchFingerprint == ""
	case LaunchExited:
		if evidence.TargetIdentity == nil || evidence.TargetIdentity.Validate() != nil {
			return false
		}
		if evidence.TargetLaunchFingerprint != job.Target.LaunchFingerprint {
			return false
		}
		if job.TargetIdentity != nil && *job.TargetIdentity != *evidence.TargetIdentity {
			return false
		}
		return true
	default:
		return false
	}
}

func applyPauseJob(journal *Journal, event PauseJobEvent) ([]Effect, bool, error) {
	job := journal.Job
	if job == nil || !boundedToken(event.ResultCode, 128) {
		return nil, false, fmt.Errorf("%w", ErrEventInvalid)
	}
	switch job.State {
	case StateStarting, StateVerifying, StateRestoring:
	default:
		return nil, false, fmt.Errorf("%w", ErrStaleEvent)
	}
	if job.ResultCode == event.ResultCode {
		return nil, false, nil
	}
	job.ResultCode = event.ResultCode
	return nil, true, nil
}

func applyRestoreLaunch(journal *Journal, event RestoreLaunchEvent) ([]Effect, bool, error) {
	job := journal.Job
	if job == nil || job.OperationID != event.OperationID || job.State != StateRestoring ||
		journal.PreviousVersion == nil || !job.RestoreAttempted ||
		job.RestoreLaunchAttempted == nil || *job.RestoreLaunchAttempted ||
		job.RestoreIdentity != nil || job.Activation.Reached {
		return nil, false, fmt.Errorf("%w", ErrStaleEvent)
	}
	job.RestoreLaunchAttempted = boolPointer(true)
	return nil, true, nil
}

func applyRestoreBound(journal *Journal, event RestoreBoundEvent) ([]Effect, bool, error) {
	job := journal.Job
	if job == nil || job.State != StateRestoring || journal.PreviousVersion == nil ||
		!job.RestoreAttempted || !boolValue(job.RestoreLaunchAttempted) ||
		event.Identity.Validate() != nil ||
		event.LaunchFingerprint == "" || event.LaunchFingerprint != journal.PreviousVersion.LaunchFingerprint {
		return nil, false, fmt.Errorf("%w", ErrStaleEvent)
	}
	if job.RestoreIdentity != nil {
		if *job.RestoreIdentity == event.Identity && job.RestoreLaunchFingerprint == event.LaunchFingerprint {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("%w", ErrStaleEvent)
	}
	identity := event.Identity
	job.RestoreLaunchAttempted = boolPointer(true)
	job.RestoreIdentity = &identity
	job.RestoreLaunchFingerprint = event.LaunchFingerprint
	return nil, true, nil
}

func applyRestoreCompleted(journal *Journal, event RestoreCompletedEvent) ([]Effect, bool, error) {
	job := journal.Job
	if job == nil || job.State != StateRestoring || journal.PreviousVersion == nil {
		return nil, false, fmt.Errorf("%w", ErrStaleEvent)
	}
	job.State = StateRestored
	job.ResultCode = ""
	journal.LaunchTarget = &lifecycle.LaunchTarget{
		ConfigPath:  job.Source.ConfigPath,
		StateDir:    job.Source.StateDir,
		Source:      journal.PreviousVersion.Source,
		CandidateID: journal.PreviousVersion.CandidateID,
	}
	return nil, true, nil
}

func applyRestoreFailed(journal *Journal, event RestoreFailedEvent) ([]Effect, bool, error) {
	job := journal.Job
	if job == nil || job.State != StateRestoring {
		return nil, false, fmt.Errorf("%w", ErrStaleEvent)
	}
	job.State = StateFailed
	return nil, true, nil
}

func applyCandidatePrepared(journal *Journal, event CandidatePreparedEvent) ([]Effect, bool, error) {
	if event.Candidate.Validate() != nil {
		return nil, false, fmt.Errorf("%w", ErrEventInvalid)
	}
	if journal.Job != nil && !isTerminalJob(journal.Job.State) {
		return nil, false, fmt.Errorf("%w", ErrTransactionBusy)
	}
	candidate := event.Candidate
	journal.Candidate = &candidate
	return nil, true, nil
}

func applyJobFailed(journal *Journal, event JobFailedEvent) ([]Effect, bool, error) {
	if event.ResultCode != "" && !boundedToken(event.ResultCode, 128) {
		return nil, false, fmt.Errorf("%w", ErrEventInvalid)
	}
	job := journal.Job
	if job == nil || isTerminalJob(job.State) {
		return nil, false, fmt.Errorf("%w", ErrStaleEvent)
	}
	job.State = StateFailed
	job.ResultCode = event.ResultCode
	return nil, true, nil
}

func abortRestartContinuation(manual *ManualStop, journal *Journal, resultCode string) bool {
	if manual.Kind != lifecycle.MethodRestartNow || manual.RestartAborted {
		return false
	}
	if resultCode == "" {
		resultCode = lifecycle.ResultCoreRestartAborted
	}
	manual.RestartAborted = true
	receipt := manual.Command
	receipt.State = lifecycle.CommandFailed
	receipt.ResultCode = resultCode
	manual.Command = receipt
	journal.RecentCommands = upsertReceipt(journal.RecentCommands, receipt)
	if journal.Execution != nil && journal.Execution.OperationID == manual.OperationID {
		journal.Execution = nil
	}
	return true
}

func reconcileUnfinishedForce(manual *ManualStop, journal *Journal) {
	if manual.ForceAttempt == nil || manual.ForceAttempt.Receipt.State != lifecycle.CommandStateAccepted {
		return
	}
	receipt := manual.ForceAttempt.Receipt
	receipt.State = lifecycle.CommandFailed
	receipt.ResultCode = lifecycle.ResultCoreForceOutcomeUnknown
	manual.ForceAttempt = &ForceAttempt{Receipt: receipt, NotSent: false}
	journal.RecentCommands = upsertReceipt(journal.RecentCommands, receipt)
}

func validExitReceipt(receipt lifecycle.ExitReceipt) bool {
	if receipt.Version != ExitReceiptVersion || receipt.OperationID == "" || receipt.Identity.Validate() != nil ||
		receipt.Build.Validate() != nil || !boundedToken(receipt.LaunchFingerprint, 256) {
		return false
	}
	if _, err := lifecycle.ParseOperationID(receipt.OperationID.String()); err != nil {
		return false
	}
	switch receipt.Mode {
	case lifecycle.ExitModeMaintenance, lifecycle.ExitModeManualStop, lifecycle.ExitModeManualRestart:
	default:
		return false
	}
	return receipt.Clean
}

func advanceRevision(current lifecycle.Revision) (lifecycle.Revision, bool) {
	if uint64(current) == math.MaxUint64 {
		return 0, true
	}
	return current + 1, false
}

func cloneJournal(journal Journal) Journal {
	out := journal
	out.SkippedCandidates = append([]string{}, journal.SkippedCandidates...)
	out.RecentCommands = append([]lifecycle.CommandReceipt{}, journal.RecentCommands...)
	if journal.Job != nil {
		job := *journal.Job
		if journal.Job.TargetIdentity != nil {
			identity := *journal.Job.TargetIdentity
			job.TargetIdentity = &identity
		}
		if journal.Job.Activation.OperationID != nil {
			job.Activation.OperationID = operationIDPointer(*journal.Job.Activation.OperationID)
		}
		if journal.Job.RestoreIdentity != nil {
			identity := *journal.Job.RestoreIdentity
			job.RestoreIdentity = &identity
		}
		out.Job = &job
	}
	if journal.LaunchTarget != nil {
		out.LaunchTarget = cloneLaunchTarget(journal.LaunchTarget)
	}
	if journal.PreviousVersion != nil {
		out.PreviousVersion = cloneTargetPointer(journal.PreviousVersion)
	}
	if journal.ManualStop != nil {
		manual := *journal.ManualStop
		if journal.ManualStop.ForceAttempt != nil {
			attempt := *journal.ManualStop.ForceAttempt
			manual.ForceAttempt = &attempt
		}
		out.ManualStop = &manual
	}
	if journal.Execution != nil {
		execution := *journal.Execution
		execution.Coordination = cloneCoordinationIntent(journal.Execution.Coordination)
		out.Execution = &execution
	}
	if journal.Candidate != nil {
		candidate := *journal.Candidate
		out.Candidate = &candidate
	}
	if journal.CoordinationResults != nil {
		out.CoordinationResults = make(map[lifecycle.OperationID]lifecycle.CoordinationResult, len(journal.CoordinationResults))
		for id, result := range journal.CoordinationResults {
			out.CoordinationResults[id] = cloneCoordinationResult(result)
		}
	}
	return out
}

func cloneLaunchTarget(target *lifecycle.LaunchTarget) *lifecycle.LaunchTarget {
	if target == nil {
		return nil
	}
	copy := *target
	return &copy
}

func cloneTargetPointer(target *TargetRecord) *TargetRecord {
	if target == nil {
		return nil
	}
	copy := *target
	return &copy
}

func operationIDPointer(id lifecycle.OperationID) *lifecycle.OperationID {
	copy := id
	return &copy
}

func launchTargetsEqual(left, right *lifecycle.LaunchTarget) bool {
	if left == nil || right == nil {
		return left == right
	}
	return *left == *right
}

func appendSkipped(values []string, candidate string) []string {
	for _, existing := range values {
		if existing == candidate {
			return values
		}
	}
	values = append(values, candidate)
	if len(values) > maxSkippedCandidates {
		values = values[len(values)-maxSkippedCandidates:]
	}
	return values
}

func appendReceipt(values []lifecycle.CommandReceipt, receipt lifecycle.CommandReceipt) []lifecycle.CommandReceipt {
	return append(values, receipt)
}

func replaceReceipt(values []lifecycle.CommandReceipt, receipt lifecycle.CommandReceipt) []lifecycle.CommandReceipt {
	out := append([]lifecycle.CommandReceipt{}, values...)
	for i := range out {
		if out[i].ID == receipt.ID {
			out[i] = receipt
			return out
		}
	}
	return appendReceipt(out, receipt)
}

func upsertReceipt(values []lifecycle.CommandReceipt, receipt lifecycle.CommandReceipt) []lifecycle.CommandReceipt {
	for _, existing := range values {
		if existing.ID == receipt.ID {
			return replaceReceipt(values, receipt)
		}
	}
	return appendReceipt(values, receipt)
}

func sha256Digest(value string) bool {
	if len(value) != 64 {
		return false
	}
	for i := 0; i < len(value); i++ {
		if !(value[i] >= '0' && value[i] <= '9') && !(value[i] >= 'a' && value[i] <= 'f') {
			return false
		}
	}
	return true
}
