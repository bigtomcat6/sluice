//go:build lifecyclefixture && darwin && !cgo

package fixturecoord

import (
	"errors"
	"os"
	"testing"
)

func TestFix1NoCgoIsUnsupportedBeforeParticipantIO(t *testing.T) {
	t.Setenv("ROUTER_FIXTURE_LAUNCH_ID", "must-not-be-read")
	if !errors.Is(Admit(Admission{Root: "/must-not-open"}), ErrUnsupported) {
		t.Fatal("no-cgo admission acquired context")
	}
	if _, err := processIdentity(os.Getpid(), "/must-not-open"); !errors.Is(err, ErrUnsupported) {
		t.Fatal("no-cgo identity fell back", err)
	}
}
