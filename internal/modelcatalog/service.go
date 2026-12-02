package modelcatalog

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	neturl "net/url"
	"os"
	"path/filepath"
	"slices"
	"sluice/internal/configured"
	"sluice/internal/outbound"
	"sluice/internal/platform"
	"strconv"
	"strings"
	"sync"
	"time"
)

const MetadataURL = "https://models.dev/api.json"

type Dependencies struct {
	// AcquireMutation admits one new refresh flight. It runs under Service.mu
	// and must perform no I/O or acquire Service locks. Release runs outside mu
	// after work and cache/persistence publication; waiters and reads reuse it.
	AcquireMutation func() (func(), error)
	Transport       http.RoundTripper
	Now             func() time.Time
	CacheDir        string
}

// Credential is deliberately absent from JSON and all formatting output.
type ProviderInput struct {
	Identity, BaseURL string
	Credential        string `json:"-"`
	// OfficialProvider is the frozen catalog template ID this account came from,
	// or empty for a custom provider. It is only used for an exact models.dev
	// provider/model comparison; it never changes discovery or routing.
	OfficialProvider string `json:"-"`
}

func (p ProviderInput) String() string   { return "modelcatalog.ProviderInput{redacted}" }
func (p ProviderInput) GoString() string { return p.String() }

// The preview request is deliberately separate from saved discovery: it keeps
// no result cache and its raw-response and encoded-response budgets are
// independent from the smaller saved-provider limits. Protocol and preset are
// caller enrichment labels only; they never fork the shared fetch/parse. The
// credential is never part of a formatted representation.
type PreviewInput struct {
	BaseURL          string `json:"-"`
	Credential       string `json:"-"`
	Protocol         string `json:"-"`
	Preset           string `json:"-"`
	OfficialProvider string `json:"-"`
}

func (p PreviewInput) String() string   { return "modelcatalog.PreviewInput{redacted}" }
func (p PreviewInput) GoString() string { return p.String() }

const (
	// PreviewMaxRawBytes is the cumulative raw model-list budget for one
	// preview, across candidate URLs and paginated responses. Redirect bodies
	// are closed without reading.
	PreviewMaxRawBytes = 16 << 20
	// PreviewMaxItems bounds the number of returned items. The parsed list may
	// be larger; total still reports the full parsed count.
	PreviewMaxItems = 1000
	// PreviewMaxBytes bounds the complete encoded success body.
	PreviewMaxBytes = 4 << 20
)

type PreviewResult struct {
	Status    string        `json:"status"`
	Items     []CatalogItem `json:"items"`
	Total     int           `json:"total"`
	Truncated bool          `json:"truncated"`
	// The control handler commits these exact bytes before the flight deadline.
	Encoded  []byte    `json:"-"`
	Deadline time.Time `json:"-"`
}

// previewFetched is the immutable shared product of one preview fetch/parse
// flight. Callers clone items before enrichment so a per-caller preset or
// metadata snapshot never mutates another caller's result.
type previewFetched struct {
	items    []CatalogItem
	deadline time.Time
	stamp    string
}

type PageQuery struct {
	Limit  int
	Cursor string
	// CatalogProvider explicitly selects one loaded models.dev provider when
	// the saved account has no usable provider list.
	CatalogProvider string
}

// ReadInput is a local-only catalog read scope. BaseURL is the configured
// provider base captured from the current core view; it is never fetched.
type ReadInput struct {
	Identity string
	BaseURL  string
	Query    PageQuery
}

type Page struct {
	Status             string           `json:"status"`
	UpdatedAt          *string          `json:"updated_at"`
	Items              []CatalogItem    `json:"items"`
	NextCursor         *string          `json:"next_cursor"`
	Total              int              `json:"total"`
	Truncated          bool             `json:"truncated"`
	ListSource         *string          `json:"list_source"`
	ReferenceProvider  *string          `json:"reference_provider"`
	ReferenceUpdatedAt *string          `json:"reference_updated_at"`
	ReferenceVersion   *string          `json:"reference_version"`
	ReferenceProviders []ProviderChoice `json:"reference_providers"`
}
type RefreshResult struct {
	Status    string  `json:"status"`
	UpdatedAt *string `json:"updated_at"`
	Total     int     `json:"total"`
}
type MetadataReceipt struct {
	Status    string  `json:"status"`
	UpdatedAt *string `json:"updated_at"`
	Revision  *string `json:"revision"`
}
type cacheEntry struct {
	key, base, stamp, generation string
	official                     string
	fetched, used                time.Time
	raw                          []byte
	stale                        bool
}
type flight struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	auto    bool
	result  any
	err     error
}

// metadataSnapshot pins one immutable parsed catalog generation (including its
// prebuilt normalized index) so callers can enrich outside Service.mu without
// observing a later publication or blocking on one.
type metadataSnapshot struct {
	metadata    Metadata
	stamp       string
	stale       bool
	publishedAt time.Time
}

func (s *Service) metadataSnapshot() metadataSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.metadataSnapshotLocked()
}

func (s *Service) metadataSnapshotLocked() metadataSnapshot {
	return metadataSnapshot{metadata: s.metadata, stamp: s.metadataStamp, stale: s.metadataStale, publishedAt: s.metadataPublishedAt}
}

type Service struct {
	acquireMutation func() (func(), error)
	closed          bool

	commitMetadata                  func(string, string) error
	mu                              sync.Mutex
	client                          *http.Client
	previewClient                   *http.Client
	now                             func() time.Time
	cacheDir                        string
	secret                          [32]byte
	cache                           map[string]*cacheEntry
	cacheBytes                      int
	flights                         map[string]*flight
	attempts                        map[string]time.Time
	previewFlights                  map[string]*flight
	previewCompleted                map[string]time.Time
	metadata                        Metadata
	metadataStale                   bool
	metadataStamp, metadataRevision string
	metadataPublishedAt             time.Time
	priceSnapshots                  []listPriceSnapshot
	sequence                        uint64

	// AutoRefresh metadata lifecycle state.
	firstReady       chan struct{}
	firstOnce        sync.Once
	firstStarted     bool
	autoStarted      bool
	autoFailedAt     time.Time
	metadataLoadedAt time.Time
}

func NewService(d Dependencies) *Service {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Transport == nil {
		d.Transport = http.DefaultTransport
	}
	// Outbound wraps the bounded transport (not the other way around):
	// boundedCatalogTransport needs the raw *http.Transport to disable
	// connection reuse, and the wrapper must sit outside so every request and
	// redirect hop is sanitized.
	d.Transport = outbound.Transport(boundedCatalogTransport(d.Transport))
	s := &Service{acquireMutation: d.AcquireMutation, commitMetadata: os.Rename, client: newCatalogClient(d.Transport), now: d.Now, cacheDir: d.CacheDir, cache: map[string]*cacheEntry{}, flights: map[string]*flight{}, attempts: map[string]time.Time{}, previewFlights: map[string]*flight{}, previewCompleted: map[string]time.Time{}, metadata: Metadata{
		index:             map[string][]metadataRow{},
		providerRows:      map[string][]metadataRow{},
		providerNames:     map[string]string{},
		endpointProviders: map[string]map[string]struct{}{},
		aliasEndpoints:    map[string]string{},
		normalized:        map[string][]normalizedRef{},
		official:          map[string][]*metadataRow{},
	}}
	previewClient := *s.client
	previewClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if err := s.client.CheckRedirect(req, via); err != nil {
			return err
		}
		// Prevent net/http's implicit redirect drain from spending untracked
		// bytes or time. Discovery's transport already disables connection reuse.
		_ = req.Response.Body.Close()
		req.Response.Body = http.NoBody
		return nil
	}
	s.previewClient = &previewClient
	if _, e := rand.Read(s.secret[:]); e != nil {
		panic("catalog random source unavailable")
	}
	s.loadMetadata()
	s.loadAutoFailure()
	s.firstReady = make(chan struct{})
	return s
}

