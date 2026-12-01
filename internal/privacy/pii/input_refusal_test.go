package pii

import (
	"context"
	"testing"
	"time"

	"sluice/internal/privacy"
)

func TestBackendRefusalReplacesExpiredCrashCode(t *testing.T) {
	fixture := newBackendFixture(t, "refuseonce")
	deadline := fixture.clock.Now().Add(30 * time.Second)
	fixture.factory.inner = func(ctx context.Context, artifacts *VerifiedArtifacts, cpu bool, deps ProcessDeps) (*Helper, error) {
		if fixture.clock.Now().Before(deadline) {
			return nil, codeError(CodeHelperFailed)
		}
		return StartHelper(ctx, artifacts, cpu, deps)
	}
	backend := fixture.open(t, false)
	defer fixture.close(t)
	find := func() error {
		return waitFind(t, startFind(backend, context.Background(), []string{"hi Alice"}, privacy.RequestPriority, backend.ArtifactIdentity())).err
	}
	requireFixed(t, find(), privacy.CodeConfigurationUnavailable)
	if status := backend.Status(); status.FailureCount != 1 || status.BackoffUntilMS != deadline.UnixMilli() || status.ErrorCode != CodeHelperFailed {
		t.Fatalf("case=first-crash code=%s failures=%d until=%d", status.ErrorCode, status.FailureCount, status.BackoffUntilMS)
	}
	fixture.clock.Advance(30 * time.Second)
	requireFixed(t, find(), privacy.CodePayloadTooLarge)
	if status := backend.Status(); !status.Running || status.FailureCount != 1 || status.BackoffUntilMS != 0 || status.ErrorCode != privacy.CodePayloadTooLarge {
		t.Fatalf("case=refusal-after-backoff running=%t code=%s failures=%d until=%d", status.Running, status.ErrorCode, status.FailureCount, status.BackoffUntilMS)
	}
	if err := find(); err != nil {
		t.Fatalf("case=next-request-refused code=%s", findCode(err))
	}
	if status := backend.Status(); status.FailureCount != 0 || status.BackoffUntilMS != 0 || status.ErrorCode != "" {
		t.Fatalf("case=refusal-not-cleared code=%s failures=%d until=%d", status.ErrorCode, status.FailureCount, status.BackoffUntilMS)
	}
}

// A batch the helper answers with the separate explicit request-local refusal
// frame (status 2) is the request's own failure. It must fail that one request
// with the fixed 413 without killing the helper or entering the crash backoff,
// which would refuse every other request for up to ten minutes. The fixed code
// is still recorded in status, without a crash count or a retry deadline.
func TestBackendInputRefusalFailsOnlyThatRequest(t *testing.T) {
	fixture := newBackendFixture(t, "refuseonce")
	backend := fixture.open(t, false)
	defer fixture.close(t)
	identity := backend.ArtifactIdentity()

	refused := waitFind(t, startFind(backend, context.Background(), []string{"hi Alice"}, privacy.RequestPriority, identity))
	requireFixed(t, refused.err, privacy.CodePayloadTooLarge)
	if len(refused.result.Matches) != 0 {
		t.Fatalf("case=refusal-returned-matches matches=%d", len(refused.result.Matches))
	}
	if fails := backendFails(backend); fails != 0 {
		t.Fatalf("case=refusal-backed-off fails=%d", fails)
	}
	if got := int(fixture.recorder.starts.Load()); got != 1 {
		t.Fatalf("case=refusal-restarted starts=%d", got)
	}
	status := backend.Status()
	if !status.Running || status.ErrorCode != privacy.CodePayloadTooLarge || status.FailureCount != 0 || status.BackoffUntilMS != 0 {
		t.Fatalf("case=refusal-status running=%t code=%s failures=%d until=%d", status.Running, status.ErrorCode, status.FailureCount, status.BackoffUntilMS)
	}

	// The same helper answers the next request at once.
	next := waitFind(t, startFind(backend, context.Background(), []string{"hi Alice"}, privacy.RequestPriority, identity))
	if next.err != nil {
		t.Fatalf("case=refusal-next-find code=%s", findCode(next.err))
	}
	if len(next.result.Matches) != 1 || len(next.result.Matches[0]) != 1 {
		t.Fatalf("case=refusal-next-matches spans=%d", countSpans(next.result.Matches))
	}
	if got := int(fixture.recorder.starts.Load()); got != 1 {
		t.Fatalf("case=refusal-next-restarted starts=%d", got)
	}
	if status := backend.Status(); status.ErrorCode != "" || status.FailureCount != 0 || status.BackoffUntilMS != 0 {
		t.Fatalf("case=refusal-cleared code=%s failures=%d until=%d", status.ErrorCode, status.FailureCount, status.BackoffUntilMS)
	}
}

