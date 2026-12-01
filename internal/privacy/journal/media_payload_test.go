package journal

import (
	"bytes"
	"context"
	"encoding/base64"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/privacy"
	"sluice/internal/protocol"
)

// mediaJournalImage returns valid PNG bytes and a base64 encoding with no
// padding, so a test can extend the inline payload while keeping strict base64.
func mediaJournalImage() (data, marker string) {
	png := []byte{
		0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a,
		0x00, 0x00, 0x00, 0x0d, 'I', 'H', 'D', 'R',
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4,
		0x89, 0x00, 0x00, 0x00, 0x0d, 'I', 'D', 'A', 'T',
		0x78, 0xda, 0x63, 0xf8, 0xcf, 0x00, 0x00, 0x00,
		0x04, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x49,
		0x45, 0x4e, 0x44, 0xae, 0x42, 0x60, 0x82,
	}
	png = append(png, []byte("synthetic-journal-image")...)
	for len(png)%3 != 0 {
		png = append(png, 0)
	}
	data = base64.StdEncoding.EncodeToString(png)
	marker = data[len(data)-40 : len(data)-24]
	return data, marker
}

func mediaDataURL(data string) string {
	return "data:image/png;base64," + data
}

// mediaJournalBody is a valid Chat body with one ordinary text part, one data
// URL image and an opaque padding root. The padding lets the test reach exact
// byte boundaries without adding scannable text.
func mediaJournalBody(text, data string) string {
	return `{"model":"m","messages":[{"role":"user","content":[` +
		`{"type":"text","text":"` + text + `"},` +
		`{"type":"image_url","image_url":{"url":"` + mediaDataURL(data) + `"}}` +
		`]}],"client_metadata":{"pad":""}}`
}

func mediaJournalBodyAtSize(t *testing.T, size int, text, data string) string {
	t.Helper()
	body := mediaJournalBody(text, data)
	if len(body) > size {
		t.Fatalf("case=media-fixture-too-large base=%d target=%d", len(body), size)
	}
	pad := size - len(body)
	return strings.Replace(body, `"pad":""`, `"pad":"`+strings.Repeat("a", pad)+`"`, 1)
}

func assertMediaPayloadAbsent(t *testing.T, j *Journal, id string) Record {
	t.Helper()
	record, err := j.Get(context.Background(), id)
	if err != nil {
		t.Fatalf("case=media-record-missing code=%s", codeOf(t, err))
	}
	if record.PayloadAvailable {
		t.Fatal("case=media-payload-available")
	}
	if record.Counts.Masked == 0 || len(record.Values) == 0 {
		t.Fatal("case=media-text-summary-lost")
	}
	if payload, err := j.Payload(context.Background(), id); err == nil {
		t.Fatalf("case=media-payload-returned body_len=%d", len(payload.Body))
	} else if codeOf(t, err) != CodeNotFound {
		t.Fatalf("case=media-payload-error code=%s", codeOf(t, err))
	}
	if _, err := j.Reveal(context.Background(), id, record.Values[0].ID); err == nil {
		t.Fatal("case=media-reveal-succeeded")
	} else if codeOf(t, err) != CodeNotFound {
		t.Fatalf("case=media-reveal-error code=%s", codeOf(t, err))
	}
	if _, _, bodies, _ := j.detailSnapshot(); bodies != 0 {
		t.Fatalf("case=media-bodies-stored bodies=%d", bodies)
	}
	return record
}

