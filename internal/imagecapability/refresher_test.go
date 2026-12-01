package imagecapability

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/configured"
	"sluice/internal/credentials"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func testResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}
}

func refreshView(t *testing.T, template, api, base string) *configured.View {
	t.Helper()
	return refreshViewWith(t, template, api, base, nil)
}

func refreshViewWith(t *testing.T, template, api, base string, mutate func(*configured.GraphInput)) *configured.View {
	t.Helper()
	in := configured.GraphInput{
		Schema4: true, DataAddr: "127.0.0.1:8787", ControlAddr: "127.0.0.1:8788",
		Providers: []configured.ProviderSpec{{
			ID: "p", TemplateID: template, Name: "p", API: api, BaseURL: base,
			Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "IMAGE_TEST_KEY"},
			Models: map[string]configured.ModelSpec{
				"m":      {WireModel: "upstream-m", Limit: configured.Limit{Context: 100, Output: 10}, Spec: &configured.InstanceSpec{Limit: configured.Limit{Context: 100, Output: 10}, Tools: true}},
				"vision": {WireModel: "vision-false", Limit: configured.Limit{Context: 100, Output: 10}, Spec: &configured.InstanceSpec{Limit: configured.Limit{Context: 100, Output: 10}, Tools: true}},
				"text":   {WireModel: "text-only", Limit: configured.Limit{Context: 100, Output: 10}, Spec: &configured.InstanceSpec{Limit: configured.Limit{Context: 100, Output: 10}, Tools: true}},
			},
		}},
	}
	if mutate != nil {
		mutate(&in)
	}
	graph, err := configured.CompileGraph(in)
	if err != nil {
		t.Fatal(err)
	}
	view, err := configured.NewView(graph, nil, strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	return view
}

func waitFor(t *testing.T, condition func() bool, message string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal(message)
}

// testProvider returns the one compiled provider the focused tests configure.
func testProvider(t *testing.T, view *configured.View) configured.ProviderSpec {
	t.Helper()
	providers := view.Graph().Providers()
	if len(providers) != 1 {
		t.Fatalf("providers = %d", len(providers))
	}
	return providers[0]
}

func testRefresher(t *testing.T, view *configured.View, store *Store, transport http.RoundTripper) *Refresher {
	return NewRefresher(Deps{
		Store:     store,
		Current:   func() *configured.View { return view },
		Resolve:   func(context.Context, credentials.Ref) (string, error) { return "secret-value", nil },
		Transport: transport,
		Logf:      t.Logf,
	})
}

func TestRefresherSendsOneCanonicalRequestAndAppliesModelEvidence(t *testing.T) {
	base := "http://127.0.0.1:41001/v1"
	view := refreshView(t, "deepseek", "openai-compatible", base)
	store := NewStore(t.TempDir() + "/state")
	var calls atomic.Int32
	refresher := testRefresher(t, view, store, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		if r.Method != http.MethodGet || r.URL.String() != base+"/models" {
			t.Errorf("request = %s %s", r.Method, r.URL)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer secret-value" {
			t.Errorf("Authorization = %q", got)
		}
		if got := r.Header.Get("X-Api-Key"); got != "" {
			t.Errorf("unexpected auth fallback header %q", got)
		}
		return testResponse(200, `{"data":[
			{"id":"upstream-m","input_modalities":["text","image/jpeg"]},
			{"id":"vision-false","vision":false,"input_modalities":["image/png"]},
			{"id":"text-only","input_modalities":["text"]},
			{"id":"unconfigured","vision":true,"input_modalities":["image/png"]},
			{"id":"unknown","name":"n"}
		]}`), nil
	}))
	refresher.Start(context.Background())
	identity := IdentityFor(testProvider(t, view))
	waitFor(t, func() bool {
		return store.ImageFor(identity, "upstream-m") != nil
	}, "refresh did not publish image evidence")
	if err := refresher.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatalf("requests = %d, want 1", calls.Load())
	}
	image := store.ImageFor(identity, "upstream-m")
	if image == nil || !*image {
		t.Fatalf("image/jpeg was not image input: %v", image)
	}
	visionFalse := store.ImageFor(identity, "vision-false")
	if visionFalse == nil || *visionFalse {
		t.Fatalf("explicit vision false = %v", visionFalse)
	}
	text := store.ImageFor(identity, "text-only")
	if text == nil || *text {
		t.Fatalf("text-only = %v", text)
	}
	if unknown := store.ImageFor(identity, "unknown"); unknown != nil {
		t.Fatalf("unknown row = %v", unknown)
	}
	// A row for a model this router does not configure is never recorded, even
	// when the provider advertises it with a usable capability.
	if unconfigured := store.ImageFor(identity, "unconfigured"); unconfigured != nil {
		t.Fatalf("unconfigured upstream row = %v", unconfigured)
	}
	raw, err := os.ReadFile(filepath.Join(store.dir, stateFileName))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "unconfigured") {
		t.Fatal("unconfigured upstream id was persisted")
	}
	if strings.Contains(string(raw), "image/jpeg") {
		t.Fatal("raw upstream modality text was persisted")
	}

	// A second Start is the same one flight, never a second provider request.
	refresher.Start(context.Background())
	time.Sleep(20 * time.Millisecond)
	if calls.Load() != 1 {
		t.Fatalf("repeated Start sent again: %d", calls.Load())
	}
}

