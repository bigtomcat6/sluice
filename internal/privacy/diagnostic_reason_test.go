package privacy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"sluice/internal/protocol"
)

func diagnosticReasonRequest() (RequestMeta, []byte) {
	return RequestMeta{
		ProviderID: "synthetic-remote",
		BaseURL:    "https://api.synthetic.example/v1",
	}, []byte(`{"model":"synthetic","messages":[{"role":"user","content":"synthetic text"}]}`)
}

// assertDiagnosticRefusal holds the public failure shape fixed: no body or
// restorer may dispatch, the status/code stay the approved 503 pair, and only
// the internal reason differs.
func assertDiagnosticRefusal(t *testing.T, label string, prep *Prepared, err error, want Reason) {
	t.Helper()
	if prep == nil {
		t.Fatalf("case=%s-prepared-missing", label)
	}
	if prep.Body() != nil || prep.Restorer() != nil {
		prep.Close()
		t.Fatalf("case=%s-fail-open", label)
	}
	prep.Close()
	if err == nil || codeOf(err) != CodeConfigurationUnavailable || StatusCode(err) != 503 {
		t.Fatalf("case=%s-public code=%s status=%d", label, codeOf(err), StatusCode(err))
	}
	if got := DiagnosticReason(err); got != want {
		t.Fatalf("case=%s-reason reason=%d", label, got)
	}
}

// TestDiagnosticReasonSeparatesPolicyAndAdmission proves the two fail-closed
// request refusals keep the same public 503/code while carrying distinct fixed
// reasons, and that a healthy request still passes afterwards.
func TestDiagnosticReasonSeparatesPolicyAndAdmission(t *testing.T) {
	ctx := context.Background()
	meta, body := diagnosticReasonRequest()
	fx := newServiceFixture(t, nil, false)
	defer fx.svc.Close(ctx)
	policy := fx.svc.Freeze()

	absent, err := fx.svc.PrepareProtocol(ctx, Policy{}, meta, protocol.OpenAIChat, body)
	assertDiagnosticRefusal(t, "absent", absent, err, ReasonPolicyAbsent)

	if err := fx.repo.Close(); err != nil {
		t.Fatalf("case=close-repository code=%s", codeOf(err))
	}
	notAdmitting, err := fx.svc.PrepareProtocol(ctx, policy, meta, protocol.OpenAIChat, body)
	assertDiagnosticRefusal(t, "not-admitting", notAdmitting, err, ReasonRepositoryNotAdmitting)
	// A zero handle produced by Freeze while admission is closed must not hide
	// the repository fact behind the policy branch.
	absentAtClosedRepo, err := fx.svc.PrepareProtocol(ctx, Policy{}, meta, protocol.OpenAIChat, body)
	assertDiagnosticRefusal(t, "absent-closed", absentAtClosedRepo, err, ReasonRepositoryNotAdmitting)

	healthy := newServiceFixture(t, nil, false)
	defer healthy.svc.Close(ctx)
	ok, err := healthy.svc.PrepareProtocol(ctx, healthy.svc.Freeze(), meta, protocol.OpenAIChat, body)
	if ok == nil {
		t.Fatal("case=healthy-prepared-missing")
	}
	defer ok.Close()
	if err != nil {
		t.Fatalf("case=healthy-failed code=%s reason=%d", codeOf(err), DiagnosticReason(err))
	}
}

// TestDiagnosticReasonServiceAndDetector separates a closed service from an
// absent detector and a detector failure, all still 503 with the existing code.
func TestDiagnosticReasonServiceAndDetector(t *testing.T) {
	ctx := context.Background()
	meta, body := diagnosticReasonRequest()

	closed := newServiceFixture(t, nil, false)
	closedPolicy := closed.svc.Freeze()
	if err := closed.svc.Close(ctx); err != nil {
		t.Fatalf("case=close-service code=%s", codeOf(err))
	}
	prep, err := closed.svc.PrepareProtocol(ctx, closedPolicy, meta, protocol.OpenAIChat, body)
	assertDiagnosticRefusal(t, "closed", prep, err, ReasonServiceNotReady)

	notReady := newServiceFixture(t, func(s *Settings) {
		s.ModelEnabled = true
	}, true)
	defer notReady.svc.Close(ctx)
	notReady.svc.models[ModelAstrLinkGuard] = nil
	prep, err = notReady.svc.PrepareProtocol(ctx, notReady.svc.Freeze(), meta, protocol.OpenAIChat, body)
	assertDiagnosticRefusal(t, "detector-not-ready", prep, err, ReasonDetectorNotReady)

	failing := newServiceFixture(t, func(s *Settings) {
		s.ModelEnabled = true
	}, true)
	defer failing.svc.Close(ctx)
	policy := failing.svc.Freeze()
	failing.manager.findErr = errors.New("synthetic detector outage")
	prep, err = failing.svc.PrepareProtocol(ctx, policy, meta, protocol.OpenAIChat, body)
	assertDiagnosticRefusal(t, "detector-failure", prep, err, ReasonDetectorFailure)
}

