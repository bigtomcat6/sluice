package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"sluice/internal/requestbudget"
)

// admissionHeaders are the fixed data-edge headers every fixture in this file
// uses. The token is supplied per handler; nothing outside the fixture reads it.
func admissionHeaders(token string) map[string]string {
	return map[string]string{
		"Authorization":      "Bearer " + token,
		"Content-Type":       "application/json",
		"X-Opencode-Session": "sess-budget",
	}
}

func admissionChatBody(t *testing.T, content string) []byte {
	t.Helper()
	quoted, err := json.Marshal(content)
	if err != nil {
		t.Fatal(err)
	}
	return []byte(`{"model":"deepseek","messages":[{"role":"user","content":` + string(quoted) + `}]}`)
}

// TestRequestAdmissionReleaseLifecycle proves the edge's one reservation is
// released on every terminal: normal end, a body read failure, a client cancel
// after the body was read, and a budget refusal after admission. None of the
// refused paths may reach the upstream, and none may leave bytes held.
func TestRequestAdmissionReleaseLifecycle(t *testing.T) {
	const token = "budget-lifecycle-token"

	newHandler := func(t *testing.T, budgetBytes int64) (*dataHandler, *harness, *requestbudget.Budget) {
		t.Helper()
		handler, h := newTestDataHandler(t, token)
		budget := requestbudget.NewBudget(budgetBytes)
		handler.requestLimits = requestbudget.Limits{HardCap: 8 << 20, Budget: budget}
		return handler, h, budget
	}

	t.Run("normal end", func(t *testing.T) {
		handler, h, budget := newHandler(t, 16<<20)
		h.rt.set(jsonResponse(200, hotOK))
		rec := doDataRequest(handler, http.MethodPost, "/v1/chat/completions", bytes.NewReader(hotBody), "", admissionHeaders(token))
		if rec.Code != http.StatusOK {
			t.Fatalf("normal request: %d %s", rec.Code, rec.Body.String())
		}
		if held := budget.Held(); held != 0 {
			t.Fatalf("normal end left %d bytes reserved", held)
		}
		if budget.Broken() {
			t.Fatal("normal end over-refunded the shared budget")
		}
	})

	t.Run("read failure", func(t *testing.T) {
		handler, h, budget := newHandler(t, 16<<20)
		body := io.MultiReader(strings.NewReader(`{"model":"deepseek",`), errorReader{})
		rec := doDataRequest(handler, http.MethodPost, "/v1/chat/completions", body, "", admissionHeaders(token))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("read failure: %d %s", rec.Code, rec.Body.String())
		}
		if h.rt.callCount() != 0 {
			t.Fatal("read failure dispatched upstream")
		}
		if held := budget.Held(); held != 0 {
			t.Fatalf("read failure left %d bytes reserved", held)
		}
	})

	t.Run("client cancel", func(t *testing.T) {
		handler, h, budget := newHandler(t, 16<<20)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8787/v1/chat/completions", bytes.NewReader(hotBody)).WithContext(ctx)
		req.RequestURI = "/v1/chat/completions"
		for key, value := range admissionHeaders(token) {
			req.Header.Set(key, value)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if h.rt.callCount() != 0 {
			t.Fatal("cancelled request dispatched upstream")
		}
		if held := budget.Held(); held != 0 {
			t.Fatalf("cancelled request left %d bytes reserved", held)
		}
	})

	t.Run("read budget refusal", func(t *testing.T) {
		// The first unknown-length increment cannot be reserved, so the body is
		// refused at the read boundary with the fixed 503 and no upstream call.
		handler, h, budget := newHandler(t, 512<<10)
		body := io.LimitReader(strings.NewReader(string(hotBody)), int64(len(hotBody)))
		rec := doDataRequest(handler, http.MethodPost, "/v1/chat/completions", body, "", admissionHeaders(token))
		if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"request_budget_unavailable"`) {
			t.Fatalf("read budget refusal: %d %s", rec.Code, rec.Body.String())
		}
		if h.rt.callCount() != 0 {
			t.Fatal("read budget refusal dispatched upstream")
		}
		if held := budget.Held(); held != 0 {
			t.Fatalf("read budget refusal left %d bytes reserved", held)
		}
	})

	t.Run("post-read budget refusal", func(t *testing.T) {
		// The body is admitted, then the assembly envelope cannot fit the same
		// shared room. The request is a fixed 503 and the reservation is gone.
		handler, h, budget := newHandler(t, 256<<10)
		rec := doDataRequest(handler, http.MethodPost, "/v1/chat/completions", bytes.NewReader(hotBody), "", admissionHeaders(token))
		if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"request_budget_unavailable"`) {
			t.Fatalf("post-read budget refusal: %d %s", rec.Code, rec.Body.String())
		}
		if h.rt.callCount() != 0 {
			t.Fatal("post-read budget refusal dispatched upstream")
		}
		if held := budget.Held(); held != 0 {
			t.Fatalf("post-read refusal left %d bytes reserved", held)
		}
	})
}