// boundedCatalogTransport keeps the catalog client from pooling upstream
// connections. HTTP/2 stays enabled: several gateways close plain HTTP/1.1
// upstreams, which failed every provider model list except the one endpoint
// that also served HTTP/1.1 (live evidence 2026-11-04).
func boundedCatalogTransport(transport http.RoundTripper) http.RoundTripper {
	if t, ok := transport.(*http.Transport); ok {
		clone := t.Clone()
		clone.DisableKeepAlives = true
		return clone
	}
	return transport
}

// maxCatalogRedirects bounds a same-origin redirect chain. A custom
// CheckRedirect replaces the standard client's own ten-hop limit.
const maxCatalogRedirects = 3

// newCatalogClient follows same-origin redirects: gateways such as AMD Radeon
// Cloud answer an intermittent 307 on the model list. A redirect that changes
// host or scheme is refused outright — the standard client forwards headers
// such as x-api-key to another host and keeps Authorization on an https→http
// downgrade, so either could leak the saved key. The refused 3xx surfaces as
// an HTTP status failure.
func newCatalogClient(transport http.RoundTripper) *http.Client {
	return &http.Client{Transport: transport, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) > maxCatalogRedirects || req.URL.Host != via[0].URL.Host || req.URL.Scheme != via[0].URL.Scheme {
			return http.ErrUseLastResponse
		}
		return nil
	}}
}
func (s *Service) digest(parts ...string) string {
	m := hmac.New(sha256.New, s.secret[:])
	m.Write([]byte("modelrouter/model-catalog/v1\x00"))
	for _, p := range parts {
		m.Write([]byte(strconv.Itoa(len(p)) + ":" + p))
	}
	return hex.EncodeToString(m.Sum(nil))
}
func (s *Service) cacheKey(p ProviderInput) string {
	return s.digest(p.Identity, p.BaseURL, p.Credential)
}
func (s *Service) run(ctx context.Context, key string, interval, timeout time.Duration, auto bool, work func(context.Context) (any, error)) (any, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, ErrUnavailable
	}
	f := s.flights[key]
	if f == nil {
		if at, ok := s.attempts[key]; ok && s.now().Sub(at) < interval {
			s.mu.Unlock()
			return nil, ErrThrottled
		}
		if len(s.flights) >= 4 {
			s.mu.Unlock()
			return nil, ErrThrottled
		}
		var endMutation func()
		if s.acquireMutation != nil {
			var err error
			endMutation, err = s.acquireMutation()
			if err != nil {
				s.mu.Unlock()
				return nil, ErrUnavailable
			}
		}
		// The bounded attempt table is separate from successful-cache LRU state.
		if len(s.attempts) >= 256 {
			var oldest string
			var at time.Time
			for k, t := range s.attempts {
				if oldest == "" || t.Before(at) {
					oldest, at = k, t
				}
			}
			delete(s.attempts, oldest)
		}
		s.attempts[key] = s.now()
		root, cancel := context.WithTimeout(context.Background(), timeout)
		f = &flight{done: make(chan struct{}), cancel: cancel}
		s.flights[key] = f
		go func() {
			result, err := work(root)
			s.mu.Lock()
			f.result, f.err = result, err
			var failedAt time.Time
			if f.auto && err != nil && !errors.Is(err, context.Canceled) {
				failedAt = s.now()
				s.autoFailedAt = failedAt
			}
			s.mu.Unlock()
			cancel()
			if !failedAt.IsZero() {
				s.persistAutoFailure(failedAt)
			}
			// A canceled last waiter may have returned during durable work.
			// Keep the flight visible to shutdown until work/publication and its
			// one lifecycle release are complete. Never release under mu.
			if endMutation != nil {
				endMutation()
			}
			s.mu.Lock()
			delete(s.flights, key)
			close(f.done)
			s.mu.Unlock()
		}()
	}
	f.waiters++
	f.auto = f.auto || auto
	s.mu.Unlock()
	select {
	case <-ctx.Done():
		s.mu.Lock()
		f.waiters--
		if f.waiters == 0 {
			f.cancel()
		}
		s.mu.Unlock()
		return nil, ctx.Err()
	case <-f.done:
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return f.result, f.err
	}
}

// runPreview is the preview-only singleflight runner. It keeps accounting
// separate from saved discovery, never acquires a mutation lease (preview
// performs no cache/config/disk write), and retains only one completion
// timestamp per key: an in-flight request joins the existing deadline, while a
// repeat after success or failure is throttled for the interval instead of
// replaying a stored result.
func (s *Service) runPreview(ctx context.Context, key string, interval, timeout time.Duration, work func(context.Context) (any, error)) (any, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, ErrUnavailable
	}
	f := s.previewFlights[key]
	if f == nil {
		now := s.now()
		if at, ok := s.previewCompleted[key]; ok && now.Sub(at) < interval {
			s.mu.Unlock()
			return nil, ErrThrottled
		}
		if len(s.previewFlights) >= 4 {
			s.mu.Unlock()
			return nil, ErrThrottled
		}
		for k, at := range s.previewCompleted {
			if now.Sub(at) >= interval {
				delete(s.previewCompleted, k)
			}
		}
		// Each active flight reserves its completion slot; a recent completion
		// cannot be evicted to make room for a different key.
		if len(s.previewFlights)+len(s.previewCompleted) >= 256 {
			s.mu.Unlock()
			return nil, ErrThrottled
		}
		root, cancel := context.WithTimeout(context.Background(), timeout)
		f = &flight{done: make(chan struct{}), cancel: cancel}
		s.previewFlights[key] = f
		go func() {
			result, err := work(root)
			if err == nil && root.Err() != nil {
				result, err = nil, root.Err()
			}
			err = normalizePreviewError(err)
			cancel()
			s.mu.Lock()
			f.result, f.err = result, err
			delete(s.previewFlights, key)
			s.previewCompleted[key] = s.now()
			close(f.done)
			s.mu.Unlock()
		}()
	}
	f.waiters++
	s.mu.Unlock()
	select {
	case <-ctx.Done():
		s.mu.Lock()
		f.waiters--
		if f.waiters == 0 {
			f.cancel()
		}
		s.mu.Unlock()
		return nil, ctx.Err()
	case <-f.done:
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return f.result, f.err
	}
}

// normalizePreviewError makes every preview work failure a fixed class or
// numeric status. Provider pagination prose, URLs, bodies and resolver text
// never reach the control detail.
func normalizePreviewError(err error) error {
	if err == nil {
		return nil
	}
	var detail *DetailError
	if errors.As(err, &detail) {
		if detail.Detail != "" {
			return detail
		}
		return &DetailError{Err: detail.Err, Detail: previewClassDetail(detail.Err)}
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return &DetailError{Err: ErrUnavailable, Detail: "timed out"}
	case errors.Is(err, context.Canceled):
		return &DetailError{Err: ErrUnavailable, Detail: "canceled"}
	case errors.Is(err, ErrInvalid):
		return &DetailError{Err: ErrInvalid, Detail: "invalid model list"}
	case errors.Is(err, ErrUnavailable):
		return &DetailError{Err: ErrUnavailable, Detail: "request failed"}
	default:
		return &DetailError{Err: ErrUnavailable, Detail: "request failed"}
	}
}

func previewClassDetail(class error) string {
	switch {
	case errors.Is(class, ErrInvalid):
		return "invalid model list"
	default:
		return "request failed"
	}
}

// maxListPages bounds the has_more/last_id pagination walk; a list that still
// claims more after this many pages is treated as invalid instead of silently
// truncated.
const maxListPages = 10

