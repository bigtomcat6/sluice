package journal

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/privacy"
)

// blockingCompression returns a deterministic packer seam: the first call
// reports that it is running and then waits for release, so a test can hold the
// single packer while exercising delivery, Finish order and removal paths.
func blockingCompression() (compress func([]byte) []byte, entered <-chan struct{}, release func()) {
	enteredCh := make(chan struct{})
	releaseCh := make(chan struct{})
	var once sync.Once
	compress = func(raw []byte) []byte {
		once.Do(func() { close(enteredCh) })
		<-releaseCh
		return compressBody(raw)
	}
	return compress, enteredCh, func() { close(releaseCh) }
}

func finishTicket(t *testing.T, j *Journal, p *pipeline, meta privacy.RequestMeta, body string, at time.Time) *Ticket {
	t.Helper()
	ticket := j.Begin(meta, p.policy)
	prep := p.prepareMasked(t, meta, body)
	ticket.Prepared(prep)
	ticket.Dispatched()
	prep.Close()
	return ticket
}

// TestJournalClientResponseCompletesWhilePackerHeld is the socket regression:
// the handler writes a chunked response and finishes the journal ticket after
// the write. The client must be able to read the complete response while the
// packer is deliberately held; the old synchronous compression in Finish would
// have delayed the handler's return and the final chunk.
func TestJournalClientResponseCompletesWhilePackerHeld(t *testing.T) {
	now := time.Date(2026, 11, 26, 13, 0, 0, 0, time.UTC)
	compress, entered, release := blockingCompression()
	released := false
	j, _ := openTestJournal(t, Options{
		Now:          testClock(now),
		DetailBytes:  4 << 20,
		MaxBodyBytes: 1 << 20,
		Bodies:       8,
		Snips:        32,
		compress:     compress,
	})
	p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
	meta := testMeta()
	meta.RequestID = "req-socket-complete"
	ticket := finishTicket(t, j, p, meta, chatBody(hexBody(64<<10)+" "+sentinelWord), now)

	const response = `{"result":"synthetic-complete"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(response))
		// This is the app's post-write finish callback. It must not wait for
		// compression to complete before the handler returns.
		ticket.Finish(Outcome{FinishedAt: now, DispatchAttempted: true, DownstreamStatus: statusPtr(200)})
	}))
	defer func() {
		if !released {
			release()
		}
		srv.Close()
	}()

	type result struct {
		body []byte
		err  error
	}
	done := make(chan result, 1)
	go func() {
		resp, err := http.Get(srv.URL)
		if err != nil {
			done <- result{err: err}
			return
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		done <- result{body: body, err: err}
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("case=packer-not-entered")
	}
	select {
	case got := <-done:
		if got.err != nil {
			t.Fatalf("case=client-response-failed err=%v", got.err)
		}
		if string(got.body) != response {
			t.Fatalf("case=client-response-differs len=%d", len(got.body))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("case=client-response-blocked-by-packer")
	}
	release()
	released = true
	waitPacker(t, j)
	closeTestJournal(t, j)
}

// TestJournalClientResetWhilePackerHeld proves a client reset does not leave
// the handler's Finish blocked behind compression. The handler flushes SSE-style
// headers, then finishes; the client cancels while the packer is held.
func TestJournalClientResetWhilePackerHeld(t *testing.T) {
	now := time.Date(2026, 11, 26, 13, 15, 0, 0, time.UTC)
	compress, _, release := blockingCompression()
	released := false
	j, _ := openTestJournal(t, Options{
		Now:          testClock(now),
		DetailBytes:  4 << 20,
		MaxBodyBytes: 1 << 20,
		Bodies:       8,
		Snips:        32,
		compress:     compress,
	})
	p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
	meta := testMeta()
	meta.RequestID = "req-socket-reset"
	ticket := finishTicket(t, j, p, meta, chatBody(hexBody(64<<10)+" "+sentinelWord), now)
	started := make(chan struct{})
	handlerDone := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		close(started)
		ticket.Finish(Outcome{FinishedAt: now, DispatchAttempted: true, DownstreamStatus: statusPtr(200)})
		close(handlerDone)
	}))
	defer func() {
		if !released {
			release()
		}
		srv.Close()
	}()

	ctx, cancel := context.WithCancel(context.Background())
	requestDone := make(chan struct{})
	go func() {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
		if err != nil {
			close(requestDone)
			return
		}
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			_ = resp.Body.Close()
		}
		close(requestDone)
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("case=sse-handler-not-started")
	}
	cancel()
	select {
	case <-requestDone:
	case <-time.After(2 * time.Second):
		t.Fatal("case=client-reset-did-not-return")
	}
	select {
	case <-handlerDone:
	case <-time.After(2 * time.Second):
		t.Fatal("case=handler-finish-blocked-by-packer")
	}
	release()
	released = true
	waitPacker(t, j)
	closeTestJournal(t, j)
}

// TestJournalHeldFirstPackPreservesFinishOrderAndDay is the ordering regression:
// the packer holds the first large body while a second later-day Finish
// completes. Publication day/FIFO order must stay first-then-second (no false
// UTC clock gap), and the packer must compress first-then-second afterwards.
func TestJournalHeldFirstPackPreservesFinishOrderAndDay(t *testing.T) {
	now := time.Date(2026, 11, 27, 8, 0, 0, 0, time.UTC)
	day1 := now
	day2 := now.AddDate(0, 0, 1)
	entered := make(chan struct{})
	releaseCh := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseCh) }) }
	var compressMu sync.Mutex
	compressCalls := 0
	compress := func(raw []byte) []byte {
		compressMu.Lock()
		compressCalls++
		call := compressCalls
		compressMu.Unlock()
		if call == 1 {
			close(entered)
			<-releaseCh
		}
		return compressBody(raw)
	}
	released := false
	defer func() {
		if !released {
			release()
		}
	}()
	j, _ := openTestJournal(t, Options{
		Now:          testClock(now),
		DetailBytes:  4 << 20,
		MaxBodyBytes: 1 << 20,
		Bodies:       8,
		Snips:        32,
		compress:     compress,
	})
	p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
	metaFirst := testMeta()
	metaFirst.RequestID = "req-held-first"
	first := finishTicket(t, j, p, metaFirst, chatBody("AAAA-"+hexBody(32<<10)+" "+sentinelWord), day1)
	metaSecond := testMeta()
	metaSecond.RequestID = "req-held-second"
	second := finishTicket(t, j, p, metaSecond, chatBody("BBBB-"+hexBody(32<<10)+" "+sentinelWord), day2)

	firstDone := make(chan struct{})
	go func() {
		first.Finish(Outcome{FinishedAt: day1, DispatchAttempted: true})
		close(firstDone)
	}()
	<-entered
	secondDone := make(chan struct{})
	go func() {
		second.Finish(Outcome{FinishedAt: day2, DispatchAttempted: true})
		close(secondDone)
	}()
	select {
	case <-secondDone:
	case <-time.After(2 * time.Second):
		t.Fatal("case=second-finish-blocked-by-first-packing")
	}

	j.mu.Lock()
	lastDay := j.lastDay
	partial := j.partial
	order := make([]string, 0, len(j.details.order))
	for _, ref := range j.details.order {
		order = append(order, ref.id)
	}
	pending := j.details.oldestPending()
	j.mu.Unlock()
	if partial {
		t.Fatal("case=false-clock-gap")
	}
	if !lastDay.Equal(startOfDayUTC(day2)) {
		t.Fatalf("case=publication-day-order-wrong last=%s want=%s", lastDay, startOfDayUTC(day2))
	}
	if len(order) != 2 || order[0] != metaFirst.RequestID || order[1] != metaSecond.RequestID {
		t.Fatalf("case=fifo-order-wrong order=%v", order)
	}
	if pending == nil || pending.recordID != metaFirst.RequestID {
		t.Fatalf("case=packer-picked-wrong-entry pending=%v", pending)
	}
	release()
	released = true
	waitPacker(t, j)
	// Both finished records remain readable and their order is unchanged after
	// the packer transfers the reservations.
	_, _, _, _ = j.detailSnapshot()
	if _, err := j.Payload(context.Background(), metaFirst.RequestID); err != nil {
		t.Fatalf("case=first-payload-missing code=%s", codeOf(t, err))
	}
	if _, err := j.Payload(context.Background(), metaSecond.RequestID); err != nil {
		t.Fatalf("case=second-payload-missing code=%s", codeOf(t, err))
	}
	closeTestJournal(t, j)
}

// TestJournalPendingReservationBoundAndRelease covers the bounded pending
// pipeline: eviction frees queued work but cannot refund the slice an active
// packer still owns. New tickets must compete with that slice for the raw bound.
func TestJournalPendingReservationBoundAndRelease(t *testing.T) {
	now := time.Date(2026, 11, 27, 9, 0, 0, 0, time.UTC)
	compress, entered, release := blockingCompression()
	released := false
	defer func() {
		if !released {
			release()
		}
	}()
	const inflightBudget = int64(768 << 10)
	j, _ := openTestJournal(t, Options{
		Now:           testClock(now),
		DetailBytes:   4 << 20,
		InflightBytes: inflightBudget,
		MaxBodyBytes:  64 << 10,
		Bodies:        2,
		Snips:         32,
		compress:      compress,
	})
	p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
	makeTicket := func(id string) *Ticket {
		meta := testMeta()
		meta.RequestID = id
		return finishTicket(t, j, p, meta, chatBody(hexBody(24<<10)+" "+sentinelWord), now)
	}
	first := makeTicket("req-bound-0")
	activeRaw := int64(cap(first.entry.body))
	first.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})
	<-entered
	second := makeTicket("req-bound-1")
	second.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})
	third := makeTicket("req-bound-2")
	thirdCharge := third.ownedBytes
	third.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})
	fourth := makeTicket("req-bound-3")
	fourthCharge := fourth.ownedBytes
	fourth.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})

	j.mu.Lock()
	entries := len(j.details.entries)
	inflight := j.inflightBytes
	pending := j.details.oldestPending()
	j.mu.Unlock()
	if entries != 2 {
		t.Fatalf("case=pending-entry-bound entries=%d", entries)
	}
	want := activeRaw + thirdCharge + fourthCharge
	if inflight != want {
		t.Errorf("case=raw-ownership-after-eviction inflight=%d want=%d", inflight, want)
	}
	granted := j.reserveInflight(inflightBudget)
	if granted != inflightBudget-want {
		t.Errorf("case=raw-budget-reused-while-packer-held grant=%d want=%d", granted, inflightBudget-want)
	}
	j.settleInflight(granted, 0)
	if pending == nil || pending.recordID != "req-bound-2" {
		t.Fatalf("case=oldest-pending-wrong pending=%v", pending)
	}
	if _, err := j.Payload(context.Background(), "req-bound-0"); err == nil {
		t.Fatal("case=evicted-pending-payload-still-served")
	}
	release()
	released = true
	waitPacker(t, j)
	if charged := inflightBytes(t, j); charged != 0 {
		t.Fatalf("case=packer-did-not-release-reservation charged=%d", charged)
	}
	_, _, bodies, bytes := j.detailSnapshot()
	if bodies > 2 || bytes > 4<<20 {
		t.Fatalf("case=completed-bound-exceeded bodies=%d bytes=%d", bodies, bytes)
	}
	closeTestJournal(t, j)
}

// TestJournalPendingReservationReleasedByClearAndClose covers removal and
// shutdown: both discard unstarted jobs; the active raw charge survives until
// the packer returns, even after a close deadline or a new Clear generation.
func TestJournalPendingReservationReleasedByClearAndClose(t *testing.T) {
	now := time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)
	t.Run("clear", func(t *testing.T) {
		compress, entered, release := blockingCompression()
		released := false
		defer func() {
			if !released {
				release()
			}
		}()
		j, _ := openTestJournal(t, Options{
			Now:          testClock(now),
			DetailBytes:  4 << 20,
			MaxBodyBytes: 1 << 20,
			Bodies:       8,
			Snips:        32,
			compress:     compress,
		})
		p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
		meta := testMeta()
		meta.RequestID = "req-clear-pending"
		ticket := finishTicket(t, j, p, meta, chatBody(hexBody(32<<10)+" "+sentinelWord), now)
		activeRaw := int64(cap(ticket.entry.body))
		ticket.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})
		<-entered
		queuedMeta := meta
		queuedMeta.RequestID = "req-clear-queued"
		queued := finishTicket(t, j, p, queuedMeta, chatBody("queued "+sentinelWord), now)
		queued.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})
		if err := j.Clear(context.Background()); err != nil {
			t.Fatalf("case=clear-failed code=%s", codeOf(t, err))
		}
		if charged := inflightBytes(t, j); charged != activeRaw {
			t.Errorf("case=clear-raw-ownership charged=%d want=%d", charged, activeRaw)
		}
		if records, _, _, _ := j.detailSnapshot(); records != 0 {
			t.Fatalf("case=clear-left-pending records=%d", records)
		}
		fresh := finishTicket(t, j, p, meta, chatBody("new-generation "+sentinelWord), now)
		fresh.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})
		// Another owner exposes a double refund even if the ledger clamps to zero.
		probe := j.reserveInflight(1 << 20)
		release()
		released = true
		waitPacker(t, j)
		if charged := inflightBytes(t, j); charged != probe {
			t.Errorf("case=stale-packer-release charged=%d want=%d", charged, probe)
		}
		j.settleInflight(probe, 0)
		payload, err := j.Payload(context.Background(), meta.RequestID)
		if err != nil || !strings.Contains(payload.Body, "new-generation") {
			t.Fatalf("case=stale-packer-replaced-detail code=%s", codeOf(t, err))
		}
		closeTestJournal(t, j)
	})

	t.Run("close", func(t *testing.T) {
		compress, entered, release := blockingCompression()
		released := false
		defer func() {
			if !released {
				release()
			}
		}()
		j, _ := openTestJournal(t, Options{
			Now:          testClock(now),
			DetailBytes:  4 << 20,
			MaxBodyBytes: 1 << 20,
			Bodies:       8,
			Snips:        32,
			compress:     compress,
		})
		p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
		meta := testMeta()
		meta.RequestID = "req-close-pending"
		ticket := finishTicket(t, j, p, meta, chatBody(hexBody(32<<10)+" "+sentinelWord), now)
		activeRaw := int64(cap(ticket.entry.body))
		ticket.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})
		<-entered
		queuedMeta := meta
		queuedMeta.RequestID = "req-close-queued"
		queued := finishTicket(t, j, p, queuedMeta, chatBody("queued "+sentinelWord), now)
		queued.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})
		probe := j.reserveInflight(1 << 20)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		if err := j.Close(ctx); !errors.Is(err, ErrTimeout) {
			t.Fatalf("case=held-packer-close-deadline code=%s", codeOf(t, err))
		}
		if charged := inflightBytes(t, j); charged != activeRaw+probe {
			t.Errorf("case=close-raw-ownership charged=%d want=%d", charged, activeRaw+probe)
		}
		release()
		released = true
		select {
		case <-j.packerDone:
		case <-time.After(2 * time.Second):
			t.Fatal("case=close-blocked-after-packer-release")
		}
		if charged := inflightBytes(t, j); charged != probe {
			t.Errorf("case=stopped-packer-release charged=%d want=%d", charged, probe)
		}
		j.settleInflight(probe, 0)
		closeTestJournal(t, j)
	})
}

func TestJournalPackerFailureReleasesReservation(t *testing.T) {
	now := time.Date(2026, 11, 27, 10, 45, 0, 0, time.UTC)
	j, _ := openTestJournal(t, Options{
		Now:          testClock(now),
		DetailBytes:  4 << 20,
		MaxBodyBytes: 1 << 20,
		Bodies:       8,
		Snips:        32,
		compress: func([]byte) []byte {
			return nil
		},
	})
	p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
	meta := testMeta()
	meta.RequestID = "req-pack-failure"
	ticket := finishTicket(t, j, p, meta, chatBody(hexBody(16<<10)+" "+sentinelWord), now)
	ticket.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})
	waitPacker(t, j)
	if charged := inflightBytes(t, j); charged != 0 {
		t.Fatalf("case=failed-pack-reservation-retained charged=%d", charged)
	}
	record, err := j.Get(context.Background(), meta.RequestID)
	if err != nil || record.Counts.Masked == 0 {
		t.Fatalf("case=failed-pack-summary-lost code=%s", codeOf(t, err))
	}
	// The body is unavailable but the already-masked fragments remain readable.
	payload, err := j.Payload(context.Background(), meta.RequestID)
	if err != nil {
		t.Fatalf("case=failed-pack-snips-lost code=%s", codeOf(t, err))
	}
	if payload.Body != "" || len(payload.Snips) == 0 {
		t.Fatalf("case=failed-pack-payload body=%d snips=%d", len(payload.Body), len(payload.Snips))
	}
	closeTestJournal(t, j)
}

// waitObservedContext signals that a detail operation has reached its
// cancellation-aware wait, without relying on timing the goroutine.
type waitObservedContext struct {
	context.Context
	waiting chan struct{}
}

func (c waitObservedContext) Done() <-chan struct{} {
	close(c.waiting)
	return c.Context.Done()
}

func TestJournalPendingDetailWaitsForCompletedBudget(t *testing.T) {
	now := time.Date(2026, 11, 27, 10, 30, 0, 0, time.UTC)
	compress, entered, release := blockingCompression()
	released := false
	defer func() {
		if !released {
			release()
		}
	}()
	j, _ := openTestJournal(t, Options{
		Now:          testClock(now),
		DetailBytes:  2 << 10,
		MaxBodyBytes: 1 << 20,
		Bodies:       8,
		Snips:        32,
		compress: func(raw []byte) []byte {
			if bytes.Contains(raw, []byte("synthetic-pending")) {
				return compress(raw)
			}
			return compressBody(raw)
		},
	})
	p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
	meta := testMeta()
	meta.RequestID = "req-ready"
	ready := finishTicket(t, j, p, meta, chatBody("already-ready "+sentinelWord), now)
	ready.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})
	waitPacker(t, j)
	_, _, _, readyBytes := j.detailSnapshot()
	meta.RequestID = "req-readable-pending"
	ticket := finishTicket(t, j, p, meta, chatBody("synthetic-pending "+strings.Repeat("sample ", 4096)+sentinelWord), now)
	want := string(ticket.entry.body)
	if int64(len(want)) <= j.opts.detailBytes {
		t.Fatal("case=pending-fixture-fits-completed-budget-uncompressed")
	}
	ticket.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})
	<-entered
	record, err := j.Get(context.Background(), meta.RequestID)
	if err != nil || !record.PayloadAvailable || len(record.Values) == 0 {
		t.Fatalf("case=pending-not-advertised code=%s available=%t", codeOf(t, err), record.PayloadAvailable)
	}
	if _, _, _, charged := j.detailSnapshot(); charged != readyBytes || charged > j.opts.detailBytes {
		t.Errorf("case=pending-counted-as-stored charged=%d before=%d", charged, readyBytes)
	}
	j.mu.Lock()
	_, rawPublished := j.details.payloadSource(meta.RequestID)
	_, capturePublished := j.details.reveal(meta.RequestID, record.Values[0].ID)
	j.mu.Unlock()
	if rawPublished || capturePublished {
		t.Errorf("case=uncharged-detail-published payload=%t capture=%t", rawPublished, capturePublished)
	}
	type result struct {
		payload Payload
		err     error
	}
	startFetch := func(ctx context.Context) <-chan result {
		waiting := make(chan struct{})
		done := make(chan result, 1)
		go func() {
			payload, err := j.Payload(waitObservedContext{ctx, waiting}, meta.RequestID)
			done <- result{payload, err}
		}()
		select {
		case <-waiting:
		case got := <-done:
			t.Fatalf("case=payload-returned-before-budget-transfer code=%s", codeOf(t, got.err))
		case <-time.After(2 * time.Second):
			t.Fatal("case=payload-did-not-reach-wait")
		}
		return done
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	canceled := startFetch(ctx)
	cancel()
	select {
	case got := <-canceled:
		if !errors.Is(got.err, ErrCanceled) {
			t.Fatalf("case=payload-wait-cancel code=%s", codeOf(t, got.err))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("case=payload-wait-ignored-cancel")
	}
	retained := startFetch(context.Background())
	release()
	released = true
	select {
	case got := <-retained:
		if got.err != nil || got.payload.Body != want || len(got.payload.Snips) == 0 {
			t.Fatalf("case=packed-detail-differs code=%s", codeOf(t, got.err))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("case=payload-not-woken-by-packer")
	}
	if got, err := j.Reveal(context.Background(), meta.RequestID, record.Values[0].ID); err != nil || got != sentinelWord {
		t.Fatalf("case=reveal-after-packing code=%s", codeOf(t, err))
	}
	if actual, charged := storedPayload(t, j); actual > charged || charged > j.opts.detailBytes {
		t.Fatalf("case=completed-budget-exceeded actual=%d charged=%d", actual, charged)
	}
	closeTestJournal(t, j)
}
