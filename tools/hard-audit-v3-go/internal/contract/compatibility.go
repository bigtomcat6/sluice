package contract

// CompatibilityStatus is read-only implementation eligibility metadata, not a
// report Code, schema field, wire vocabulary, or operational approval.
type CompatibilityStatus string

const (
	BlockedGoEd25519ReferenceCompatibility     CompatibilityStatus = "BLOCKED_GO_ED25519_REFERENCE_COMPATIBILITY"
	BlockedCalendarBandTransitionCompatibility CompatibilityStatus = "BLOCKED_CALENDAR_BAND_TRANSITION_COMPATIBILITY"
)

// CompatibilityBlockers returns an owned fixed array. Future launchers can read
// these gates without importing verify or evaluating submitted evidence.
func CompatibilityBlockers(profile string) [2]CompatibilityStatus {
	if profile == "GO_BOUNDARY" {
		return [2]CompatibilityStatus{BlockedGoEd25519ReferenceCompatibility, BlockedCalendarBandTransitionCompatibility}
	}
	return [2]CompatibilityStatus{}
}

// OperationalCompatibilityEligible means only that these two technical gates
// do not prohibit the profile. All independent custody, native, source, human,
// report and paid gates remain mandatory. Unknown profiles fail closed.
func OperationalCompatibilityEligible(profile string) bool {
	return profile == "SYNTHETIC" || profile == "INCIDENT"
}