func TestRefresherRefusesRedirectAndDoesNotRetry(t *testing.T) {
	base := "http://127.0.0.1:41002/v1"
	view := refreshView(t, "deepseek", "openai-compatible", base)
	store := NewStore(t.TempDir() + "/state")
	var calls atomic.Int32
	refresher := testRefresher(t, view, store, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		response := testResponse(307, "")
		response.Header.Set("Location", base+"/models")
		return response, nil
	}))
	refresher.Start(context.Background())
	identity := IdentityFor(testProvider(t, view))
	waitFor(t, func() bool {
		record, _ := store.Use(identity)
		return record.FailureAt != ""
	}, "redirect failure was not recorded")
	if err := refresher.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatalf("redirect was followed or retried: %d", calls.Load())
	}
	record, _ := store.Use(identity)
	if record.Failure != "redirect refused" || record.SuccessAt != "" {
		t.Fatalf("record = %+v", record)
	}
}

func TestRefresherRecords401WithoutAuthFallback(t *testing.T) {
	base := "http://127.0.0.1:41003/v1"
	view := refreshView(t, "deepseek", "openai-compatible", base)
	store := NewStore(t.TempDir() + "/state")
	var calls atomic.Int32
	var sawAPIKey atomic.Bool
	refresher := testRefresher(t, view, store, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		sawAPIKey.Store(r.Header.Get("X-Api-Key") != "")
		return testResponse(401, `{"error":"no"}`), nil
	}))
	identity := IdentityFor(testProvider(t, view))
	refresher.Start(context.Background())
	waitFor(t, func() bool {
		record, _ := store.Use(identity)
		return record.FailureAt != ""
	}, "401 was not recorded")
	_ = refresher.Shutdown(context.Background())
	if calls.Load() != 1 || sawAPIKey.Load() {
		t.Fatalf("calls=%d api-key-fallback=%v", calls.Load(), sawAPIKey.Load())
	}
	record, _ := store.Use(identity)
	if record.Failure != "HTTP 401" {
		t.Fatalf("failure = %q", record.Failure)
	}
}

