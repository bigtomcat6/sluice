package session

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
	"sluice/internal/store"
	"sluice/internal/targetgroup"
)

func allocationConfigDocument() credentials.RouterDocument {
	doc := credentials.EmptyRouter()
	doc.Version = credentials.RouterVersionCurrent
	doc.Models = []credentials.RouterModel{
		{ID: "m1", ContextLimit: 1000, OutputLimit: 100},
		{ID: "m2", ContextLimit: 2000, OutputLimit: 200},
	}
	for _, id := range []string{"a", "b", "c"} {
		doc.Providers = append(doc.Providers, credentials.RouterProvider{
			ID: id, BaseURL: "https://fake.invalid/" + id + "/v1", Protocol: protocol.OpenAIChat,
			Auth: credentials.RouterAuth{Type: credentials.AuthTypeAPI, Key: "fake-" + id},
			Models: []credentials.RouterProviderModel{
				{Model: "m1", Upstream: id + "-one"},
				{Model: "m2", Upstream: id + "-two"},
			},
		})
	}
	doc.Links = []credentials.RouterLink{
		{ID: "alpha", Model: "m1", Models: []string{"m1", "m2"}, Attempts: 2, Route: []routepolicy.Card{{Group: "outer"}}},
		{ID: "beta", Model: "m1", Models: []string{"m1", "m2"}, Attempts: 2, Route: []routepolicy.Card{{Group: "other"}}},
	}
	doc.Schedules = []routepolicy.Schedule{{
		ID: "day", Name: "Day", Timezone: "UTC",
		When: targetgroup.Condition{Time: &targetgroup.TimeCondition{Start: "09:00", End: "18:00"}},
	}}
	doc.Groups = []routepolicy.Group{
		{ID: "chooser", Name: "Chooser", Kind: routepolicy.KindRules,
			Rules: []routepolicy.Rule{{ID: "r-day", If: "day", Then: routepolicy.Card{Provider: "a"}}},
			Else:  &routepolicy.Card{Provider: "b"}},
		{ID: "inner", Name: "Inner", Kind: routepolicy.KindAllocation, Mode: "sequential",
			Members: []routepolicy.Card{{Provider: "a"}, {Provider: "b"}}},
		{ID: "outer", Name: "Outer", Kind: routepolicy.KindAllocation, Mode: "balanced",
			Members: []routepolicy.Card{{Group: "chooser"}, {Group: "inner"}, {Provider: "c"}}},
		{ID: "other", Name: "Other", Kind: routepolicy.KindAllocation, Mode: "sequential",
			Members: []routepolicy.Card{{Provider: "b"}, {Provider: "c"}}},
	}
	return doc
}

func allocationConfigGroup(doc *credentials.RouterDocument, id string) *routepolicy.Group {
	for i := range doc.Groups {
		if doc.Groups[i].ID == id {
			return &doc.Groups[i]
		}
	}
	return nil
}

// allocationConfigWithoutProviderA removes one upstream and rewrites every
// group that reachable links reference, so the current default selection is no
// longer a valid route after publication.
func allocationConfigWithoutProviderA() credentials.RouterDocument {
	doc := allocationConfigDocument()
	doc.Providers = doc.Providers[1:]
	chooser := allocationConfigGroup(&doc, "chooser")
	chooser.Rules[0].Then = routepolicy.Card{Provider: "b"}
	chooser.Else = &routepolicy.Card{Provider: "c"}
	allocationConfigGroup(&doc, "inner").Members = []routepolicy.Card{{Provider: "b"}, {Provider: "c"}}
	allocationConfigGroup(&doc, "outer").Members = []routepolicy.Card{{Group: "chooser"}, {Group: "inner"}, {Provider: "c"}}
	return doc
}

type allocationConfigHarness struct {
	r              *Router
	st             *store.Store
	db             *sql.DB
	dir, path, dsn string
	now            time.Time
}

func openAllocationConfigStore(t *testing.T, path string) (*store.Store, *sql.DB) {
	t.Helper()
	st, err := openSeededStore(path)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		st.Close()
		t.Fatal(err)
	}
	return st, db
}

func newAllocationConfigHarness(t *testing.T, doc credentials.RouterDocument, revision string) *allocationConfigHarness {
	t.Helper()
	h := &allocationConfigHarness{dir: t.TempDir(), now: hotTime}
	h.path = filepath.Join(h.dir, "router.json")
	h.dsn = filepath.Join(h.dir, "router.db")
	if _, err := credentials.WriteRouter(h.path, doc); err != nil {
		t.Fatal(err)
	}
	view, err := c2Compile(h.path, doc, revision)
	if err != nil {
		t.Fatal(err)
	}
	h.st, h.db = openAllocationConfigStore(t, h.dsn)
	h.r = h.newRouter(t, view)
	t.Cleanup(func() { h.db.Close(); h.st.Close() })
	return h
}

