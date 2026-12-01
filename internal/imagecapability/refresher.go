package imagecapability

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/modelcatalog"
	"sluice/internal/outbound"
	"sluice/internal/protocol"
)

const (
	// One startup refresh per provider is deliberately bounded and non-blocking.
	refreshTimeout      = 8 * time.Second
	refreshConcurrency  = 2
	maxModelListBytes   = modelcatalog.ProviderMaxBytes
	maxModelsPerRefresh = modelcatalog.ProviderMaxModels
)

// officialModelListProviders is the audited first-version allowlist. Each
// frozen template documents an OpenAI-compatible GET {base}/models contract.
// Custom providers and every non-Chat protocol are never probed: their list
// contract is unaudited, so they remain unknown without a failure record.
var officialModelListProviders = map[string]struct{}{
	"opencode-go":      {},
	"commandcode":      {},
	"deepseek":         {},
	"openrouter":       {},
	"bigmodel":         {},
	"zai":              {},
	"amd-radeon-cloud": {},
	"zro":              {},
	"ratecloud":        {},
	"openscale":        {},
}

// Deps are the composition seams for one process-local refresher. Current must
// return the same immutable runtime view that route admission uses.
type Deps struct {
	Store           *Store
	Current         func() *configured.View
	Resolve         func(context.Context, credentials.Ref) (string, error)
	AcquireMutation func() (func(), error)
	// LockPublication fences local evidence writes against config publication.
	LockPublication func() func()
	DisableHTTP     bool // local state maintenance still runs in isolated test instances
	Transport       http.RoundTripper
	Now             func() time.Time
	Logf            func(format string, args ...any)
}

type Refresher struct {
	deps   Deps
	client *http.Client

	startOnce sync.Once
	mu        sync.Mutex
	cancel    context.CancelFunc
	done      chan struct{}
}

func NewRefresher(deps Deps) *Refresher {
	if deps.Store == nil {
		panic("imagecapability: nil store")
	}
	if deps.Now == nil {
		deps.Now = time.Now
	}
	transport := deps.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	r := &Refresher{deps: deps, done: make(chan struct{})}
	r.client = &http.Client{
		Transport: outbound.Transport(transport),
		// A model-list refresh never follows a redirect, not even same-origin:
		// the saved key must not be replayed to a location the provider chose.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return r
}

// Start captures the startup view after the active caller has loaded and
// reconciled local state in publication order. Credential resolution and HTTP
// run in the background, without a publication lock.
func (r *Refresher) Start(parent context.Context) {
	if r == nil {
		return
	}
	r.startOnce.Do(func() {
		view := r.deps.Current()
		ctx, cancel := context.WithCancel(parent)
		r.mu.Lock()
		r.cancel = cancel
		r.mu.Unlock()
		go func() {
			defer close(r.done)
			var refresh sync.WaitGroup
			if !r.deps.DisableHTTP {
				refresh.Go(func() { r.refreshAll(ctx, view) })
			}
			r.retryCleanup(ctx)
			refresh.Wait()
		}()
	})
}

// Shutdown cancels and joins the one refresh flight. A canceled attempt is not
// a provider failure: it is discarded without writing state.
func (r *Refresher) Shutdown(ctx context.Context) error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	cancel := r.cancel
	r.mu.Unlock()
	if cancel == nil {
		return nil
	}
	cancel()
	select {
	case <-r.done:
		return nil
	default:
	}
	select {
	case <-r.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *Refresher) retryCleanup(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !r.deps.Store.cleanupPending() {
				continue
			}
			end, err := r.acquire()
			if err != nil {
				continue
			}
			// Retry the authoritative memory state, never the old disk bytes.
			// The triggering reconcile already reported the failure.
			_ = r.deps.Store.retryCleanup()
			end()
		}
	}
}

func (r *Refresher) refreshAll(ctx context.Context, view *configured.View) {
	if view == nil || view.Graph() == nil {
		return
	}
	type job struct {
		p configured.ProviderSpec
	}
	jobs := make([]job, 0)
	for _, p := range view.Graph().Providers() {
		if r.eligible(p) {
			jobs = append(jobs, job{p: p})
		}
	}
	if len(jobs) == 0 {
		return
	}
	sem := make(chan struct{}, refreshConcurrency)
	var wg sync.WaitGroup
	for _, j := range jobs {
		if ctx.Err() != nil {
			break
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return
		}
		wg.Add(1)
		go func(j job) {
			defer wg.Done()
			defer func() { <-sem }()
			r.refreshOne(ctx, j.p)
		}(j)
	}
	wg.Wait()
}

