package journal

import (
	"bytes"
	"context"
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"sluice/internal/privacy"
)

func documentJournalPDF() (dataURL, bare, marker string) {
	bare = base64.StdEncoding.EncodeToString([]byte("%PDF-1.7\nsynthetic-journal-document\n"))
	return "data:application/pdf;base64," + bare, bare, bare[12:28]
}

func documentJournalBody(text, dataURL string) string {
	return `{"model":"m","messages":[{"role":"user","content":[` +
		`{"type":"text","text":"` + text + `"},` +
		`{"type":"file","file":{"file_data":"` + dataURL + `","filename":"report.pdf"}}` +
		`]}],"client_metadata":{"pad":""}}`
}

// TestMediaDocumentJournalExclusion proves a document request is identified by
// its final body, so the journal stores only the bounded summary of ordinary
// text that was actually scanned and never a full-body copy, snip or reveal
// derived from the document bytes.
func TestMediaDocumentJournalExclusion(t *testing.T) {
	now := time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC)
	dataURL, bare, marker := documentJournalPDF()

	t.Run("document request keeps only the text summary", func(t *testing.T) {
		j, dir := openTestJournal(t, Options{
			Now:          testClock(now),
			MaxBodyBytes: 4 << 20,
			DetailBytes:  64 << 20,
			Bodies:       8,
			Snips:        32,
		})
		p := newPipeline(t, func(s *privacy.Settings) {
			s.Words = []string{sentinelWord, marker}
			s.AllowOpaqueMedia = true
		})
		meta := testMeta()
		meta.RequestID = "req-document-unavailable"
		body := documentJournalBody(sentinelWord, dataURL)
		ticket := j.Begin(meta, p.policy)
		prep := p.prepareMasked(t, meta, body)
		if !prep.HasOpaqueMedia() {
			prep.Close()
			t.Fatal("case=document-marker-missing")
		}
		foundText, foundMedia := false, false
		for _, hit := range prep.Hits() {
			value, ok := prep.Capture().Reveal(hit.ID)
			if !ok {
				continue
			}
			if value == sentinelWord {
				foundText = true
			}
			if strings.Contains(value, marker) {
				foundMedia = true
			}
		}
		if !foundText || foundMedia {
			prep.Close()
			t.Fatalf("case=document-capture text=%t media=%t", foundText, foundMedia)
		}
		ticket.Prepared(prep)
		if owned := ownedBytesOf(t, ticket); owned != 0 {
			prep.Close()
			t.Fatalf("case=document-owned-bytes owned=%d", owned)
		}
		if charged := inflightBytes(t, j); charged != 0 {
			prep.Close()
			t.Fatalf("case=document-inflight-bytes charged=%d", charged)
		}
		ticket.Dispatched()
		prep.Close()
		ticket.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})
		record := assertMediaPayloadAbsent(t, j, meta.RequestID)
		if record.ErrorCode != "" {
			t.Fatalf("case=document-error-code code=%s", record.ErrorCode)
		}
		for _, entry := range fileWalk(t, dir) {
			if bytes.Contains(entry, []byte(dataURL)) || bytes.Contains(entry, []byte(bare)) ||
				bytes.Contains(entry, []byte(marker)) || bytes.Contains(entry, []byte(sentinelWord)) {
				t.Fatal("case=document-value-on-disk")
			}
		}
		closeTestJournal(t, j)
	})

	t.Run("a document body over 4 MiB is never copied", func(t *testing.T) {
		j, _ := openTestJournal(t, Options{
			Now:          testClock(now),
			MaxBodyBytes: 4 << 20,
			DetailBytes:  64 << 20,
			Bodies:       8,
			Snips:        32,
		})
		p := newPipeline(t, func(s *privacy.Settings) {
			s.Words = []string{sentinelWord, marker}
			s.AllowOpaqueMedia = true
		})
		base := documentJournalBody(sentinelWord, dataURL)
		const size = (5 << 20)
		if len(base) > size {
			t.Fatalf("case=document-fixture-too-large base=%d", len(base))
		}
		body := strings.Replace(base, `"pad":""`, `"pad":"`+strings.Repeat("a", size-len(base))+`"`, 1)
		if len(body) != size {
			t.Fatalf("case=document-fixture-size size=%d", len(body))
		}
		meta := testMeta()
		meta.RequestID = "req-document-large"
		ticket := j.Begin(meta, p.policy)
		prep := p.prepareMasked(t, meta, body)
		if !prep.HasOpaqueMedia() {
			prep.Close()
			t.Fatal("case=document-large-marker-missing")
		}
		ticket.Prepared(prep)
		if owned := ownedBytesOf(t, ticket); owned != 0 {
			prep.Close()
			t.Fatalf("case=document-large-owned-bytes owned=%d", owned)
		}
		if charged := inflightBytes(t, j); charged != 0 {
			prep.Close()
			t.Fatalf("case=document-large-inflight-bytes charged=%d", charged)
		}
		ticket.Dispatched()
		prep.Close()
		ticket.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})
		assertMediaPayloadAbsent(t, j, meta.RequestID)
		if _, err := j.Payload(context.Background(), meta.RequestID); err == nil {
			t.Fatal("case=document-large-payload-returned")
		}
		closeTestJournal(t, j)
	})
}