func TestRefresherPaginationFailsWithoutOverwritingEarlierSuccess(t *testing.T) {
	base := "http://127.0.0.1:41004/v1"
	view := refreshView(t, "deepseek", "openai-compatible", base)
	store := NewStore(t.TempDir() + "/state")
	identity := IdentityFor(testProvider(t, view))
	first := testRefresher(t, view, store, roundTripFunc(func(*http.Request) (*http.Response, error) {
		return testResponse(200, `{"data":[{"id":"upstream-m","input_modalities":["image/png"]}]}`), nil
	}))
	first.Start(context.Background())
	waitFor(t, func() bool {
		image := store.ImageFor(identity, "upstream-m")
		return image != nil && *image
	}, "initial success missing")
	_ = first.Shutdown(context.Background())

	second := testRefresher(t, view, store, roundTripFunc(func(*http.Request) (*http.Response, error) {
		return testResponse(200, `{"data":[{"id":"upstream-m","vision":false}],"has_more":true,"last_id":"next"}`), nil
	}))
	second.Start(context.Background())
	waitFor(t, func() bool {
		record, _ := store.Use(identity)
		return record.FailureAt != ""
	}, "pagination failure missing")
	_ = second.Shutdown(context.Background())
	image := store.ImageFor(identity, "upstream-m")
	if image == nil || !*image {
		t.Fatalf("pagination overwrote successful evidence: %v", image)
	}
	record, _ := store.Use(identity)
	if record.Failure != "provider returned a paginated list" || record.SuccessAt == "" {
		t.Fatalf("record = %+v", record)
	}
}