func (r *Refresher) eligible(p configured.ProviderSpec) bool {
	return AuditedProvider(p.TemplateID, p.API, p.BaseURL)
}

// AuditedProvider reports whether this exact provider is on the first-version
// model-list allowlist: a frozen template with a documented OpenAI Chat
// GET {base}/models contract, at its canonical address.
func AuditedProvider(templateID, api, baseURL string) bool {
	if _, ok := officialModelListProviders[templateID]; !ok {
		return false
	}
	id, ok := configured.ProtocolForAPI(api)
	if !ok || id != protocol.OpenAIChat {
		return false
	}
	base, err := configured.CanonicalModelBaseURL(baseURL)
	return err == nil && base == baseURL
}

func (r *Refresher) refreshOne(ctx context.Context, p configured.ProviderSpec) {
	if ctx.Err() != nil {
		return
	}
	identity := IdentityFor(p)
	// Capture the provider incarnation before any network work. A later
	// publication of an unrelated route or limit keeps this generation; a
	// changed address/protocol/credential or a delete-and-recreate retires it.
	generation, ok := r.deps.Store.Incarnation(identity)
	if !ok {
		return
	}
	key, err := r.deps.Resolve(ctx, p.Credential)
	if err != nil || key == "" {
		if ctx.Err() != nil {
			return
		}
		r.fail(ctx, identity, generation, key, "credential_unavailable")
		return
	}
	if ctx.Err() != nil {
		return
	}
	// A previous successful file record is applied only after its HMAC identity
	// is verified against this exact resolved value. A changed value invalidates
	// the old rows before any network attempt.
	if !r.commit(ctx, identity, generation, func() { r.deps.Store.Activate(identity, key) }) {
		return
	}

	items, fetchErr := r.fetchModels(ctx, p.BaseURL, key)
	if ctx.Err() != nil {
		return
	}
	// A reference can point to a different value without a config publication.
	// Verify it again before publishing a result obtained with the old value.
	if currentKey, err := r.deps.Resolve(ctx, p.Credential); err != nil || currentKey != key {
		if err != nil {
			currentKey = ""
		}
		r.commit(ctx, identity, generation, func() { r.deps.Store.Activate(identity, currentKey) })
		return
	}
	if fetchErr != nil {
		if ctx.Err() != nil || errors.Is(fetchErr, context.Canceled) {
			return
		}
		r.fail(ctx, identity, generation, key, fetchErr.Error())
		return
	}
	if ctx.Err() != nil {
		return
	}
	models := modelEvidence(items, configuredWireModels(p))
	r.succeed(ctx, identity, generation, key, models)
}

// configuredWireModels is the trusted set of upstream ids this provider is
// allowed to record. The upstream list is unbounded untrusted text; a row for
// any other id must never be persisted or projected.
func configuredWireModels(p configured.ProviderSpec) map[string]bool {
	ids := make(map[string]bool, len(p.Models))
	for id, model := range p.Models {
		wire := model.WireModel
		if wire == "" {
			wire = id
		}
		ids[wire] = true
	}
	return ids
}

func (r *Refresher) fetchModels(ctx context.Context, base, key string) ([]modelcatalog.CatalogItem, error) {
	reqCtx, cancel := context.WithTimeout(ctx, refreshTimeout)
	defer cancel()
	endpoint := strings.TrimSuffix(base, "/") + "/models"
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, errors.New("request_build_failed")
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Accept", "application/json")
	resp, err := r.client.Do(req)
	if err != nil {
		switch {
		case ctx.Err() != nil:
			return nil, ctx.Err()
		case errors.Is(err, context.DeadlineExceeded):
			return nil, errors.New("timed out")
		default:
			return nil, errors.New("connection failed")
		}
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return nil, errors.New("redirect refused")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxModelListBytes+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("response read failed")
	}
	if int64(len(raw)) > maxModelListBytes {
		return nil, errors.New("response over the size bound")
	}
	if reqCtx.Err() != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("timed out")
	}
	var envelope struct {
		Data          json.RawMessage `json:"data"`
		HasMore       *bool           `json:"has_more"`
		LastID        *string         `json:"last_id"`
		Next          *string         `json:"next"`
		NextPageToken *string         `json:"next_page_token"`
	}
	if json.Unmarshal(raw, &envelope) != nil || envelope.Data == nil {
		return nil, errors.New("not a model list")
	}
	if envelope.HasMore != nil && *envelope.HasMore ||
		envelope.Next != nil && *envelope.Next != "" ||
		envelope.NextPageToken != nil && *envelope.NextPageToken != "" {
		// The first version never walks pages. An explicitly paginated answer is
		// a failed refresh and must not overwrite earlier complete evidence.
		return nil, errors.New("provider returned a paginated list")
	}
	items, err := modelcatalog.ParseProvider(strings.NewReader(string(raw)))
	if err != nil {
		return nil, errors.New("not a model list")
	}
	if len(items) > maxModelsPerRefresh {
		return nil, errors.New("model list over the count bound")
	}
	return items, nil
}

