package app

import (
	"testing"

	"sluice/internal/session"
)

// An ordered instance route rejects a pin with 400 invalid_request and keeps
// the user-facing guidance to change member order. It must not become the
// generic 503 persistence error.
func TestSelectionErrorForControlPinUnsupported(t *testing.T) {
	got := selectionErrorForControl(nil, &session.Error{Code: session.CodePinUnsupported, Detail: "synthetic"}, "p")
	if got == nil || got.Status != 400 || got.Code != "invalid_request" || got.Message != "instance routes do not support pins; adjust the member order" {
		t.Fatalf("pin error = %+v", got)
	}
}