// A helper that refuses every batch with the explicit frame still never backs
// off: each refusal is that request's own failure, so the next request is tried
// again instead of waiting out a crash delay.
func TestBackendRepeatedRefusalsNeverBackOff(t *testing.T) {
	fixture := newBackendFixture(t, "refusealways")
	backend := fixture.open(t, false)
	defer fixture.close(t)
	identity := backend.ArtifactIdentity()
	for attempt := 0; attempt < 3; attempt++ {
		outcome := waitFind(t, startFind(backend, context.Background(), []string{"hi Alice"}, privacy.RequestPriority, identity))
		requireFixed(t, outcome.err, privacy.CodePayloadTooLarge)
	}
	if fails := backendFails(backend); fails != 0 {
		t.Fatalf("case=refusal-loop-backed-off fails=%d", fails)
	}
	if status := backend.Status(); status.FailureCount != 0 || status.BackoffUntilMS != 0 || status.ErrorCode != privacy.CodePayloadTooLarge {
		t.Fatalf("case=refusal-loop-status failures=%d until=%d code=%s", status.FailureCount, status.BackoffUntilMS, status.ErrorCode)
	}
	if got := int(fixture.recorder.starts.Load()); got != 1 {
		t.Fatalf("case=refusal-loop-restarted starts=%d", got)
	}
}

// The pinned pf-serve reports every pf_classify failure as status 1, and its
// context error is sticky: once set, that context cannot answer again. Status 1
// is therefore ambiguous, not a proven request-local refusal, and keeps the
// legacy helper-failure path: the process is removed and the crash backoff
// applies. Treating it as request-local would keep a poisoned helper installed
// and answer every later request with a 413.
func TestBackendLegacyErrorFrameStillBacksOff(t *testing.T) {
	fixture := newBackendFixture(t, "errorframe")
	backend := fixture.open(t, false)
	defer fixture.close(t)
	identity := backend.ArtifactIdentity()

	outcome := waitFind(t, startFind(backend, context.Background(), []string{"hi Alice"}, privacy.RequestPriority, identity))
	requireFixed(t, outcome.err, privacy.CodeConfigurationUnavailable)
	if len(outcome.result.Matches) != 0 {
		t.Fatalf("case=legacy-error-returned-matches matches=%d", len(outcome.result.Matches))
	}
	if fails := backendFails(backend); fails != 1 {
		t.Fatalf("case=legacy-error-not-backed-off fails=%d", fails)
	}
	status := backend.Status()
	if status.FailureCount != 1 || status.BackoffUntilMS == 0 || status.ErrorCode != CodeHelperFailed {
		t.Fatalf("case=legacy-error-status failures=%d until=%d code=%s", status.FailureCount, status.BackoffUntilMS, status.ErrorCode)
	}
}

// A crash is still a crash: the process dies, so the crash backoff remains and
// the status reports its deadline.
func TestBackendCrashStillBacksOff(t *testing.T) {
	fixture := newBackendFixture(t, "crash")
	backend := fixture.open(t, false)
	defer fixture.close(t)
	identity := backend.ArtifactIdentity()
	outcome := waitFind(t, startFind(backend, context.Background(), []string{"hi Alice"}, privacy.RequestPriority, identity))
	requireFixed(t, outcome.err, privacy.CodeConfigurationUnavailable)
	if fails := backendFails(backend); fails != 1 {
		t.Fatalf("case=crash-not-backed-off fails=%d", fails)
	}
	status := backend.Status()
	if status.FailureCount != 1 || status.BackoffUntilMS == 0 || status.ErrorCode != CodeHelperFailed {
		t.Fatalf("case=crash-status failures=%d until=%d code=%s", status.FailureCount, status.BackoffUntilMS, status.ErrorCode)
	}
}

// A missing or unverified asset set is installer state, not a model crash. A
// request that found no artifacts must not start the 30-second (and growing)
// crash backoff: once the install completes, the very next request has to load
// and answer instead of waiting out that delay.
func TestBackendMissingAssetsDoNotBackOff(t *testing.T) {
	fixture := newBackendFixture(t, "ok")
	if err := fixture.installer.Remove(context.Background()); err != nil {
		t.Fatalf("case=missing-assets-remove-failed")
	}
	backend := fixture.open(t, false)
	defer fixture.close(t)
	identity := backend.ArtifactIdentity()

	outcome := waitFind(t, startFind(backend, context.Background(), []string{"hi Alice"}, privacy.RequestPriority, identity))
	requireFixed(t, outcome.err, privacy.CodeConfigurationUnavailable)
	if fails := backendFails(backend); fails != 0 {
		t.Fatalf("case=missing-assets-backed-off fails=%d", fails)
	}
	if status := backend.Status(); status.FailureCount != 0 || status.BackoffUntilMS != 0 {
		t.Fatalf("case=missing-assets-status failures=%d until=%d", status.FailureCount, status.BackoffUntilMS)
	}

	startAndWait(t, fixture.installer)
	if !backend.Status().Installed {
		t.Fatalf("case=missing-assets-install-not-complete code=%s", backend.Status().ErrorCode)
	}
	if _, err := backend.Find(context.Background(), []string{"hi Alice"}, privacy.RequestPriority, identity); err != nil {
		t.Fatalf("case=missing-assets-next-find code=%s", findCode(err))
	}
	if fails := backendFails(backend); fails != 0 {
		t.Fatalf("case=missing-assets-next-fails fails=%d", fails)
	}
}