func TestMediaJournalPayloadUnavailable(t *testing.T) {
	now := time.Date(2026, 11, 13, 9, 0, 0, 0, time.UTC)
	imageData, imageMarker := mediaJournalImage()
	j, dir := openTestJournal(t, Options{
		Now:          testClock(now),
		MaxBodyBytes: 4 << 20,
		DetailBytes:  64 << 20,
		Bodies:       8,
		Snips:        32,
	})
	p := newPipeline(t, func(s *privacy.Settings) {
		s.Words = []string{sentinelWord, imageMarker}
		s.AllowOpaqueMedia = true
	})
	meta := testMeta()
	meta.RequestID = "req-media-unavailable"
	body := mediaJournalBody(sentinelWord, imageData)
	ticket := j.Begin(meta, p.policy)
	prep := p.prepareMasked(t, meta, body)
	if !prep.HasOpaqueMedia() {
		prep.Close()
		t.Fatal("case=media-marker-missing")
	}
	foundText := false
	for _, hit := range prep.Hits() {
		value, ok := prep.Capture().Reveal(hit.ID)
		if !ok {
			continue
		}
		if value == sentinelWord {
			foundText = true
		}
		if value == imageMarker {
			prep.Close()
			t.Fatal("case=media-capture")
		}
	}
	if !foundText {
		prep.Close()
		t.Fatal("case=ordinary-text-missing-from-capture")
	}
	ticket.Prepared(prep)
	if owned := ownedBytesOf(t, ticket); owned != 0 {
		prep.Close()
		t.Fatalf("case=media-owned-bytes owned=%d", owned)
	}
	if charged := inflightBytes(t, j); charged != 0 {
		prep.Close()
		t.Fatalf("case=media-inflight-bytes charged=%d", charged)
	}
	ticket.Dispatched()
	prep.Close()
	ticket.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})
	record := assertMediaPayloadAbsent(t, j, meta.RequestID)
	if record.ErrorCode != "" {
		t.Fatalf("case=media-error-code code=%s", record.ErrorCode)
	}
	for _, entry := range fileWalk(t, dir) {
		if bytes.Contains(entry, []byte(mediaDataURL(imageData))) ||
			bytes.Contains(entry, []byte(imageData)) ||
			bytes.Contains(entry, []byte(sentinelWord)) {
			t.Fatal("case=media-value-on-disk")
		}
	}
	closeTestJournal(t, j)
}

