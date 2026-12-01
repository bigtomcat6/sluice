package contract

import "testing"

func TestCompatibilityEligibility(t *testing.T) {
	if OperationalCompatibilityEligible("GO_BOUNDARY") {
		t.Fatal("known incompatible Go profile admitted")
	}
	want := [2]CompatibilityStatus{BlockedGoEd25519ReferenceCompatibility, BlockedCalendarBandTransitionCompatibility}
	if CompatibilityBlockers("GO_BOUNDARY") != want {
		t.Fatal("missing technical gates")
	}
	copy := CompatibilityBlockers("GO_BOUNDARY")
	copy[0] = ""
	if CompatibilityBlockers("GO_BOUNDARY") != want {
		t.Fatal("mutable shared metadata")
	}
	for _, profile := range []string{"SYNTHETIC", "INCIDENT"} {
		if !OperationalCompatibilityEligible(profile) || CompatibilityBlockers(profile) != ([2]CompatibilityStatus{}) {
			t.Fatal("independent profile blocked", profile)
		}
	}
	if OperationalCompatibilityEligible("") || OperationalCompatibilityEligible("UNKNOWN") {
		t.Fatal("unknown profile eligible")
	}
}
