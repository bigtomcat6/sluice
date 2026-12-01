package session

import "time"

// Idle tool turns expire normally; no production timer or network cancellation
// is involved. The accepted result's account/instant cannot be changed by an old End.
func (v RuntimeObservation) finishing(now time.Time) bool {
	return v.ResultAccount == v.ProviderID && v.FinishReason != nil && *v.FinishReason == "tool_calls" && now.Before(time.UnixMilli(v.completedAtMS).Add(30*time.Second))
}

// CredentialState describes a local read, never upstream authentication.
type CredentialState string

const (
	CredentialNotChecked       CredentialState = "not_checked"
	CredentialLocallyAvailable CredentialState = "locally_available"
	CredentialUnavailable      CredentialState = "unavailable"
)

type credentialObservation struct {
	state     CredentialState
	checkedAt time.Time
	order     uint64
}

type ConfiguredCredentialObservation struct {
	ProviderID string
	State      CredentialState
	CheckedAt  time.Time
}