// TestMaskingModelErrorBareDetectorUnavailableIsDetectorFailure covers the
// pii/backend.go projection: a bare fixed configuration-unavailable returned by
// the actual Find operation must carry a detector reason through Engine.
func TestMaskingModelErrorBareDetectorUnavailableIsDetectorFailure(t *testing.T) {
	artifact := testModelArtifact()
	policy := privacyTestPolicy(t, func(s *Settings) {
		s.ModelEnabled = true
	})
	policy = policyWithModelIdentity(policy, artifact)
	finder := &fakeModelFinder{
		artifact: artifact,
		err:      &Error{Code: CodeConfigurationUnavailable},
	}
	body := []byte(`{"model":"synthetic","messages":[{"role":"user","content":"synthetic text"}]}`)
	prep, err := NewEngine(mustEngineStore(t), finder).MaskJSON(
		context.Background(), policy, Scope{SessionHMAC: "synthetic-detector"}, body, RequestPriority)
	if prep == nil {
		t.Fatal("case=bare-detector-prepared-missing")
	}
	defer prep.Close()
	if prep.Body() != nil {
		t.Fatal("case=bare-detector-fail-open")
	}
	if err == nil || codeOf(err) != CodeConfigurationUnavailable || StatusCode(err) != 503 {
		t.Fatalf("case=bare-detector-public code=%s status=%d", codeOf(err), StatusCode(err))
	}
	if got := DiagnosticReason(err); got != ReasonDetectorFailure {
		t.Fatalf("case=bare-detector-reason reason=%d", got)
	}
}

// TestMaskingModelErrorPreservesAnnotatedAndTerminalReasons keeps an existing
// annotation and leaves cancellation/timeout projection unchanged.
func TestMaskingModelErrorPreservesAnnotatedAndTerminalReasons(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		code   string
		reason Reason
		status int
	}{
		{"bare unavailable", &Error{Code: CodeConfigurationUnavailable}, CodeConfigurationUnavailable, ReasonDetectorFailure, 503},
		{"wrapped bare unavailable", fmt.Errorf("detector: %w", &Error{Code: CodeConfigurationUnavailable}), CodeConfigurationUnavailable, ReasonDetectorFailure, 503},
		{"annotated not ready", &Error{Code: CodeConfigurationUnavailable, reason: ReasonDetectorNotReady}, CodeConfigurationUnavailable, ReasonDetectorNotReady, 503},
		{"annotated failure", &Error{Code: CodeConfigurationUnavailable, reason: ReasonDetectorFailure}, CodeConfigurationUnavailable, ReasonDetectorFailure, 503},
		{"privacy canceled", &Error{Code: CodeCanceled}, CodeCanceled, ReasonUnknown, 499},
		{"privacy timeout", &Error{Code: CodeTimeout}, CodeTimeout, ReasonUnknown, 504},
		{"context canceled", context.Canceled, CodeCanceled, ReasonUnknown, 499},
		{"context deadline", context.DeadlineExceeded, CodeTimeout, ReasonUnknown, 504},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := maskingModelError(tc.err)
			if got == nil || codeOf(got) != tc.code || StatusCode(got) != tc.status {
				t.Fatalf("case=%s-public code=%s status=%d", tc.name, codeOf(got), StatusCode(got))
			}
			if reason := DiagnosticReason(got); reason != tc.reason {
				t.Fatalf("case=%s-reason reason=%d", tc.name, reason)
			}
		})
	}
}

// TestDiagnosticReasonUnknownAndProtocolPreserved holds the public error
// protocol and JSON shape fixed while the internal reason stays out of them.
func TestDiagnosticReasonUnknownAndProtocolPreserved(t *testing.T) {
	if got := DiagnosticReason(nil); got != ReasonUnknown {
		t.Fatalf("case=nil reason=%d", got)
	}
	if got := DiagnosticReason(errors.New("synthetic raw detail")); got != ReasonUnknown {
		t.Fatalf("case=foreign reason=%d", got)
	}
	plain := &Error{Code: CodeTimeout}
	if got := DiagnosticReason(plain); got != ReasonUnknown {
		t.Fatalf("case=unset reason=%d", got)
	}

	err := &Error{Code: CodeConfigurationUnavailable, reason: ReasonDetectorFailure}
	if err.Error() != CodeConfigurationUnavailable || err.String() != CodeConfigurationUnavailable {
		t.Fatalf("case=text error=%q string=%q", err.Error(), err.String())
	}
	if got := err.GoString(); got != `privacy.Error{Code:privacy_configuration_unavailable}` {
		t.Fatalf("case=gostring value=%q", got)
	}
	if got := StatusCode(err); got != 503 {
		t.Fatalf("case=status value=%d", got)
	}
	raw, marshalErr := json.Marshal(err)
	if marshalErr != nil {
		t.Fatalf("case=marshal err=%v", marshalErr)
	}
	if got := string(raw); got != `{"Code":"privacy_configuration_unavailable"}` {
		t.Fatalf("case=json value=%q", got)
	}
	if got := DiagnosticReason(err); got != ReasonDetectorFailure {
		t.Fatalf("case=known reason=%d", got)
	}
}

// A request the detector cannot represent is the request's own failure, not an
// unavailable detector: the fixed 413 must survive the detector boundary so the
// client is not told to retry when retrying cannot help.
func TestMaskingModelErrorPreservesInputRefusal(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"payload too large", &Error{Code: CodePayloadTooLarge}},
		{"wrapped payload too large", fmt.Errorf("detector: %w", &Error{Code: CodePayloadTooLarge})},
	} {
		got := maskingModelError(tc.err)
		if got == nil || codeOf(got) != CodePayloadTooLarge || StatusCode(got) != 413 {
			t.Fatalf("case=%s code=%s status=%d", tc.name, codeOf(got), StatusCode(got))
		}
		if reason := DiagnosticReason(got); reason != ReasonUnknown {
			t.Fatalf("case=%s-reason reason=%d", tc.name, reason)
		}
	}
}
