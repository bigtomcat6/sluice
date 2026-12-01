package pii

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"sluice/internal/privacy"
	"sluice/internal/privacy/pii/guard"
)

func TestGuardBackendRefusalReplacesExpiredCrashCode(t *testing.T) {
	kit := newGuardBackendFixture(t)
	clock := newTestClock()
	kit.backend.now = clock.Now
	kit.detector.spans = func(text string) ([]guard.Span, error) {
		switch text {
		case "crash":
			return nil, errors.New("synthetic detector detail")
		case "refuse":
			return nil, guard.ErrTextTooLarge
		}
		return nil, nil
	}
	find := func(text string) error {
		_, err := kit.find(t, context.Background(), []string{text})
		return err
	}
	requireFixed(t, find("crash"), privacy.CodeConfigurationUnavailable)
	deadline := clock.Now().Add(30 * time.Second).UnixMilli()
	if status := kit.backend.Status(); status.FailureCount != 1 || status.BackoffUntilMS != deadline || status.ErrorCode != CodeVerificationFailed {
		t.Fatalf("case=guard-first-crash code=%s failures=%d until=%d", status.ErrorCode, status.FailureCount, status.BackoffUntilMS)
	}
	clock.Advance(30 * time.Second)
	requireFixed(t, find("refuse"), privacy.CodePayloadTooLarge)
	if status := kit.backend.Status(); !status.Running || status.FailureCount != 1 || status.BackoffUntilMS != 0 || status.ErrorCode != privacy.CodePayloadTooLarge {
		t.Errorf("case=guard-refusal-after-backoff running=%t code=%s failures=%d until=%d", status.Running, status.ErrorCode, status.FailureCount, status.BackoffUntilMS)
	}
	requireFixed(t, find("crash"), privacy.CodeConfigurationUnavailable)
	deadline = clock.Now().Add(60 * time.Second).UnixMilli()
	if status := kit.backend.Status(); status.Running || status.FailureCount != 2 || status.BackoffUntilMS != deadline || status.ErrorCode != CodeVerificationFailed {
		t.Errorf("case=guard-next-crash running=%t code=%s failures=%d until=%d", status.Running, status.ErrorCode, status.FailureCount, status.BackoffUntilMS)
	}
	// After the second backoff expires, a detector input refusal replaces the
	// expired crash code without counting another failure or starting a delay.
	clock.Advance(60 * time.Second)
	requireFixed(t, find("refuse"), privacy.CodePayloadTooLarge)
	if status := kit.backend.Status(); !status.Running || status.FailureCount != 2 || status.BackoffUntilMS != 0 || status.ErrorCode != privacy.CodePayloadTooLarge {
		t.Errorf("case=guard-refusal-after-second-backoff running=%t code=%s failures=%d until=%d", status.Running, status.ErrorCode, status.FailureCount, status.BackoffUntilMS)
	}
}

func guardFailures(backend *GuardBackend) int {
	backend.mu.Lock()
	defer backend.mu.Unlock()
	return backend.fails
}

func backendFails(backend *Backend) int {
	backend.mu.Lock()
	defer backend.mu.Unlock()
	return backend.fails
}