func (s *Service) fetch(ctx context.Context, url, key string, max int64) ([]byte, error) {
	return s.fetchWithin(ctx, url, key, max, nil)
}

// fetchWithin applies the optional cumulative preview budget to one response
// body. Saved discovery passes nil and keeps its per-response bound.
func (s *Service) fetchWithin(ctx context.Context, url, key string, max int64, remaining *int64) ([]byte, error) {
	preview := remaining != nil
	if preview && *remaining <= 0 {
		return nil, &DetailError{Err: ErrInvalid, Detail: "response over the size bound"}
	}
	req, e := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if e != nil {
		return nil, &DetailError{Err: ErrUnavailable, Detail: "request build failed"}
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	req.Header.Set("Accept", "application/json")
	client := s.client
	if preview {
		client = s.previewClient
	}
	resp, e := client.Do(req)
	if e != nil {
		detail := sanitizeDetail(url + ": " + fetchClass(e))
		if preview {
			detail = fetchClass(e)
		}
		return nil, &DetailError{Err: ErrUnavailable, Detail: detail}
	}
	defer resp.Body.Close()
	if resp.StatusCode == 401 || resp.StatusCode == 403 {
		// One bounded auth-shape fallback: some gateways require the key in
		// x-api-key and refuse the Bearer form (3rd-magpie authheader behavior).
		if alt, e := s.fetchOnceWithin(ctx, url, key, "X-Api-Key", max, remaining); e == nil {
			return alt, nil
		}
	}
	if resp.StatusCode != 200 {
		detail := sanitizeDetail(fmt.Sprintf("%s: HTTP %d", url, resp.StatusCode))
		if preview {
			detail = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
		return nil, &DetailError{Err: ErrUnavailable, Detail: detail}
	}
	limit := max
	if preview {
		limit = min(limit, *remaining)
	}
	b, e := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if preview {
		// Charge every byte actually consumed, including a partial or
		// oversized read, before deciding whether another candidate may run.
		*remaining -= int64(len(b))
	}
	if e != nil {
		if preview {
			return nil, &DetailError{Err: ErrUnavailable, Detail: "response read failed"}
		}
		return nil, &DetailError{Err: ErrInvalid, Detail: sanitizeDetail(url + ": response over the size bound")}
	}
	if int64(len(b)) > limit {
		detail := sanitizeDetail(url + ": response over the size bound")
		if preview {
			detail = "response over the size bound"
		}
		return nil, &DetailError{Err: ErrInvalid, Detail: detail}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return b, nil
}

// fetchOnceWithin re-issues the list request with the key moved into the named
// header; its result is only used to replace a failed Bearer attempt.
func (s *Service) fetchOnceWithin(ctx context.Context, url, key, header string, max int64, remaining *int64) ([]byte, error) {
	preview := remaining != nil
	req, e := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if e != nil {
		return nil, &DetailError{Err: ErrUnavailable, Detail: "request build failed"}
	}
	if key != "" {
		req.Header.Set(header, key)
	}
	req.Header.Set("Accept", "application/json")
	client := s.client
	if preview {
		client = s.previewClient
	}
	resp, e := client.Do(req)
	if e != nil {
		detail := sanitizeDetail(url + ": " + fetchClass(e))
		if preview {
			detail = fetchClass(e)
		}
		return nil, &DetailError{Err: ErrUnavailable, Detail: detail}
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		detail := sanitizeDetail(fmt.Sprintf("%s: HTTP %d", url, resp.StatusCode))
		if preview {
			detail = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
		return nil, &DetailError{Err: ErrUnavailable, Detail: detail}
	}
	limit := max
	if preview {
		limit = min(limit, *remaining)
	}
	b, e := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if preview {
		*remaining -= int64(len(b))
	}
	if e != nil {
		if preview {
			return nil, &DetailError{Err: ErrUnavailable, Detail: "response read failed"}
		}
		return nil, &DetailError{Err: ErrInvalid, Detail: sanitizeDetail(url + ": response over the size bound")}
	}
	if int64(len(b)) > limit {
		detail := sanitizeDetail(url + ": response over the size bound")
		if preview {
			detail = "response over the size bound"
		}
		return nil, &DetailError{Err: ErrInvalid, Detail: detail}
	}
	if preview && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return b, nil
}

// fetchClass reduces a transport error to a fixed failure class; the wrapped
// error text can embed upstream or resolver prose.
func fetchClass(e error) string {
	switch {
	case errors.Is(e, context.DeadlineExceeded):
		return "timed out"
	case errors.Is(e, context.Canceled):
		return "canceled"
	default:
		return "connection failed"
	}
}

// sanitizeDetail bounds and flattens a failure reason for control display.
func sanitizeDetail(detail string) string {
	detail = strings.Join(strings.Fields(detail), " ")
	if len(detail) > 256 {
		detail = strings.TrimSpace(detail[:256])
	}
	return detail
}

// fetchModelList asks the bounded candidate list URLs until one yields a model
// list, then merges the has_more/last_id pages into one raw data array. A
// versioned base (…/v1, …/v4, …/v1beta) is asked only as written.
func (s *Service) fetchModelList(ctx context.Context, base, key string) ([]byte, error) {
	return s.fetchModelListWithin(ctx, base, key, nil)
}

func (s *Service) fetchModelListWithin(ctx context.Context, base, key string, remaining *int64) ([]byte, error) {
	preview := remaining != nil
	var errs []string
	var previewErr error
	class := error(ErrUnavailable)
	for _, endpoint := range modelListURLs(base) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if preview && *remaining <= 0 {
			return nil, &DetailError{Err: ErrInvalid, Detail: "response over the size bound"}
		}
		b, err := s.fetchListPagesWithin(ctx, endpoint, key, remaining)
		if err == nil {
			return b, nil
		}
		// A reachable but wrong-shaped upstream is a URL problem the user can
		// fix, so that class wins over a later candidate's connection failure.
		if errors.Is(err, ErrInvalid) {
			class = ErrInvalid
			if previewErr == nil || !errors.Is(previewErr, ErrInvalid) {
				previewErr = err
			}
		} else if previewErr == nil {
			previewErr = err
		}
		if preview && *remaining <= 0 {
			return nil, &DetailError{Err: ErrInvalid, Detail: "response over the size bound"}
		}
		if !preview {
			errs = append(errs, err.Error())
		}
	}
	if preview {
		if previewErr != nil {
			if errors.Is(previewErr, ErrInvalid) {
				return nil, &DetailError{Err: ErrInvalid, Detail: previewDetail(previewErr)}
			}
			return nil, previewErr
		}
		return nil, &DetailError{Err: ErrUnavailable, Detail: "request failed"}
	}
	return nil, &DetailError{Err: class, Detail: sanitizeDetail(strings.Join(errs, "; "))}
}

// previewDetail returns a fixed class for a preview candidate failure. A
// numeric HTTP status is kept; internal pagination/shape prose is not.
func previewDetail(err error) string {
	var detail *DetailError
	if errors.As(err, &detail) && detail.Detail != "" {
		return detail.Detail
	}
	if errors.Is(err, ErrInvalid) {
		return "invalid model list"
	}
	return "request failed"
}

// fetchListPages walks the OpenAI-style has_more/last_id pagination to the end.
// Half a list is not a list: a missing, repeated or non-terminating cursor is
// an invalid catalog, never a silently truncated one.
func (s *Service) fetchListPages(ctx context.Context, endpoint, key string) ([]byte, error) {
	return s.fetchListPagesWithin(ctx, endpoint, key, nil)
}

func (s *Service) fetchListPagesWithin(ctx context.Context, endpoint, key string, remaining *int64) ([]byte, error) {
	preview := remaining != nil
	var items []json.RawMessage
	previous := ""
	first := endpoint
	for i := 0; i < maxListPages; i++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		b, err := s.fetchWithin(ctx, endpoint, key, ProviderMaxBytes, remaining)
		if err != nil {
			return nil, err
		}
		var page struct {
			Data    []json.RawMessage `json:"data"`
			HasMore *bool             `json:"has_more"`
			LastID  string            `json:"last_id"`
		}
		if json.Unmarshal(b, &page) != nil || page.Data == nil {
			detail := sanitizeDetail(endpoint + ": not a model list")
			if preview {
				detail = "invalid model list"
			}
			return nil, &DetailError{Err: ErrInvalid, Detail: detail}
		}
		items = append(items, page.Data...)
		if len(items) > ProviderMaxModels {
			detail := sanitizeDetail(endpoint + ": model list over the count bound")
			if preview {
				detail = "invalid model list"
			}
			return nil, &DetailError{Err: ErrInvalid, Detail: detail}
		}
		if page.HasMore == nil || !*page.HasMore || page.LastID == "" {
			return rebuildDataArray(items), nil
		}
		if page.LastID == previous {
			detail := sanitizeDetail(endpoint + ": pagination stalled")
			if preview {
				detail = "invalid model list"
			}
			return nil, &DetailError{Err: ErrInvalid, Detail: detail}
		}
		previous = page.LastID
		endpoint = first + "?limit=1000&after_id=" + neturl.QueryEscape(page.LastID)
	}
	detail := sanitizeDetail(endpoint + ": pagination did not end")
	if preview {
		detail = "invalid model list"
	}
	return nil, &DetailError{Err: ErrInvalid, Detail: detail}
}

// rebuildDataArray merges raw page rows into one strict envelope for the
// existing provider parser without re-encoding upstream values.
func rebuildDataArray(items []json.RawMessage) []byte {
	var buf bytes.Buffer
	buf.WriteString(`{"data":[`)
	for i, item := range items {
		if i > 0 {
			buf.WriteByte(',')
		}
		buf.Write(item)
	}
	buf.WriteString(`]}`)
	return buf.Bytes()
}

// maxModelListURLs is the documented per-refresh candidate bound.
const maxModelListURLs = 3

// modelListURLs mirrors the 3rd-magpie candidate order: base/models, then a
// versioned subpath, then the stripped-root spelling for pasted endpoint URLs,
// bounded to maxModelListURLs.
func modelListURLs(base string) []string {
	urls := []string{base + "/models"}
	if versionedPath(base) {
		return urls
	}
	urls = append(urls, base+"/v1/models")
	root := base
	for _, suffix := range []string{"/anthropic", "/apps/anthropic", "/api/anthropic", "/v1", "/api", "/api/v1"} {
		root = strings.TrimSuffix(root, suffix)
	}
	if root != base {
		urls = append(urls, root+"/v1/models", root+"/models")
	}
	return urls[:min(len(urls), maxModelListURLs)]
}

// versionedPath reports whether the base path already names an API version, so
// appending another one can only miss.
func versionedPath(base string) bool {
	u, err := neturl.Parse(base)
	if err != nil {
		return false
	}
	for _, part := range strings.Split(u.Path, "/") {
		if len(part) >= 2 && part[0] == 'v' && (part[1] >= '0' && part[1] <= '9') {
			return true
		}
		if part == "v1beta" || part == "v1alpha" {
			return true
		}
	}
	return false
}
func (s *Service) RefreshProvider(ctx context.Context, p ProviderInput) (RefreshResult, error) {
	base, e := configured.CanonicalModelBaseURL(p.BaseURL)
	if e != nil || p.Identity == "" || len(p.Identity) > 512 || strings.ContainsAny(p.Credential, "\r\n") {
		return RefreshResult{}, ErrInvalid
	}
	p.BaseURL = base
	key := s.cacheKey(p)
	// Once a different credential is observed the old cache is invalid, even if
	// the explicit refresh fails. A read itself never resolves a credential.
	s.mu.Lock()
	if old := s.cache[p.Identity]; old == nil || old.key != key {
		if old != nil {
			s.cacheBytes -= len(old.raw)
			delete(s.cache, p.Identity)
		}
		for len(s.cache) >= 128 {
			var oldest string
			var at time.Time
			for k, v := range s.cache {
				if oldest == "" || v.used.Before(at) {
					oldest, at = k, v.used
				}
			}
			s.cacheBytes -= len(s.cache[oldest].raw)
			delete(s.cache, oldest)
		}
		s.cache[p.Identity] = &cacheEntry{key: key, base: base, official: p.OfficialProvider, used: s.now()}
	} else {
		old.official = p.OfficialProvider
	}
	s.mu.Unlock()
	result, e := s.run(ctx, key, 5*time.Second, 8*time.Second, false, func(ctx context.Context) (any, error) {
		raw, e := s.fetchModelList(ctx, base, p.Credential)
		var items []CatalogItem
		if e == nil {
			items, e = ParseProvider(strings.NewReader(string(raw)))
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if current := s.cache[p.Identity]; current == nil || current.key != key {
			return nil, ErrCursor
		}
		if e != nil {
			if entry := s.cache[p.Identity]; entry != nil && entry.key == key {
				entry.stale = true
			}
			return nil, e
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		stamp := s.now().UTC().Format(time.RFC3339Nano)
		stampProviderSources(items, stamp)
		encoded, _ := json.Marshal(items)
		if len(encoded) > 16<<20 {
			return nil, ErrInvalid
		}
		if old := s.cache[p.Identity]; old != nil {
			s.cacheBytes -= len(old.raw)
			delete(s.cache, p.Identity)
		}
		for len(s.cache) >= 128 || s.cacheBytes+len(encoded) > 16<<20 {
			var oldest string
			var at time.Time
			for k, v := range s.cache {
				if oldest == "" || v.used.Before(at) {
					oldest, at = k, v.used
				}
			}
			if oldest == "" {
				return nil, ErrInvalid
			}
			s.cacheBytes -= len(s.cache[oldest].raw)
			delete(s.cache, oldest)
		}
		s.sequence++
		s.cache[p.Identity] = &cacheEntry{key: key, base: base, stamp: stamp, generation: strconv.FormatUint(s.sequence, 10), official: p.OfficialProvider, fetched: s.now(), used: s.now(), raw: encoded}
		s.cacheBytes += len(encoded)
		return RefreshResult{Status: "loaded", UpdatedAt: &stamp, Total: len(items)}, nil
	})
	if e != nil {
		return RefreshResult{}, e
	}
	return result.(RefreshResult), nil
}

// PreviewProvider performs one bounded, read-only provider model-list read. The
// shared flight key is only the canonical URL plus resolved credential digest;
// protocol and preset affect per-caller enrichment, never shared fetch identity.
func (s *Service) PreviewProvider(ctx context.Context, p PreviewInput) (PreviewResult, error) {
	base, e := configured.CanonicalModelBaseURL(p.BaseURL)
	if e != nil || p.Credential == "" || strings.ContainsAny(p.Credential, "\r\n") {
		return PreviewResult{}, ErrInvalid
	}
	p.BaseURL = base
	key := s.digest("preview-fetch", base, p.Credential)
	result, e := s.runPreview(ctx, key, 5*time.Second, 8*time.Second, func(ctx context.Context) (any, error) {
		remaining := int64(PreviewMaxRawBytes)
		raw, e := s.fetchModelListWithin(ctx, base, p.Credential, &remaining)
		if e != nil {
			return nil, e
		}
		stamp := s.now().UTC().Format(time.RFC3339Nano)
		items, e := ParseProvider(strings.NewReader(string(raw)))
		if e != nil {
			return nil, e
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		deadline, _ := ctx.Deadline()
		return previewFetched{items: items, deadline: deadline, stamp: stamp}, nil
	})
	if e != nil {
		return PreviewResult{}, e
	}
	fetched, ok := result.(previewFetched)
	if !ok {
		return PreviewResult{}, &DetailError{Err: ErrUnavailable, Detail: "request failed"}
	}
	postCtx, cancel := previewPostContext(ctx, fetched.deadline)
	defer cancel()
	return s.completePreview(postCtx, p, fetched)
}

func (s *Service) completePreview(ctx context.Context, p PreviewInput, fetched previewFetched) (PreviewResult, error) {
	if err := ctx.Err(); err != nil {
		return PreviewResult{}, normalizePreviewError(err)
	}
	deadline, _ := ctx.Deadline()
	remaining := time.Until(deadline)
	softDeadline := deadline.Add(-min(250*time.Millisecond, remaining/4))
	optional, cancel := context.WithDeadline(ctx, softDeadline)
	defer cancel()
	cutoff := time.Now().Add(previewMetadataMaxWait)
	if softDeadline.Before(cutoff) {
		cutoff = softDeadline
	}
	type enrichment struct {
		result PreviewResult
		err    error
	}
	enriched := make(chan enrichment, 1)
	entry := &cacheEntry{base: p.BaseURL, official: p.OfficialProvider}
	// Prepare the bounded fallback while metadata waits, so optional work cannot
	// leave encoding the fallback until just before the hard deadline.
	go func() {
		defer close(enriched)
		snap := s.awaitInitialMetadata(optional, cutoff)
		if snap.stamp != "" && optional.Err() == nil {
			result, err := s.encodePreview(optional, fetched, p.Credential, entry, snap)
			enriched <- enrichment{result, err}
		}
	}()
	result, err := s.encodePreview(ctx, fetched, p.Credential, entry, metadataSnapshot{})
	if err != nil {
		return PreviewResult{}, normalizePreviewError(err)
	}
	select {
	case candidate, ok := <-enriched:
		if ok && optional.Err() == nil && time.Now().Before(softDeadline) {
			result, err = candidate.result, candidate.err
		}
	case <-optional.Done():
	}
	if err := ctx.Err(); err != nil {
		return PreviewResult{}, normalizePreviewError(err)
	}
	if !time.Now().Before(deadline) {
		return PreviewResult{}, normalizePreviewError(context.DeadlineExceeded)
	}
	return result, normalizePreviewError(err)
}

func (s *Service) encodePreview(ctx context.Context, fetched previewFetched, credential string, entry *cacheEntry, snap metadataSnapshot) (PreviewResult, error) {
	total := len(fetched.items)
	items := slices.Clone(fetched.items[:min(total, PreviewMaxItems)])
	for i := range items {
		if err := ctx.Err(); err != nil {
			return PreviewResult{}, err
		}
		items[i].Sources = maps.Clone(items[i].Sources)
		items[i].Details = cloneValue(items[i].Details)
	}
	stampProviderSources(items, fetched.stamp)
	for i := range items {
		if err := ctx.Err(); err != nil {
			return PreviewResult{}, err
		}
		if snap.stamp != "" {
			s.enrichProviderItem(&items[i], entry, snap)
		}
		detachPreviewValues(&items[i])
	}
	if previewLeaksCredential(items, credential) {
		return PreviewResult{}, &DetailError{Err: ErrInvalid, Detail: "invalid model list"}
	}
	bounded, e := boundPreviewResult(ctx, items, total)
	if e != nil {
		return PreviewResult{}, e
	}
	bounded.Deadline = fetched.deadline
	return bounded, nil
}

// previewPostContext keeps the original flight deadline while also honoring the
// caller's cancellation. Enrichment and encoding never extend the shared 8s.
func previewPostContext(ctx context.Context, deadline time.Time) (context.Context, context.CancelFunc) {
	if deadline.IsZero() {
		return context.WithCancel(ctx)
	}
	if current, ok := ctx.Deadline(); ok && current.Before(deadline) {
		deadline = current
	}
	return context.WithDeadline(ctx, deadline)
}

// previewMetadataMaxWait caps the wait, independently of the time needed to
// enrich and encode the chosen snapshot.
const previewMetadataMaxWait = 2 * time.Second

// Detach values after enrichment: the top-level pointers may come from the
// metadata snapshot, and the details values come from the shared parsed result.
// The details container, sources map, and recomputed comparison already belong
// to this caller.
func detachPreviewValues(item *CatalogItem) {
	item.Name = cloneValue(item.Name)
	item.ContextLimit = cloneValue(item.ContextLimit)
	item.OutputLimit = cloneValue(item.OutputLimit)
	item.Capabilities.Tools = cloneValue(item.Capabilities.Tools)
	item.Capabilities.Vision = cloneValue(item.Capabilities.Vision)
	item.Capabilities.Reasoning = cloneValue(item.Capabilities.Reasoning)
	if item.ListPrice != nil {
		price := *item.ListPrice
		price.Input = cloneValue(price.Input)
		price.Output = cloneValue(price.Output)
		price.CacheRead = cloneValue(price.CacheRead)
		price.CacheWrite = cloneValue(price.CacheWrite)
		item.ListPrice = &price
	}
	if d := item.Details; d != nil {
		d.ContextWindow = cloneValue(d.ContextWindow)
		d.MaxInputTokens = cloneValue(d.MaxInputTokens)
		d.MaxOutputTokens = cloneValue(d.MaxOutputTokens)
		d.InputModalities = cloneStrings(d.InputModalities)
		d.OutputModalities = cloneStrings(d.OutputModalities)
		d.Tools = cloneValue(d.Tools)
		d.Vision = cloneValue(d.Vision)
		d.Reasoning = cloneValue(d.Reasoning)
	}
}

func cloneStrings(in *[]string) *[]string {
	if in == nil {
		return nil
	}
	values := slices.Clone(*in)
	return &values
}

func cloneValue[T any](in *T) *T {
	if in == nil {
		return nil
	}
	value := *in
	return &value
}

func stampProviderSources(items []CatalogItem, stamp string) {
	for i := range items {
		for field, source := range items[i].Sources {
			source.FetchedAt = stamp
			source.Status = "fresh"
			items[i].Sources[field] = source
		}
	}
}

// previewLeaksCredential checks final variable string data, including derived
// IDs and enrichment. Built-in markers and generated timestamps aren't input.
func previewLeaksCredential(items []CatalogItem, credential string) bool {
	if credential == "" {
		return false
	}
	contains := func(values ...*string) bool {
		for _, value := range values {
			if value != nil && strings.Contains(*value, credential) {
				return true
			}
		}
		return false
	}
	for i := range items {
		item := &items[i]
		if strings.Contains(item.UpstreamID, credential) || strings.Contains(item.SuggestedID, credential) || contains(item.Name) {
			return true
		}
		if p := item.ListPrice; p != nil && contains(p.Input, p.Output, p.CacheRead, p.CacheWrite) {
			return true
		}
		if item.Details == nil {
			continue
		}
		if c := item.Details.Comparison; contains(c.OfficialProvider, c.OfficialID) {
			return true
		}
		for _, values := range []*[]string{item.Details.InputModalities, item.Details.OutputModalities} {
			if values == nil {
				continue
			}
			for _, value := range *values {
				if strings.Contains(value, credential) {
					return true
				}
			}
		}
	}
	return false
}

// boundPreviewResult trims the enriched prefix until the complete encoded
// receipt fits PreviewMaxBytes. total always remains the parsed list size, so
// truncated is accurate rather than a count of a silently shrunken list. The
// preview deadline is checked through encoding so a late success is never
// returned.
func boundPreviewResult(ctx context.Context, items []CatalogItem, total int) (PreviewResult, error) {
	if items == nil {
		items = []CatalogItem{}
	}
	if err := ctx.Err(); err != nil {
		return PreviewResult{}, err
	}
	encode := func(count int) (PreviewResult, []byte, error) {
		out := PreviewResult{Status: "loaded", Items: items[:count], Total: total, Truncated: count < total}
		raw, e := json.Marshal(out)
		return out, raw, e
	}
	out, raw, e := encode(len(items))
	if e != nil {
		return PreviewResult{}, ErrInvalid
	}
	if len(raw) <= PreviewMaxBytes {
		if err := ctx.Err(); err != nil {
			return PreviewResult{}, err
		}
		out.Encoded = raw
		return out, nil
	}
	lo, hi := 0, len(items)-1
	var best PreviewResult
	found := false
	for lo <= hi {
		if err := ctx.Err(); err != nil {
			return PreviewResult{}, err
		}
		mid := (lo + hi) / 2
		candidate, raw, e := encode(mid)
		if e != nil {
			return PreviewResult{}, ErrInvalid
		}
		if len(raw) <= PreviewMaxBytes {
			candidate.Encoded = raw
			best, found = candidate, true
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	if !found {
		return PreviewResult{}, ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return PreviewResult{}, err
	}
	return best, nil
}

type pageCursor struct {
	Identity   string `json:"i"`
	Generation string `json:"g"`
	Offset     int    `json:"o"`
}

func (s *Service) cursor(scope, generation string, offset int) string {
	b, _ := json.Marshal(pageCursor{s.digest(scope), generation, offset})
	return base64.RawURLEncoding.EncodeToString(b) + "." + s.digest(string(b))
}
func (s *Service) offset(cursor, scope, generation string) (int, error) {
	parts := strings.Split(cursor, ".")
	if len(cursor) > 2048 || len(parts) != 2 {
		return 0, ErrCursor
	}
	b, e := base64.RawURLEncoding.DecodeString(parts[0])
	if e != nil || !hmac.Equal([]byte(parts[1]), []byte(s.digest(string(b)))) {
		return 0, ErrCursor
	}
	var c pageCursor
	if json.Unmarshal(b, &c) != nil || c.Identity != s.digest(scope) || c.Generation != generation || c.Offset < 0 {
		return 0, ErrCursor
	}
	return c.Offset, nil
}

// readScope binds one account/config identity, explicit provider selection and
// effective source identity/revision. A change in any part invalidates a page
// cursor rather than mixing two lists.
func readScope(identity, selection, source, reference, revision string) string {
	return identity + "\x00" + selection + "\x00" + source + "\x00" + reference + "\x00" + revision
}

func (s *Service) metadataReady() bool { return s.metadataStamp != "" }

type referenceSource struct {
	source, provider, version string
	updatedAt                 *string
	items                     []CatalogItem
	truncated                 bool
}

func boundedReference(items []CatalogItem) ([]CatalogItem, bool) {
	if len(items) <= ProviderMaxModels {
		return items, false
	}
	return items[:ProviderMaxModels], true
}

func (s *Service) referenceSource(in ReadInput, q PageQuery) *referenceSource {
	if q.CatalogProvider != "" {
		items, ok := s.metadata.referenceItems(q.CatalogProvider, s.metadataStamp, s.metadataStale)
		if !ok {
			return nil
		}
		items, truncated := boundedReference(items)
		updated := s.metadataStamp
		return &referenceSource{source: ListSourceModelsDev, provider: q.CatalogProvider, version: s.metadataRevision, updatedAt: &updated, items: items, truncated: truncated}
	}
	if s.metadataReady() {
		if provider, ok := s.metadata.matchProviderEndpoint(in.BaseURL); ok {
			items, found := s.metadata.referenceItems(provider, s.metadataStamp, s.metadataStale)
			if !found {
				return nil
			}
			items, truncated := boundedReference(items)
			updated := s.metadataStamp
			return &referenceSource{source: ListSourceModelsDev, provider: provider, version: s.metadataRevision, updatedAt: &updated, items: items, truncated: truncated}
		}
	}
	if canonical, err := configured.CanonicalModelBaseURL(in.BaseURL); err == nil && canonical == OpenDesignBaseURL {
		return &referenceSource{source: ListSourceOpenDesignPlugin, provider: OpenDesignPluginProvider, version: OpenDesignPluginVersion, items: openDesignReferenceItems()}
	}
	return nil
}

func (s *Service) enrichProviderItem(item *CatalogItem, entry *cacheEntry, snap metadataSnapshot) {
	match := MatchMetadata(entry.base, item.UpstreamID, snap.metadata)
	item.Ambiguous = match.Ambiguous
	if match.Item != nil {
		m := match.Item
		item.ContextLimit, item.OutputLimit, item.Capabilities, item.ListPrice = m.ContextLimit, m.OutputLimit, m.Capabilities, m.ListPrice
		if item.Name == nil {
			item.Name = m.Name
		}
		for field, source := range m.Sources {
			if field == "name" && item.Sources["name"].Source == "provider" {
				continue
			}
			source.FetchedAt = snap.stamp
			source.Status = "fresh"
			if snap.stale {
				source.Status = "stale"
			}
			item.Sources[field] = source
		}
		value := "exact"
		item.CatalogMatch = &value
	} else if !match.Ambiguous {
		// No exact base+id row: fall back to the normalized cross-provider
		// lookup. An ambiguous exact row suppresses this fallback entirely.
		// Provider details are never merged with metadata, and details keep no
		// catalog_match field.
		describe := snap.metadata.Describe(entry.base, item.UpstreamID)
		if describe.ContextLimit != nil {
			item.ContextLimit = describe.ContextLimit
		}
		if describe.OutputLimit != nil {
			item.OutputLimit = describe.OutputLimit
		}
		if describe.ContextLimit != nil || describe.OutputLimit != nil {
			value := describe.Match
			item.CatalogMatch = &value
			if item.Sources == nil {
				item.Sources = map[string]FieldSource{}
			}
			status := "fresh"
			if snap.stale {
				status = "stale"
			}
			if describe.ContextLimit != nil {
				item.Sources["context_limit"] = FieldSource{Source: "catalog", Status: status, FetchedAt: snap.stamp}
			}
			if describe.OutputLimit != nil {
				item.Sources["output_limit"] = FieldSource{Source: "catalog", Status: status, FetchedAt: snap.stamp}
			}
			item.OutputDefaulted = describe.OutputDefaulted
		}
	}
	// Provider details are never merged with metadata. Recompute only the
	// labelled comparison so a later metadata refresh is reflected while the
	// cached provider profile keeps its own fetch timestamp.
	if item.Details != nil {
		item.Details.Comparison = compareCatalogDetails(item.Details, matchOfficialReference(entry.official, item.UpstreamID, snap.metadata))
	}
}

func (s *Service) fillPage(out Page, items []CatalogItem, offset, limit int, scope, generation string, enrich func(*CatalogItem)) (Page, error) {
	if offset > len(items) {
		return Page{}, ErrInvalid
	}
	end := min(offset+limit, len(items))
	for i := offset; i < end; i++ {
		item := items[i]
		if enrich != nil {
			enrich(&item)
		}
		out.Items = append(out.Items, item)
		// Fit the wire page with room for the control envelope and cursor. A single
		// bounded item always fits; failure never masquerades as a complete list.
		b, _ := json.Marshal(out)
		if len(b) > 240<<10 {
			out.Items = out.Items[:len(out.Items)-1]
			break
		}
	}
	if len(out.Items) == 0 && offset < len(items) {
		return Page{}, ErrInvalid
	}
	next := offset + len(out.Items)
	if next < len(items) {
		c := s.cursor(scope, generation, next)
		out.NextCursor = &c
	}
	return out, nil
}

// Read keeps the provider-list-only read seam used by older callers. A real
// provider page passes its configured base through ReadCatalog.
func (s *Service) Read(identity string, q PageQuery) (Page, error) {
	return s.ReadCatalog(ReadInput{Identity: identity, Query: q})
}

// maxPriceSnapshots bounds the in-memory captured metadata generations used to
// price quota buckets. The public catalog carries no vendor effective dates, so
// a past bucket can only be priced by a snapshot this checkout actually saw.
// Eight generations keep ordinary manual refreshes from erasing the prior quote
// without growing into a second persistent store.
const maxPriceSnapshots = 8

type listPriceSnapshot struct {
	capturedMS int64
	// bases exists only for endpoints that resolved to exactly one provider at
	// capture time. A present base with no upstream entry means that provider
	// no longer listed the model; it is a real unknown, not a reason to borrow
	// an older snapshot.
	bases map[string]map[string]ListPrice
}

// ListPriceHistory returns this service's captured list-price snapshots for one
// exact provider endpoint and upstream, oldest first. It resolves the base only
// through the same unambiguous direct-or-validated-alias match as catalog reads
// and never infers from an account name or model suffix. Each entry's
// CapturedAtMS is when this checkout captured that metadata; it is never
// backdated to a vendor-claimed date. An entry with a nil Price still marks a
// captured snapshot that no longer listed the model.
func (s *Service) ListPriceHistory(base, upstream string) []DatedListPrice {
	lookup := s.CaptureListPriceHistory(base)
	if lookup == nil {
		return nil
	}
	return lookup(upstream)
}

// CaptureListPriceHistory freezes one endpoint's bounded capture history, so
// every upstream lookup in an estimate sees the same generations. Only the
// dates and references to immutable endpoint maps are copied under Service.mu.
func (s *Service) CaptureListPriceHistory(base string) func(string) []DatedListPrice {
	if s == nil {
		return nil
	}
	canonical, err := configured.CanonicalModelBaseURL(base)
	if err != nil {
		return nil
	}
	type endpointSnapshot struct {
		capturedMS int64
		prices     map[string]ListPrice
	}
	var history [maxPriceSnapshots]endpointSnapshot
	n := 0
	s.mu.Lock()
	for _, snapshot := range s.priceSnapshots {
		prices, ok := snapshot.bases[canonical]
		if !ok && n == 0 {
			continue
		}
		// After an endpoint has matched, a disappearance is a nil-price
		// barrier rather than permission to reuse the preceding quote.
		history[n] = endpointSnapshot{snapshot.capturedMS, prices}
		n++
	}
	s.mu.Unlock()
	return func(upstream string) []DatedListPrice {
		if upstream == "" {
			return nil
		}
		out := make([]DatedListPrice, 0, n)
		for _, snapshot := range history[:n] {
			entry := DatedListPrice{CapturedAtMS: snapshot.capturedMS}
			if price, ok := snapshot.prices[upstream]; ok {
				copied := cloneListPrice(price)
				entry.Price = &copied
			}
			out = append(out, entry)
		}
		return out
	}
}

func cloneListPrice(price ListPrice) ListPrice {
	for _, field := range []**string{&price.Input, &price.Output, &price.CacheRead, &price.CacheWrite} {
		if *field != nil {
			value := **field
			*field = &value
		}
	}
	return price
}

// rememberPriceSnapshot records one parsed metadata generation. Callers hold
// Service.mu under normal refresh; initial load runs before the service is
// shared. Invalid stamps never enter the dated price history.
func (s *Service) rememberPriceSnapshot(m Metadata, stamp string) {
	captured, err := time.Parse(time.RFC3339Nano, stamp)
	if err != nil || captured.UnixMilli() < 0 {
		return
	}
	snapshot := listPriceSnapshot{capturedMS: captured.UnixMilli(), bases: map[string]map[string]ListPrice{}}
	bases := make(map[string]struct{}, len(m.endpointProviders)+len(m.aliasEndpoints))
	for base := range m.endpointProviders {
		bases[base] = struct{}{}
	}
	for base := range m.aliasEndpoints {
		bases[base] = struct{}{}
	}
	for base := range bases {
		provider, ok := m.matchProviderEndpoint(base)
		if !ok {
			continue
		}
		snapshot.bases[base] = m.providerListPrices(provider)
	}
	// The public catalog's OpenAI, Anthropic and Google entries may omit `api`,
	// which leaves no endpoint-index row even though the exact official base is
	// known. Fall back only for those exact canonical bases, and only when the
	// exact endpoint match above did not already bind the base to a provider.
	for base, provider := range knownOfficialPriceProviders {
		if _, ok := snapshot.bases[base]; ok {
			continue
		}
		if _, ok := m.providerRows[provider]; !ok {
			continue
		}
		snapshot.bases[base] = m.providerListPrices(provider)
	}
	s.priceSnapshots = append(s.priceSnapshots, snapshot)
	if excess := len(s.priceSnapshots) - maxPriceSnapshots; excess > 0 {
		s.priceSnapshots = append([]listPriceSnapshot(nil), s.priceSnapshots[excess:]...)
	}
}

// providerListPrices copies one exact provider's model list prices. An empty map
// is a real captured generation with no quoted prices, not a missing match.
func (m Metadata) providerListPrices(provider string) map[string]ListPrice {
	prices := make(map[string]ListPrice)
	for i := range m.providerRows[provider] {
		item := m.providerRows[provider][i].item
		if item.UpstreamID == "" || item.ListPrice == nil {
			continue
		}
		prices[item.UpstreamID] = cloneListPrice(*item.ListPrice)
	}
	return prices
}

func (s *Service) ReadCatalog(in ReadInput) (Page, error) {
	q := in.Query
	if q.Limit == 0 {
		q.Limit = 50
	}
	if q.Limit < 1 || q.Limit > 100 || len(q.Cursor) > 2048 {
		return Page{}, ErrInvalid
	}
	if q.CatalogProvider != "" && !referenceProviderID.MatchString(q.CatalogProvider) {
		return Page{}, ErrSelection
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := Page{Status: "not_loaded", Items: []CatalogItem{}, ReferenceProviders: []ProviderChoice{}}
	if s.metadataReady() {
		out.ReferenceProviders = s.metadata.ProviderChoices()
	}
	if q.CatalogProvider != "" && (!s.metadataReady() || !s.metadata.knownProvider(q.CatalogProvider)) {
		return Page{}, ErrSelection
	}
	entry := s.cache[in.Identity]
	var providerItems []CatalogItem
	if entry != nil && entry.raw != nil {
		out.UpdatedAt = &entry.stamp
		if s.now().Sub(entry.fetched) >= 10*time.Minute {
			out.Status = "expired"
		} else {
			out.Status = "loaded"
			if entry.stale {
				out.Status = "stale"
			}
			if json.Unmarshal(entry.raw, &providerItems) != nil {
				return Page{}, ErrInvalid
			}
		}
	}
	if len(providerItems) > 0 {
		source := ListSourceProvider
		out.ListSource = &source
		scope := readScope(in.Identity, q.CatalogProvider, source, "", "")
		off, err := 0, error(nil)
		if q.Cursor != "" {
			off, err = s.offset(q.Cursor, scope, entry.generation)
			if err != nil {
				return Page{}, err
			}
		}
		entry.used = s.now()
		out.Total = len(providerItems)
		snap := s.metadataSnapshotLocked()
		return s.fillPage(out, providerItems, off, q.Limit, scope, entry.generation, func(item *CatalogItem) { s.enrichProviderItem(item, entry, snap) })
	}
	ref := s.referenceSource(in, q)
	if ref == nil {
		if q.Cursor != "" {
			return Page{}, ErrCursor
		}
		return out, nil
	}
	scope := readScope(in.Identity, q.CatalogProvider, ref.source, ref.provider, ref.version)
	off, err := 0, error(nil)
	if q.Cursor != "" {
		off, err = s.offset(q.Cursor, scope, "")
		if err != nil {
			return Page{}, err
		}
	}
	out.ListSource = &ref.source
	if ref.source == ListSourceModelsDev {
		out.ReferenceProvider = &ref.provider
	}
	out.ReferenceUpdatedAt = ref.updatedAt
	if ref.version != "" {
		out.ReferenceVersion = &ref.version
	}
	out.Total = len(ref.items)
	out.Truncated = ref.truncated
	return s.fillPage(out, ref.items, off, q.Limit, scope, "", nil)
}
func (s *Service) RefreshMetadata(ctx context.Context) (MetadataReceipt, error) {
	return s.refreshMetadata(ctx, false)
}

func (s *Service) refreshMetadata(ctx context.Context, auto bool) (MetadataReceipt, error) {
	result, e := s.run(ctx, "public-metadata", 60*time.Second, 10*time.Second, auto, func(ctx context.Context) (any, error) {
		raw, e := s.fetch(ctx, MetadataURL, "", MetadataMaxBytes)
		var m Metadata
		if e == nil {
			m, e = ParseMetadata(strings.NewReader(string(raw)))
		}
		if e == nil && ctx.Err() != nil {
			e = ctx.Err()
		}
		if e == nil {
			e = s.saveMetadata(raw)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if e != nil {
			if ctx.Err() == context.Canceled {
				return nil, context.Canceled
			}
			if !auto {
				s.metadataStale = true
			}
			return nil, e
		}
		stamp := s.now().UTC().Format(time.RFC3339Nano)
		hash := sha256.Sum256(raw)
		revision := hex.EncodeToString(hash[:])
		s.metadata = m
		s.metadataStamp = stamp
		s.metadataRevision = revision
		s.metadataStale = false
		s.metadataLoadedAt = s.now()
		s.rememberPriceSnapshot(m, stamp)
		// Use the same monotonic clock as the preview wait cutoff.
		s.metadataPublishedAt = time.Now()
		return MetadataReceipt{Status: "loaded", UpdatedAt: &stamp, Revision: &revision}, nil
	})
	if e != nil {
		return MetadataReceipt{}, e
	}
	return result.(MetadataReceipt), nil
}

// Describe resolves a batch of model ids against the loaded metadata. It waits
// up to budget for the first metadata download when none was ever loaded; a
// stale-but-valid cache returns immediately. The call never contacts an upstream
// provider and never requires credentials.
func (s *Service) Describe(ctx context.Context, baseURL string, ids []string, budget time.Duration) ([]DescribeResult, error) {
	m := s.awaitInitialMetadata(ctx, time.Now().Add(budget)).metadata
	out := make([]DescribeResult, len(ids))
	for i, id := range ids {
		out[i] = m.Describe(baseURL, id)
	}
	return out, nil
}

// Close refuses new flights and cancels existing work without waiting. Call
// Shutdown to affirmatively join any work already inside persistence/publication.
func (s *Service) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	for _, f := range s.flights {
		f.cancel()
	}
	for _, f := range s.previewFlights {
		f.cancel()
	}
}

// AutoRefreshAsync starts the one-time startup metadata download when there is
// no usable local cache or it is older than 24 hours. A genuine failed attempt
// keeps the old cache and is not retried automatically within one hour, even
// across a restart through the atomically written failed-at sidecar. firstReady
// closes once the attempt completes (or is unnecessary), so Describe/Preview
// waiters never block past the result. It runs at most once per process.
func (s *Service) AutoRefreshAsync() {
	s.mu.Lock()
	if s.closed || s.autoStarted {
		s.mu.Unlock()
		s.firstOnce.Do(func() { close(s.firstReady) })
		return
	}
	needed := s.metadataStamp == "" || !s.metadataLoadedAt.IsZero() && s.now().Sub(s.metadataLoadedAt) >= autoRefreshStaleAge
	recentFailure := !s.autoFailedAt.IsZero() && s.now().Sub(s.autoFailedAt) < autoRefreshRetryInterval
	if !needed || recentFailure {
		s.mu.Unlock()
		s.firstOnce.Do(func() { close(s.firstReady) })
		return
	}
	s.autoStarted = true
	s.firstStarted = true
	s.mu.Unlock()
	go func() {
		defer s.firstOnce.Do(func() { close(s.firstReady) })
		ctx, cancel := context.WithTimeout(context.Background(), autoRefreshTimeout)
		defer cancel()
		_, _ = s.refreshMetadata(ctx, true)
	}()
}

const (
	autoRefreshStaleAge      = 24 * time.Hour
	autoRefreshRetryInterval = time.Hour
	autoRefreshTimeout       = 30 * time.Second
	autoFailureFile          = "metadata-failed-at"
)

// persistAutoFailure runs under the original flight's lease, including during
// drain. A failed write leaves the in-memory cooldown intact.
func (s *Service) persistAutoFailure(at time.Time) {
	if s.cacheDir == "" {
		return
	}
	if platform.EnsurePrivateDir(s.cacheDir) != nil {
		return
	}
	f, err := platform.CreatePrivateTemp(s.cacheDir, ".metadata-failed-*")
	if err != nil {
		return
	}
	defer os.Remove(f.Name())
	_, err = f.WriteString(at.UTC().Format(time.RFC3339Nano))
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return
	}
	_ = s.commitMetadata(f.Name(), filepath.Join(s.cacheDir, autoFailureFile))
}

// loadAutoFailure restores the persisted automatic cooldown. A malformed,
// unreadable or future-dated stamp is ignored rather than suppressing refresh.
func (s *Service) loadAutoFailure() {
	if s.cacheDir == "" {
		return
	}
	raw, err := platform.ReadPrivateFile(filepath.Join(s.cacheDir, autoFailureFile), 128)
	if err != nil {
		return
	}
	at, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(string(raw)))
	if err != nil || at.After(s.now()) {
		return
	}
	s.autoFailedAt = at
}

// awaitInitialMetadata pins a loaded snapshot immediately, or waits until
// cutoff for the first download. The publication time decides eligibility even
// when the timer and publication race or the service lock delays the reader.
func (s *Service) awaitInitialMetadata(ctx context.Context, cutoff time.Time) metadataSnapshot {
	if deadline, ok := ctx.Deadline(); ok && deadline.Before(cutoff) {
		cutoff = deadline
	}
	s.mu.Lock()
	snap := s.metadataSnapshotLocked()
	wait := snap.stamp == "" && s.firstStarted && s.firstReady != nil
	ch := s.firstReady
	s.mu.Unlock()
	if budget := time.Until(cutoff); wait && budget > 0 {
		timer := time.NewTimer(budget)
		defer timer.Stop()
		select {
		case <-ch:
		case <-timer.C:
		case <-ctx.Done():
		}
		snap = s.metadataSnapshot()
	}
	if snap.publishedAt.After(cutoff) {
		return metadataSnapshot{}
	}
	return snap
}

// Shutdown joins every admitted flight after closing admission. Context expiry
// is an unclean result, not evidence that a writer stopped. A caller must retain
// resources until a later affirmative join; repeated calls remain safe.
func (s *Service) Shutdown(ctx context.Context) error {
	s.Close()
	s.mu.Lock()
	done := make([]<-chan struct{}, 0, len(s.flights)+len(s.previewFlights))
	for _, f := range s.flights {
		done = append(done, f.done)
	}
	for _, f := range s.previewFlights {
		done = append(done, f.done)
	}
	s.mu.Unlock()
	for _, joined := range done {
		select {
		case <-joined:
			continue
		default:
		}
		select {
		case <-joined:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}