// TestRequestAdmissionConcurrentExhaustion proves a live request's reservation
// is visible to a concurrent admission and that the newcomer is refused at once
// instead of waiting. The first request's upstream is held open so the
// reservation is demonstrably live at the moment the second is refused.
func TestRequestAdmissionConcurrentExhaustion(t *testing.T) {
	const token = "budget-concurrent-token"
	const bodySize = 3 << 20

	handler, h := newTestDataHandler(t, token)
	budget := requestbudget.NewBudget(5 << 20)
	handler.requestLimits = requestbudget.Limits{HardCap: 8 << 20, Budget: budget}
	handler.queueWait = time.Second

	reached := make(chan struct{}, 1)
	release := make(chan struct{})
	h.rt.set(func(*http.Request, int) (*http.Response, error) {
		select {
		case reached <- struct{}{}:
		default:
		}
		<-release
		return hotResponse(200, hotOK), nil
	})

	firstDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		firstDone <- doDataRequest(handler, http.MethodPost, "/v1/chat/completions",
			bytes.NewReader(admissionChatBody(t, strings.Repeat("a", bodySize))), "", admissionHeaders(token))
	}()
	select {
	case <-reached:
	case <-time.After(30 * time.Second):
		t.Fatal("first request never reached the upstream")
	}
	if held := budget.Held(); held == 0 {
		t.Fatal("first request holds no shared reservation while live")
	}

	second := doDataRequest(handler, http.MethodPost, "/v1/chat/completions",
		bytes.NewReader(admissionChatBody(t, strings.Repeat("b", bodySize))), "", admissionHeaders(token))
	if second.Code != http.StatusServiceUnavailable || !strings.Contains(second.Body.String(), `"request_budget_unavailable"`) {
		t.Fatalf("second request: %d %s", second.Code, second.Body.String())
	}
	if calls := h.rt.callCount(); calls != 1 {
		t.Fatalf("refused request reached the upstream: %d attempts", calls)
	}

	close(release)
	select {
	case rec := <-firstDone:
		if rec.Code != http.StatusOK {
			t.Fatalf("first request: %d %s", rec.Code, rec.Body.String())
		}
	case <-time.After(30 * time.Second):
		t.Fatal("first request did not finish")
	}
	if held := budget.Held(); held != 0 {
		t.Fatalf("completed requests left %d bytes reserved", held)
	}
}

// recordingBody reports the shared bytes already held at the start of every
// read, so an unknown-length body's incremental admission is observable.
type recordingBody struct {
	reader io.Reader
	budget *requestbudget.Budget
	seen   []int64
}

func (b *recordingBody) Read(p []byte) (int, error) {
	b.seen = append(b.seen, b.budget.Held())
	return b.reader.Read(p)
}