func TestRefresherCancellationAndGenerationChangeDoNotRecordFailure(t *testing.T) {
	base := "http://127.0.0.1:41005/v1"
	t.Run("cancellation", func(t *testing.T) {
		view := refreshView(t, "deepseek", "openai-compatible", base)
		store := NewStore(t.TempDir() + "/state")
		started := make(chan struct{})
		refresher := testRefresher(t, view, store, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			close(started)
			<-r.Context().Done()
			return nil, r.Context().Err()
		}))
		refresher.Start(context.Background())
		<-started
		if err := refresher.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
		record, ok := store.Use(IdentityFor(testProvider(t, view)))
		if ok && (record.FailureAt != "" || record.SuccessAt != "") {
			t.Fatalf("cancellation recorded failure: %+v", record)
		}
	})
	t.Run("unrelated publication keeps startup response", func(t *testing.T) {
		view := refreshView(t, "deepseek", "openai-compatible", base)
		store := NewStore(t.TempDir() + "/state")
		var current atomic.Pointer[configured.View]
		current.Store(view)
		// A route/limit/display publication recompiles the view without changing
		// this provider's audited identity or its generation.
		unrelated := refreshViewWith(t, "deepseek", "openai-compatible", base, func(in *configured.GraphInput) {
			in.Providers[0].Name = "renamed"
			m := in.Providers[0].Models["m"]
			m.Limit = configured.Limit{Context: 200, Output: 20}
			m.Spec = &configured.InstanceSpec{Limit: m.Limit, Tools: true}
			in.Providers[0].Models["m"] = m
		})
		started, release := make(chan struct{}), make(chan struct{})
		var publication sync.Mutex
		refresher := NewRefresher(Deps{
			Store:   store,
			Current: func() *configured.View { return current.Load() },
			Resolve: func(context.Context, credentials.Ref) (string, error) { return "secret-value", nil },
			LockPublication: func() func() {
				publication.Lock()
				return publication.Unlock
			},
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				close(started)
				<-release
				return testResponse(200, `{"data":[{"id":"upstream-m","vision":true}]}`), nil
			}),
		})
		refresher.Start(context.Background())
		<-started
		// Synthetic controlled publication while the GET is in flight. The
		// refresh's check and apply run under the same publication lock.
		publication.Lock()
		current.Store(unrelated)
		if err := store.Reconcile(unrelated); err != nil {
			t.Fatal(err)
		}
		publication.Unlock()
		close(release)
		identity := IdentityFor(testProvider(t, view))
		waitFor(t, func() bool { return store.ImageFor(identity, "upstream-m") != nil }, "unrelated publication discarded the startup response")
		_ = refresher.Shutdown(context.Background())
	})
	for _, tc := range []struct {
		name   string
		change func(*configured.GraphInput)
	}{
		{"address", func(in *configured.GraphInput) { in.Providers[0].BaseURL = "http://127.0.0.1:41999/v1" }},
		{"protocol", func(in *configured.GraphInput) { in.Providers[0].API = "openai-responses" }},
		{"credential", func(in *configured.GraphInput) {
			in.Providers[0].Credential = credentials.Ref{Kind: credentials.KindEnv, Env: "IMAGE_TEST_OTHER"}
		}},
	} {
		t.Run("changed "+tc.name+" discards startup response", func(t *testing.T) {
			view := refreshView(t, "deepseek", "openai-compatible", base)
			store := NewStore(t.TempDir() + "/state")
			var current atomic.Pointer[configured.View]
			current.Store(view)
			changed := refreshViewWith(t, "deepseek", "openai-compatible", base, tc.change)
			started, release := make(chan struct{}), make(chan struct{})
			refresher := NewRefresher(Deps{
				Store:   store,
				Current: func() *configured.View { return current.Load() },
				Resolve: func(context.Context, credentials.Ref) (string, error) { return "secret-value", nil },
				Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					close(started)
					<-release
					return testResponse(200, `{"data":[{"id":"upstream-m","vision":true}]}`), nil
				}),
			})
			refresher.Start(context.Background())
			<-started
			current.Store(changed)
			if err := store.Reconcile(changed); err != nil {
				t.Fatal(err)
			}
			close(release)
			_ = refresher.Shutdown(context.Background())
			if record, ok := store.Use(IdentityFor(testProvider(t, changed))); ok {
				t.Fatalf("late result published for the changed incarnation: %+v", record)
			}
		})
	}
	t.Run("delete and recreate ABA discards startup response", func(t *testing.T) {
		view := refreshView(t, "deepseek", "openai-compatible", base)
		store := NewStore(t.TempDir() + "/state")
		var current atomic.Pointer[configured.View]
		current.Store(view)
		started, release := make(chan struct{}), make(chan struct{})
		refresher := NewRefresher(Deps{
			Store:   store,
			Current: func() *configured.View { return current.Load() },
			Resolve: func(context.Context, credentials.Ref) (string, error) { return "secret-value", nil },
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				close(started)
				<-release
				return testResponse(200, `{"data":[{"id":"upstream-m","vision":true}]}`), nil
			}),
		})
		refresher.Start(context.Background())
		<-started
		// A removal publication retires the generation; a same-identity
		// recreation gets a new one and can never revive the old response.
		identity := IdentityFor(testProvider(t, view))
		current.Store(nil)
		if err := store.reconcile(nil); err != nil {
			t.Fatal(err)
		}
		current.Store(view)
		if err := store.reconcile([]Identity{identity}); err != nil {
			t.Fatal(err)
		}
		close(release)
		_ = refresher.Shutdown(context.Background())
		if record, ok := store.Use(identity); ok {
			t.Fatalf("re-created incarnation revived the old response: %+v", record)
		}
	})
}

func TestRefresherSkipsUnauditedProvidersWithoutStateWrites(t *testing.T) {
	base := "http://127.0.0.1:41006/v1"
	for _, tc := range []struct {
		name     string
		template string
		api      string
	}{
		{"custom openai chat", "", "openai-compatible"},
		{"system one", "deepseek", "system-one"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir() + "/state"
			view := refreshView(t, tc.template, tc.api, base)
			store := NewStore(dir)
			var calls atomic.Int32
			refresher := NewRefresher(Deps{
				Store:   store,
				Current: func() *configured.View { return view },
				Resolve: func(context.Context, credentials.Ref) (string, error) {
					t.Fatal("unaudited provider resolved a credential")
					return "", errors.New("unreachable")
				},
				Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					calls.Add(1)
					return testResponse(200, `{"data":[]}`), nil
				}),
			})
			refresher.Start(context.Background())
			_ = refresher.Shutdown(context.Background())
			if calls.Load() != 0 {
				t.Fatalf("unaudited provider was probed %d times", calls.Load())
			}
			if _, err := os.Stat(filepath.Join(dir, keyFileName)); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("unaudited provider wrote the private HMAC key")
			}
			if _, err := os.Stat(filepath.Join(dir, stateFileName)); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("unaudited provider wrote evidence state")
			}
		})
	}
}

