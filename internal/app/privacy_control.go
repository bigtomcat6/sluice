package app

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"sluice/internal/control"
	"sluice/internal/privacy"
	"sluice/internal/privacy/journal"
	"sluice/internal/privacy/pii/guard"
	"sluice/internal/privacy/pii/guardort"
)

// Admission uses the existing HTTP request drain. Background downloads remain
// Backend-owned; an HTTP 202 is not a completion or a background-task join.
type privacyControl struct {
	service  *privacy.Service
	journal  *journal.Journal
	mu       sync.Mutex
	draining bool
	closed   bool
	active   sync.WaitGroup              // admitted HTTP operations, NOT background downloads
	observe  func(string, *http.Request) // test-only lifecycle observation
	// ortSupported memoizes the macOS arm64 plus verified-helper capability.
	// The first privacy GET does the attachment resolution at most once; no
	// route hashes helper files per request or starts the helper.
	ortSupported func() bool
}

func newPrivacyControl(s *privacy.Service, j *journal.Journal) control.PrivacyAPI {
	return &privacyControl{service: s, journal: j, ortSupported: memoizedORTEngineSupported()}
}

// memoizedORTEngineSupported resolves the already-staged verified helper pair
// once. guardort.Resolve also enforces the macOS arm64 target, so an ordinary
// unpinned development build never advertises the optional engine.
func memoizedORTEngineSupported() func() bool {
	var once sync.Once
	var supported bool
	return func() bool {
		once.Do(func() {
			_, err := guardort.Resolve()
			supported = err == nil
		})
		return supported
	}
}
func (p *privacyControl) beginDrain() { p.mu.Lock(); p.draining = true; p.mu.Unlock() }
func (p *privacyControl) drain() {
	// Close read admission under the same lock as Add before Wait: ordinary
	// drain still permits observations, but final teardown owns their full HTTP
	// lifetime, including response encoding/writes after backend work returns.
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	if p.observe != nil {
		p.observe("closed", nil)
	}
	p.active.Wait()
}

func privacyHTTPError(w http.ResponseWriter, err error) {
	status, code := 503, privacy.CodeConfigurationUnavailable
	var pe *privacy.Error
	if errors.As(err, &pe) {
		// StatusCode accepts only the service's fixed categories.
		status = privacy.StatusCode(err)
		if status != 500 {
			code = pe.Code
		} else {
			status = 503
		}
	}
	var je *journal.Error
	if errors.As(err, &je) {
		switch je.Code {
		case journal.CodeInvalid:
			status, code = 400, journal.CodeInvalid
		case journal.CodeNotFound:
			status, code = 410, journal.CodeNotFound
		case journal.CodeTooLarge:
			status, code = 413, journal.CodeTooLarge
		case journal.CodeCanceled:
			status, code = 499, journal.CodeCanceled
		case journal.CodeTimeout:
			status, code = 504, journal.CodeTimeout
		case journal.CodeUnavailable:
			status, code = 503, journal.CodeUnavailable
		}
	}
	control.WritePrivacyError(w, status, code)
}

