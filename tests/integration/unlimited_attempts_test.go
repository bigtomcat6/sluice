package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"testing"

	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/platform"
	"sluice/internal/routepolicy"
	"sluice/internal/store"
)

func TestRouteUnlimitedAttempts(t *testing.T) {
	for _, tc := range []struct {
		name       string
		allocation bool
		pin        bool
		limit      int
		wantStatus int
		wantSends  []string
	}{
		{"ordinary/unlimited", false, false, routepolicy.UnlimitedAttempts, http.StatusOK, []string{"a", "b", "c", "d", "e"}},
		{"ordinary/four", false, false, 4, http.StatusBadGateway, []string{"a", "b", "c", "d"}},
		{"allocation/unlimited", true, false, routepolicy.UnlimitedAttempts, http.StatusOK, []string{"a", "b", "c", "d", "e"}},
		{"allocation/four", true, false, 4, http.StatusBadGateway, []string{"a", "b", "c", "d"}},
		{"allocation/pinned_off_plan", true, true, routepolicy.UnlimitedAttempts, http.StatusOK, []string{"a", "b", "c", "d", "e"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newConfiguredCoreFixture(t, hotConfigTemplate)
			cards := []routepolicy.Card{t34Card("a"), t34Card("b"), t34Card("c"), t34Card("d"), t34Card("e")}
			route := cards
			var groups []routepolicy.Group
			if tc.allocation {
				members := cards
				if tc.pin {
					members = cards[1:]
				}
				groups = []routepolicy.Group{t34Sequential("pool", members...)}
				route = []routepolicy.Card{{Group: "pool"}}
			}
			t34PublishGroupDocument(t, &t34Backends{f: f}, route, groups, func(doc *credentials.RouterDocument) {
				doc.Links[0].Attempts = tc.limit
				template := doc.Providers[0]
				doc.Providers = nil
				for _, card := range cards {
					id := card.Provider
					reply := t34Status(http.StatusServiceUnavailable, "", false)
					if id == "e" {
						reply = t34OK()
					}
					backend := httptest.NewServer(newT34Upstream(reply))
					t.Cleanup(backend.Close)
					host := fmt.Sprintf("route-%s.example.invalid", id)
					f.spy.destinations[host], f.spy.providerLabels[host], f.spy.backendURL[id] = "provider", id, backend.URL
					p := template
					p.ID, p.Preset, p.BaseURL = id, nil, "https://"+host+"/v1"
					doc.Providers = append(doc.Providers, p)
				}
			})
			base, _ := startConfiguredCore(t, f)
			if tc.pin {
				code, raw, err := c2HTTP(f, "POST", "/api/v3/endpoints/deepseek/selection", []byte(`{"provider":"a"}`))
				if err != nil || code != http.StatusOK {
					t.Fatalf("pin status=%d err=%v: %s", code, err, raw)
				}
			}
			status, raw := t34Post(t, base, t34Session, "user", nil)
			if status != tc.wantStatus {
				t.Fatalf("status=%d want=%d: %s", status, tc.wantStatus, raw)
			}
			var sends []string
			for _, call := range f.spy.records() {
				sends = append(sends, call.host)
			}
			if !slices.Equal(sends, tc.wantSends) {
				t.Fatalf("sends=%v want=%v", sends, tc.wantSends)
			}
			state := configuredDurable(t, f)
			request := t34RecordBySession(t, state, t34Session)
			code, data, err := c2HTTP(f, "GET", "/api/v3/history/requests/"+request.RequestID, nil)
			var detail control.HistoryDetail
			if err != nil || code != 200 || json.Unmarshal(data, &detail) != nil || len(detail.Attempts) != len(tc.wantSends) || detail.Request.AttemptCount != int64(len(tc.wantSends)) {
				t.Fatalf("history status=%d err=%v: %s", code, err, data)
			}
			for i, attempt := range detail.Attempts {
				if attempt.Number != int64(i+1) || attempt.Provider != tc.wantSends[i] {
					t.Fatalf("attempt %d: %+v", i+1, attempt)
				}
			}
			if tc.allocation {
				st, err := store.Open(filepath.Join(f.StateDir, platform.DatabaseName))
				if err != nil {
					t.Fatal(err)
				}
				defer st.Close()
				record, err := st.LoadAllocationRecord(context.Background(), request.RequestID)
				if err != nil {
					t.Fatal(err)
				}
				projection := detail.Request.Allocation
				if record == nil || len(record.Attempts) != len(tc.wantSends) || projection == nil || len(projection.Attempts) != len(tc.wantSends) {
					t.Fatalf("allocation evidence: durable=%+v projection=%+v", record, projection)
				}
				if tc.pin && (record.Attempts[0].Scope != "legacy" || record.Attempts[0].Path != nil || record.Attempts[1].Scope != "allocation" || record.Attempts[1].Path == nil) {
					t.Fatalf("pin must not invent allocation provenance: %+v", record.Attempts)
				}
			}
		})
	}
}
