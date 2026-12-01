package journal

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"sluice/internal/privacy"
)

func TestJournalPreserveFormatEncodedBudget(t *testing.T) {
	for _, size := range []int{2048, 4096} {
		t.Run(fmt.Sprintf("bytes-%d", size), func(t *testing.T) { testPreserveFormatEncodedBudget(t, size) })
	}
}

func testPreserveFormatEncodedBudget(t *testing.T, size int) {
	p := newPipeline(t, func(s *privacy.Settings) {
		s.PreserveFormat = true
		s.Rules = []privacy.Rule{{Kind: "SYNTH_KEY", Prefix: "synth_"}}
	})
	values := make([]string, 160)
	for i := range values {
		values[i] = fmt.Sprintf("synth_%04d", i) + strings.Repeat("a", size-10)
	}
	// Non-ASCII context and JSON/HTML escaping surround real format-preserving
	// hits. Each canonical value occurs twice but remains one retained row.
	text := "中文 \" <>& " + strings.Join(values, " ") + " " + strings.Join(values, " ")
	body, _ := json.Marshal(map[string]any{"messages": []any{map[string]any{"role": "user", "content": text}}})
	meta := testMeta()
	opts := Options{Now: testClock(meta.StartedAt.Add(2 * time.Second))}
	j, dir := openTestJournal(t, opts)
	prep := p.prepareMasked(t, meta, string(body))
	if len(prep.Hits()) != 160 {
		t.Fatalf("hits=%d", len(prep.Hits()))
	}
	hits := prep.Hits()
	restored := make(map[string]uint64, len(hits))
	for _, hit := range hits {
		if len(hit.Placeholder) != size || hit.Count != 2 {
			t.Fatal("format or count changed")
		}
		restored[hit.Placeholder] = 3
	}
	ticket := j.Begin(meta, p.policy)
	ticket.Prepared(prep)
	prep.Close()
	ticket.Dispatched()
	ticket.Finish(Outcome{FinishedAt: meta.StartedAt.Add(time.Second), ErrorCode: privacy.CodeTimeout, DispatchAttempted: true, DownstreamStatus: statusPtr(502), Restored: restored})
	record, err := j.Get(context.Background(), meta.RequestID)
	if err != nil || !record.PayloadAvailable {
		t.Fatal("live detail missing")
	}
	if len(record.Values) == 0 {
		t.Fatal("no retained values")
	}
	if value, err := j.Reveal(context.Background(), meta.RequestID, record.Values[0].ID); err != nil || value != values[0] {
		t.Fatal("owned reveal changed")
	}
	if _, err := j.Reveal(context.Background(), "req-other", record.Values[0].ID); err == nil {
		t.Fatal("cross-record reveal admitted")
	}
	if payload, err := j.Payload(context.Background(), meta.RequestID); err != nil || len(payload.Body) == 0 {
		t.Fatal("owned payload missing")
	}
	closeTestJournal(t, j)
	for _, raw := range fileWalk(t, dir) {
		for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
			if len(line) > maxLineBytes {
				t.Fatalf("line_bytes=%d", len(line))
			}
		}
		for _, value := range values {
			if strings.Contains(string(raw), value) {
				t.Fatal("original persisted")
			}
		}
	}
	record, err = j.Get(context.Background(), meta.RequestID)
	if err != nil {
		t.Fatalf("get code=%s", codeOf(t, err))
	}
	if record.Counts.Masked != 320 || record.Counts.Restored != 480 || !record.Truncated || record.ExtraValues != 160-len(record.Values) {
		t.Fatalf("masked=%d retained=%d extra=%d truncated=%t", record.Counts.Masked, len(record.Values), record.ExtraValues, record.Truncated)
	}
	if record.PayloadAvailable || record.UpstreamStatus != nil || record.DownstreamStatus == nil || *record.DownstreamStatus != 502 || record.ErrorCode != privacy.CodeTimeout || record.MaskingUS == nil || record.ModelWaitUS == nil {
		t.Fatal("late fields or observations changed")
	}
	encoded, _ := json.Marshal(record)
	if len(encoded)+1024 > maxPageBytes {
		t.Fatalf("record_bytes=%d", len(encoded))
	}
	reopened, err := Open(context.Background(), dir, opts)
	if err != nil {
		t.Fatal("reopen failed")
	}
	defer closeTestJournal(t, reopened)
	if _, err = reopened.Get(context.Background(), meta.RequestID); err != nil {
		t.Fatalf("reopen get code=%s", codeOf(t, err))
	}
	for _, reader := range []*Journal{j, reopened} {
		summary, err := reader.Summary(context.Background(), 1)
		if err != nil || summary.Coverage != CoverageComplete || summary.RecordedRequests != 1 || summary.Counts.Masked != 320 || summary.Counts.Restored != 480 || summary.ByKind["SYNTH_KEY"] != 320 || summary.BySource[privacy.ByYours] != 320 || summary.ByProvider[meta.ProviderID] != 1 || summary.ByLink[meta.LinkID] != 1 {
			t.Fatalf("summary error=%t complete=%t requests=%d masked=%d restored=%d kind=%d source=%d provider=%d link=%d", err != nil, summary.Coverage == CoverageComplete, summary.RecordedRequests, summary.Counts.Masked, summary.Counts.Restored, summary.ByKind["SYNTH_KEY"], summary.BySource[privacy.ByYours], summary.ByProvider[meta.ProviderID], summary.ByLink[meta.LinkID])
		}
		page, err := reader.List(context.Background(), Query{Days: 1})
		if err != nil || len(page.Records) != 1 || page.Coverage != CoverageComplete {
			t.Fatal("durable list lost record")
		}
		raw, _ := json.Marshal(page)
		if len(raw) > maxPageBytes {
			t.Fatalf("page_bytes=%d", len(raw))
		}
	}
}

func TestJournalOversizeWriterRejectsBeforeOpen(t *testing.T) {
	opened := false
	fs := defaultFileSystem()
	fs.openAppend = func(*os.Root, string) (*os.File, error) { opened = true; return nil, ErrUnavailable }
	record := Record{Values: []privacy.Hit{{Placeholder: strings.Repeat("x", maxLineBytes)}}}
	_, err := appendLine(nil, fs, "synthetic", diskLine{Version: diskLineVersion, Kind: lineKindRecord, Record: &record})
	if err != ErrTooLarge || opened {
		t.Fatalf("oversize_rejected=%t opened=%t", err == ErrTooLarge, opened)
	}
	// Even a malformed internal job cannot turn rejection into apparently
	// complete durable coverage. Legal producers are bounded before this seam.
	now := time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)
	j, _ := openTestJournal(t, Options{Now: testClock(now)})
	j.handle(job{gen: j.generationNow(), day: startOfDayUTC(now), line: diskLine{Version: diskLineVersion, Kind: lineKindRecord, Record: &record}})
	j.mu.Lock()
	dropped, partial := j.dropped, j.partial
	j.mu.Unlock()
	if dropped != 1 || !partial {
		t.Fatalf("dropped=%d partial=%t", dropped, partial)
	}
	closeTestJournal(t, j)
	summary, err := j.Summary(context.Background(), 1)
	if err != nil || summary.Coverage != CoveragePartial || summary.Dropped != 1 || summary.RecordedRequests != 0 {
		t.Fatal("writer rejection coverage lost")
	}
}
