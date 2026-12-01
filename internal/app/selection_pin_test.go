package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sluice/internal/catalog"
	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/routepolicy"
	"sluice/internal/session"
	"sluice/internal/store"
	"sluice/internal/targetgroup"
)

const selectionTestToken = "control-token"

type selectionPinFixture struct {
	dispatcher *Dispatcher
	runtime    *session.Runtime
	store      *store.Store
	handler    http.Handler
	path       string
	now        time.Time
}

// newSelectionPinFixture builds the real router, SQLite store and control
// handler for the v5 pin path. The second store handle is the test's read/write
// observation of the same isolated database; it is never a routing authority.
func newSelectionPinFixture(t *testing.T, mutate func(*credentials.RouterDocument, *[]routepolicy.Schedule, *[]routepolicy.Group), configure ...func(*seams)) *selectionPinFixture {
	t.Helper()
	now := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	d, runtime, _, path, _ := c2MutationCompositionFull(t, func(h *seams) {
		h.now = func() time.Time { return now }
		for _, fn := range configure {
			fn(h)
		}
	})
	doc, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatal(err)
	}
	base := doc.Providers[0]
	other := base
	other.ID = "other"
	other.Name = "Other"
	small := base
	small.ID = "small-only"
	small.Name = "Small only"
	small.Models = []credentials.RouterProviderModel{{Model: "small"}}
	doc.Providers = append(doc.Providers, other, small)
	doc.Links[0].Route = []routepolicy.Card{{Provider: "fake"}, {Provider: "other"}}
	doc.Links[0].Attempts = 2
	schedules := []routepolicy.Schedule{}
	groups := []routepolicy.Group{}
	if mutate != nil {
		mutate(&doc, &schedules, &groups)
	}
	if _, err := d.router.PutConfig(context.Background(), session.ConfigUpdate{
		BaseRevision: runtime.Load().Revision(),
		Models:       doc.Models,
		Providers:    doc.Providers,
		Links:        doc.Links,
		Schedules:    &schedules,
		Groups:       &groups,
	}); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(filepath.Dir(path), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	api := configurationForControl(d.router, runtime, path, catalog.Builtins(), nil)
	handler := control.NewConfigurationHandler(task6ControlSource{}, selectionTestToken, "127.0.0.1:8788", switchForControl(d.router), api)
	return &selectionPinFixture{dispatcher: d, runtime: runtime, store: st, handler: handler, path: path, now: now}
}

func (f *selectionPinFixture) request(t *testing.T, method, path, body string) (int, []byte) {
	t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Host = "127.0.0.1:8788"
	r.Header.Set("Authorization", "Bearer "+selectionTestToken)
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	return w.Code, w.Body.Bytes()
}