func TestMediaJournalBudget(t *testing.T) {
	now := time.Date(2026, 11, 13, 10, 0, 0, 0, time.UTC)
	imageData, imageMarker := mediaJournalImage()
	// A replacement is longer than a short word. Using a word longer than the
	// placeholder keeps a boundary-sized body at or below its original size
	// after masking, so the boundary case tests the journal rather than
	// placeholder growth.
	budgetWord := "synthetic-media-budget-word-0123456789abcdef0123456789abcdef"
	newFixture := func(t *testing.T) (*Journal, *pipeline) {
		t.Helper()
		j, _ := openTestJournal(t, Options{
			Now:          testClock(now),
			MaxBodyBytes: 4 << 20,
			DetailBytes:  64 << 20,
			Bodies:       8,
			Snips:        32,
		})
		p := newPipeline(t, func(s *privacy.Settings) {
			s.Words = []string{budgetWord, imageMarker}
			s.AllowOpaqueMedia = true
		})
		return j, p
	}
	measurePrepared := func(t *testing.T, j *Journal, p *pipeline, body string) (*privacy.Prepared, *Ticket, uint64) {
		t.Helper()
		meta := testMeta()
		meta.RequestID = "req-media-budget-" + itoa(len(body))
		ticket := j.Begin(meta, p.policy)
		prep, err := p.prepare(t, meta, body)
		if err != nil {
			t.Fatalf("case=media-prepare err=%v", err)
		}
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		ticket.Prepared(prep)
		runtime.ReadMemStats(&after)
		return prep, ticket, after.TotalAlloc - before.TotalAlloc
	}

	t.Run("4 MiB media body never copies the body", func(t *testing.T) {
		j, p := newFixture(t)
		body := mediaJournalBodyAtSize(t, 4<<20, budgetWord, imageData)
		if len(body) != 4<<20 {
			t.Fatalf("case=fixture-size size=%d", len(body))
		}
		prep, ticket, alloc := measurePrepared(t, j, p, body)
		if !prep.HasOpaqueMedia() {
			t.Fatal("case=media-marker-missing")
		}
		if alloc > 1<<20 {
			t.Fatalf("case=media-body-copied alloc=%d", alloc)
		}
		if owned := ownedBytesOf(t, ticket); owned != 0 {
			t.Fatalf("case=media-owned-bytes owned=%d", owned)
		}
		if charged := inflightBytes(t, j); charged != 0 {
			t.Fatalf("case=media-inflight-bytes charged=%d", charged)
		}
		ticket.Dispatched()
		prep.Close()
		ticket.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})
		assertMediaPayloadAbsent(t, j, ticket.base.ID)
		closeTestJournal(t, j)
	})

	t.Run("8 MiB media body is accepted without a payload", func(t *testing.T) {
		j, p := newFixture(t)
		body := mediaJournalBodyAtSize(t, 8<<20, budgetWord, imageData)
		if len(body) != 8<<20 {
			t.Fatalf("case=fixture-size size=%d", len(body))
		}
		prep, ticket, alloc := measurePrepared(t, j, p, body)
		if !prep.HasOpaqueMedia() {
			t.Fatal("case=media-marker-missing")
		}
		if alloc > 1<<20 {
			t.Fatalf("case=media-body-copied alloc=%d", alloc)
		}
		if ledger := inflightBytes(t, j); ledger != 0 {
			t.Fatalf("case=media-inflight-bytes charged=%d", ledger)
		}
		ticket.Dispatched()
		prep.Close()
		ticket.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})
		assertMediaPayloadAbsent(t, j, ticket.base.ID)
		closeTestJournal(t, j)
	})

	t.Run("body over the old 8 MiB threshold is accepted without a payload", func(t *testing.T) {
		// The request hard cap is now 512 MiB, so this body is admitted. The
		// journal's own 4 MiB payload bound is unchanged: media bodies still
		// keep only their text summary.
		j, p := newFixture(t)
		body := mediaJournalBodyAtSize(t, (8<<20)+1, budgetWord, imageData)
		if len(body) != (8<<20)+1 {
			t.Fatalf("case=fixture-size size=%d", len(body))
		}
		prep, ticket, alloc := measurePrepared(t, j, p, body)
		if !prep.HasOpaqueMedia() {
			t.Fatal("case=media-marker-missing")
		}
		if alloc > 1<<20 {
			t.Fatalf("case=media-body-copied alloc=%d", alloc)
		}
		if owned := ownedBytesOf(t, ticket); owned != 0 {
			t.Fatalf("case=media-owned-bytes owned=%d", owned)
		}
		if charged := inflightBytes(t, j); charged != 0 {
			t.Fatalf("case=media-inflight-bytes charged=%d", charged)
		}
		ticket.Dispatched()
		prep.Close()
		ticket.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})
		assertMediaPayloadAbsent(t, j, ticket.base.ID)
		closeTestJournal(t, j)
	})

	t.Run("plain 4 MiB text keeps its payload", func(t *testing.T) {
		j, p := newFixture(t)
		base := chatBody(" " + budgetWord)
		pad := (4 << 20) - len(base)
		if pad < 0 {
			t.Fatalf("case=plain-fixture-too-large base=%d", len(base))
		}
		body := chatBody(strings.Repeat("a", pad) + " " + budgetWord)
		if len(body) != 4<<20 {
			t.Fatalf("case=plain-fixture-size size=%d", len(body))
		}
		meta := testMeta()
		meta.RequestID = "req-plain-budget"
		ticket := j.Begin(meta, p.policy)
		prep := p.prepareMasked(t, meta, body)
		ticket.Prepared(prep)
		if owned := ownedBytesOf(t, ticket); owned <= 0 {
			t.Fatal("case=plain-body-not-owned")
		}
		ticket.Dispatched()
		prep.Close()
		ticket.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})
		record := assertPlainPayloadPresent(t, j, meta.RequestID)
		if !record.PayloadAvailable {
			t.Fatal("case=plain-payload-unavailable")
		}
		closeTestJournal(t, j)
	})

	t.Run("concurrent media lifecycles release every charge", func(t *testing.T) {
		j, p := newFixture(t)
		const workers = 6
		var wg sync.WaitGroup
		errs := make(chan string, workers)
		for i := 0; i < workers; i++ {
			i := i
			wg.Add(1)
			go func() {
				defer wg.Done()
				meta := testMeta()
				meta.RequestID = "req-media-concurrent-" + itoa(i)
				body := mediaJournalBody(sentinelWord, imageData)
				ticket := j.Begin(meta, p.policy)
				prep, err := p.svc.Prepare(context.Background(), p.policy, meta, []byte(body))
				if err != nil || prep == nil {
					errs <- "prepare"
					return
				}
				defer prep.Close()
				ticket.Prepared(prep)
				if ownedBytesOf(t, ticket) != 0 {
					errs <- "owned"
					return
				}
				ticket.Dispatched()
				ticket.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatalf("case=concurrent-%s", err)
		}
		if charged := inflightBytes(t, j); charged != 0 {
			t.Fatalf("case=concurrent-inflight charged=%d", charged)
		}
		for i := 0; i < workers; i++ {
			if _, err := j.Payload(context.Background(), "req-media-concurrent-"+itoa(i)); err == nil {
				t.Fatalf("case=concurrent-payload-%d", i)
			}
		}
		closeTestJournal(t, j)
	})
}