func TestRefresherDiscardsResponseAfterSameReferenceKeyRotation(t *testing.T) {
	base := "http://127.0.0.1:41007/v1"
	view := refreshView(t, "deepseek", "openai-compatible", base)
	store := NewStore(t.TempDir() + "/state")
	key := "synthetic-before"
	refresher := NewRefresher(Deps{
		Store: store, Current: func() *configured.View { return view },
		Resolve: func(context.Context, credentials.Ref) (string, error) { return key, nil },
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			key = "synthetic-after"
			return testResponse(200, `{"data":[{"id":"upstream-m","vision":true}]}`), nil
		}),
	})
	refresher.refreshAll(context.Background(), view)
	if _, err := os.Stat(filepath.Join(store.dir, stateFileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("late response for rotated credential wrote state: %v", err)
	}
}

func TestCanonicalModelListURLNeverGuesses(t *testing.T) {
	got, err := CanonicalModelListURL("https://api.deepseek.com")
	if err != nil || got != "https://api.deepseek.com/models" {
		t.Fatalf("url = %q err=%v", got, err)
	}
	got, err = CanonicalModelListURL("https://opencode.ai/zen/go/v1")
	if err != nil || got != "https://opencode.ai/zen/go/v1/models" {
		t.Fatalf("url = %q err=%v", got, err)
	}
}

// A provider that echoes its secret, an unconfigured id and arbitrary modality
// text into the model list must leave state holding only the configured id and
// the finite modality vocabulary. Neither the credential nor the raw upstream
// string may reach the persisted file that the WebView projection reads.
func TestRefresherNeverPersistsEchoedCredentialOrUpstreamText(t *testing.T) {
	const secret = "sk-synthetic-echo-0123456789"
	base := "http://127.0.0.1:41008/v1"
	view := refreshView(t, "deepseek", "openai-compatible", base)
	dir := filepath.Join(t.TempDir(), "state")
	store := NewStore(dir)
	refresher := NewRefresher(Deps{
		Store:   store,
		Current: func() *configured.View { return view },
		// The provider echoes the value it was given in Authorization.
		Resolve: func(context.Context, credentials.Ref) (string, error) { return secret, nil },
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			echoed := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			body := `{"data":[
				{"id":"upstream-m","name":"` + echoed + `","description":"` + echoed + `","input_modalities":["` + echoed + `","image/<svg onload=alert(1)>","IMAGE/PNG"]},
				{"id":"` + echoed + `","input_modalities":["text"]}
			]}`
			return testResponse(200, body), nil
		}),
	})
	refresher.refreshAll(context.Background(), view)
	identity := IdentityFor(testProvider(t, view))
	image := store.ImageFor(identity, "upstream-m")
	if image == nil || !*image {
		t.Fatalf("configured model evidence = %v", image)
	}
	if echo := store.ImageFor(identity, secret); echo != nil {
		t.Fatalf("echoed upstream id was recorded: %v", echo)
	}
	raw, err := os.ReadFile(filepath.Join(dir, stateFileName))
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{secret, "image/<svg", "IMAGE/PNG"} {
		if strings.Contains(string(raw), leak) {
			t.Fatalf("persisted state contains %q: %s", leak, raw)
		}
	}
	record, found := store.Use(identity)
	if !found || record.Models["upstream-m"].InputModalities == nil {
		t.Fatalf("record = %+v", record)
	}
	// "image/<svg …>" and "IMAGE/PNG" both collapse to the one trusted kind.
	if got := *record.Models["upstream-m"].InputModalities; len(got) != 1 || got[0] != ModalityImage {
		t.Fatalf("normalized modalities = %v", got)
	}
}
