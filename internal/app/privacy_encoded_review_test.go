package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sluice/internal/privacy"
	"sluice/internal/privacy/journal"
)

func TestPrivacyControlPreserveFormatDurableEncodedBudget(t *testing.T) {
	p, _, state := privacyHTTPFixtureState(t, privacy.RepositoryOptions{}, nil)
	doc := p.service.Inspect()
	settings := doc.Settings
	settings.Enabled = true
	settings.PreserveFormat = true
	settings.Rules = []privacy.Rule{{Kind: "SYNTH_KEY", Prefix: "synth_"}}
	if w := privacyPut(t, p, privacy.UpdateRequest{BaseRevision: doc.Revision, Settings: settings}); w.Code != 200 {
		t.Fatalf("update_status=%d", w.Code)
	}
	policy := p.service.Freeze()
	ids := []string{"encoded-2048", "encoded-4096"}
	for n, size := range []int{2048, 4096} {
		values := make([]string, 160)
		for i := range values {
			values[i] = fmt.Sprintf("synth_%04d", i) + strings.Repeat("a", size-10)
		}
		raw, _ := json.Marshal(map[string]string{"content": "中文 \" <>& " + strings.Join(values, " ")})
		meta := privacy.RequestMeta{RequestID: ids[n], StartedAt: time.Now(), ProviderID: "synthetic-provider", LinkID: "synthetic-link"}
		prep, err := p.service.Prepare(context.Background(), policy, meta, raw)
		if err != nil {
			t.Fatal("prepare failed")
		}
		if len(prep.Hits()) != 160 {
			prep.Close()
			t.Fatal("hit count changed")
		}
		ticket := p.journal.Begin(meta, policy)
		ticket.Prepared(prep)
		ticket.Dispatched()
		ticket.Finish(journal.Outcome{FinishedAt: time.Now(), DispatchAttempted: true, ErrorCode: privacy.CodeTimeout})
		prep.Close()
	}
	check := func(live bool) {
		t.Helper()
		h := privacyWrapped(p)
		for _, id := range ids {
			w := privacyRequest(t, h, http.MethodGet, "/api/v3/privacy/masking/records/"+id, nil)
			if w.Code != 200 || w.Body.Len() > 256<<10 {
				t.Fatalf("get_status=%d bytes=%d", w.Code, w.Body.Len())
			}
			var record journal.Record
			if json.Unmarshal(w.Body.Bytes(), &record) != nil || record.Counts.Masked != 160 || !record.Truncated || record.ExtraValues != 160-len(record.Values) || record.PayloadAvailable != live {
				t.Fatal("GET record metadata changed")
			}
		}
		cursor := ""
		seen := 0
		for pageIndex := 0; pageIndex < 3; pageIndex++ {
			path := "/api/v3/privacy/masking/records?days=1&limit=200"
			if cursor != "" {
				path += "&cursor=" + cursor
			}
			w := privacyRequest(t, h, http.MethodGet, path, nil)
			if w.Code != 200 || w.Body.Len() > 256<<10 {
				t.Fatalf("list_status=%d bytes=%d", w.Code, w.Body.Len())
			}
			var page journal.Page
			if json.Unmarshal(w.Body.Bytes(), &page) != nil {
				t.Fatal("page decode failed")
			}
			seen += len(page.Records)
			cursor = page.NextCursor
			if cursor == "" {
				break
			}
		}
		if seen != 2 || cursor != "" {
			t.Fatalf("seen=%d cursor_present=%t", seen, cursor != "")
		}
		w := privacyRequest(t, h, http.MethodGet, "/api/v3/privacy/masking/summary?days=1", nil)
		var summary journal.Summary
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &summary) != nil || summary.RecordedRequests != 2 || summary.Counts.Masked != 320 || summary.ByKind["SYNTH_KEY"] != 320 || summary.BySource[privacy.ByYours] != 320 {
			t.Fatal("HTTP summary lost totals")
		}
	}
	check(true)
	if p.journal.Close(context.Background()) != nil {
		t.Fatal("close failed")
	}
	check(false)
	reopened, err := journal.Open(context.Background(), filepath.Join(state, "privacy", "masking"), journal.Options{})
	if err != nil {
		t.Fatal("reopen failed")
	}
	defer func() { _ = reopened.Close(context.Background()) }()
	p.journal = reopened
	check(false)
}