// Every response is preencoded before committing headers, with no global
// budget widening for the two sensitive detail routes.
func privacyJSON(w http.ResponseWriter, status int, value any, budget int) {
	// Empty collections are real observations only alongside their explicit
	// coverage/availability flags. Keep the non-null DTO collection contract.
	switch v := value.(type) {
	case privacy.PreviewResult:
		if v.Hits == nil {
			v.Hits = []privacy.Hit{}
		}
		value = v
	case journal.Record:
		if v.Values == nil {
			v.Values = []privacy.Hit{}
		}
		value = v
	case journal.Page:
		if v.Records == nil {
			v.Records = []journal.Record{}
		}
		for i := range v.Records {
			if v.Records[i].Values == nil {
				v.Records[i].Values = []privacy.Hit{}
			}
		}
		value = v
	case journal.Payload:
		if v.Snips == nil {
			v.Snips = []journal.Snip{}
		}
		value = v
	}
	raw, err := json.Marshal(value)
	if err != nil {
		privacyHTTPError(w, err)
		return
	}
	if len(raw) > budget {
		privacyHTTPError(w, &privacy.Error{Code: privacy.CodePayloadTooLarge})
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

func (p *privacyControl) ServePrivacy(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	path, methods := control.PrivacyRoute(r.RequestURI)
	if path == "" {
		control.WritePrivacyError(w, 404, "not_found")
		return
	}
	if !strings.Contains(", "+methods+", ", ", "+r.Method+", ") {
		control.WritePrivacyError(w, 405, "method_not_allowed")
		return
	}
	p.mu.Lock()
	declined := p.closed || p.draining && r.Method != http.MethodGet
	if !declined {
		p.active.Add(1)
	}
	p.mu.Unlock()
	if declined {
		control.WritePrivacyError(w, 503, "router_draining")
		return
	}
	defer p.active.Done()
	const small = 256 << 10
	if p.observe != nil {
		p.observe("admitted", r)
		defer p.observe("returned", r)
	}
	budget, status := small, 200
	var value any
	var err error
	switch path {
	case "/api/v3/privacy":
		budget = privacy.MaxDocumentResponseBytes
		if r.Method == http.MethodGet {
			value = p.service.Inspect()
			break
		}
		var raw []byte
		raw, err = control.ReadPrivacyBody(r, small)
		if err != nil {
			break
		}
		var update privacy.UpdateRequest
		update, err = privacy.DecodeUpdateRequest(raw)
		if err != nil {
			break
		}
		value, err = p.service.Update(r.Context(), update)
	case "/api/v3/privacy/preview":
		var raw []byte
		raw, err = control.ReadPrivacyBody(r, small+(128<<10))
		if err != nil {
			break
		}
		var in privacy.PreviewRequest
		in, err = control.DecodePrivacyPreview(raw)
		if err != nil {
			break
		}
		value, err = p.service.Preview(r.Context(), in)
		budget = 1 << 20
	case "/api/v3/privacy/model/download", "/api/v3/privacy/model/cancel", "/api/v3/privacy/model/remove":
		var raw []byte
		raw, err = control.ReadPrivacyBody(r, small)
		if err != nil {
			break
		}
		var cmd privacy.ModelCommand
		cmd, err = control.DecodePrivacyModelCommand(raw)
		if err != nil {
			break
		}
		switch path {
		case "/api/v3/privacy/model/download":
			value, err = p.service.StartDownload(cmd)
			status = 202
		case "/api/v3/privacy/model/cancel":
			value, err = p.service.CancelDownload(cmd)
		case "/api/v3/privacy/model/remove":
			// Synchronous terminal response: never launch this operation in a goroutine.
			value, err = p.service.RemoveModel(r.Context(), cmd)
		}
	case "/api/v3/privacy/masking/clear":
		var raw []byte
		raw, err = control.ReadPrivacyBody(r, small)
		if err == nil {
			err = control.DecodePrivacyEmpty(raw)
		}
		if err == nil {
			err = p.journal.Clear(r.Context())
		}
		if err == nil {
			value, err = p.journal.Summary(r.Context(), 30)
		}
	case "/api/v3/privacy/masking/summary":
		days := 30
		if r.URL.Query().Has("days") {
			days, err = strconv.Atoi(r.URL.Query().Get("days"))
			if err != nil || days < 1 || days > 30 {
				err = journal.ErrInvalid
				break
			}
		}
		value, err = p.journal.Summary(r.Context(), days)
	case "/api/v3/privacy/masking/records":
		q := r.URL.Query()
		query := journal.Query{Cursor: q.Get("cursor"), Provider: q.Get("provider"), Model: q.Get("model"), Link: q.Get("link"), Kind: q.Get("kind"), By: q.Get("by"), Action: q.Get("action")}
		if q.Has("limit") {
			query.Limit, err = strconv.Atoi(q.Get("limit"))
			if err != nil || query.Limit < 1 || query.Limit > 200 {
				err = journal.ErrInvalid
				break
			}
		}
		if q.Has("days") {
			query.Days, err = strconv.Atoi(q.Get("days"))
			if err != nil || query.Days < 1 || query.Days > 30 {
				err = journal.ErrInvalid
				break
			}
		}
		value, err = p.journal.List(r.Context(), query)
	default:
		parts := strings.Split(strings.TrimPrefix(path, "/api/v3/privacy/masking/records/"), "/")
		if len(parts) == 1 {
			value, err = p.journal.Get(r.Context(), parts[0])
			break
		}
		budget = 8 << 20
		if parts[1] == "payload" {
			var payload journal.Payload
			payload, err = p.journal.Payload(r.Context(), parts[0])
			if len(payload.Body) > 4<<20 {
				err = journal.ErrTooLarge
			}
			value = payload
		} else {
			var raw []byte
			raw, err = control.ReadPrivacyBody(r, small)
			if err != nil {
				break
			}
			var in control.PrivacyRevealRequest
			in, err = control.DecodePrivacyReveal(raw)
			if err != nil {
				break
			}
			var original string
			original, err = p.journal.Reveal(r.Context(), parts[0], in.HitID)
			value = control.PrivacyRevealResult{Value: original}
		}
	}
	if err != nil {
		privacyHTTPError(w, err)
		return
	}
	wire := control.PrivacyWireRequested(r)
	if doc, ok := value.(privacy.PrivacyDocument); ok {
		if wire {
			// Read-only verified attachment capability for the optional ORT
			// engine. It is stripped below unless the request sent the newer
			// versioned wire opt-in; the baseline details header is not enough.
			supported := false
			if p.ortSupported != nil {
				supported = p.ortSupported()
			}
			doc.ModelEngineORTSupported = supported
			doc.PrivacyWireVersion = privacy.PrivacyWireVersion
		}
		value = doc
	}
	if !control.PrivacyDetailsRequested(r) {
		// The failure and reuse detail fields are additive opt-in data. Without
		// the fixed native header an older strict privacy v2 decoder gets the
		// exact legacy document/status/record shape, and a new GUI talking to an
		// older Core simply never sees the fields and defaults them to zero.
		switch v := value.(type) {
		case privacy.PrivacyDocument:
			value = v.WithoutDetectorDetails()
		case privacy.ModelStatus:
			value = v.WithoutDetectorDetails()
		case journal.Page:
			value = v.WithoutReuseDetails()
		case journal.Record:
			value = v.WithoutReuseDetails()
		}
	}
	if !wire {
		// The engine settings and actual model identity are a newer opt-in than
		// the baseline details header, so baseline native clients still receive
		// exactly the strict privacy v2 shapes they already decode.
		switch v := value.(type) {
		case privacy.PrivacyDocument:
			value = v.WithoutModelEngineDetails()
		case journal.Page:
			value = v.WithoutModelEngineDetails()
		case journal.Record:
			value = v.WithoutModelEngineDetails()
		}
	}
	if control.PrivacyCoresRequested(r) {
		// One read of the paired facts for whichever status shape this
		// response carries; a concurrent settings publication cannot mix two
		// reads inside one document.
		cores, efficiencyCores := guard.Cores(), guard.EfficiencyCores()
		switch v := value.(type) {
		case privacy.PrivacyDocument:
			value = v.WithCoreCounts(cores, efficiencyCores)
		case privacy.ModelStatus:
			value = v.WithCoreCounts(cores, efficiencyCores)
		}
	} else {
		switch v := value.(type) {
		case privacy.PrivacyDocument:
			value = v.WithoutCoresDetails()
		case privacy.ModelStatus:
			value = v.WithoutCoresDetails()
		}
	}
	privacyJSON(w, status, value, budget)
}
