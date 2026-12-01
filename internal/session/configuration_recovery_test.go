package session

import (
	"context"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"sluice/internal/credentials"
	"sluice/internal/routepolicy"
	"sluice/internal/store"
)

func TestConfigAlignmentRecoveryKeepsDurableGeneration(t *testing.T) {
	for _, failure := range []string{"save", "deadline", "saved_then_deadline"} {
		for _, recovery := range []string{"put", "switch", "restart"} {
			t.Run(failure+"/"+recovery, func(t *testing.T) {
				h := newConfigHarness(t, c2Document())
				ctx := context.Background()
				for _, id := range []string{"b", "a"} {
					if _, err := h.r.Pin(ctx, "build", id, ""); err != nil {
						t.Fatal(err)
					}
				}
				old, _ := h.r.CurrentSelection("build")
				if old.ProviderID != "a" || old.Generation != 3 {
					t.Fatal("fixture generation")
				}
				switch failure {
				case "save":
					h.r.saveSelection = func(context.Context, store.EndpointSelection) error { return hotExternalError{} }
				case "deadline":
					h.r.writeRouter = func(ctx context.Context, path string, doc credentials.RouterDocument) (credentials.AccountWriteResult, error) {
						result, err := credentials.WriteRouterContext(ctx, path, doc)
						result.CommittedAt = result.CommittedAt.Add(-6 * time.Second)
						return result, err
					}
				case "saved_then_deadline":
					h.r.saveSelection = func(ctx context.Context, row store.EndpointSelection) error {
						if err := h.st.PutEndpointSelection(ctx, row); err != nil {
							return err
						}
						// The write committed but finalization can no longer publish.
						return context.DeadlineExceeded
					}
				}
				doc := c2Document()
				doc.Providers[0].Models = []credentials.RouterProviderModel{}
				doc.Links[0].Route = []routepolicy.Card{}
				result := h.update(t, doc)
				if !slices.Contains(result.Warnings, selectionNotPersistedWarning) {
					t.Fatal("missing failure warning")
				}
				if _, ok := h.r.CurrentSelection("build"); ok {
					t.Fatal("failed alignment remains usable")
				}
				_, _, err := h.r.Begin(ctx, "build", strings.Repeat("a", 64), hotRequest(t, "user"), h.now)
				hotCode(t, err, "store_unavailable")
				durable, err := h.st.LoadEndpointSelection(ctx, "build")
				if err != nil {
					t.Fatal(err)
				}
				if failure == "saved_then_deadline" {
					if durable.ProviderID != "b" || durable.Generation != 4 {
						t.Fatal("write did not commit")
					}
				} else if durable != old {
					t.Fatal("failed save changed durable authority")
				}
				h.r.saveSelection, h.r.writeRouter = h.st.PutEndpointSelection, credentials.WriteRouterContext
				switch recovery {
				case "put":
					h.update(t, doc)
				case "switch":
					result, err := h.r.Pin(ctx, "build", "b", "")
					if err != nil || !result.Changed || result.Previous != "" || result.Generation != 4 {
						t.Fatalf("recovery receipt: %+v %v", result, err)
					}
				case "restart":
					h.r, err = NewRouter(RouterDeps{Runtime: NewRuntime(h.r.runtime.Load()), Store: h.st, Now: func() time.Time { return h.now }})
					if err != nil {
						t.Fatal(err)
					}
				}
				current, ok := h.r.CurrentSelection("build")
				durable, err = h.st.LoadEndpointSelection(ctx, "build")
				if !ok || err != nil || current != durable || current.ProviderID != "b" || current.Generation != 4 {
					t.Fatalf("recovery reset generation: current=%+v durable=%+v err=%v", current, durable, err)
				}
				if request := h.begin(t, "user"); request.Current.Generation != 4 {
					t.Fatal("admission generation reset")
				}
			})
		}
	}
}

func TestConfigAlignmentRecoveryCannotBypassExhaustion(t *testing.T) {
	h := newConfigHarness(t, c2Document())
	ctx := context.Background()
	row, _ := h.r.CurrentSelection("build")
	row.Generation = math.MaxInt64
	if err := h.st.PutEndpointSelection(ctx, row); err != nil {
		t.Fatal(err)
	}
	h.r.publishSelection(h.r.selections["build"], &row)
	doc := c2Document()
	doc.Providers[0].Models = []credentials.RouterProviderModel{}
	doc.Links[0].Route = []routepolicy.Card{}
	for i := 0; i < 2; i++ {
		result := h.update(t, doc)
		if !slices.Contains(result.Warnings, selectionNotPersistedWarning) {
			t.Error("exhausted alignment lacks warning")
		}
		if _, ok := h.r.CurrentSelection("build"); ok {
			t.Error("exhausted selection became usable")
		}
	}
	_, err := h.r.Pin(ctx, "build", "b", "")
	hotCode(t, err, "store_unavailable")
	durable, err := h.st.LoadEndpointSelection(ctx, "build")
	if err != nil || durable != row {
		t.Fatal("exhausted durable authority overwritten", durable, err)
	}
	_, err = NewRouter(RouterDeps{Runtime: NewRuntime(h.r.runtime.Load()), Store: h.st})
	hotCode(t, err, "store_unavailable")
}

func TestConfigAlignmentRecoveryClearsAuthorityForRealAbsence(t *testing.T) {
	for _, absence := range []string{"no_providers", "deleted_link"} {
		t.Run(absence, func(t *testing.T) {
			h := newConfigHarness(t, c2Document())
			first := h.begin(t, "user")
			h.r.End(first, h.now, nil, false)
			for _, id := range []string{"b", "a"} {
				if _, err := h.r.Pin(context.Background(), "build", id, ""); err != nil {
					t.Fatal(err)
				}
			}
			h.r.saveSelection = func(context.Context, store.EndpointSelection) error { return hotExternalError{} }
			doc := c2Document()
			doc.Providers[0].Models = []credentials.RouterProviderModel{}
			doc.Links[0].Route = []routepolicy.Card{}
			h.update(t, doc)
			h.r.saveSelection = h.st.PutEndpointSelection
			if absence == "no_providers" {
				for i := range doc.Providers {
					doc.Providers[i].Models = []credentials.RouterProviderModel{}
				}
			} else {
				doc.Links = []credentials.RouterLink{}
			}
			h.update(t, doc)
			if _, err := h.st.LoadEndpointSelection(context.Background(), "build"); !storeMissing(err) {
				t.Fatal("real absence retained selection", err)
			}
			_, err := h.st.LoadTurnBinding(context.Background(), first.SessionHMAC, "build")
			if absence == "deleted_link" && !storeMissing(err) || absence == "no_providers" && err != nil {
				t.Fatal("absence changed binding semantics", err)
			}
			h.update(t, c2Document())
			row, ok := h.r.CurrentSelection("build")
			if !ok || row.ProviderID != "a" || row.Generation != 1 {
				t.Fatal("real absence inherited old authority", row)
			}
		})
	}
}