// A detector that failed and is inside its crash backoff is invisible today:
// the status says running=true and error_code is empty because the model is
// still parsed and the installer has no failure. The status must carry the
// last fixed failure code, how many consecutive failures there were, and when
// the next attempt is allowed.
func TestGuardBackendStatusReportsBackoff(t *testing.T) {
	f := newGuardFixture(t)
	installer := newGuardTestInstaller(t, f, InstallDeps{})
	startGuardAndWait(t, installer)
	backend, err := newGuardBackend(context.Background(), f.state, GuardDeps{}, f.manifest,
		func(context.Context, *guardCredential, *guardInstaller) (guardDetector, error) {
			return nil, codeError(CodeHelperFailed)
		})
	if err != nil {
		t.Fatalf("case=guard-backend-open-failed code=%s", errorCode(err))
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = backend.Close(ctx)
	})
	fixed := time.Unix(1_700_000_000, 0).UTC()
	backend.now = func() time.Time { return fixed }

	if _, err := backend.Find(context.Background(), []string{"hello"}, privacy.RequestPriority, backend.ArtifactIdentity()); findCode(err) != privacy.CodeConfigurationUnavailable {
		t.Fatalf("case=guard-backoff-find code=%s", findCode(err))
	}
	status := backend.Status()
	if status.ErrorCode != CodeHelperFailed || status.FailureCount != 1 {
		t.Fatalf("case=guard-backoff-status code=%s failures=%d", status.ErrorCode, status.FailureCount)
	}
	wantUntil := fixed.Add(backoffAfter(1)).UnixMilli()
	if status.BackoffUntilMS != wantUntil {
		t.Fatalf("case=guard-backoff-until got=%d want=%d", status.BackoffUntilMS, wantUntil)
	}
	// The document projection of the same status must never carry text: only the
	// fixed code, a count and a deadline.
	raw, marshalErr := json.Marshal(status)
	if marshalErr != nil {
		t.Fatalf("case=marshal-status-failed")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("case=unmarshal-status-failed")
	}
	for _, name := range []string{"failure_count", "backoff_until_ms"} {
		if _, ok := fields[name]; !ok {
			t.Fatalf("case=status-wire-field-missing name=%s", name)
		}
	}

	// After the backoff, the failure is remembered but the deadline has passed.
	backend.now = func() time.Time { return fixed.Add(backoffAfter(1)) }
	expired := backend.Status()
	if expired.FailureCount != 1 || expired.BackoffUntilMS != 0 || expired.ErrorCode != CodeHelperFailed {
		t.Fatalf("case=guard-backoff-expired failures=%d until=%d code=%s", expired.FailureCount, expired.BackoffUntilMS, expired.ErrorCode)
	}

	// A successful detection after the delay clears the failure and deadline.
	backend.now = func() time.Time { return fixed.Add(backoffAfter(1)) }
	backend.load = func(context.Context, *guardCredential, *guardInstaller) (guardDetector, error) {
		return &fakeGuardDetector{}, nil
	}
	if _, err := backend.Find(context.Background(), []string{"hello"}, privacy.RequestPriority, backend.ArtifactIdentity()); err != nil {
		t.Fatalf("case=guard-backoff-recovered code=%s", findCode(err))
	}
	if healed := backend.Status(); healed.ErrorCode != "" || healed.FailureCount != 0 || healed.BackoffUntilMS != 0 {
		t.Fatalf("case=guard-backoff-cleared code=%s failures=%d until=%d", healed.ErrorCode, healed.FailureCount, healed.BackoffUntilMS)
	}
}

// A detector failure recorded by the pf-serve backend is reported the same way,
// so the privacy page shows why detection is being refused for either model.
func TestBackendStatusReportsBackoff(t *testing.T) {
	fixture := newBackendFixture(t, "gpuonlyloadfail")
	backend := fixture.open(t, false)
	defer fixture.close(t)
	outcome := startFind(backend, context.Background(), []string{"hi Alice"}, privacy.RequestPriority, backend.ArtifactIdentity())
	waitStarts(t, fixture.recorder, 1)
	if !fixture.loads.latest().fire() {
		t.Fatal("case=fake-load-timer-already-fired")
	}
	requireFixed(t, waitFind(t, outcome).err, privacy.CodeConfigurationUnavailable)
	status := backend.Status()
	if status.ErrorCode != CodeHelperFailed || status.FailureCount != 1 {
		t.Fatalf("case=backend-backoff-status code=%s failures=%d", status.ErrorCode, status.FailureCount)
	}
	if want := fixture.clock.Now().Add(backoffAfter(1)).UnixMilli(); status.BackoffUntilMS != want {
		t.Fatalf("case=backend-backoff-until got=%d want=%d", status.BackoffUntilMS, want)
	}
}