// TestRequestAdmissionChunkedGrowth proves an unknown-length body is charged in
// bounded increments before each read and append, never all at once and never
// past the declared hard cap, and that the completed request releases the whole
// hold.
func TestRequestAdmissionChunkedGrowth(t *testing.T) {
	const token = "budget-chunked-token"
	const bodySize = 2 << 20

	handler, h := newTestDataHandler(t, token)
	budget := requestbudget.NewBudget(16 << 20)
	handler.requestLimits = requestbudget.Limits{HardCap: 8 << 20, Budget: budget}
	h.rt.set(jsonResponse(200, hotOK))

	payload := admissionChatBody(t, strings.Repeat("c", bodySize))
	body := &recordingBody{
		reader: bytes.NewReader(payload),
		budget: budget,
	}
	// The upper bound includes the JSON wrapper, not only the repeated content.
	fixtureLen := int64(len(payload))
	rec := doDataRequest(handler, http.MethodPost, "/v1/chat/completions", body, "", admissionHeaders(token))
	if rec.Code != http.StatusOK {
		t.Fatalf("chunked growth: %d %s", rec.Code, rec.Body.String())
	}
	if len(body.seen) < 2 {
		t.Fatalf("body was read in %d step(s); expected incremental admission", len(body.seen))
	}
	if body.seen[0] == 0 {
		t.Fatalf("first read ran before any reservation: %v", body.seen)
	}
	sawPartial := false
	for i, held := range body.seen {
		if held < 0 || held > fixtureLen+requestbudget.ReserveUnit {
			t.Fatalf("read %d observed an impossible reservation: %d (all %v)", i, held, body.seen)
		}
		if held > 0 && held < bodySize {
			sawPartial = true
		}
	}
	if !sawPartial {
		t.Fatalf("no bounded intermediate reservation was observed: %v", body.seen)
	}
	if held := budget.Held(); held != 0 {
		t.Fatalf("chunked request left %d bytes reserved", held)
	}
}

// TestRequestAdmissionChunkedRefusesWithoutReading proves an exhausted shared
// budget is refused before any read: a chunked body cannot even probe the
// reader while the hold cannot cover the first increment.
func TestRequestAdmissionChunkedRefusesWithoutReading(t *testing.T) {
	budget := requestbudget.NewBudget(2 << 20)
	limits := requestbudget.Limits{HardCap: 8 << 20, Budget: budget}
	hold := limits.NewHold()
	limits.Hold = hold
	defer hold.Release()
	// Another live request owns the room the first chunk would need.
	other := limits.NewHold()
	if err := other.ReserveRepresentation(2 << 20); err != nil {
		t.Fatalf("pre-hold reservation: %v", err)
	}
	defer other.Release()

	body := &recordingBody{reader: bytes.NewReader(hotBody), budget: budget}
	got, err := readAdmittedRequest(body, -1, limits, hold)
	if !errors.Is(err, requestbudget.ErrNoSpace) {
		t.Fatalf("exhausted budget error = %v, want ErrNoSpace", err)
	}
	if got != nil {
		t.Fatalf("exhausted budget returned %d body bytes", len(got))
	}
	if len(body.seen) != 0 {
		t.Fatalf("exhausted budget performed %d read(s)", len(body.seen))
	}
}

// TestRequestAdmissionDeclaredGrowthIsChecked proves a declared Content-Length
// is only the first reservation: a reader that produces more is measured
// against the hard cap and refused before the extra bytes are appended.
func TestRequestAdmissionDeclaredGrowthIsChecked(t *testing.T) {
	budget := requestbudget.NewBudget(16 << 20)
	limits := requestbudget.Limits{HardCap: 8, Budget: budget}
	hold := limits.NewHold()
	limits.Hold = hold
	defer hold.Release()

	body, err := readAdmittedRequest(strings.NewReader("0123456789"), 4, limits, hold)
	if !errors.Is(err, requestbudget.ErrOverHardCap) {
		t.Fatalf("grown body error = %v, want ErrOverHardCap", err)
	}
	if body != nil {
		t.Fatalf("grown body returned %d bytes above the hard cap", len(body))
	}
}
