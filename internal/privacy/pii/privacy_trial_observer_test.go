package pii

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"sluice/internal/privacy"
)

func TestPrivacyTrialEntryRejectsAmbientAndSubstitution(t *testing.T) {
	for _, root := range []string{"", ".", "/", os.Getenv("HOME")} {
		if _, err := trialRoot(root); err == nil {
			t.Fatal("case=ambient-root-accepted")
		}
	}
	root := t.TempDir()
	link := filepath.Join(root, "link")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal("case=link-fixture")
	}
	if _, err := trialRoot(link); err == nil {
		t.Fatal("case=symlink-root-accepted")
	}
}

type trialSink struct {
	limit int
	fail  bool
}

func (s trialSink) Write(p []byte) (int, error) {
	n := len(p)
	if s.limit > 0 && n > s.limit {
		n = s.limit
	}
	if s.fail {
		return n, io.ErrClosedPipe
	}
	return n, nil
}
func (trialSink) Close() error { return nil }

type trialFailingPipe struct{ io.WriteCloser }

func (w trialFailingPipe) Write(p []byte) (int, error) {
	n, _ := w.WriteCloser.Write(p[:min(len(p), 5)])
	return n, io.ErrClosedPipe
}

func TestPrivacyTrialBackendFailedWriteIsNotCompleted(t *testing.T) {
	f := newBackendFixture(t, "ok")
	var counters []*trialFrames
	f.factory.inner = func(ctx context.Context, a *VerifiedArtifacts, cpu bool, deps ProcessDeps) (*Helper, error) {
		h, err := StartHelper(ctx, a, cpu, deps)
		if err == nil {
			w := newTrialFrames(trialFailingPipe{h.stdin})
			h.stdin = w
			counters = append(counters, w)
		}
		return h, err
	}
	b := f.open(t, false)
	defer f.close(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	result, err := b.Find(ctx, []string{"synthetic partial write"}, privacy.RequestPriority, b.ArtifactIdentity())
	if err == nil || len(result.Matches) != 0 {
		t.Fatal("case=partial-write-completed")
	}
	f.close(t) // worker join publishes the factory observations to this goroutine.
	if len(counters) == 0 {
		t.Fatal("case=failed-write-not-observed")
	}
	for _, w := range counters {
		frames, texts, valid := w.counts()
		if frames != 0 || texts != 0 || valid {
			t.Fatal("case=partial-frame-counted")
		}
	}
}

func TestPrivacyTrialAcceptedFrames(t *testing.T) {
	for _, width := range []int{1, 3, 4, 7, 64} {
		w := newTrialFrames(trialSink{limit: width})
		for _, texts := range [][]string{{"synthetic-one", "synthetic-two"}, {""}, {"synthetic-three"}} {
			if err := writeBatch(w, texts); err != nil {
				t.Fatal("case=frame-write")
			}
		}
		b, n, valid := w.counts()
		if b != 3 || n != 4 || !valid {
			t.Fatal("case=accepted-count")
		}
	}
	w := newTrialFrames(trialSink{limit: 5, fail: true})
	if !errors.Is(writeBatch(w, []string{"synthetic"}), io.ErrClosedPipe) {
		t.Fatal("case=write-error")
	}
	b, n, _ := w.counts()
	if b != 0 || n != 0 {
		t.Fatal("case=partial-is-not-frame")
	}
	// No payload storage is needed even when a text is split across many writes.
}

func TestPrivacyTrialBackendSubmissionCounts(t *testing.T) {
	f := newBackendFixture(t, "gate")
	var mu sync.Mutex
	var observed *trialFrames
	f.factory.inner = func(ctx context.Context, a *VerifiedArtifacts, cpu bool, deps ProcessDeps) (*Helper, error) {
		h, err := StartHelper(ctx, a, cpu, deps)
		if err == nil {
			mu.Lock()
			observed = newTrialFrames(h.stdin)
			h.stdin = observed
			mu.Unlock()
		}
		return h, err
	}
	f.keys.set([]byte("synthetic-trial-cache-key"))
	b := f.open(t, true)
	defer f.close(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	text := []string{"synthetic trial repeated history"}
	first := make(chan error, 1)
	go func() { _, err := b.Find(ctx, text, privacy.RequestPriority, b.ArtifactIdentity()); first <- err }()
	f.waitBatches(t, 1)
	queued, stopQueued := context.WithCancel(ctx)
	second := make(chan error, 1)
	go func() {
		_, err := b.Find(queued, []string{"synthetic canceled queue"}, privacy.RequestPriority, b.ArtifactIdentity())
		second <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	for b.Status().Waiting == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if b.Status().Waiting != 1 {
		t.Fatal("case=queue-not-admitted")
	}
	stopQueued()
	if <-second == nil {
		t.Fatal("case=queued-cancel")
	}
	// A second identical request waits for the first, then rechecks the real cache.
	coalesced := make(chan error, 1)
	go func() { _, err := b.Find(ctx, text, privacy.RequestPriority, b.ArtifactIdentity()); coalesced <- err }()
	f.releaseGate(t)
	if <-first != nil || <-coalesced != nil {
		t.Fatal("case=completed-find")
	}
	if _, err := b.Find(ctx, text, privacy.RequestPriority, b.ArtifactIdentity()); err != nil {
		t.Fatal("case=warm-find")
	}
	mu.Lock()
	w := observed
	mu.Unlock()
	if w == nil {
		t.Fatal("case=observer-missing")
	}
	frames, texts, valid := w.counts()
	if frames != 1 || texts != 1 || !valid {
		t.Fatal("case=cache-coalescing-or-cancel-submitted")
	}
	f.close(t)
	for _, call := range f.factory.snapshot() {
		select {
		case <-call.helper.waitDone:
		default:
			t.Fatal("case=wait-not-joined")
		}
		select {
		case <-call.helper.stderrDone:
		default:
			t.Fatal("case=stderr-not-joined")
		}
	}
	select {
	case <-b.workerDone:
	default:
		t.Fatal("case=worker-not-joined")
	}
	select {
	case <-b.cache.done:
	default:
		t.Fatal("case=cache-not-joined")
	}
}