// mediaJournalAudio returns a valid WAV header plus a base64 marker segment,
// so a size-boundary body can carry real admitted audio without offering its
// bytes to the text scanner.
func mediaJournalAudio() (data, marker string) {
	raw := []byte{'R', 'I', 'F', 'F', 0x24, 0x00, 0x00, 0x00, 'W', 'A', 'V', 'E',
		'f', 'm', 't', ' ', 0x10, 0x00, 0x00, 0x00}
	raw = append(raw, []byte("synthetic-journal-audio")...)
	for len(raw)%3 != 0 {
		raw = append(raw, 0)
	}
	data = base64.StdEncoding.EncodeToString(raw)
	marker = data[len(data)-40 : len(data)-24]
	return data, marker
}

func mediaJournalVideo() (data, marker string) {
	raw := []byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm'}
	raw = append(raw, []byte("synthetic-journal-video")...)
	for len(raw)%3 != 0 {
		raw = append(raw, 0)
	}
	data = base64.StdEncoding.EncodeToString(raw)
	marker = data[len(data)-40 : len(data)-24]
	return data, marker
}

func mediaJournalChatAudioBody(text, data string) string {
	return `{"model":"m","messages":[{"role":"user","content":[` +
		`{"type":"text","text":"` + text + `"},` +
		`{"type":"input_audio","input_audio":{"data":"` + data + `","format":"wav"}}` +
		`]}],"client_metadata":{"pad":""}}`
}

func mediaJournalGeminiVideoBody(text, data string) string {
	return `{"contents":[{"role":"user","parts":[` +
		`{"text":"` + text + `"},` +
		`{"inlineData":{"mimeType":"video/mp4","data":"` + data + `"},` +
		`"videoMetadata":{"startOffset":"1.5s","endOffset":"2s","fps":2.5}}` +
		`]}],"client_metadata":{"pad":""}}`
}

func mediaJournalBodyAtSizeWithPad(t *testing.T, body string, size int) string {
	t.Helper()
	if len(body) > size {
		t.Fatalf("case=media-fixture-too-large base=%d target=%d", len(body), size)
	}
	pad := size - len(body)
	return strings.Replace(body, `"pad":""`, `"pad":"`+strings.Repeat("a", pad)+`"`, 1)
}

