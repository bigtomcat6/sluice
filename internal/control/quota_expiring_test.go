package control

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func quotaExpiringTestHandler(api QuotaExpiringAPI) http.Handler {
	handler := NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost).(*Handler)
	return WithQuotaExpiring(handler, api)
}

func quotaExpiringRequest(t *testing.T, handler http.Handler, method, target, token, origin, body string) (int, []byte) {
	t.Helper()
	request := httptest.NewRequest(method, target, strings.NewReader(body))
	request.Host = testHost
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	if origin != "" {
		request.Header.Set("Origin", origin)
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder.Code, recorder.Body.Bytes()
}

func TestQuotaExpiringAuthenticatesAndValidatesBeforeList(t *testing.T) {
	calls := 0
	api := QuotaExpiringAPI{List: func(_ context.Context, within int) ([]QuotaExpiringWindow, error) {
		calls++
		if within != 168 {
			t.Fatalf("within_hours=%d", within)
		}
		return []QuotaExpiringWindow{}, nil
	}}
	handler := quotaExpiringTestHandler(api)
	for _, tc := range []struct {
		method, target, token, origin, body string
		want                                int
	}{
		{"GET", QuotaExpiringPath + "?within_hours=168", "", "", "", http.StatusUnauthorized},
		{"GET", QuotaExpiringPath + "?within_hours=168", testToken, "https://evil.example", "", http.StatusForbidden},
		{"POST", QuotaExpiringPath + "?within_hours=168", testToken, "", "", http.StatusMethodNotAllowed},
		{"GET", QuotaExpiringPath, testToken, "", "", http.StatusBadRequest},
		{"GET", QuotaExpiringPath + "?within_hours=", testToken, "", "", http.StatusBadRequest},
		{"GET", QuotaExpiringPath + "?within_hours=0", testToken, "", "", http.StatusBadRequest},
		{"GET", QuotaExpiringPath + "?within_hours=337", testToken, "", "", http.StatusBadRequest},
		{"GET", QuotaExpiringPath + "?within_hours=1.5", testToken, "", "", http.StatusBadRequest},
		{"GET", QuotaExpiringPath + "?within_hours=+1", testToken, "", "", http.StatusBadRequest},
		{"GET", QuotaExpiringPath + "?within_hours=1&within_hours=2", testToken, "", "", http.StatusBadRequest},
		{"GET", QuotaExpiringPath + "?within_hours=1&other=2", testToken, "", "", http.StatusBadRequest},
		{"GET", QuotaExpiringPath + "?within_hours=168", testToken, "", "{}", http.StatusBadRequest},
		{"GET", QuotaExpiringPath + "/?within_hours=168", testToken, "", "", http.StatusNotFound},
	} {
		t.Run(tc.method+tc.target, func(t *testing.T) {
			before := calls
			status, body := quotaExpiringRequest(t, handler, tc.method, tc.target, tc.token, tc.origin, tc.body)
			if status != tc.want {
				t.Fatalf("status=%d want=%d body=%s", status, tc.want, body)
			}
			if status != http.StatusOK && calls != before {
				t.Fatal("invalid request reached the list")
			}
		})
	}
	if calls != 0 {
		t.Fatalf("invalid requests reached the list: %d", calls)
	}

	status, body := quotaExpiringRequest(t, handler, http.MethodGet, QuotaExpiringPath+"?within_hours=168", testToken, "", "")
	if status != http.StatusOK {
		t.Fatalf("status=%d body=%s", status, body)
	}
	if calls != 1 {
		t.Fatalf("list calls=%d", calls)
	}
	var response QuotaExpiringResponse
	if err := json.Unmarshal(body, &response); err != nil {
		t.Fatal(err)
	}
	if response.Windows == nil || len(response.Windows) != 0 {
		t.Fatalf("windows=%#v", response.Windows)
	}
	if !strings.Contains(string(body), `"windows":[]`) {
		t.Fatalf("empty list shape=%s", body)
	}
}

func TestQuotaExpiringUnsupportedAndFailureShapes(t *testing.T) {
	handler := quotaExpiringTestHandler(QuotaExpiringAPI{})
	status, body := quotaExpiringRequest(t, handler, http.MethodGet, QuotaExpiringPath+"?within_hours=1", testToken, "", "")
	if status != http.StatusNotFound || !strings.Contains(string(body), `quota_expiring_unsupported`) {
		t.Fatalf("unsupported status=%d body=%s", status, body)
	}

	failing := quotaExpiringTestHandler(QuotaExpiringAPI{List: func(context.Context, int) ([]QuotaExpiringWindow, error) {
		return nil, errors.New("private detail")
	}})
	status, body = quotaExpiringRequest(t, failing, http.MethodGet, QuotaExpiringPath+"?within_hours=1", testToken, "", "")
	if status != http.StatusServiceUnavailable || strings.Contains(string(body), "private") {
		t.Fatalf("failure status=%d body=%s", status, body)
	}

	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	stale := quotaExpiringTestHandler(QuotaExpiringAPI{List: func(context.Context, int) ([]QuotaExpiringWindow, error) {
		return []QuotaExpiringWindow{{
			Provider: "acme", ProviderName: "Acme", WindowID: "weekly", Period: "week",
			UsedPercent: 59, ResetsAt: now.Add(6 * time.Hour).Format(time.RFC3339),
			CheckedAt: now.Add(-25 * time.Minute).Format(time.RFC3339), Stale: true,
			RemainingValueUSD: nil,
		}}, nil
	}})
	status, body = quotaExpiringRequest(t, stale, http.MethodGet, QuotaExpiringPath+"?within_hours=168", testToken, "", "")
	if status != http.StatusOK {
		t.Fatalf("stale status=%d body=%s", status, body)
	}
	if !strings.Contains(string(body), `"remaining_value_usd":null`) || !strings.Contains(string(body), `"stale":true`) {
		t.Fatalf("stale row shape=%s", body)
	}
}

func TestQuotaExpiringResponseIsBounded(t *testing.T) {
	windows := make([]QuotaExpiringWindow, 0, 1024)
	for i := 0; i < 1024; i++ {
		windows = append(windows, QuotaExpiringWindow{
			Provider: strings.Repeat("p", 64), ProviderName: strings.Repeat("n", 64),
			WindowID: strings.Repeat("w", 64), Period: "week", UsedPercent: 50,
			ResetsAt: time.Now().UTC().Format(time.RFC3339), CheckedAt: time.Now().UTC().Format(time.RFC3339),
		})
	}
	handler := quotaExpiringTestHandler(QuotaExpiringAPI{List: func(context.Context, int) ([]QuotaExpiringWindow, error) {
		return windows, nil
	}})
	status, body := quotaExpiringRequest(t, handler, http.MethodGet, QuotaExpiringPath+"?within_hours=1", testToken, "", "")
	if status != http.StatusServiceUnavailable || !strings.Contains(string(body), `quota_expiring_too_large`) {
		t.Fatalf("oversize status=%d body=%s", status, body)
	}
}
