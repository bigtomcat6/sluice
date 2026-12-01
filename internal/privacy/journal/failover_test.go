package journal

import (
	"context"
	"testing"
	"time"

	"sluice/internal/privacy"
)

func TestProviderCapacityFullIsKnownJournalCode(t *testing.T) {
	if safeErrorCode("provider_capacity_full") != "provider_capacity_full" {
		t.Fatal("provider_capacity_full collapsed to an unknown code")
	}
	now := time.Date(2026, 10, 30, 2, 0, 0, 0, time.UTC)
	j, _ := openTestJournal(t, Options{Now: testClock(now)})
	ticket := j.Begin(testMeta(), privacy.Policy{})
	ticket.Finish(Outcome{FinishedAt: now, ErrorCode: "provider_capacity_full", DownstreamStatus: statusPtr(429)})
	record, err := j.Get(context.Background(), testMeta().RequestID)
	if err != nil || record.ErrorCode != "provider_capacity_full" {
		t.Fatalf("provider_capacity_full was not stored as a known code: %q err=%v", record.ErrorCode, err)
	}
}

func TestQuotaAccountFrozenIsKnownJournalCode(t *testing.T) {
	if safeErrorCode("quota_account_frozen") != "quota_account_frozen" {
		t.Fatal("quota_account_frozen collapsed to an unknown code")
	}
}

func TestJournalFinalAttemptReplacesAndReleasesPriorDetail(t *testing.T) {
	now := time.Date(2026, 10, 30, 1, 0, 0, 0, time.UTC)
	j, _ := openTestJournal(t, Options{Now: testClock(now)})
	p := newPipeline(t, func(settings *privacy.Settings) { settings.Words = []string{"synthetic-first", "synthetic-final"} })
	meta := testMeta()
	meta.ProviderID = "first"
	ticket := j.Begin(meta, p.policy)
	first := p.prepareMasked(t, meta, chatBody("synthetic-first"))
	ticket.PreparedAttempt(meta, first)
	ticket.Dispatched()
	first.Close()
	oldEntry := ticketEntry(t, ticket)
	if oldEntry == nil || retainedPayloadBytes(oldEntry) == 0 {
		t.Fatal("missing first owned detail")
	}
	meta.ProviderID = "final"
	final := p.prepareMasked(t, meta, chatBody("synthetic-final"))
	ticket.PreparedAttempt(meta, final)
	final.Close()
	if retainedPayloadBytes(oldEntry) != 0 {
		t.Fatal("prior detail remained pinned")
	}
	if charged := inflightBytes(t, j); charged == 0 || charged != ownedBytesOf(t, ticket) {
		t.Fatal("replacement detail ownership", charged)
	}
	// A send to the earlier target does not make this unattempted final body's
	// sensitive payload available, even though logical send history stays true.
	ticket.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})
	ticket.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})
	if inflightBytes(t, j) != 0 {
		t.Fatal("final ownership charge leaked")
	}
	record, err := j.Get(context.Background(), meta.RequestID)
	if err != nil || record.Provider != "final" || !record.DispatchAttempted || record.PayloadAvailable || record.Counts.Masked != 1 {
		t.Fatalf("final attempt summary: %#v %v", record, err)
	}
	if _, err := j.Payload(context.Background(), meta.RequestID); err == nil {
		t.Fatal("unattempted payload exposed")
	}
}
