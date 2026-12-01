package session

import (
	"context"
	"errors"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/routepolicy"
	"sluice/internal/store"
)

func TestConfigConcurrentPUTAndModelSwitchSerialize(t *testing.T) {
	for _, second := range []string{"put", "model"} {
		t.Run(second, func(t *testing.T) {
			h := newConfigHarness(t, c2Document())
			base := h.r.runtime.Load().Revision()
			d := c2Document()
			d.Links[0].Model = "m2"
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			defer unblock()
			calls := 0
			h.r.writeRouter = func(ctx context.Context, path string, doc credentials.RouterDocument) (credentials.AccountWriteResult, error) {
				calls++
				if calls == 1 {
					close(entered)
					<-release
				}
				return credentials.WriteRouterContext(ctx, path, doc)
			}
			firstDone := make(chan error, 1)
			go func() {
				_, err := h.r.PutConfig(context.Background(), ConfigUpdate{BaseRevision: base, Models: d.Models, Providers: d.Providers, Links: d.Links})
				firstDone <- err
			}()
			mutAwait(t, entered, "first writer")
			if h.r.runtime.DecisionRW.TryRLock() {
				h.r.runtime.DecisionRW.RUnlock()
				t.Fatal("rename does not own decision WRITE lock")
			}
			if h.r.runtime.MutationMu.TryLock() {
				h.r.runtime.MutationMu.Unlock()
				t.Fatal("rename does not own mutation lock")
			}
			secondDone := make(chan error, 1)
			go func() {
				var err error
				if second == "put" {
					_, err = h.r.PutConfig(context.Background(), ConfigUpdate{BaseRevision: base, Models: d.Models, Providers: d.Providers, Links: d.Links})
				} else {
					_, err = h.r.SwitchModel(context.Background(), "build", "m1")
				}
				secondDone <- err
			}()
			unblock()
			if err := mutAwait(t, firstDone, "first commit"); err != nil {
				t.Fatal(err)
			}
			err := mutAwait(t, secondDone, "second mutation")
			if second == "put" {
				hotCode(t, err, CodeConfigConflict)
				if calls != 1 {
					t.Fatal("conflicting edit wrote")
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				ep, _ := h.r.graph().Endpoint("build")
				if ep.Model != "m1" || calls != 2 {
					t.Fatal("model switch did not serialize after PUT")
				}
			}
			_, err = h.r.PutConfig(context.Background(), ConfigUpdate{BaseRevision: base, Models: d.Models, Providers: d.Providers, Links: d.Links})
			hotCode(t, err, CodeConfigConflict)
		})
	}
}

func TestConfigSwitchPreflightCannotCommitToRecreatedCell(t *testing.T) {
	h := newConfigHarness(t, c2Document())
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	h.r.resolve = func(ctx context.Context, ref credentials.Ref) (string, error) {
		if ref.ProviderID == "b" {
			close(entered)
			<-release
		}
		return credentials.Resolve(ctx, ref)
	}
	done := make(chan error, 1)
	go func() { _, err := h.r.Pin(context.Background(), "build", "b", ""); done <- err }()
	mutAwait(t, entered, "selection preflight")
	d := c2Document()
	d.Links = []credentials.RouterLink{}
	h.update(t, d)
	d.Links = c2Document().Links
	h.update(t, d)
	unblock()
	hotCode(t, mutAwait(t, done, "stale switch"), "endpoint_not_found")
	row, _ := h.r.CurrentSelection("build")
	persisted, err := h.st.LoadEndpointSelection(context.Background(), "build")
	if err != nil || row.ProviderID != "a" || row.Generation != 1 || persisted != row {
		t.Fatal("stale preflight persisted to new link")
	}
}

func TestConfigFinalizationIsCoreOwnedAndSharesRenameDeadline(t *testing.T) {
	for _, expired := range []bool{false, true} {
		t.Run(map[bool]string{false: "client_cancelled", true: "budget_consumed"}[expired], func(t *testing.T) {
			h := newConfigHarness(t, c2Document())
			oldView := h.r.runtime.Load()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var committedAt time.Time
			h.r.writeRouter = func(ctx context.Context, path string, doc credentials.RouterDocument) (credentials.AccountWriteResult, error) {
				result, err := credentials.WriteRouterContext(ctx, path, doc)
				if err != nil {
					return result, err
				}
				if h.r.runtime.Load() != oldView {
					t.Fatal("publication preceded writer return")
				}
				cancel()
				if expired {
					result.CommittedAt = result.CommittedAt.Add(-6 * time.Second)
				}
				committedAt = result.CommittedAt
				result.Warnings = []string{"accounts_directory_sync_failed", "accounts_directory_sync_failed"}
				return result, nil
			}
			var deadlines []time.Time
			h.r.saveSelection = func(ctx context.Context, row store.EndpointSelection) error {
				if h.r.runtime.Load() == oldView {
					t.Fatal("selection persistence preceded view publication")
				}
				deadline, ok := ctx.Deadline()
				if !ok || ctx.Err() != nil || deadline != committedAt.Add(5*time.Second) {
					t.Fatal("client context or separate deadline owns finalization")
				}
				deadlines = append(deadlines, deadline)
				return h.st.PutEndpointSelection(ctx, row)
			}
			d := c2Document()
			d.Providers[0].Models = []credentials.RouterProviderModel{}
			extra := d.Links[0]
			extra.ID = "other"
			extra.Route = []routepolicy.Card{}
			d.Links[0].Route = []routepolicy.Card{}
			d.Links = append(d.Links, extra)
			result, err := h.r.PutConfig(ctx, ConfigUpdate{BaseRevision: oldView.Revision(), Models: d.Models, Providers: d.Providers, Links: d.Links})
			if err != nil {
				t.Fatal("post-rename cancellation rolled back success", err)
			}
			if h.r.runtime.Load() == oldView || result.Revision == oldView.Revision() {
				t.Fatal("committed candidate not published")
			}
			if result.Warnings[0] != "accounts_directory_sync_failed" {
				t.Fatal("directory sync warning order lost")
			}
			row, present := h.r.CurrentSelection("build")
			if expired {
				if present || len(result.Warnings) != 2 || result.Warnings[1] != selectionNotPersistedWarning || len(deadlines) != 0 {
					t.Fatal("expired budget published selection", result)
				}
			} else {
				if !present || row.ProviderID != "b" || len(deadlines) != 2 || deadlines[0] != deadlines[1] {
					t.Fatal("core-owned alignment did not complete", result)
				}
			}
		})
	}
}

func TestConfigPrecommitBudgetOrWriterFailureLeavesEverything(t *testing.T) {
	for _, mode := range []string{"budget", "writer", "cancelled"} {
		t.Run(mode, func(t *testing.T) {
			h := newConfigHarness(t, c2Document())
			before, _ := os.ReadFile(h.path)
			view := h.r.runtime.Load()
			row, _ := h.r.CurrentSelection("build")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			switch mode {
			case "budget":
				h.r.validateCandidate = func(*configured.View) error { return hotExternalError{} }
			case "writer":
				h.r.writeRouter = func(context.Context, string, credentials.RouterDocument) (credentials.AccountWriteResult, error) {
					return credentials.AccountWriteResult{}, hotExternalError{}
				}
			case "cancelled":
				cancel()
			}
			d := c2Document()
			d.Providers[0].Models = []credentials.RouterProviderModel{}
			_, err := h.r.PutConfig(ctx, ConfigUpdate{BaseRevision: view.Revision(), Models: d.Models, Providers: d.Providers, Links: d.Links})
			if err == nil {
				t.Fatal("precommit failure succeeded")
			}
			after, _ := os.ReadFile(h.path)
			current, _ := h.r.CurrentSelection("build")
			persisted, loadErr := h.st.LoadEndpointSelection(context.Background(), "build")
			if string(before) != string(after) || view != h.r.runtime.Load() || row != current || persisted != row || loadErr != nil {
				t.Fatal("precommit failure changed authority")
			}
		})
	}
}

func waitForGoroutineStack(t *testing.T, needle string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		buffer := make([]byte, 1<<20)
		n := runtime.Stack(buffer, true)
		if strings.Contains(string(buffer[:n]), needle) {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("goroutine never reached %s", needle)
}

func TestConfigCellLifecycleConcurrentReaders(t *testing.T) {
	h := newConfigHarness(t, c2Document())
	stop := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		for {
			select {
			case <-stop:
				done <- nil
				return
			default:
			}
			h.r.CurrentSelection("build")
			_, err := h.r.Pin(context.Background(), "build", "a", "")
			if err != nil {
				var e *Error
				if !errors.As(err, &e) || (e.Code != "endpoint_not_found" && e.Code != "provider_not_in_endpoint") {
					done <- err
					return
				}
			}
		}
	}()
	for i := 0; i < 20; i++ {
		d := c2Document()
		if i%2 == 0 {
			d.Links = []credentials.RouterLink{}
		}
		h.update(t, d)
	}
	close(stop)
	if err := mutAwait(t, done, "cell readers"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.r.Begin(context.Background(), "build", strings.Repeat("f", 64), hotRequest(t, "user"), h.now); err != nil {
		t.Fatal("new cell cannot admit", err)
	}
}

// A configuration publication applies the effective global concurrency to the
// installed observer under the same DecisionRW write section; an unrelated
// switch and a rejected edit never invoke it with a stale value.
func TestConfigPublicationAppliesGlobalConcurrency(t *testing.T) {
	h := newConfigHarness(t, c2Document())
	var got []int
	h.r.runtime.SetGlobalLimitObserver(func(value int) { got = append(got, value) })
	doc := c2Document()
	value := 16
	result, err := h.r.PutConfig(context.Background(), ConfigUpdate{BaseRevision: h.r.runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links, MaxConcurrentRequests: &value})
	if err != nil || len(got) != 1 || got[0] != 16 {
		t.Fatalf("global publication = %v, result=%+v err=%v", got, result, err)
	}
	if h.r.graph().MaxConcurrentRequests() != 16 {
		t.Fatalf("graph max = %d", h.r.graph().MaxConcurrentRequests())
	}
	// Omission keeps the published 16, so no observer call resets the default.
	doc = c2Document()
	if _, err := h.r.PutConfig(context.Background(), ConfigUpdate{BaseRevision: h.r.runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links}); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[1] != 16 {
		t.Fatalf("omitted PUT published %v, want 16", got)
	}
	// The explicit default restores 32 and reaches the limiter observer.
	restore := 32
	if _, err := h.r.PutConfig(context.Background(), ConfigUpdate{BaseRevision: h.r.runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links, MaxConcurrentRequests: &restore}); err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[2] != 32 {
		t.Fatalf("restore published %v, want 32", got)
	}
	staleValue := 8
	stale := c2Document()
	_, err = h.r.PutConfig(context.Background(), ConfigUpdate{BaseRevision: strings.Repeat("f", 64), Models: stale.Models, Providers: stale.Providers, Links: stale.Links, MaxConcurrentRequests: &staleValue})
	hotCode(t, err, CodeConfigConflict)
	if len(got) != 3 {
		t.Fatalf("rejected edit published %v", got)
	}
}
