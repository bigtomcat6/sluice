package failurediag

import "time"

// Source identifies the fixed local observation plane. No upstream value can
// become a source.
type Source string

const (
	SourceDispatch   Source = "dispatch"
	SourcePrehistory Source = "prehistory"
	SourceRecovery   Source = "recovery"
)

// Stage is the bounded location of the failure.
type Stage string

const (
	StagePrehistory     Stage = "prehistory"
	StagePrivacyPrepare Stage = "privacy_prepare"
	StageDispatch       Stage = "dispatch"
	StageResponse       Stage = "response"
	StageStream         Stage = "stream"
	StageRecovery       Stage = "recovery"
)

// Reason is the bounded, locally assigned failure reason. An upstream error
// code or message is never stored here, even when it looks like an identifier.
type Reason string

const (
	ReasonUnknown                      Reason = "unknown"
	ReasonPrivacyPrepare               Reason = "privacy_prepare"
	ReasonPrivacyPolicyUnavailable     Reason = "privacy_policy_unavailable"
	ReasonPrivacyServiceNotReady       Reason = "privacy_service_not_ready"
	ReasonPrivacyRepositoryUnavailable Reason = "privacy_repository_unavailable"
	ReasonPrivacyDetectorUnavailable   Reason = "privacy_detector_unavailable"
	ReasonUpstreamStream               Reason = "upstream_stream"
	ReasonToolIdentityIDConflict       Reason = "tool_identity_id_conflict"
	ReasonDNS                          Reason = "dns"
	ReasonConnect                      Reason = "connect"
	ReasonTLS                          Reason = "tls"
	ReasonTimeout                      Reason = "timeout"
	ReasonHTTP                         Reason = "http"
	ReasonStream                       Reason = "stream"
	ReasonCancel                       Reason = "cancel"
	ReasonRecovery                     Reason = "recovery"
)

// Dispatch is the closed tri-state for whether an upstream send happened.
type Dispatch string

const (
	DispatchUnknown Dispatch = "unknown"
	DispatchNo      Dispatch = "no"
	DispatchYes     Dispatch = "yes"
)

// Commit is the closed tri-state for response commitment.
type Commit string

const (
	CommitUnknown Commit = "unknown"
	CommitNo      Commit = "no"
	CommitYes     Commit = "yes"
)

// Record is one content-free observation for one request attempt. HTTP status
// values are optional; 0 means not observed. Rejected marks a standalone
// record with no main-history parent expected.
type Record struct {
	RequestID        string
	AttemptNo        int
	ObservedAt       time.Time
	Source           Source
	Stage            Stage
	Reason           Reason
	Dispatch         Dispatch
	Commit           Commit
	UpstreamStatus   int
	DownstreamStatus int
	Rejected         bool
}

// valid is the single closed-enum and cross-field gate. It must reject anything
// that cannot originate from a fixed local classification, including
// well-formed upstream identifiers outside the enum.
func (r Record) valid() bool {
	if !validRequestID(r.RequestID) || r.AttemptNo < 0 || r.AttemptNo > MaxAttemptNo {
		return false
	}
	if r.ObservedAt.IsZero() || r.ObservedAt.UnixMilli() < 0 {
		return false
	}
	if !validSource(r.Source) || !validStage(r.Stage) || !validReason(r.Reason) ||
		!validDispatch(r.Dispatch) || !validCommit(r.Commit) {
		return false
	}
	if !validHTTPStatus(r.UpstreamStatus) || !validHTTPStatus(r.DownstreamStatus) {
		return false
	}
	if r.AttemptNo == 0 {
		if r.Dispatch != DispatchNo || r.Commit != CommitNo || r.Source != SourcePrehistory {
			return false
		}
		if r.Stage != StagePrehistory && r.Stage != StagePrivacyPrepare {
			return false
		}
		if r.Stage == StagePrivacyPrepare {
			if !r.Rejected || !isPrivacyReason(r.Reason) {
				return false
			}
		}
		if r.Rejected && r.Stage != StagePrehistory && r.Stage != StagePrivacyPrepare {
			return false
		}
		return true
	}
	// An attempt row is linked to main history; it may record a dispatch that
	// was not yet proven to have reached the network, so all three states stay
	// available here. Only a standalone rejection may use attempt 0.
	if r.Rejected {
		return false
	}
	if r.Source != SourceDispatch && r.Source != SourceRecovery {
		return false
	}
	if r.Stage == StagePrivacyPrepare {
		// A privacy refusal after one or more real attempts owns that attempt's
		// number. It is always a pre-send refusal: nothing reached the network,
		// so the send facts stay fixed instead of carrying an observed status.
		return r.Source == SourceDispatch && isPrivacyReason(r.Reason) &&
			r.Dispatch == DispatchNo && r.Commit == CommitNo &&
			r.UpstreamStatus == 0 && r.DownstreamStatus == 0
	}
	return r.Stage == StageDispatch || r.Stage == StageResponse || r.Stage == StageStream || r.Stage == StageRecovery
}

func validRequestID(value string) bool {
	if len(value) != 32 {
		return false
	}
	for i := 0; i < len(value); i++ {
		if !(value[i] >= '0' && value[i] <= '9' || value[i] >= 'a' && value[i] <= 'f') {
			return false
		}
	}
	return true
}

func validHTTPStatus(value int) bool {
	return value == 0 || value >= 100 && value <= 599
}

func validSource(value Source) bool {
	switch value {
	case SourceDispatch, SourcePrehistory, SourceRecovery:
		return true
	default:
		return false
	}
}

func validStage(value Stage) bool {
	switch value {
	case StagePrehistory, StagePrivacyPrepare, StageDispatch, StageResponse, StageStream, StageRecovery:
		return true
	default:
		return false
	}
}

func validReason(value Reason) bool {
	switch value {
	case ReasonUnknown, ReasonPrivacyPrepare, ReasonPrivacyPolicyUnavailable,
		ReasonPrivacyServiceNotReady, ReasonPrivacyRepositoryUnavailable,
		ReasonPrivacyDetectorUnavailable, ReasonUpstreamStream,
		ReasonToolIdentityIDConflict, ReasonDNS, ReasonConnect, ReasonTLS,
		ReasonTimeout, ReasonHTTP, ReasonStream, ReasonCancel, ReasonRecovery:
		return true
	default:
		return false
	}
}

func isPrivacyReason(value Reason) bool {
	switch value {
	case ReasonUnknown, ReasonPrivacyPrepare, ReasonPrivacyPolicyUnavailable,
		ReasonPrivacyServiceNotReady, ReasonPrivacyRepositoryUnavailable,
		ReasonPrivacyDetectorUnavailable:
		return true
	default:
		return false
	}
}

func validDispatch(value Dispatch) bool {
	switch value {
	case DispatchUnknown, DispatchNo, DispatchYes:
		return true
	default:
		return false
	}
}

func validCommit(value Commit) bool {
	switch value {
	case CommitUnknown, CommitNo, CommitYes:
		return true
	default:
		return false
	}
}