func TestMediaAudioVideoJournalBudget(t *testing.T) {
	now := time.Date(2026, 11, 13, 11, 0, 0, 0, time.UTC)
	audioData, audioMarker := mediaJournalAudio()
	videoData, videoMarker := mediaJournalVideo()
	budgetWord := "synthetic-av-journal-budget-word-0123456789abcdef0123456789abcdef"
	newFixture := func(t *testing.T) (*Journal, *pipeline) {
		t.Helper()
		j, _ := openTestJournal(t, Options{
			Now:          testClock(now),
			MaxBodyBytes: 4 << 20,
			DetailBytes:  64 << 20,
			Bodies:       8,
			Snips:        32,
		})
		p := newPipeline(t, func(s *privacy.Settings) {
			s.Words = []string{budgetWord, audioMarker, videoMarker}
			s.AllowOpaqueMedia = true
		})
		return j, p
	}
	measurePrepared := func(t *testing.T, j *Journal, p *pipeline, id protocol.ID, body string) (*privacy.Prepared, *Ticket, uint64) {
		t.Helper()
		meta := testMeta()
		meta.RequestID = "req-av-media-budget-" + itoa(len(body)) + "-" + string(id)
		ticket := j.Begin(meta, p.policy)
		prep, err := p.svc.PrepareProtocol(context.Background(), p.policy, meta, id, []byte(body))
		if err != nil {
			t.Fatalf("case=av-media-prepare err=%v", err)
		}
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		ticket.Prepared(prep)
		runtime.ReadMemStats(&after)
		return prep, ticket, after.TotalAlloc - before.TotalAlloc
	}
	finish := func(t *testing.T, j *Journal, prep *privacy.Prepared, ticket *Ticket) {
		t.Helper()
		if !prep.HasOpaqueMedia() {
			t.Fatal("case=av-media-marker-missing")
		}
		if owned := ownedBytesOf(t, ticket); owned != 0 {
			t.Fatalf("case=av-media-owned-bytes owned=%d", owned)
		}
		if charged := inflightBytes(t, j); charged != 0 {
			t.Fatalf("case=av-media-inflight-bytes charged=%d", charged)
		}
		ticket.Dispatched()
		prep.Close()
		ticket.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})
		assertMediaPayloadAbsent(t, j, ticket.base.ID)
		closeTestJournal(t, j)
	}

	t.Run("4 MiB chat audio body never copies the body", func(t *testing.T) {
		j, p := newFixture(t)
		body := mediaJournalBodyAtSizeWithPad(t, mediaJournalChatAudioBody(budgetWord, audioData), 4<<20)
		if len(body) != 4<<20 {
			t.Fatalf("case=fixture-size size=%d", len(body))
		}
		prep, ticket, alloc := measurePrepared(t, j, p, protocol.OpenAIChat, body)
		if alloc > 1<<20 {
			t.Fatalf("case=av-media-body-copied alloc=%d", alloc)
		}
		for _, hit := range prep.Hits() {
			value, ok := prep.Capture().Reveal(hit.ID)
			if ok && (value == audioData || value == audioMarker) {
				prep.Close()
				t.Fatal("case=av-media-capture")
			}
		}
		finish(t, j, prep, ticket)
	})

	t.Run("8 MiB gemini video body is accepted without a payload", func(t *testing.T) {
		j, p := newFixture(t)
		body := mediaJournalBodyAtSizeWithPad(t, mediaJournalGeminiVideoBody(budgetWord, videoData), 8<<20)
		if len(body) != 8<<20 {
			t.Fatalf("case=fixture-size size=%d", len(body))
		}
		prep, ticket, alloc := measurePrepared(t, j, p, protocol.Gemini, body)
		if alloc > 1<<20 {
			t.Fatalf("case=av-media-body-copied alloc=%d", alloc)
		}
		for _, hit := range prep.Hits() {
			value, ok := prep.Capture().Reveal(hit.ID)
			if ok && (value == videoData || value == videoMarker) {
				prep.Close()
				t.Fatal("case=av-media-capture")
			}
		}
		finish(t, j, prep, ticket)
	})

	t.Run("audio body over the old 8 MiB threshold is accepted without a payload", func(t *testing.T) {
		j, p := newFixture(t)
		body := mediaJournalBodyAtSizeWithPad(t, mediaJournalChatAudioBody(budgetWord, audioData), (8<<20)+1)
		if len(body) != (8<<20)+1 {
			t.Fatalf("case=fixture-size size=%d", len(body))
		}
		prep, ticket, _ := measurePrepared(t, j, p, protocol.OpenAIChat, body)
		finish(t, j, prep, ticket)
	})
}

func assertPlainPayloadPresent(t *testing.T, j *Journal, id string) Record {
	t.Helper()
	record, err := j.Get(context.Background(), id)
	if err != nil {
		t.Fatalf("case=plain-record-missing code=%s", codeOf(t, err))
	}
	payload, err := j.Payload(context.Background(), id)
	if err != nil {
		t.Fatalf("case=plain-payload-missing code=%s", codeOf(t, err))
	}
	if len(payload.Body) == 0 {
		t.Fatal("case=plain-payload-empty")
	}
	return record
}
