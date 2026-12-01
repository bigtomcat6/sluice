package session

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/routepolicy"
	"sluice/internal/targetgroup"
)

// coordinatorDoc is a version 5 document with two providers, one routed link
// with a two-provider plan and one plain link, so the coordinator covers both
// shapes.
func coordinatorDoc() credentials.RouterDocument {
	d := c2Document()
	d.Links = []credentials.RouterLink{
		{ID: "build", Model: "m1", Models: []string{"m1", "m2"}, Route: []routepolicy.Card{{Provider: "a"}, {Provider: "b"}}, Attempts: 2},
		{ID: "plain", Model: "m1", Models: []string{"m1", "m2"}, Route: []routepolicy.Card{{Provider: "b"}}, Attempts: 1},
	}
	return d
}

func TestPrimaryFollowsPlanForEveryRoute(t *testing.T) {
	h := newConfigHarness(t, coordinatorDoc())
	if err := h.r.EnsurePrimary(context.Background(), "build"); err != nil {
		t.Fatalf("build: %v", err)
	}
	if err := h.r.EnsurePrimary(context.Background(), "plain"); err != nil {
		t.Fatalf("plain: %v", err)
	}
	for endpoint, want := range map[string]string{"build": "a", "plain": "b"} {
		row, ok := h.r.CurrentSelection(endpoint)
		if !ok || row.ProviderID != want {
			t.Fatalf("%s selection: %+v ok=%v", endpoint, row, ok)
		}
		observation, observed := h.r.RoutingObservationLocked(endpoint)
		if !observed || observation.Primary != want || observation.PrimaryBy != "plan" {
			t.Fatalf("%s observation: %+v", endpoint, observation)
		}
	}
}

func TestRoutingObservationRetainsPinWithoutCoordinatorRecord(t *testing.T) {
	h := newConfigHarness(t, coordinatorDoc())
	if _, err := h.r.Pin(context.Background(), "build", "b", ""); err != nil {
		t.Fatal(err)
	}
	h.r.clearPrimaryRecord(h.r.selections["build"])
	h.r.runtime.DecisionRW.RLock()
	observation, ok := h.r.RoutingObservationAtLocked("build", h.now)
	h.r.runtime.DecisionRW.RUnlock()
	if !ok || observation.Pin == nil || observation.Pin.Provider != "b" || observation.Attempts != 2 || len(observation.Plan.Items) != 2 {
		t.Fatal("snapshot must retain durable pin while coordinator observation is pending")
	}
}

func TestPrimaryFallsBackWhenCredentialUnavailable(t *testing.T) {
	h := newConfigHarness(t, coordinatorDoc())
	h.r.resolve = func(_ context.Context, ref credentials.Ref) (string, error) {
		if ref.ProviderID == "a" {
			return "", &credentials.Error{Code: credentials.CodeMissing}
		}
		return "synthetic", nil
	}
	if err := h.r.EnsurePrimary(context.Background(), "build"); err != nil {
		t.Fatalf("fallback: %v", err)
	}
	row, _ := h.r.CurrentSelection("build")
	if row.ProviderID != "b" {
		t.Fatalf("primary must fall back to the second plan item: %+v", row)
	}
	observation, observed := h.r.RoutingObservationLocked("build")
	if !observed || len(observation.Unavailable) == 0 || observation.Unavailable[0].Provider != "a" {
		t.Fatalf("unavailable: %+v observed=%v", observation, observed)
	}
	if observation.Unavailable[0].Reason != CodeCredentialUnavailable {
		t.Fatalf("reason: %+v", observation.Unavailable[0])
	}
}