func (f *selectionPinFixture) pins(t *testing.T) []store.RoutePin {
	t.Helper()
	pins, err := f.store.LoadRoutePins(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return pins
}

func TestSelectionPostPinsAndReturnsExpiry(t *testing.T) {
	f := newSelectionPinFixture(t, func(doc *credentials.RouterDocument, schedules *[]routepolicy.Schedule, groups *[]routepolicy.Group) {
		*schedules = []routepolicy.Schedule{{ID: "day", Timezone: "UTC", When: targetgroup.Condition{Time: &targetgroup.TimeCondition{Start: "09:00", End: "18:00"}}}}
		*groups = []routepolicy.Group{{
			ID: "auto", Kind: routepolicy.KindRules,
			Rules: []routepolicy.Rule{{ID: "day", If: "day", Then: routepolicy.Card{Provider: "fake"}}},
			Else:  &routepolicy.Card{Provider: "other"},
		}}
		doc.Links[0].Route = []routepolicy.Card{{Group: "auto"}}
	})
	status, raw := f.request(t, http.MethodPost, "/api/v3/endpoints/build/selection", `{"provider":"other"}`)
	if status != 200 {
		t.Fatalf("pin status=%d body=%s", status, raw)
	}
	var receipt control.SelectionResult
	if err := json.Unmarshal(raw, &receipt); err != nil {
		t.Fatal(err)
	}
	wantPinnedAt := f.now.UTC().Format(time.RFC3339Nano)
	wantExpiresAt := time.Date(2026, 11, 1, 18, 0, 0, 0, time.UTC).Format(time.RFC3339Nano)
	if !receipt.Changed || receipt.Current != "other" || receipt.Pin == nil || receipt.Pin.Provider != "other" || receipt.Pin.PinnedAt != wantPinnedAt || receipt.Pin.ExpiresAt == nil || *receipt.Pin.ExpiresAt != wantExpiresAt {
		t.Fatalf("pin receipt=%+v pin=%+v", receipt, receipt.Pin)
	}
	pins := f.pins(t)
	if len(pins) != 1 || pins[0].EndpointID != "build" || pins[0].ProviderID != "other" || pins[0].PinnedAtMS != f.now.UnixMilli() || pins[0].ExpiresAtMS == nil || *pins[0].ExpiresAtMS != time.Date(2026, 11, 1, 18, 0, 0, 0, time.UTC).UnixMilli() {
		t.Fatalf("durable pin=%+v", pins)
	}
}

func TestSelectionDeleteUnpinsIdempotent(t *testing.T) {
	f := newSelectionPinFixture(t, nil)
	if status, raw := f.request(t, http.MethodPost, "/api/v3/endpoints/build/selection", `{"provider":"other"}`); status != 200 {
		t.Fatalf("pin status=%d body=%s", status, raw)
	}
	status, raw := f.request(t, http.MethodDelete, "/api/v3/endpoints/build/selection", "")
	if status != 200 {
		t.Fatalf("unpin status=%d body=%s", status, raw)
	}
	var first control.SelectionResult
	if err := json.Unmarshal(raw, &first); err != nil {
		t.Fatal(err)
	}
	if first.Pin != nil || !first.Changed || first.Current != "fake" || first.Generation != 3 {
		t.Fatalf("first unpin receipt=%+v", first)
	}
	if pins := f.pins(t); len(pins) != 0 {
		t.Fatalf("pin survived unpin: %+v", pins)
	}
	status, raw = f.request(t, http.MethodDelete, "/api/v3/endpoints/build/selection", "")
	if status != 200 {
		t.Fatalf("second unpin status=%d body=%s", status, raw)
	}
	var second control.SelectionResult
	if err := json.Unmarshal(raw, &second); err != nil {
		t.Fatal(err)
	}
	if second.Pin != nil || second.Changed || second.Current != "fake" || second.Generation != first.Generation {
		t.Fatalf("idempotent unpin receipt=%+v", second)
	}
}

func TestSelectionDeleteWithoutPinSkipsCoordination(t *testing.T) {
	var reads int
	unavailable := false
	f := newSelectionPinFixture(t, nil, func(h *seams) {
		h.resolveCredential = func(context.Context, credentials.Ref) (string, error) {
			reads++
			if unavailable {
				return "", &credentials.Error{Code: credentials.CodeMissing}
			}
			return "synthetic-key", nil
		}
	})
	before, ok := f.dispatcher.router.CurrentSelection("build")
	if !ok {
		t.Fatal("fixture has no current selection")
	}
	if pins := f.pins(t); len(pins) != 0 {
		t.Fatalf("fixture starts with pins: %+v", pins)
	}
	unavailable = true
	readsBefore := reads
	status, raw := f.request(t, http.MethodDelete, "/api/v3/endpoints/build/selection", "")
	if status != http.StatusOK {
		t.Fatalf("no-pin unpin status=%d body=%s", status, raw)
	}
	var receipt control.SelectionResult
	if err := json.Unmarshal(raw, &receipt); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"pin":null`) {
		t.Fatalf("no-pin unpin must encode pin:null: %s", raw)
	}
	if receipt.Pin != nil || receipt.Changed || receipt.Current != before.ProviderID || receipt.Generation != before.Generation {
		t.Fatalf("no-pin unpin receipt=%+v before=%+v", receipt, before)
	}
	if reads != readsBefore {
		t.Fatalf("no-pin unpin read credentials: %d -> %d", readsBefore, reads)
	}
	after, ok := f.dispatcher.router.CurrentSelection("build")
	if !ok || after != before {
		t.Fatalf("no-pin unpin changed selection: %+v -> %+v", before, after)
	}
	if pins := f.pins(t); len(pins) != 0 {
		t.Fatalf("no-pin unpin wrote pins: %+v", pins)
	}
}

func TestSelectionDeleteWithoutSelectionReturnsUnavailable(t *testing.T) {
	for _, cause := range []string{"empty_upstreams", "alignment_write_failure"} {
		t.Run(cause, func(t *testing.T) {
			var reads, writes int
			f := newSelectionPinFixture(t, func(doc *credentials.RouterDocument, _ *[]routepolicy.Schedule, _ *[]routepolicy.Group) {
				if cause == "empty_upstreams" {
					doc.Providers = []credentials.RouterProvider{}
					doc.Links[0].Route = []routepolicy.Card{}
					doc.Links[0].Attempts = 1
				}
			}, func(h *seams) {
				h.resolveCredential = func(context.Context, credentials.Ref) (string, error) {
					reads++
					return "synthetic-key", nil
				}
				if cause == "alignment_write_failure" {
					h.saveSelection = func(context.Context, store.EndpointSelection) error {
						writes++
						return errors.New("selection write failure")
					}
				}
			})
			ep, ok := f.runtime.Load().Graph().Endpoint("build")
			if !ok || (cause == "empty_upstreams" && len(ep.Upstreams) != 0) || (cause == "alignment_write_failure" && (len(ep.Upstreams) == 0 || writes < 2)) {
				t.Fatal("fixture did not reach the intended no-selection state")
			}
			assertAbsent := func() {
				t.Helper()
				if selection, ok := f.dispatcher.router.CurrentSelection("build"); ok {
					t.Fatalf("invented current selection: %+v", selection)
				}
				_, err := f.store.LoadEndpointSelection(context.Background(), "build")
				var storeError *store.Error
				if !errors.As(err, &storeError) || storeError.Code != store.CodeBindingNotFound {
					t.Fatalf("expected absent durable selection, got %v", err)
				}
				if pins := f.pins(t); len(pins) != 0 {
					t.Fatalf("unexpected durable pins: %+v", pins)
				}
			}
			assertAbsent()
			readsBefore, writesBefore := reads, writes
			server := httptest.NewServer(f.handler)
			defer server.Close()
			for attempt := 0; attempt < 2; attempt++ {
				r, err := http.NewRequest(http.MethodDelete, server.URL+"/api/v3/endpoints/build/selection", nil)
				if err != nil {
					t.Fatal(err)
				}
				r.Host = "127.0.0.1:8788"
				r.Header.Set("Authorization", "Bearer "+selectionTestToken)
				response, err := server.Client().Do(r)
				if err != nil {
					t.Fatal(err)
				}
				raw, err := io.ReadAll(response.Body)
				response.Body.Close()
				if err != nil {
					t.Fatal(err)
				}
				if response.StatusCode != http.StatusServiceUnavailable {
					t.Errorf("no-selection unpin status=%d body=%s", response.StatusCode, raw)
				}
				var wire struct {
					Error control.SelectionError `json:"error"`
				}
				if err := json.Unmarshal(raw, &wire); err != nil || wire.Error.Code != "store_unavailable" || wire.Error.Message != "selection persistence is unavailable" {
					t.Errorf("no-selection unpin error=%s err=%v", raw, err)
				}
				assertAbsent()
				if reads != readsBefore || writes != writesBefore {
					t.Fatalf("no-selection unpin did extra local work: reads %d -> %d, writes %d -> %d", readsBefore, reads, writesBefore, writes)
				}
			}
		})
	}
}

func TestSelectionPinRejectsStaleRevision(t *testing.T) {
	f := newSelectionPinFixture(t, nil)
	oldRevision := f.runtime.Load().Revision()
	doc, err := credentials.ReadRouter(f.path)
	if err != nil {
		t.Fatal(err)
	}
	doc.Links[0].Attempts = 3
	if _, err := f.dispatcher.router.PutConfig(context.Background(), session.ConfigUpdate{
		BaseRevision: oldRevision,
		Models:       doc.Models,
		Providers:    doc.Providers,
		Links:        doc.Links,
	}); err != nil {
		t.Fatal(err)
	}
	if f.runtime.Load().Revision() == oldRevision {
		t.Fatal("configuration revision did not change")
	}
	status, raw := f.request(t, http.MethodPost, "/api/v3/endpoints/build/selection", `{"provider":"other","config_revision":"`+oldRevision+`"}`)
	if status != http.StatusConflict {
		t.Fatalf("stale pin status=%d body=%s", status, raw)
	}
	var wire struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil || wire.Error.Code != session.CodeConfigConflict {
		t.Fatalf("stale pin error=%s err=%v", raw, err)
	}
	if pins := f.pins(t); len(pins) != 0 {
		t.Fatalf("stale pin wrote route_pins: %+v", pins)
	}
	if current, ok := f.dispatcher.router.CurrentSelection("build"); !ok || current.ProviderID != "fake" {
		t.Fatalf("stale pin changed selection: %+v ok=%v", current, ok)
	}
}

func TestSelectionPinOutsideListRequiresModel(t *testing.T) {
	f := newSelectionPinFixture(t, func(doc *credentials.RouterDocument, _ *[]routepolicy.Schedule, _ *[]routepolicy.Group) {
		doc.Links[0].Route = []routepolicy.Card{{Provider: "fake"}}
		doc.Links[0].Attempts = 1
	})
	status, raw := f.request(t, http.MethodPost, "/api/v3/endpoints/build/selection", `{"provider":"other"}`)
	if status != 200 {
		t.Fatalf("outside-list pin status=%d body=%s", status, raw)
	}
	var receipt control.SelectionResult
	if err := json.Unmarshal(raw, &receipt); err != nil || receipt.Pin == nil || receipt.Pin.Provider != "other" {
		t.Fatalf("outside-list pin receipt=%+v err=%v", receipt, err)
	}
	if status, raw := f.request(t, http.MethodDelete, "/api/v3/endpoints/build/selection", ""); status != 200 {
		t.Fatalf("unpin status=%d body=%s", status, raw)
	}
	status, raw = f.request(t, http.MethodPost, "/api/v3/endpoints/build/selection", `{"provider":"small-only"}`)
	if status != 400 {
		t.Fatalf("incompatible pin status=%d body=%s", status, raw)
	}
	var wire struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil || wire.Error.Code != "provider_not_in_endpoint" {
		t.Fatalf("incompatible pin error=%s err=%v", raw, err)
	}
	if pins := f.pins(t); len(pins) != 0 {
		t.Fatalf("incompatible pin wrote route_pins: %+v", pins)
	}
}
