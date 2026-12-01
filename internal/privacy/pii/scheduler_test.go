package pii

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"sluice/internal/privacy"
)

// The scheduler tests drive the real Backend worker over a compiled synthetic
// helper. Mode gate makes the helper hold every batch until this test releases
// it, so queue order and queue wait are observed by state instead of a sleep.

func TestPIISchedulerPriorityAndCancel(t *testing.T) {
	t.Run("real requests wait in order however many queue, and only a preview is refused", func(t *testing.T) {
		// Queue length never refuses a real request. The incident bound was
		// eight and a later stopgap was a hundred, so this waits for more.
		const waiting = 150
		fixture := newBackendFixture(t, "gate")
		backend := fixture.open(t, false)
		defer fixture.close(t)
		identity := backend.ArtifactIdentity()

		active := startFind(backend, context.Background(), []string{"active Alice"}, privacy.RequestPriority, identity)
		fixture.waitBatches(t, 1)

		// Each text has its own length, so the batch log shows the run order.
		queued := make([]<-chan findOutcome, 0, waiting)
		for index := 0; index < waiting; index++ {
			queued = append(queued, startFind(backend, context.Background(), []string{strings.Repeat("q", index+1)}, privacy.RequestPriority, identity))
			waitWaiting(t, backend, index+1)
		}

		// A canceled waiter and one past its deadline both leave at once.
		ctx, cancel := context.WithCancel(context.Background())
		canceled := startFind(backend, ctx, []string{"canceled waiter"}, privacy.RequestPriority, identity)
		waitWaiting(t, backend, waiting+1)
		cancel()
		if got := findCode(waitFind(t, canceled).err); got != privacy.CodeCanceled {
			t.Fatalf("case=waiter-cancel-code code_len=%d", len(got))
		}
		waitWaiting(t, backend, waiting)
		deadlineCtx, deadlineCancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer deadlineCancel()
		expired := startFind(backend, deadlineCtx, []string{"deadline waiter"}, privacy.RequestPriority, identity)
		if got := findCode(waitFind(t, expired).err); got != privacy.CodeTimeout {
			t.Fatalf("case=waiter-deadline-code code_len=%d", len(got))
		}
		waitWaiting(t, backend, waiting)

		previewCtx, previewCancel := context.WithCancel(context.Background())
		preview := startFind(backend, previewCtx, []string{"preview"}, privacy.PreviewPriority, identity)
		waitWaiting(t, backend, waiting+1)
		second := waitFind(t, startFind(backend, context.Background(), []string{"preview two"}, privacy.PreviewPriority, identity))
		if got := findCode(second.err); got != privacy.CodeConfigurationUnavailable {
			t.Fatalf("case=preview-full-code code_len=%d", len(got))
		}
		if second.result.Wait != 0 {
			t.Fatalf("case=preview-full-wait wait_ns=%d", int64(second.result.Wait))
		}
		previewCancel()
		if got := findCode(waitFind(t, preview).err); got != privacy.CodeCanceled {
			t.Fatalf("case=preview-cancel-code code_len=%d", len(got))
		}
		waitWaiting(t, backend, waiting)

		fixture.releaseGate(t)
		if result := waitFind(t, active); result.err != nil {
			t.Fatalf("case=active-batch-failed")
		}
		for index, outcome := range queued {
			got := waitFind(t, outcome)
			if got.err != nil {
				t.Fatalf("case=queued-request-failed index=%d code_len=%d", index, len(findCode(got.err)))
			}
		}
		records := fixture.waitBatches(t, waiting+1)
		for index := 0; index < waiting; index++ {
			if records[index+1].bytes != index+1 {
				t.Fatalf("case=queue-order index=%d bytes=%d", index, records[index+1].bytes)
			}
		}
		waitWaiting(t, backend, 0)
	})

	t.Run("a waiting request runs before an earlier waiting preview", func(t *testing.T) {
		fixture := newBackendFixture(t, "gate")
		backend := fixture.open(t, false)
		defer fixture.close(t)
		identity := backend.ArtifactIdentity()

		previewText := strings.Repeat("p", 7)
		requestText := strings.Repeat("r", 11)
		active := startFind(backend, context.Background(), []string{"active"}, privacy.RequestPriority, identity)
		fixture.waitBatches(t, 1)
		preview := startFind(backend, context.Background(), []string{previewText}, privacy.PreviewPriority, identity)
		waitWaiting(t, backend, 1)
		request := startFind(backend, context.Background(), []string{requestText}, privacy.RequestPriority, identity)
		waitWaiting(t, backend, 2)

		fixture.releaseGate(t)
		records := fixture.waitBatches(t, 3)
		if records[1].bytes != len(requestText) {
			t.Fatalf("case=preview-overtook-request bytes=%d", records[1].bytes)
		}
		if records[2].bytes != len(previewText) {
			t.Fatalf("case=preview-order bytes=%d", records[2].bytes)
		}
		if got := waitFind(t, active); got.err != nil {
			t.Fatalf("case=active-failed")
		}
		if got := waitFind(t, request); got.err != nil {
			t.Fatalf("case=request-failed")
		}
		if got := waitFind(t, preview); got.err != nil {
			t.Fatalf("case=preview-failed")
		}
		if got := backend.Status().Waiting; got != 0 {
			t.Fatalf("case=waiting-after-run got=%d", got)
		}
	})

	t.Run("a canceled queued job reports its exact wait and frees its slot", func(t *testing.T) {
		fixture := newBackendFixture(t, "gate")
		backend := fixture.open(t, false)
		defer fixture.close(t)
		identity := backend.ArtifactIdentity()

		_ = startFind(backend, context.Background(), []string{"active"}, privacy.RequestPriority, identity)
		fixture.waitBatches(t, 1)

		ctx, cancel := context.WithCancel(context.Background())
		queued := startFind(backend, ctx, []string{"queued"}, privacy.RequestPriority, identity)
		waitWaiting(t, backend, 1)
		fixture.clock.Advance(3 * time.Second)
		cancel()
		outcome := waitFind(t, queued)
		if got := findCode(outcome.err); got != privacy.CodeCanceled {
			t.Fatalf("case=queued-cancel-code code_len=%d", len(got))
		}
		if outcome.result.Wait != 3*time.Second {
			t.Fatalf("case=queued-cancel-wait wait_ns=%d want_ns=%d", int64(outcome.result.Wait), int64(3*time.Second))
		}
		if got := backend.Status().Waiting; got != 0 {
			t.Fatalf("case=queued-cancel-waiting got=%d", got)
		}

		// The claim time, not the completion time, is the measured wait.
		claimed := startFind(backend, context.Background(), []string{"claimed"}, privacy.RequestPriority, identity)
		waitWaiting(t, backend, 1)
		fixture.clock.Advance(2 * time.Second)
		fixture.releaseGate(t)
		outcome = waitFind(t, claimed)
		if outcome.err != nil {
			t.Fatalf("case=claimed-failed")
		}
		if outcome.result.Wait != 2*time.Second {
			t.Fatalf("case=claimed-wait wait_ns=%d want_ns=%d", int64(outcome.result.Wait), int64(2*time.Second))
		}
	})

	t.Run("an identity mismatch fails before any inference", func(t *testing.T) {
		fixture := newBackendFixture(t, "ok")
		backend := fixture.open(t, false)
		defer fixture.close(t)
		before := fixture.batchCount(t)
		wrong := backend.ArtifactIdentity()
		wrong.ModelSHA256 = strings.Repeat("0", 64)
		outcome := waitFind(t, startFind(backend, context.Background(), []string{"hi Alice"}, privacy.RequestPriority, wrong))
		if got := findCode(outcome.err); got != privacy.CodeConfigurationUnavailable {
			t.Fatalf("case=identity-mismatch-code code_len=%d", len(got))
		}
		if outcome.result.Wait != 0 {
			t.Fatalf("case=identity-mismatch-wait wait_ns=%d", int64(outcome.result.Wait))
		}
		if outcome.result.ModelArtifact != wrong {
			t.Fatal("case=identity-mismatch-artifact-changed")
		}
		if got := fixture.batchCount(t); got != before {
			t.Fatalf("case=identity-mismatch-inference count=%d", got)
		}
		if got := int(fixture.recorder.starts.Load()); got != 0 {
			t.Fatalf("case=identity-mismatch-start-count count=%d", got)
		}
		if got := backend.Status().Waiting; got != 0 {
			t.Fatalf("case=identity-mismatch-queued count=%d", got)
		}
	})

	t.Run("a canceled in-flight batch returns at once and the worker keeps one bounded helper", func(t *testing.T) {
		fixture := newBackendFixture(t, "gate")
		fixture.keys.set([]byte(strings.Repeat("g", 32)))
		backend := fixture.open(t, true)
		defer fixture.close(t)
		identity := backend.ArtifactIdentity()

		ctx, cancel := context.WithCancel(context.Background())
		running := startFind(backend, ctx, []string{"hi Alice"}, privacy.RequestPriority, identity)
		fixture.waitBatches(t, 1)
		if got := backend.Status().Waiting; got != 0 {
			t.Fatalf("case=in-flight-waiting got=%d", got)
		}
		cancel()
		started := time.Now()
		outcome := waitFind(t, running)
		if got := findCode(outcome.err); got != privacy.CodeCanceled {
			t.Fatalf("case=in-flight-cancel-code code_len=%d", len(got))
		}
		if elapsed := time.Since(started); elapsed > 5*time.Second {
			t.Fatalf("case=in-flight-cancel-blocked seconds=%d", int(elapsed/time.Second))
		}
		// The batch the helper already holds is finished, not thrown away: the
		// release lets it answer, and its non-original result is cached.
		fixture.releaseGate(t)
		waitJobIdle(t, backend)
		if got := int(fixture.recorder.starts.Load()); got != 1 {
			t.Fatalf("case=in-flight-restarted count=%d want=1", got)
		}
		// The same text now hits the cache and starts nothing.
		if _, err := backend.Find(context.Background(), []string{"hi Alice"}, privacy.RequestPriority, identity); err != nil {
			t.Fatalf("case=in-flight-cache-failed")
		}
		if got := int(fixture.recorder.starts.Load()); got != 1 {
			t.Fatalf("case=in-flight-cache-hit-restarted count=%d want=1", got)
		}
		// A new text still reuses the one helper.
		next := startFind(backend, context.Background(), []string{"mail bob@example.com"}, privacy.RequestPriority, identity)
		if got := waitFind(t, next); got.err != nil {
			t.Fatalf("case=worker-reuse-failed")
		}
		if got := int(fixture.recorder.starts.Load()); got != 1 {
			t.Fatalf("case=worker-restart-count count=%d want=1", got)
		}
	})

	t.Run("a nil context and invalid texts are refused without a queue slot", func(t *testing.T) {
		fixture := newBackendFixture(t, "ok")
		backend := fixture.open(t, false)
		defer fixture.close(t)
		identity := backend.ArtifactIdentity()
		if _, err := backend.Find(nil, []string{"hi Alice"}, privacy.RequestPriority, identity); err == nil {
			t.Fatal("case=nil-context-accepted")
		}
		if _, err := backend.Find(context.Background(), []string{string([]byte{0xff})}, privacy.RequestPriority, identity); err == nil {
			t.Fatal("case=invalid-utf8-accepted")
		}
		if _, err := backend.Find(context.Background(), []string{"hi Alice"}, privacy.Priority(7), identity); err == nil {
			t.Fatal("case=unknown-priority-accepted")
		}
		if got := backend.Status().Waiting; got != 0 {
			t.Fatalf("case=invalid-request-queued count=%d", got)
		}
	})
}

// findCode extracts a fixed code from either the Backend's parent wire error or
// a helper-layer error. A Backend must never return an error that carries helper
// text, a path or a wrapped OS error.
func findCode(err error) string {
	if err == nil {
		return ""
	}
	var wire *privacy.Error
	if errors.As(err, &wire) && wire != nil {
		return wire.Code
	}
	var layer *Error
	if errors.As(err, &layer) && layer != nil {
		return layer.Code
	}
	return ""
}

// requireFixed asserts the exact fixed parent code, and that the error carries
// nothing else.
func requireFixed(t *testing.T, err error, code string) {
	t.Helper()
	if err == nil {
		t.Fatalf("case=error-missing want_len=%d", len(code))
	}
	if got := findCode(err); got != code {
		t.Fatalf("case=error-code-mismatch want_len=%d got_len=%d", len(code), len(got))
	}
}