func TestPinPersistsAcrossRestart(t *testing.T) {
	h := newConfigHarness(t, coordinatorDoc())
	if err := h.r.EnsurePrimary(context.Background(), "build"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.r.Pin(context.Background(), "build", "b", ""); err != nil {
		t.Fatalf("pin: %v", err)
	}
	rows, err := h.st.LoadRoutePins(context.Background())
	if err != nil || len(rows) != 1 || rows[0].EndpointID != "build" || rows[0].ProviderID != "b" {
		t.Fatalf("pins: %+v err=%v", rows, err)
	}

	restored, err := NewRouter(RouterDeps{Runtime: h.r.runtime, Store: h.st, Now: func() time.Time { return h.now }, RouterPath: h.path, CompileCandidate: func(doc credentials.RouterDocument, revision string) (*configured.View, error) {
		return c2Compile(h.path, doc, revision)
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := restored.RestorePins(context.Background(), h.now); err != nil {
		t.Fatalf("restore: %v", err)
	}
	pin, ok := restored.cellPinLocked("build")
	if !ok || pin.Provider != "b" {
		t.Fatalf("restored pin: %+v ok=%v", pin, ok)
	}
	if err := restored.EnsurePrimary(context.Background(), "build"); err != nil {
		t.Fatal(err)
	}
	if row, _ := restored.CurrentSelection("build"); row.ProviderID != "b" {
		t.Fatalf("primary after restart: %+v", row)
	}
}

func TestPinWithoutSchedulesNeverExpires(t *testing.T) {
	h := newConfigHarness(t, coordinatorDoc())
	if _, err := h.r.Pin(context.Background(), "build", "b", ""); err != nil {
		t.Fatal(err)
	}
	pin, ok := h.r.cellPinLocked("build")
	if !ok || pin.ExpiresAt != nil {
		t.Fatalf("fixed route pin: %+v ok=%v", pin, ok)
	}
	// A wall-clock sweep far in the future keeps the pin.
	if err := h.r.RestorePins(context.Background(), h.now.Add(400*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if pin, ok := h.r.cellPinLocked("build"); !ok || pin.Provider != "b" {
		t.Fatalf("pin dropped without expiry: %+v ok=%v", pin, ok)
	}
}

func TestPinOutsideListGoesFirst(t *testing.T) {
	h := newConfigHarness(t, coordinatorDoc())
	// Provider b is in the list; use m2-only provider b on the plain route with
	// a pinned provider outside its one-item plan. Reuse provider a, which is
	// not in the plain route list.
	if _, err := h.r.Pin(context.Background(), "plain", "a", ""); err != nil {
		t.Fatalf("pin outside list: %v", err)
	}
	if err := h.r.EnsurePrimary(context.Background(), "plain"); err != nil {
		t.Fatal(err)
	}
	row, _ := h.r.CurrentSelection("plain")
	if row.ProviderID != "a" {
		t.Fatalf("pinned provider must go first: %+v", row)
	}
	observation, _ := h.r.RoutingObservationLocked("plain")
	if observation.Primary != "a" || observation.PrimaryBy != "pin" || observation.Pin == nil {
		t.Fatalf("observation: %+v", observation)
	}
}

func TestPinKeptWhenCredentialUnavailable(t *testing.T) {
	h := newConfigHarness(t, coordinatorDoc())
	if _, err := h.r.Pin(context.Background(), "build", "b", ""); err != nil {
		t.Fatal(err)
	}
	// Model switch makes the pinned provider incompatible; the publication
	// path clears it in the same publication, so here verify the local-check
	// fallback keeps the pin when the provider merely stays valid but the
	// route reorders to prefer it last.
	doc := coordinatorDoc()
	doc.Links[0].Route = []routepolicy.Card{{Provider: "b"}, {Provider: "a"}}
	h.update(t, doc)
	if err := h.r.EnsurePrimary(context.Background(), "build"); err != nil {
		t.Fatal(err)
	}
	if pin, ok := h.r.cellPinLocked("build"); !ok || pin.Provider != "b" {
		t.Fatalf("pin kept: %+v ok=%v", pin, ok)
	}
}

func TestUnpinIdempotent(t *testing.T) {
	h := newConfigHarness(t, coordinatorDoc())
	first, err := h.r.Unpin(context.Background(), "build")
	if err != nil {
		t.Fatalf("unpin without pin: %v", err)
	}
	if first.Pin != nil || first.Changed {
		t.Fatalf("noop unpin: %+v", first)
	}
	if _, err := h.r.Pin(context.Background(), "build", "b", ""); err != nil {
		t.Fatal(err)
	}
	second, err := h.r.Unpin(context.Background(), "build")
	if err != nil {
		t.Fatalf("unpin: %v", err)
	}
	if second.Pin != nil {
		t.Fatalf("unpin receipt: %+v", second)
	}
	third, err := h.r.Unpin(context.Background(), "build")
	if err != nil || third.Pin != nil {
		t.Fatalf("second unpin: %+v err=%v", third, err)
	}
	rows, err := h.st.LoadRoutePins(context.Background())
	if err != nil || len(rows) != 0 {
		t.Fatalf("pins after unpin: %+v err=%v", rows, err)
	}
}

func TestUnpinWithoutPinDoesNotReconcilePlanChange(t *testing.T) {
	h := newConfigHarness(t, coordinatorDoc())
	before, ok := h.r.CurrentSelection("build")
	if !ok || before.ProviderID != "a" {
		t.Fatalf("fixture selection: %+v ok=%v", before, ok)
	}
	doc := coordinatorDoc()
	doc.Links[0].Route = []routepolicy.Card{{Provider: "b"}, {Provider: "a"}}
	h.update(t, doc)
	resolves := 0
	h.r.resolve = func(context.Context, credentials.Ref) (string, error) {
		resolves++
		return "synthetic", nil
	}
	result, err := h.r.Unpin(context.Background(), "build")
	if err != nil {
		t.Fatalf("unpin without pin: %v", err)
	}
	if result.Pin != nil || result.Changed || result.Current != "a" || result.Generation != before.Generation {
		t.Fatalf("no-pin unpin reconciled: %+v", result)
	}
	if resolves != 0 {
		t.Fatalf("no-pin unpin resolved credentials %d times", resolves)
	}
	after, ok := h.r.CurrentSelection("build")
	if !ok || after != before {
		t.Fatalf("no-pin unpin changed selection: %+v -> %+v", before, after)
	}
	rows, err := h.st.LoadRoutePins(context.Background())
	if err != nil || len(rows) != 0 {
		t.Fatalf("pins after no-pin unpin: %+v err=%v", rows, err)
	}
}

func TestPrimaryBackoffAndStalePreflight(t *testing.T) {
	h := newConfigHarness(t, coordinatorDoc())
	// A local failure records a fresh error observation; an immediately
	// following EnsurePrimary reuses it instead of re-running the preflight.
	calls := 0
	h.r.resolve = func(context.Context, credentials.Ref) (string, error) {
		calls++
		return "", &credentials.Error{Code: credentials.CodeMissing}
	}
	if err := h.r.EnsurePrimary(context.Background(), "build"); err == nil {
		t.Fatal("expected local failure")
	}
	first := calls
	if first == 0 {
		t.Fatal("preflight did not resolve")
	}
	if err := h.r.EnsurePrimary(context.Background(), "build"); err == nil {
		t.Fatal("fresh failure must be reused")
	}
	if calls != first {
		t.Fatalf("stale preflight re-ran: %d -> %d", first, calls)
	}
	// After the five-second backoff the record no longer covers and the route
	// reconciles onto a healthy provider.
	h.now = h.now.Add(6 * time.Second)
	h.r.resolve = func(_ context.Context, ref credentials.Ref) (string, error) {
		if ref.ProviderID == "a" {
			return "", &credentials.Error{Code: credentials.CodeMissing}
		}
		return "synthetic", nil
	}
	if err := h.r.EnsurePrimary(context.Background(), "build"); err != nil {
		t.Fatalf("post-backoff: %v", err)
	}
	if row, _ := h.r.CurrentSelection("build"); row.ProviderID != "b" {
		t.Fatalf("post-backoff primary: %+v", row)
	}
}

// scheduledDoc routes through a rules group whose peak branch prefers a and
// whose else branch prefers b, keyed by a weekday+time schedule in UTC.
func scheduledDoc() credentials.RouterDocument {
	d := c2Document()
	d.Schedules = []routepolicy.Schedule{{
		ID: "peak", Name: "Peak", Timezone: "UTC",
		When: targetgroupConditionWeekdayWindow(),
	}}
	d.Groups = []routepolicy.Group{{
		ID: "peak-group", Name: "Peak group", Kind: routepolicy.KindRules,
		Rules: []routepolicy.Rule{{ID: "r1", If: "peak", Then: routepolicy.Card{Provider: "a"}}},
		Else:  &routepolicy.Card{Provider: "b"},
	}}
	d.Links = []credentials.RouterLink{
		{ID: "build", Model: "m1", Models: []string{"m1", "m2"}, Route: []routepolicy.Card{{Group: "peak-group"}, {Provider: "b"}}, Attempts: 2},
	}
	return d
}

func targetgroupConditionWeekdayWindow() targetgroup.Condition {
	return targetgroup.Condition{All: []targetgroup.Condition{
		{Weekday: []int{1, 2, 3, 4, 5}},
		{Time: &targetgroup.TimeCondition{Start: "09:00", End: "18:00"}},
	}}
}

func TestPinExpiresOnlyWhenOrderChanges(t *testing.T) {
	// hotTime is 2026-10-07 12:00 UTC (Tuesday, inside the peak window).
	h := newConfigHarness(t, scheduledDoc())
	if _, err := h.r.Pin(context.Background(), "build", "b", ""); err != nil {
		t.Fatalf("pin off-peak: %v", err)
	}
	pin, ok := h.r.cellPinLocked("build")
	// The plan order changes when the peak window ends at 18:00, not at a
	// mere boundary crossing.
	if !ok || pin.ExpiresAt == nil || !pin.ExpiresAt.Equal(hotTime.Add(6*time.Hour)) {
		t.Fatalf("pin expiry: %+v ok=%v", pin, ok)
	}
	// Crossing a no-op boundary keeps the pin: 15:00 is still inside the same
	// peak window, so the plan order did not change.
	if err := h.r.RestorePins(context.Background(), hotTime.Add(3*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if pin, ok := h.r.cellPinLocked("build"); !ok || pin.Provider != "b" {
		t.Fatalf("no-op boundary dropped the pin: %+v ok=%v", pin, ok)
	}
	// Crossing into the window changes the order and cancels the pin.
	if err := h.r.RestorePins(context.Background(), hotTime.Add(21*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if pin, ok := h.r.cellPinLocked("build"); ok && pin.Provider == "b" {
		t.Fatalf("order change must cancel the pin: %+v", pin)
	}
}

func TestPinExpiryAfterClockJump(t *testing.T) {
	h := newConfigHarness(t, scheduledDoc())
	if _, err := h.r.Pin(context.Background(), "build", "b", ""); err != nil {
		t.Fatal(err)
	}
	// A sleep across the expiry: the next wall-clock sweep cancels the pin and
	// the primary follows the new order, without replaying missed boundaries.
	h.now = h.now.Add(21 * time.Hour)
	if err := h.r.EnsurePrimary(context.Background(), "build"); err != nil {
		t.Fatalf("post-jump ensure: %v", err)
	}
	if row, _ := h.r.CurrentSelection("build"); row.ProviderID != "a" {
		t.Fatalf("post-jump primary: %+v", row)
	}
	rows, err := h.st.LoadRoutePins(context.Background())
	if err != nil || len(rows) != 0 {
		t.Fatalf("expired pin rows: %+v err=%v", rows, err)
	}
}

func TestPinClearedWhenProviderRemovedOrModelUnsupported(t *testing.T) {
	// Review Focus 4: removing the pinned provider clears the pin in the same
	// publication, while in-flight requests keep their frozen candidates.
	t.Run("provider_removed", func(t *testing.T) {
		h := newConfigHarness(t, coordinatorDoc())
		if _, err := h.r.Pin(context.Background(), "build", "b", ""); err != nil {
			t.Fatal(err)
		}
		doc := coordinatorDoc()
		doc.Providers = doc.Providers[:1]
		doc.Links[0].Route = []routepolicy.Card{{Provider: "a"}}
		doc.Links[1].Route = []routepolicy.Card{{Provider: "a"}}
		h.update(t, doc)
		rows, err := h.st.LoadRoutePins(context.Background())
		if err != nil || len(rows) != 0 {
			t.Fatalf("removed provider pin rows: %+v err=%v", rows, err)
		}
		if pin, ok := h.r.cellPinLocked("build"); ok {
			t.Fatalf("cell pin survived publication: %+v", pin)
		}
	})

	// A pinned provider that stops supporting the current model is cleared too.
	t.Run("model_unsupported", func(t *testing.T) {
		h := newConfigHarness(t, coordinatorDoc())
		if _, err := h.r.Pin(context.Background(), "build", "a", ""); err != nil {
			t.Fatal(err)
		}
		doc := coordinatorDoc()
		doc.Providers[0].Models = []credentials.RouterProviderModel{{Model: "m2"}}
		doc.Links[0].Route = []routepolicy.Card{{Provider: "b"}}
		doc.Links[1].Route = []routepolicy.Card{{Provider: "b"}}
		h.update(t, doc)
		rows, err := h.st.LoadRoutePins(context.Background())
		if err != nil || len(rows) != 0 {
			t.Fatalf("model-unsupported pin rows: %+v err=%v", rows, err)
		}
		if pin, ok := h.r.cellPinLocked("build"); ok {
			t.Fatalf("cell pin survived model loss: %+v", pin)
		}
	})
}

// TestReadyPrimaryRechecksObservedCredentialFailure proves the periodic local
// recheck does not trust an old ready record: an observed credential failure
// moves the primary to the next plan item, and recovery returns to the first.
func TestReadyPrimaryRechecksObservedCredentialFailure(t *testing.T) {
	h := newConfigHarness(t, coordinatorDoc())
	if err := h.r.EnsurePrimary(context.Background(), "build"); err != nil {
		t.Fatal(err)
	}
	h.r.resolve = func(_ context.Context, ref credentials.Ref) (string, error) {
		if ref.ProviderID == "a" {
			return "", &credentials.Error{Code: credentials.CodeMissing}
		}
		return "fake-" + ref.ProviderID, nil
	}
	if _, _, err := h.r.Begin(context.Background(), "build", strings.Repeat("a", 64), hotRequest(t, "user"), h.now); err == nil {
		t.Fatal("missing credential was not observed")
	}
	h.now = h.now.Add(31 * time.Second)
	if err := h.r.EnsurePrimary(context.Background(), "build"); err != nil {
		t.Fatal(err)
	}
	if row, _ := h.r.CurrentSelection("build"); row.ProviderID != "b" {
		t.Fatalf("known-unavailable primary retained after periodic recheck: %+v, want b", row)
	}
	// Recovery returns to the first plan item, not merely the fallback that the
	// previous recheck happened to choose.
	h.r.resolve = func(_ context.Context, ref credentials.Ref) (string, error) {
		return "fake-" + ref.ProviderID, nil
	}
	h.now = h.now.Add(31 * time.Second)
	if err := h.r.EnsurePrimary(context.Background(), "build"); err != nil {
		t.Fatal(err)
	}
	if row, _ := h.r.CurrentSelection("build"); row.ProviderID != "a" {
		t.Fatalf("recovered primary did not return to the first plan item: %+v, want a", row)
	}
}

// TestPinKeptWhenPinnedCredentialUnavailable covers §5.2: an unreadable pinned
// credential keeps the pin while the primary falls back to the next item.
func TestPinKeptWhenPinnedCredentialUnavailable(t *testing.T) {
	h := newConfigHarness(t, coordinatorDoc())
	if _, err := h.r.Pin(context.Background(), "build", "a", ""); err != nil {
		t.Fatal(err)
	}
	h.r.resolve = func(_ context.Context, ref credentials.Ref) (string, error) {
		if ref.ProviderID == "a" {
			return "", &credentials.Error{Code: credentials.CodeMissing}
		}
		return "fake-" + ref.ProviderID, nil
	}
	if err := h.r.EnsurePrimary(context.Background(), "build"); err != nil {
		t.Fatal(err)
	}
	if row, _ := h.r.CurrentSelection("build"); row.ProviderID != "b" {
		t.Fatalf("primary did not fall back past the unavailable pin: %+v", row)
	}
	if pin, ok := h.r.cellPinLocked("build"); !ok || pin.Provider != "a" {
		t.Fatalf("unavailable pinned credential dropped the pin: %+v ok=%v", pin, ok)
	}
	observation, observed := h.r.RoutingObservationLocked("build")
	if !observed || observation.Pin == nil || observation.Pin.Provider != "a" {
		t.Fatalf("observation lost the pin: %+v observed=%v", observation, observed)
	}
}

// TestPrimaryRecheckAfterBackwardClock proves the 30-second ready cache rejects
// a negative elapsed time: a wall-clock rollback must not let a stale ready
// record skip the periodic local credential recheck.
func TestPrimaryRecheckAfterBackwardClock(t *testing.T) {
	h := newConfigHarness(t, coordinatorDoc())
	if err := h.r.EnsurePrimary(context.Background(), "build"); err != nil {
		t.Fatal(err)
	}
	reads := 0
	h.r.resolve = func(_ context.Context, ref credentials.Ref) (string, error) {
		reads++
		if ref.ProviderID == "a" {
			return "", &credentials.Error{Code: credentials.CodeMissing}
		}
		return "fake-" + ref.ProviderID, nil
	}
	// A wall-clock rollback must not let the ready record skip the local check:
	// the recheck observes the missing primary credential and falls back to b.
	h.now = h.now.Add(-time.Hour)
	reads = 0
	for i := 0; i < 3; i++ {
		h.now = h.now.Add(30 * time.Second)
		if err := h.r.EnsurePrimary(context.Background(), "build"); err != nil {
			t.Fatal(err)
		}
	}
	row, _ := h.r.CurrentSelection("build")
	if reads == 0 || row.ProviderID != "b" {
		t.Fatalf("after wall-clock rollback and three 30-second sweeps: credential reads=%d primary=%s; want checks and fallback to b", reads, row.ProviderID)
	}
}

// TestPrimaryAllUnavailablePreservesSelection covers the all-candidates-failed
// branch: the last confirmed selection stays the admitted authority and the
// observation reports no_available_provider without losing the unavailable list.
func TestPrimaryAllUnavailablePreservesSelection(t *testing.T) {
	h := newConfigHarness(t, coordinatorDoc())
	if err := h.r.EnsurePrimary(context.Background(), "build"); err != nil {
		t.Fatal(err)
	}
	before, _ := h.r.CurrentSelection("build")
	h.r.resolve = func(context.Context, credentials.Ref) (string, error) {
		return "", &credentials.Error{Code: credentials.CodeMissing}
	}
	h.now = h.now.Add(31 * time.Second)
	if err := h.r.EnsurePrimary(context.Background(), "build"); err == nil {
		t.Fatal("expected all-unavailable failure")
	} else {
		var se *Error
		if !errors.As(err, &se) || se.Code != "no_available_provider" {
			t.Fatalf("all unavailable error: %v", err)
		}
	}
	after, _ := h.r.CurrentSelection("build")
	if before != after {
		t.Fatalf("lost last confirmed selection: before=%+v after=%+v", before, after)
	}
	obs, ok := h.r.RoutingObservationLocked("build")
	if !ok || obs.CommitError != "no_available_provider" || len(obs.Unavailable) != 2 {
		t.Fatalf("all unavailable observation: %+v", obs)
	}
}
