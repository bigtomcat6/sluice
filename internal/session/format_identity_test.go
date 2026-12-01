package session_test

import (
	"testing"

	"sluice/internal/session"
)

func TestFormatIdentity(t *testing.T) {
	if got := session.FormatIdentity(); got != "configured-session-bindings-v1" {
		t.Fatalf("session format identity = %q", got)
	}
}