func (h *allocationConfigHarness) newRouter(t *testing.T, view *configured.View) *Router {
	t.Helper()
	runtime := NewRuntime(view)
	r, err := NewRouter(RouterDeps{
		Runtime: runtime, Store: h.st, Now: func() time.Time { return h.now }, RouterPath: h.path,
		CompileCandidate: func(doc credentials.RouterDocument, revision string) (*configured.View, error) {
			return c2Compile(h.path, doc, revision)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func (h *allocationConfigHarness) reopen(t *testing.T, revision string) {
	t.Helper()
	h.db.Close()
	h.st.Close()
	doc, err := credentials.ReadRouter(h.path)
	if err != nil {
		t.Fatal(err)
	}
	view, err := c2Compile(h.path, doc, revision)
	if err != nil {
		t.Fatal(err)
	}
	h.st, h.db = openAllocationConfigStore(t, h.dsn)
	h.r = h.newRouter(t, view)
}

func (h *allocationConfigHarness) put(t *testing.T, doc credentials.RouterDocument) (ConfigMutationResult, error) {
	t.Helper()
	return h.putContext(t, context.Background(), doc)
}

func (h *allocationConfigHarness) putContext(t *testing.T, ctx context.Context, doc credentials.RouterDocument) (ConfigMutationResult, error) {
	t.Helper()
	schedules := append([]routepolicy.Schedule(nil), doc.Schedules...)
	groups := append([]routepolicy.Group(nil), doc.Groups...)
	return h.r.PutConfig(ctx, ConfigUpdate{
		BaseRevision: h.r.runtime.Load().Revision(),
		Models:       doc.Models, Providers: doc.Providers, Links: doc.Links,
		Schedules: &schedules, Groups: &groups,
	})
}

func (h *allocationConfigHarness) mustPut(t *testing.T, doc credentials.RouterDocument) ConfigMutationResult {
	t.Helper()
	result, err := h.put(t, doc)
	if err != nil {
		t.Fatalf("put configuration: %v", err)
	}
	return result
}

func allocationEpochMap(view AllocationPublicationView) map[string]int64 {
	out := make(map[string]int64, len(view.Epochs))
	for _, epoch := range view.Epochs {
		out[epoch.EndpointID+"/"+epoch.GroupID] = epoch.Epoch
	}
	return out
}

func requireAllocationReady(t *testing.T, r *Router) AllocationPublicationView {
	t.Helper()
	view := r.AllocationPublication()
	if view.Phase != AllocationPublicationReady {
		t.Fatalf("allocation publication phase: %s", view.Phase)
	}
	if err := r.AllocationFence(); err != nil {
		t.Fatalf("allocation fence: %v", err)
	}
	return view
}

func requireAllocationNotReady(t *testing.T, r *Router) {
	t.Helper()
	if phase := r.AllocationPublication().Phase; phase == AllocationPublicationReady {
		t.Fatal("allocation publication unexpectedly ready")
	}
	var e *Error
	if err := r.AllocationFence(); !errors.As(err, &e) || e.Code != CodeAllocationPublicationPending {
		t.Fatalf("allocation fence did not reject unsettled publication: %v", err)
	}
}

func allocationRulesFor(t *testing.T, path string, doc credentials.RouterDocument) []routepolicy.RuleIdentity {
	t.Helper()
	view, err := c2Compile(path, doc, strings.Repeat("9", 64))
	if err != nil {
		t.Fatal(err)
	}
	return view.Graph().AllocationRules()
}

func allocationPendingSQL(t *testing.T, db *sql.DB) (base, candidate sql.NullString) {
	t.Helper()
	if err := db.QueryRow(`SELECT pending_base_disk_revision,pending_candidate_disk_revision FROM allocation_publication WHERE singleton=1`).Scan(&base, &candidate); err != nil {
		t.Fatal(err)
	}
	return base, candidate
}

// TestAllocationPublicationRestoreNotifiesWaiters proves that a failed
// allocation publication restores the previous memory state through the same
// wake bridge as every normal store. A waiter subscribed while the candidate is
// pending must not stay asleep on the restored state.
func TestAllocationPublicationRestoreNotifiesWaiters(t *testing.T) {
	h := newAllocationConfigHarness(t, allocationConfigDocument(), strings.Repeat("a", 64))
	before := requireAllocationReady(t, h.r)
	realCompile := h.r.compileCandidate
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	h.r.compileCandidate = func(doc credentials.RouterDocument, revision string) (*configured.View, error) {
		for _, model := range doc.Models {
			if model.Name == "restore-failure" {
				once.Do(func() { close(entered) })
				<-release
				return nil, errors.New("synthetic restore failure")
			}
		}
		return realCompile(doc, revision)
	}
	next := allocationConfigDocument()
	next.Models[0].Name = "restore-failure"
	done := make(chan error, 1)
	go func() {
		_, err := h.put(t, next)
		done <- err
	}()
	<-entered
	if phase := h.r.AllocationPublication().Phase; phase != AllocationPublicationPending {
		t.Fatalf("publication phase before restore = %s", phase)
	}
	restoredWake := h.r.AllocationPublicationChanged()
	select {
	case <-restoredWake:
		t.Fatal("restored state notified before it was installed")
	default:
	}
	close(release)
	if err := <-done; err == nil {
		t.Fatal("failed publication unexpectedly succeeded")
	}
	if after := requireAllocationReady(t, h.r); !reflect.DeepEqual(before, after) {
		t.Fatalf("restored publication = %+v, want %+v", after, before)
	}
	select {
	case <-restoredWake:
	case <-time.After(time.Second):
		t.Fatal("restoring the previous publication did not wake waiters")
	}
}

// TestAllocationPublicationChangedGeneration pins the one-channel-per-state
// bridge: a notify closes and replaces the current generation, every caller
// observes the same open generation, and the replacement stays open.
func TestAllocationPublicationChangedGeneration(t *testing.T) {
	var nilRouter *Router
	if changed := nilRouter.AllocationPublicationChanged(); changed != nil {
		t.Fatal("nil router returned a publication channel")
	}
	h := newAdmissionHarness(t, nil)
	first := h.r.AllocationPublicationChanged()
	if second := h.r.AllocationPublicationChanged(); second != first {
		t.Fatal("one publication generation was not shared by callers")
	}
	h.r.storeAllocationPublication(AllocationPublicationReady, "generation", nil)
	select {
	case <-first:
	default:
		t.Fatal("publication store did not close the current generation")
	}
	next := h.r.AllocationPublicationChanged()
	if next == first {
		t.Fatal("publication store did not replace the closed generation")
	}
	select {
	case <-next:
		t.Fatal("the replacement publication generation was already closed")
	default:
	}
}

// TestAllocationEpochPublicationRecovery covers every prepared-publication
// boundary with real private files, a real SQLite store and the production
// startup entry: stage, file save, same-source read/resolve and memory publish.
func TestAllocationEpochPublicationRecovery(t *testing.T) {
	ctx := context.Background()

	t.Run("stage before write recovers the base document", func(t *testing.T) {
		h := newAllocationConfigHarness(t, allocationConfigDocument(), strings.Repeat("a", 64))
		base := requireAllocationReady(t, h.r)
		baseEpochs := allocationEpochMap(base)
		_, baseDigest, err := credentials.ReadRouterSnapshot(h.path)
		if err != nil {
			t.Fatal(err)
		}
		candidate := allocationConfigDocument()
		allocationConfigGroup(&candidate, "outer").Mode = "sequential"
		candidateDigest, err := credentials.RouterWriteDigest(candidate)
		if err != nil {
			t.Fatal(err)
		}
		if err := h.st.StageAllocationRules(ctx, store.AllocationPublication{
			BaseDiskRevision: baseDigest, CandidateDiskRevision: candidateDigest,
			Rules: allocationRulesFor(t, h.path, candidate),
		}); err != nil {
			t.Fatal(err)
		}
		// Crash before the atomic save: restart still sees the base bytes.
		h.reopen(t, strings.Repeat("b", 64))
		recovered := requireAllocationReady(t, h.r)
		if _, candidatePending := allocationPendingSQL(t, h.db); candidatePending.Valid {
			t.Fatal("base recovery kept a prepared journal")
		}
		if got := allocationEpochMap(recovered); !reflect.DeepEqual(got, baseEpochs) {
			t.Fatalf("base recovery moved epochs: %v != %v", got, baseEpochs)
		}
	})

	t.Run("write before resolve recovers the candidate document", func(t *testing.T) {
		h := newAllocationConfigHarness(t, allocationConfigDocument(), strings.Repeat("a", 64))
		baseEpochs := allocationEpochMap(requireAllocationReady(t, h.r))
		_, baseDigest, err := credentials.ReadRouterSnapshot(h.path)
		if err != nil {
			t.Fatal(err)
		}
		candidate := allocationConfigDocument()
		allocationConfigGroup(&candidate, "outer").Mode = "sequential"
		candidateDigest, err := credentials.RouterWriteDigest(candidate)
		if err != nil {
			t.Fatal(err)
		}
		if err := h.st.StageAllocationRules(ctx, store.AllocationPublication{
			BaseDiskRevision: baseDigest, CandidateDiskRevision: candidateDigest,
			Rules: allocationRulesFor(t, h.path, candidate),
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := credentials.WriteRouter(h.path, candidate); err != nil {
			t.Fatal(err)
		}
		// Crash after rename but before Resolve: startup reads the new bytes.
		h.reopen(t, strings.Repeat("b", 64))
		recovered := requireAllocationReady(t, h.r)
		if recovered.DiskRevision != candidateDigest {
			t.Fatalf("recovered disk revision: %q != %q", recovered.DiskRevision, candidateDigest)
		}
		epochs := allocationEpochMap(recovered)
		if epochs["alpha/outer"] <= baseEpochs["alpha/outer"] || epochs["alpha/inner"] != baseEpochs["alpha/inner"] || epochs["beta/other"] != baseEpochs["beta/other"] {
			t.Fatalf("candidate recovery did not apply only the changed rule: %v from %v", epochs, baseEpochs)
		}
		if base, candidatePending := allocationPendingSQL(t, h.db); base.Valid || candidatePending.Valid {
			t.Fatal("candidate recovery left a prepared journal")
		}
	})

	t.Run("resolve failure leaves memory pending and restart completes it", func(t *testing.T) {
		h := newAllocationConfigHarness(t, allocationConfigDocument(), strings.Repeat("a", 64))
		before := h.r.runtime.Load()
		requireAllocationReady(t, h.r)
		candidate := allocationConfigDocument()
		allocationConfigGroup(&candidate, "outer").Mode = "sequential"
		calls := 0
		realResolve := h.r.resolveAllocationRules
		h.r.resolveAllocationRules = func(ctx context.Context, disk string, rules []routepolicy.RuleIdentity) ([]store.AllocationEpoch, error) {
			calls++
			if calls == 2 {
				return nil, errors.New("synthetic resolve failure")
			}
			return realResolve(ctx, disk, rules)
		}
		if _, err := h.put(t, candidate); err == nil {
			t.Fatal("resolve failure was reported as success")
		}
		if h.r.runtime.Load() != before {
			t.Fatal("resolve failure published the candidate view")
		}
		requireAllocationNotReady(t, h.r)
		if _, pending := allocationPendingSQL(t, h.db); !pending.Valid {
			t.Fatal("resolve failure lost the prepared journal")
		}
		h.reopen(t, strings.Repeat("b", 64))
		requireAllocationReady(t, h.r)
		if _, pending := allocationPendingSQL(t, h.db); pending.Valid {
			t.Fatal("restart did not complete the prepared publication")
		}
	})

	t.Run("publish boundary is fenced until the memory view is installed", func(t *testing.T) {
		h := newAllocationConfigHarness(t, allocationConfigDocument(), strings.Repeat("a", 64))
		base := requireAllocationReady(t, h.r)
		candidate := allocationConfigDocument()
		allocationConfigGroup(&candidate, "outer").Mode = "sequential"
		candidateDigest, err := credentials.RouterWriteDigest(candidate)
		if err != nil {
			t.Fatal(err)
		}
		entered, release := make(chan struct{}), make(chan struct{})
		h.r.beforeAllocationPublish = func() { close(entered); <-release }
		done := make(chan error, 1)
		go func() {
			_, err := h.put(t, candidate)
			done <- err
		}()
		mutAwait(t, entered, "publish boundary")
		requireAllocationNotReady(t, h.r)
		_, diskDigest, err := credentials.ReadRouterSnapshot(h.path)
		if err != nil || diskDigest != candidateDigest {
			t.Fatalf("candidate bytes not durable before publish: %q %v", diskDigest, err)
		}
		if _, pending := allocationPendingSQL(t, h.db); pending.Valid {
			t.Fatal("resolved publication still has a prepared journal")
		}
		if !h.r.runtime.DecisionRW.TryRLock() {
			t.Fatal("decision lock held across the publish boundary")
		}
		h.r.runtime.DecisionRW.RUnlock()
		close(release)
		if err := mutAwait(t, done, "publish"); err != nil {
			t.Fatal(err)
		}
		published := requireAllocationReady(t, h.r)
		if allocationEpochMap(published)["alpha/outer"] <= allocationEpochMap(base)["alpha/outer"] {
			t.Fatal("published epoch did not move")
		}
	})

	t.Run("unknown disk digest stays pending and resolves only for the candidate", func(t *testing.T) {
		h := newAllocationConfigHarness(t, allocationConfigDocument(), strings.Repeat("a", 64))
		_, baseDigest, err := credentials.ReadRouterSnapshot(h.path)
		if err != nil {
			t.Fatal(err)
		}
		candidate := allocationConfigDocument()
		allocationConfigGroup(&candidate, "outer").Mode = "sequential"
		candidateDigest, err := credentials.RouterWriteDigest(candidate)
		if err != nil {
			t.Fatal(err)
		}
		if err := h.st.StageAllocationRules(ctx, store.AllocationPublication{
			BaseDiskRevision: baseDigest, CandidateDiskRevision: candidateDigest,
			Rules: allocationRulesFor(t, h.path, candidate),
		}); err != nil {
			t.Fatal(err)
		}
		other := allocationConfigDocument()
		other.Providers[0].Name = "edited offline"
		if _, err := credentials.WriteRouter(h.path, other); err != nil {
			t.Fatal(err)
		}
		h.reopen(t, strings.Repeat("b", 64))
		requireAllocationNotReady(t, h.r)
		if _, epoch := h.r.AllocationEpoch("alpha", "outer"); epoch {
			t.Fatal("unknown disk digest exposed an allocation epoch")
		}
		if got := allocationEpochMap(h.r.AllocationPublication()); len(got) != 0 {
			t.Fatalf("unknown disk digest exposed memory epochs: %v", got)
		}
		if base, pending := allocationPendingSQL(t, h.db); !base.Valid || !pending.Valid {
			t.Fatal("unknown disk digest guessed instead of keeping the journal")
		}
		// Only restoring the exact candidate completes the prepared journal.
		if _, err := credentials.WriteRouter(h.path, candidate); err != nil {
			t.Fatal(err)
		}
		h.reopen(t, strings.Repeat("c", 64))
		requireAllocationReady(t, h.r)
	})

	t.Run("same bytes with a new random View revision keep epochs", func(t *testing.T) {
		h := newAllocationConfigHarness(t, allocationConfigDocument(), strings.Repeat("a", 64))
		first := allocationEpochMap(requireAllocationReady(t, h.r))
		for _, revision := range []string{strings.Repeat("b", 64), strings.Repeat("c", 64)} {
			h.reopen(t, revision)
			requireAllocationReady(t, h.r)
			if got := allocationEpochMap(h.r.AllocationPublication()); !reflect.DeepEqual(got, first) {
				t.Fatalf("random view revision %s changed epochs: %v != %v", revision, got, first)
			}
		}
	})
}

// TestAllocationInvalidationIsSelective proves that only material allocation
// structure changes move an epoch. The publication is the real PutConfig path.
func TestAllocationInvalidationIsSelective(t *testing.T) {
	h := newAllocationConfigHarness(t, allocationConfigDocument(), strings.Repeat("a", 64))
	base := allocationEpochMap(requireAllocationReady(t, h.r))
	if len(base) != 3 {
		t.Fatalf("baseline allocation identities: %v", base)
	}

	cosmetic := allocationConfigDocument()
	cosmetic.Providers[0].Name = "A renamed"
	ttl := 900
	cosmetic.Providers[0].CacheTTLSeconds = &ttl
	concurrency := 2
	cosmetic.Providers[0].Limits = &credentials.RouterLimits{Concurrency: &concurrency}
	allocationConfigGroup(&cosmetic, "outer").Name = "Outer renamed"
	allocationConfigGroup(&cosmetic, "inner").Name = "Inner renamed"
	h.mustPut(t, cosmetic)
	if got := allocationEpochMap(requireAllocationReady(t, h.r)); !reflect.DeepEqual(got, base) {
		t.Fatalf("cosmetic publication moved epochs: %v != %v", got, base)
	}

	unrelated := allocationConfigDocument()
	unrelated.Links = append(unrelated.Links, credentials.RouterLink{
		ID: "gamma", Model: "m1", Models: []string{"m1"}, Attempts: 2,
		Route: []routepolicy.Card{{Provider: "a"}},
	})
	h.mustPut(t, unrelated)
	if got := allocationEpochMap(requireAllocationReady(t, h.r)); !reflect.DeepEqual(got, base) {
		t.Fatalf("unrelated publication moved epochs: %v != %v", got, base)
	}

	mode := allocationConfigDocument()
	allocationConfigGroup(&mode, "outer").Mode = "sequential"
	h.mustPut(t, mode)
	afterMode := allocationEpochMap(requireAllocationReady(t, h.r))
	if afterMode["alpha/outer"] <= base["alpha/outer"] || afterMode["alpha/inner"] != base["alpha/inner"] || afterMode["beta/other"] != base["beta/other"] {
		t.Fatalf("mode did not selectively move the affected node: %v from %v", afterMode, base)
	}

	conditions := allocationConfigDocument()
	conditions.Schedules[0].When.Time.Start = "08:00"
	h.mustPut(t, conditions)
	afterConditions := allocationEpochMap(requireAllocationReady(t, h.r))
	if afterConditions["alpha/outer"] <= afterMode["alpha/outer"] || afterConditions["alpha/inner"] != afterMode["alpha/inner"] || afterConditions["beta/other"] != afterMode["beta/other"] {
		t.Fatalf("nested condition did not selectively invalidate: %v from %v", afterConditions, afterMode)
	}

	order := allocationConfigDocument()
	members := allocationConfigGroup(&order, "inner").Members
	members[0], members[1] = members[1], members[0]
	h.mustPut(t, order)
	afterOrder := allocationEpochMap(requireAllocationReady(t, h.r))
	if afterOrder["alpha/inner"] <= afterConditions["alpha/inner"] || afterOrder["alpha/outer"] <= afterConditions["alpha/outer"] || afterOrder["beta/other"] != afterConditions["beta/other"] {
		t.Fatalf("member order did not selectively invalidate the nested path: %v from %v", afterOrder, afterConditions)
	}

	target := allocationConfigDocument()
	allocationConfigGroup(&target, "inner").Members[0] = routepolicy.Card{Provider: "c"}
	h.mustPut(t, target)
	afterTarget := allocationEpochMap(requireAllocationReady(t, h.r))
	if afterTarget["alpha/inner"] <= afterOrder["alpha/inner"] || afterTarget["alpha/outer"] <= afterOrder["alpha/outer"] || afterTarget["beta/other"] != afterOrder["beta/other"] {
		t.Fatalf("nested target did not selectively invalidate: %v from %v", afterTarget, afterOrder)
	}

	model := allocationConfigDocument()
	model.Links[0].Model = "m2"
	h.mustPut(t, model)
	afterModel := allocationEpochMap(requireAllocationReady(t, h.r))
	if afterModel["alpha/inner"] <= afterTarget["alpha/inner"] || afterModel["alpha/outer"] <= afterTarget["alpha/outer"] || afterModel["beta/other"] != afterTarget["beta/other"] {
		t.Fatalf("model change did not selectively invalidate: %v from %v", afterModel, afterTarget)
	}

	removed := allocationConfigDocument()
	outer := allocationConfigGroup(&removed, "outer")
	outer.Members = []routepolicy.Card{{Provider: "a"}, {Provider: "c"}}
	other := *allocationConfigGroup(&removed, "other")
	removed.Groups = []routepolicy.Group{*outer, other} // drop inner
	h.mustPut(t, removed)
	afterRemove := allocationEpochMap(requireAllocationReady(t, h.r))
	if _, ok := afterRemove["alpha/inner"]; ok {
		t.Fatalf("removed group kept an epoch: %v", afterRemove)
	}
	if afterRemove["alpha/outer"] <= afterModel["alpha/outer"] || afterRemove["beta/other"] != afterModel["beta/other"] {
		t.Fatalf("removal did not selectively move the parent: %v from %v", afterRemove, afterModel)
	}

	readded := allocationConfigDocument()
	h.mustPut(t, readded)
	afterReadd := allocationEpochMap(requireAllocationReady(t, h.r))
	if afterReadd["alpha/inner"] <= afterTarget["alpha/inner"] {
		t.Fatalf("re-added group resurrected its old epoch: %v <= %v", afterReadd, afterTarget)
	}
}

// TestAllocationConfigFenceNoLockedIO holds each new I/O boundary open while
// proving the decision/session maps are free and the allocation fence rejects.
func TestAllocationConfigFenceNoLockedIO(t *testing.T) {
	for _, boundary := range []string{"stage", "write", "disk read", "resolve", "publish"} {
		t.Run(boundary, func(t *testing.T) {
			h := newAllocationConfigHarness(t, allocationConfigDocument(), strings.Repeat("a", 64))
			requireAllocationReady(t, h.r)
			candidate := allocationConfigDocument()
			allocationConfigGroup(&candidate, "outer").Mode = "sequential"
			entered, release := make(chan struct{}), make(chan struct{})
			var calls int
			switch boundary {
			case "stage":
				realStage := h.r.stageAllocationRules
				h.r.stageAllocationRules = func(ctx context.Context, publication store.AllocationPublication) error {
					close(entered)
					<-release
					return realStage(ctx, publication)
				}
			case "write":
				h.r.writeRouter = func(ctx context.Context, path string, doc credentials.RouterDocument) (credentials.AccountWriteResult, error) {
					close(entered)
					<-release
					return credentials.WriteRouterContext(ctx, path, doc)
				}
			case "disk read":
				realRead := h.r.readRouterSnapshot
				h.r.readRouterSnapshot = func(path string) (credentials.RouterDocument, string, error) {
					calls++
					if calls == 2 {
						close(entered)
						<-release
					}
					return realRead(path)
				}
			case "resolve":
				realResolve := h.r.resolveAllocationRules
				h.r.resolveAllocationRules = func(ctx context.Context, disk string, rules []routepolicy.RuleIdentity) ([]store.AllocationEpoch, error) {
					calls++
					if calls == 2 {
						close(entered)
						<-release
					}
					return realResolve(ctx, disk, rules)
				}
			case "publish":
				h.r.beforeAllocationPublish = func() {
					close(entered)
					<-release
				}
			}

			done := make(chan error, 1)
			go func() {
				_, err := h.put(t, candidate)
				done <- err
			}()
			mutAwait(t, entered, boundary)
			requireAllocationNotReady(t, h.r)
			if !h.r.runtime.DecisionRW.TryRLock() {
				t.Fatalf("%s owns the decision write lock during I/O", boundary)
			}
			h.r.runtime.DecisionRW.RUnlock()
			if !h.r.mapMu.TryLock() {
				t.Fatalf("%s owns the session map lock during I/O", boundary)
			}
			h.r.mapMu.Unlock()
			if h.r.runtime.MutationMu.TryLock() {
				h.r.runtime.MutationMu.Unlock()
				t.Fatalf("%s is not serialized by the mutation owner", boundary)
			}
			close(release)
			if err := mutAwait(t, done, boundary); err != nil {
				t.Fatal(err)
			}
			requireAllocationReady(t, h.r)
			if _, err := os.Stat(h.path); err != nil {
				t.Fatalf("published configuration missing: %v", err)
			}
		})
	}
}

// TestAllocationSwitchModelKeepsBaseSnapshot reproduces the mutation that
// changed the snapshot document in place: the base compile no longer matched
// the running view and the whole allocation publication became unavailable.
func TestAllocationSwitchModelKeepsBaseSnapshot(t *testing.T) {
	h := newAllocationConfigHarness(t, allocationConfigDocument(), strings.Repeat("a", 64))
	base := requireAllocationReady(t, h.r)
	baseEpochs := allocationEpochMap(base)
	baseView := h.r.runtime.Load()
	baseRevision := baseView.Revision()

	result, err := h.r.SwitchModel(context.Background(), "alpha", "m2")
	if err != nil {
		t.Fatalf("switch model: %v", err)
	}
	if !result.Changed || result.PreviousModel != "m1" || result.Model != "m2" {
		t.Fatalf("switch result: %+v", result)
	}
	if result.Revision != h.r.runtime.Load().Revision() || h.r.runtime.Load() == baseView {
		t.Fatal("switch receipt does not describe the published view")
	}
	if baseView.Revision() != baseRevision {
		t.Fatal("previous view changed")
	}
	baseEndpoint, ok := baseView.Graph().Endpoint("alpha")
	if !ok || baseEndpoint.Model != "m1" {
		t.Fatalf("base snapshot was mutated: %+v", baseEndpoint)
	}
	disk, err := credentials.ReadRouter(h.path)
	if err != nil {
		t.Fatal(err)
	}
	if disk.Links[0].Model != "m2" {
		t.Fatalf("model switch was not written: %+v", disk.Links[0])
	}
	published := requireAllocationReady(t, h.r)
	epochs := allocationEpochMap(published)
	// All reachable providers support both models, so the structural rule
	// identity is unchanged; the switch must not invent invalidation. The
	// unrelated route keeps its durable epoch as well.
	if !reflect.DeepEqual(epochs, baseEpochs) {
		t.Fatalf("model switch moved unchanged rule identities: %v from %v", epochs, baseEpochs)
	}
	if _, ok := h.r.AllocationEpoch("alpha", "outer"); !ok {
		t.Fatal("model switch removed the affected node's epoch")
	}
}

// TestAllocationPublicationCancellationBoundaries keeps the request context
// canceled at each side of the atomic rename. Before it, the base must be
// restored; after it, the committed candidate must finish using the Core
// finalization deadline.
func TestAllocationPublicationCancellationBoundaries(t *testing.T) {
	t.Run("cancel after stage restores the base", func(t *testing.T) {
		h := newAllocationConfigHarness(t, allocationConfigDocument(), strings.Repeat("a", 64))
		before := h.r.runtime.Load()
		base := requireAllocationReady(t, h.r)
		_, baseDigest, err := credentials.ReadRouterSnapshot(h.path)
		if err != nil {
			t.Fatal(err)
		}
		candidate := allocationConfigDocument()
		allocationConfigGroup(&candidate, "outer").Mode = "sequential"

		ctx, cancel := context.WithCancel(context.Background())
		entered, release := make(chan struct{}), make(chan struct{})
		realStage := h.r.stageAllocationRules
		h.r.stageAllocationRules = func(stageCtx context.Context, publication store.AllocationPublication) error {
			if err := realStage(stageCtx, publication); err != nil {
				return err
			}
			close(entered)
			<-release
			return nil
		}
		done := make(chan error, 1)
		go func() {
			_, err := h.putContext(t, ctx, candidate)
			done <- err
		}()
		mutAwait(t, entered, "stage")
		cancel()
		close(release)
		if err := mutAwait(t, done, "canceled stage"); err == nil {
			t.Fatal("canceled publication reported success")
		}
		if h.r.runtime.Load() != before {
			t.Fatal("canceled stage changed the active view")
		}
		_, diskDigest, err := credentials.ReadRouterSnapshot(h.path)
		if err != nil || diskDigest != baseDigest {
			t.Fatalf("canceled stage changed disk: %q %v", diskDigest, err)
		}
		recovered := requireAllocationReady(t, h.r)
		if allocationEpochMap(recovered)["alpha/outer"] != allocationEpochMap(base)["alpha/outer"] {
			t.Fatal("base recovery moved the epoch")
		}
		if _, pending := allocationPendingSQL(t, h.db); pending.Valid {
			t.Fatal("base recovery kept the prepared journal")
		}
	})

	t.Run("cancel after rename completes the candidate", func(t *testing.T) {
		h := newAllocationConfigHarness(t, allocationConfigDocument(), strings.Repeat("a", 64))
		before := h.r.runtime.Load()
		baseEpochs := allocationEpochMap(requireAllocationReady(t, h.r))
		candidate := allocationConfigDocument()
		allocationConfigGroup(&candidate, "outer").Mode = "sequential"
		candidateDigest, err := credentials.RouterWriteDigest(candidate)
		if err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		entered, release := make(chan struct{}), make(chan struct{})
		calls := 0
		realResolve := h.r.resolveAllocationRules
		h.r.resolveAllocationRules = func(resolveCtx context.Context, disk string, rules []routepolicy.RuleIdentity) ([]store.AllocationEpoch, error) {
			calls++
			if calls == 2 {
				close(entered)
				<-release
			}
			return realResolve(resolveCtx, disk, rules)
		}
		done := make(chan error, 1)
		go func() {
			_, err := h.putContext(t, ctx, candidate)
			done <- err
		}()
		mutAwait(t, entered, "post-rename resolve")
		cancel()
		close(release)
		if err := mutAwait(t, done, "committed publication"); err != nil {
			t.Fatalf("committed publication did not finish: %v", err)
		}
		if h.r.runtime.Load() == before {
			t.Fatal("committed candidate was not published")
		}
		_, diskDigest, err := credentials.ReadRouterSnapshot(h.path)
		if err != nil || diskDigest != candidateDigest {
			t.Fatalf("committed candidate not on disk: %q %v", diskDigest, err)
		}
		published := requireAllocationReady(t, h.r)
		if published.DiskRevision != candidateDigest {
			t.Fatalf("published disk revision: %q != %q", published.DiskRevision, candidateDigest)
		}
		if allocationEpochMap(published)["alpha/outer"] <= baseEpochs["alpha/outer"] {
			t.Fatal("committed candidate did not move the changed epoch")
		}
		if _, pending := allocationPendingSQL(t, h.db); pending.Valid {
			t.Fatal("committed candidate kept the prepared journal")
		}
	})

	t.Run("finalize deadline exhaustion fails closed and recovers on restart", func(t *testing.T) {
		h := newAllocationConfigHarness(t, allocationConfigDocument(), strings.Repeat("a", 64))
		before := h.r.runtime.Load()
		requireAllocationReady(t, h.r)
		candidate := allocationConfigDocument()
		allocationConfigGroup(&candidate, "outer").Mode = "sequential"
		candidateDigest, err := credentials.RouterWriteDigest(candidate)
		if err != nil {
			t.Fatal(err)
		}
		realWrite := h.r.writeRouter
		h.r.writeRouter = func(writeCtx context.Context, path string, doc credentials.RouterDocument) (credentials.AccountWriteResult, error) {
			result, err := realWrite(writeCtx, path, doc)
			if err == nil && result.Committed {
				// Force the shared CommittedAt finalization deadline into the past.
				result.CommittedAt = time.Now().Add(-selectionFinalizeTimeout - time.Second)
			}
			return result, err
		}
		if _, err := h.put(t, candidate); err == nil {
			t.Fatal("expired finalization deadline reported success")
		}
		if h.r.runtime.Load() != before {
			t.Fatal("expired finalization published the candidate view")
		}
		requireAllocationNotReady(t, h.r)
		_, diskDigest, err := credentials.ReadRouterSnapshot(h.path)
		if err != nil || diskDigest != candidateDigest {
			t.Fatalf("committed bytes were lost: %q %v", diskDigest, err)
		}
		if base, pending := allocationPendingSQL(t, h.db); !base.Valid || !pending.Valid {
			t.Fatal("expired finalization did not keep a recoverable journal")
		}
		h.reopen(t, strings.Repeat("b", 64))
		recovered := requireAllocationReady(t, h.r)
		if recovered.DiskRevision != candidateDigest {
			t.Fatalf("restart did not adopt the committed candidate: %q", recovered.DiskRevision)
		}
		if _, pending := allocationPendingSQL(t, h.db); pending.Valid {
			t.Fatal("restart did not complete the prepared journal")
		}
	})
}

// TestAllocationConfigTailNoLockedIO holds the real selection/pin persistence
// and endpoint cleanup boundaries open. The short memory-publish section must
// not own DecisionRW while those store calls run.
func TestAllocationConfigTailNoLockedIO(t *testing.T) {
	t.Run("selection persistence", func(t *testing.T) {
		h := newAllocationConfigHarness(t, allocationConfigDocument(), strings.Repeat("a", 64))
		requireAllocationReady(t, h.r)
		candidate := allocationConfigWithoutProviderA()
		entered, release := make(chan struct{}), make(chan struct{})
		realSave := h.r.saveSelection
		var once sync.Once
		h.r.saveSelection = func(saveCtx context.Context, row store.EndpointSelection) error {
			once.Do(func() {
				close(entered)
				<-release
			})
			return realSave(saveCtx, row)
		}
		done := make(chan error, 1)
		go func() {
			_, err := h.put(t, candidate)
			done <- err
		}()
		mutAwait(t, entered, "selection persistence")
		requireAllocationNotReady(t, h.r)
		if !h.r.runtime.DecisionRW.TryRLock() {
			t.Fatal("decision lock held across selection persistence")
		}
		h.r.runtime.DecisionRW.RUnlock()
		if !h.r.mapMu.TryLock() {
			t.Fatal("session map lock held across selection persistence")
		}
		h.r.mapMu.Unlock()
		if h.r.runtime.MutationMu.TryLock() {
			h.r.runtime.MutationMu.Unlock()
			t.Fatal("tail persistence escaped the serial mutation owner")
		}
		close(release)
		if err := mutAwait(t, done, "selection persistence"); err != nil {
			t.Fatal(err)
		}
		requireAllocationReady(t, h.r)
		current, ok := h.r.CurrentSelection("alpha")
		if !ok || current.ProviderID != "b" {
			t.Fatalf("aligned selection: %+v %v", current, ok)
		}
	})

	t.Run("selection persistence failure is explicit", func(t *testing.T) {
		h := newAllocationConfigHarness(t, allocationConfigDocument(), strings.Repeat("a", 64))
		requireAllocationReady(t, h.r)
		h.r.saveSelection = func(context.Context, store.EndpointSelection) error {
			return errors.New("synthetic selection failure")
		}
		result, err := h.put(t, allocationConfigWithoutProviderA())
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(result.Warnings, selectionNotPersistedWarning) {
			t.Fatalf("missing explicit persistence warning: %v", result.Warnings)
		}
		if _, ok := h.r.CurrentSelection("alpha"); ok {
			t.Fatal("failed selection persistence left a usable selection")
		}
		requireAllocationReady(t, h.r)
	})

	t.Run("pin persistence", func(t *testing.T) {
		h := newAllocationConfigHarness(t, allocationConfigDocument(), strings.Repeat("a", 64))
		requireAllocationReady(t, h.r)
		if _, err := h.r.Pin(context.Background(), "alpha", "a", ""); err != nil {
			t.Fatal(err)
		}
		candidate := allocationConfigDocument()
		allocationConfigGroup(&candidate, "outer").Mode = "sequential"
		entered, release := make(chan struct{}), make(chan struct{})
		h.r.beforeAllocationPublish = func() { close(entered); <-release }

		conn, err := h.db.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		done := make(chan error, 1)
		go func() {
			_, err := h.put(t, candidate)
			done <- err
		}()
		mutAwait(t, entered, "publish boundary")
		if _, err := conn.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
			t.Fatal(err)
		}
		close(release)
		// The pin write must now be blocked before the short memory publish.
		time.Sleep(50 * time.Millisecond)
		lockFree := h.r.runtime.DecisionRW.TryRLock()
		if lockFree {
			h.r.runtime.DecisionRW.RUnlock()
		}
		if _, err := conn.ExecContext(context.Background(), "ROLLBACK"); err != nil {
			t.Fatal(err)
		}
		if err := mutAwait(t, done, "pin persistence"); err != nil {
			t.Fatal(err)
		}
		if !lockFree {
			t.Fatal("decision lock held across pin persistence")
		}
		requireAllocationReady(t, h.r)
		if pin, ok := h.r.cellPinLocked("alpha"); !ok || pin.Provider != "a" {
			t.Fatalf("pin cache after publication: %+v %v", pin, ok)
		}
	})

	t.Run("endpoint cleanup", func(t *testing.T) {
		h := newAllocationConfigHarness(t, allocationConfigDocument(), strings.Repeat("a", 64))
		requireAllocationReady(t, h.r)
		candidate := allocationConfigDocument()
		candidate.Links = candidate.Links[:1]
		entered, release := make(chan struct{}), make(chan struct{})
		h.r.beforeAllocationPublish = func() { close(entered); <-release }

		conn, err := h.db.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		done := make(chan error, 1)
		go func() {
			_, err := h.put(t, candidate)
			done <- err
		}()
		mutAwait(t, entered, "publish boundary")
		if _, err := conn.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
			t.Fatal(err)
		}
		close(release)
		// The memory publication and its short lock finish before cleanup I/O.
		time.Sleep(50 * time.Millisecond)
		if phase := h.r.AllocationPublication().Phase; phase != AllocationPublicationReady {
			t.Fatalf("memory publication waited for endpoint cleanup: %s", phase)
		}
		lockFree := h.r.runtime.DecisionRW.TryRLock()
		if lockFree {
			h.r.runtime.DecisionRW.RUnlock()
		}
		if _, err := conn.ExecContext(context.Background(), "ROLLBACK"); err != nil {
			t.Fatal(err)
		}
		if err := mutAwait(t, done, "endpoint cleanup"); err != nil {
			t.Fatal(err)
		}
		if !lockFree {
			t.Fatal("decision lock held across endpoint cleanup")
		}
	})
}

// Wait for a pin operation to finish or park on the mutation owner. Unlike a
// timed delay, this proves which interleaving the publication barrier releases.
func awaitAllocationPinMutation(t *testing.T, done <-chan error, method string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			return
		default:
		}
		buffer := make([]byte, 1<<20)
		n := runtime.Stack(buffer, true)
		for _, stack := range strings.Split(string(buffer[:n]), "\n\n") {
			if strings.Contains(stack, "[sync.Mutex.Lock]") &&
				strings.Contains(stack, "internal/session.(*Router)."+method+"(") &&
				!strings.Contains(stack, "database/sql.") {
				return
			}
		}
		runtime.Gosched()
	}
	t.Fatalf("pin operation neither completed nor waited on the mutation owner: %s", method)
}

func TestAllocationPublicationDoesNotResurrectUnpin(t *testing.T) {
	doc := allocationConfigDocument()
	// alpha is deliberately legacy while beta keeps the allocation publication
	// path active. Unpin(alpha) can reconcile to a without a selection commit.
	doc.Links[0].Route = []routepolicy.Card{{Provider: "a"}}
	h := newAllocationConfigHarness(t, doc, strings.Repeat("a", 64))
	ctx := context.Background()
	if _, err := h.r.Pin(ctx, "alpha", "a", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := h.r.Pin(ctx, "beta", "b", ""); err != nil {
		t.Fatal(err)
	}
	candidate := doc
	candidate.Links = slices.Clone(doc.Links)
	candidate.Links[1].Route = []routepolicy.Card{{Provider: "c"}, {Group: "other"}}
	// Force the beta selection save after alpha's pin has been prepared.
	candidate.Providers = slices.Clone(doc.Providers)
	candidate.Providers[1].Models = []credentials.RouterProviderModel{}
	allocationConfigGroup(&candidate, "other").Members = []routepolicy.Card{{Provider: "c"}}
	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	realSave := h.r.saveSelection
	h.r.saveSelection = func(ctx context.Context, row store.EndpointSelection) error {
		if row.EndpointID == "beta" {
			close(entered)
			<-release
		}
		return realSave(ctx, row)
	}
	published := make(chan error, 1)
	go func() { _, err := h.put(t, candidate); published <- err }()
	select {
	case <-entered:
	case err := <-published:
		t.Fatalf("publication ended before beta selection: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("publication did not reach beta selection")
	}
	unpinned := make(chan error, 1)
	go func() { _, err := h.r.Unpin(ctx, "alpha"); unpinned <- err; close(unpinned) }()
	awaitAllocationPinMutation(t, unpinned, "Unpin")
	releaseOnce.Do(func() { close(release) })
	if err := mutAwait(t, published, "publish"); err != nil {
		t.Fatal(err)
	}
	if err := mutAwait(t, unpinned, "unpin after publication"); err != nil {
		t.Fatal(err)
	}
	rows, err := h.st.LoadRoutePins(ctx)
	if err != nil || len(rows) != 0 {
		t.Fatalf("durable pins after successful unpin: %+v %v", rows, err)
	}
	if pin, ok := h.r.cellPinLocked("alpha"); ok {
		t.Fatalf("publication resurrected successfully removed pin: %+v", pin)
	}
}

func TestAllocationPublicationSerializesPinMutators(t *testing.T) {
	for _, operation := range []string{"pin", "expiry", "restore"} {
		t.Run(operation, func(t *testing.T) {
			doc := allocationConfigDocument()
			doc.Links[0].Route = []routepolicy.Card{{Group: "chooser"}}
			h := newAllocationConfigHarness(t, doc, strings.Repeat("a", 64))
			ctx := context.Background()
			if _, err := h.r.Pin(ctx, "alpha", "a", ""); err != nil {
				t.Fatal(err)
			}
			pin, ok := h.r.cellPinLocked("alpha")
			if !ok || pin.ExpiresAt == nil || !pin.ExpiresAt.Equal(hotTime.Add(6*time.Hour)) {
				t.Fatalf("old expiry: %+v %v", pin, ok)
			}
			h.now = hotTime.Add(7 * time.Hour) // 19:00, past the old 18:00 expiry.
			candidate := allocationConfigDocument()
			candidate.Links[0].Route = []routepolicy.Card{{Group: "chooser"}}
			candidate.Models[0].Name = "Cosmetic publication"
			entered, release := make(chan struct{}), make(chan struct{})
			var releaseOnce sync.Once
			defer releaseOnce.Do(func() { close(release) })
			h.r.beforeAllocationPublish = func() { close(entered); <-release }
			published := make(chan error, 1)
			go func() { _, err := h.put(t, candidate); published <- err }()
			mutAwait(t, entered, "publication before pin prepare")
			mutated := make(chan error, 1)
			method := map[string]string{"pin": "Pin", "expiry": "EnsurePrimary", "restore": "RestorePins"}[operation]
			go func() {
				var err error
				switch operation {
				case "pin":
					_, err = h.r.Pin(ctx, "alpha", "c", "")
				case "expiry":
					err = h.r.EnsurePrimary(ctx, "alpha")
				case "restore":
					err = h.r.RestorePins(ctx, h.now)
				}
				mutated <- err
				close(mutated)
			}()
			awaitAllocationPinMutation(t, mutated, method)
			releaseOnce.Do(func() { close(release) })
			if err := mutAwait(t, published, "publish before pin mutation"); err != nil {
				t.Fatal(err)
			}
			if err := mutAwait(t, mutated, "pin mutation after publish"); err != nil {
				t.Fatal(err)
			}
			wantProvider := "a"
			if operation == "pin" {
				wantProvider = "c"
			}
			wantExpiry := hotTime.Add(21 * time.Hour) // next day's 09:00.
			pin, ok = h.r.cellPinLocked("alpha")
			if !ok || pin.Provider != wantProvider || pin.ExpiresAt == nil || !pin.ExpiresAt.Equal(wantExpiry) {
				t.Fatalf("published pin was lost or overwritten: %+v %v", pin, ok)
			}
			rows, err := h.st.LoadRoutePins(ctx)
			if err != nil || len(rows) != 1 || rows[0].ProviderID != wantProvider || rows[0].ExpiresAtMS == nil || *rows[0].ExpiresAtMS != wantExpiry.UnixMilli() {
				t.Fatalf("pin DB/cache diverged: %+v %v", rows, err)
			}
		})
	}
}

func TestAllocationPinWriteOwnsPublication(t *testing.T) {
	h := newAllocationConfigHarness(t, allocationConfigDocument(), strings.Repeat("a", 64))
	ctx := context.Background()
	conn, err := h.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	defer conn.ExecContext(ctx, "ROLLBACK")
	done := make(chan error, 1)
	go func() { _, err := h.r.Pin(ctx, "alpha", "a", ""); done <- err }()
	waitForGoroutineStack(t, "internal/store.(*Store).PutRoutePin")
	owned := !h.r.runtime.MutationMu.TryLock()
	if !owned {
		h.r.runtime.MutationMu.Unlock()
	}
	lockFree := h.r.runtime.DecisionRW.TryLock()
	if lockFree {
		h.r.runtime.DecisionRW.Unlock()
	}
	if _, err := conn.ExecContext(ctx, "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	if err := mutAwait(t, done, "pin persistence"); err != nil {
		t.Fatal(err)
	}
	if !owned || !lockFree {
		t.Fatalf("pin I/O must own MutationMu, not DecisionRW: owner=%v lockFree=%v", owned, lockFree)
	}
	rows, err := h.st.LoadRoutePins(ctx)
	pin, ok := h.r.cellPinLocked("alpha")
	if err != nil || len(rows) != 1 || rows[0].ProviderID != "a" || !ok || pin.Provider != "a" {
		t.Fatalf("pin DB/cache mismatch: %+v %+v %v", rows, pin, err)
	}
}

func TestAllocationConfigurationGetRejectsUnavailable(t *testing.T) {
	doc := allocationConfigDocument()
	h := newAllocationConfigHarness(t, doc, strings.Repeat("a", 64))
	view := h.r.runtime.Load()
	if err := os.Remove(h.path); err != nil {
		t.Fatal(err)
	}
	h.r = h.newRouter(t, view) // Startup cannot prove the view's disk source.
	if h.r.AllocationPublication().Phase != AllocationPublicationUnavailable {
		t.Fatal("startup did not fail closed")
	}
	if _, err := credentials.WriteRouter(h.path, doc); err != nil {
		t.Fatal(err)
	}
	_, _, err := h.r.PublishedConfiguration(context.Background())
	var sessionError *Error
	if !errors.As(err, &sessionError) || sessionError.Code != CodeConfigMutationUnavailable {
		t.Fatalf("a matching graph falsely made an unavailable publication ready: %v", err)
	}
}

func TestLegacyPublishedConfigurationKeepsExternalRead(t *testing.T) {
	h := newConfigHarness(t, coordinatorDoc())
	before := h.r.runtime.Load()
	doc := coordinatorDoc()
	doc.Providers[0].BaseURL = "https://offline-edit.invalid/v1"
	if _, err := credentials.WriteRouter(h.path, doc); err != nil {
		t.Fatal(err)
	}
	view, got, err := h.r.PublishedConfiguration(context.Background())
	if err != nil || view != before || got.Providers[0].BaseURL != "https://offline-edit.invalid/v1" {
		t.Fatalf("legacy external-edit read changed: %v", err)
	}
}