// modelEvidence keeps only the configured wire ids. A provider list is
// untrusted text; rows for models this router does not route must never reach
// state or a WebView, and modalities are reduced to the trusted finite kinds.
func modelEvidence(items []modelcatalog.CatalogItem, configuredModels map[string]bool) map[string]ModelEvidence {
	out := make(map[string]ModelEvidence, len(configuredModels))
	for _, item := range items {
		if !configuredModels[item.UpstreamID] {
			continue
		}
		details := item.Details
		if details == nil {
			continue
		}
		evidence := ModelEvidence{
			Image:            details.ImageInput(),
			InputModalities:  NormalizeModalities(details.InputModalities),
			OutputModalities: NormalizeModalities(details.OutputModalities),
		}
		if evidence.Image == nil && evidence.InputModalities == nil && evidence.OutputModalities == nil {
			continue
		}
		out[item.UpstreamID] = evidence
	}
	return out
}

func (r *Refresher) succeed(ctx context.Context, identity Identity, generation uint64, key string, models map[string]ModelEvidence) {
	r.commit(ctx, identity, generation, func() {
		if err := r.deps.Store.ApplySuccess(identity, key, models, r.deps.Now()); err != nil {
			r.logf("image_capability_state_write_failed provider=%s", identity.ProviderID)
		}
	})
}

func (r *Refresher) fail(ctx context.Context, identity Identity, generation uint64, key, detail string) {
	r.commit(ctx, identity, generation, func() {
		if err := r.deps.Store.ApplyFailure(identity, key, detail, r.deps.Now()); err != nil {
			r.logf("image_capability_state_write_failed provider=%s", identity.ProviderID)
			return
		}
		r.logf("image_capability_refresh_failed provider=%s reason=%s", identity.ProviderID, sanitizeFailure(detail))
	})
}

func (r *Refresher) commit(ctx context.Context, identity Identity, generation uint64, apply func()) bool {
	if ctx.Err() != nil {
		return false
	}
	endMutation, err := r.acquire()
	if err != nil {
		return false
	}
	defer endMutation()
	if r.deps.LockPublication != nil {
		unlock := r.deps.LockPublication()
		defer unlock()
	}
	if !r.commitAllowed(ctx, identity, generation) {
		return false
	}
	apply()
	return true
}

func (r *Refresher) acquire() (func(), error) {
	if r.deps.AcquireMutation == nil {
		return func() {}, nil
	}
	return r.deps.AcquireMutation()
}

// commitAllowed re-checks the current provider incarnation after the network
// wait and again after the mutation lease. It deliberately never compares whole
// view pointers: an unrelated route, limit or display edit keeps the same
// provider identity and generation, while a changed address/protocol/credential
// or a removed/re-created incarnation cannot publish a late result.
func (r *Refresher) commitAllowed(ctx context.Context, identity Identity, generation uint64) bool {
	if ctx.Err() != nil || generation == 0 {
		return false
	}
	current := r.deps.Current()
	if current == nil || current.Graph() == nil {
		return false
	}
	found := false
	for _, p := range current.Graph().Providers() {
		if p.ID != identity.ProviderID {
			continue
		}
		found = IdentityFor(p) == identity
		break
	}
	if !found {
		return false
	}
	active, ok := r.deps.Store.Incarnation(identity)
	return ok && active == generation
}

func (r *Refresher) logf(format string, args ...any) {
	if r.deps.Logf != nil {
		r.deps.Logf(format, args...)
	}
}

// CanonicalModelListURL is exposed for a focused contract test: the first
// version sends exactly one canonical base + /models URL and never guesses a
// version suffix or query.
func CanonicalModelListURL(base string) (string, error) {
	canonical, err := configured.CanonicalModelBaseURL(base)
	if err != nil {
		return "", err
	}
	u, err := url.Parse(canonical + "/models")
	if err != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("invalid model list URL")
	}
	return u.String(), nil
}
