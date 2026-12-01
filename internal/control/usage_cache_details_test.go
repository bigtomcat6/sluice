package control

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const usageCacheDetailsBody = `{"filters":{"endpoint":{"mode":"all"},"provider":{"mode":"all"},"model":{"mode":"all"}},"timezone":"UTC","action":"read"}`

// usageCacheMeasuredStatus returns every optional detail so a test can prove
// the header, not the response shape, decides whether the legacy envelope or
// the measured one leaves the handler.
func usageCacheMeasuredStatus() UsageCacheStatus {
	generation := "gen-a"
	used, recent, compressed, unknown := int64(600), int64(100), int64(200), int64(300)
	return UsageCacheStatus{
		ServerEpoch: "e", CacheKey: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Generation: &generation, StatsVersion: 1, CacheTimezone: ptr("UTC"),
		CurrentTimezone: "UTC", State: UsageCacheStateReady, Days: []UsageCacheDay{},
		Ranges:   UsageCacheRanges{Today: UsageDayStateReady, SevenDay: UsageDayStateReady, Fourteen: UsageDayStateReady, Custom: UsageDayStatePending},
		Progress: &UsageCacheProgress{CompletedUnits: 2, TotalUnits: 5},
		Storage: UsageCacheStorage{
			BudgetBytes: 1 << 30, UsedBytes: &used, State: "within_budget",
			RecentBytes: &recent, CompressedBytes: &compressed, UnknownBytes: &unknown,
		},
	}
}

func usageCacheDetailsHandler(t *testing.T, status UsageCacheStatus) (http.Handler, *UsageCacheQuery) {
	t.Helper()
	got := &UsageCacheQuery{}
	h := WithUsage(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), UsageAPI{
		Cache: func(_ context.Context, q UsageCacheQuery) (UsageCacheStatus, error) {
			*got = q
			return status, nil
		},
	})
	return h, got
}

func usageCacheServe(t *testing.T, h http.Handler, headers map[string][]string) (int, map[string]any) {
	t.Helper()
	r := httptest.NewRecorder()
	req := usageHTTPRequest(t, UsageCachePath, http.MethodPost, usageCacheDetailsBody)
	for key, values := range headers {
		for _, value := range values {
			req.Header.Add(key, value)
		}
	}
	h.ServeHTTP(r, req)
	var decoded map[string]any
	if r.Code == http.StatusOK && json.Unmarshal(r.Body.Bytes(), &decoded) != nil {
		t.Fatalf("invalid JSON body: %s", r.Body.String())
	}
	return r.Code, decoded
}

func TestUsageCacheDetailsHeaderOptsIn(t *testing.T) {
	h, got := usageCacheDetailsHandler(t, usageCacheMeasuredStatus())

	code, body := usageCacheServe(t, h, nil)
	if code != http.StatusOK || got.IncludeDetails {
		t.Fatalf("legacy code=%d include=%v query=%+v", code, got.IncludeDetails, got)
	}
	if _, present := body["progress"]; present {
		t.Fatalf("legacy response leaked progress: %v", body)
	}
	for _, key := range []string{"recent_bytes", "compressed_bytes", "unknown_bytes"} {
		if _, present := body["storage"].(map[string]any)[key]; present {
			t.Fatalf("legacy response leaked storage.%s: %v", key, body)
		}
	}

	code, body = usageCacheServe(t, h, map[string][]string{usageCacheDetailsHeader: {"1"}})
	if code != http.StatusOK || !got.IncludeDetails {
		t.Fatalf("opt-in code=%d include=%v query=%+v", code, got.IncludeDetails, got)
	}
	progress, ok := body["progress"].(map[string]any)
	if !ok || len(progress) != 2 {
		t.Fatalf("opt-in response progress = %v", body["progress"])
	}
	storage := body["storage"].(map[string]any)
	for _, key := range []string{"recent_bytes", "compressed_bytes", "unknown_bytes"} {
		if _, present := storage[key]; !present {
			t.Fatalf("opt-in response missing storage.%s: %v", key, storage)
		}
	}

	// Only one exact value opts in. A different value, a duplicate header or a
	// header on another usage route keeps the legacy envelope.
	for name, values := range map[string][]string{
		"zero":      {"0"},
		"true":      {"true"},
		"duplicate": {"1", "1"},
		"empty":     {""},
	} {
		code, body := usageCacheServe(t, h, map[string][]string{usageCacheDetailsHeader: values})
		if code != http.StatusOK || got.IncludeDetails {
			t.Fatalf("%s: code=%d include=%v", name, code, got.IncludeDetails)
		}
		if _, present := body["progress"]; present {
			t.Fatalf("%s: legacy response leaked progress", name)
		}
	}
}

func TestUsageCacheDetailsBodyCannotOptIn(t *testing.T) {
	h, got := usageCacheDetailsHandler(t, usageCacheMeasuredStatus())
	r := httptest.NewRecorder()
	body := `{"filters":{"endpoint":{"mode":"all"},"provider":{"mode":"all"},"model":{"mode":"all"}},"timezone":"UTC","action":"read","include_details":true}`
	h.ServeHTTP(r, usageHTTPRequest(t, UsageCachePath, http.MethodPost, body))
	if r.Code != http.StatusBadRequest || got.IncludeDetails {
		t.Fatalf("status=%d include=%v body=%s", r.Code, got.IncludeDetails, r.Body.String())
	}
}

func TestUsageCacheDetailsMalformedDroppedWhenOptedIn(t *testing.T) {
	for name, mutate := range map[string]func(*UsageCacheStatus){
		"progress_total_zero":     func(s *UsageCacheStatus) { s.Progress.TotalUnits = 0 },
		"progress_completed_over": func(s *UsageCacheStatus) { s.Progress.CompletedUnits = 6 },
		"progress_negative":       func(s *UsageCacheStatus) { s.Progress.CompletedUnits = -1 },
		"storage_partial": func(s *UsageCacheStatus) {
			s.Storage.CompressedBytes, s.Storage.UnknownBytes = nil, nil
		},
		"storage_unreconciled": func(s *UsageCacheStatus) { s.Storage.UnknownBytes = ptr(int64(301)) },
		"storage_without_used": func(s *UsageCacheStatus) { s.Storage.UsedBytes = nil },
		"storage_negative":     func(s *UsageCacheStatus) { s.Storage.RecentBytes = ptr(int64(-1)) },
	} {
		t.Run(name, func(t *testing.T) {
			status := usageCacheMeasuredStatus()
			mutate(&status)
			h, _ := usageCacheDetailsHandler(t, status)
			// A measured block that cannot satisfy the wire contract becomes
			// absent, the documented "unavailable" state, instead of emitting
			// an unparseable success or failing a usable cache status. The
			// other, independently valid block stays.
			code, body := usageCacheServe(t, h, map[string][]string{usageCacheDetailsHeader: {"1"}})
			if code != http.StatusOK {
				t.Fatalf("opt-in status=%d, want 200", code)
			}
			storage := body["storage"].(map[string]any)
			if strings.HasPrefix(name, "progress_") {
				if _, present := body["progress"]; present {
					t.Fatalf("opt-in response kept malformed progress: %v", body["progress"])
				}
				if _, present := storage["recent_bytes"]; !present {
					t.Fatalf("valid storage detail was dropped: %v", storage)
				}
			} else {
				if _, present := body["progress"]; !present {
					t.Fatal("valid progress was dropped")
				}
				if _, present := storage["recent_bytes"]; present {
					t.Fatalf("opt-in response kept malformed storage bytes: %v", storage)
				}
			}
			if storage["budget_bytes"] != float64(1<<30) || storage["state"] != "within_budget" {
				t.Fatalf("opt-in response lost the storage summary: %v", storage)
			}
			// The same producer must not break an older caller either.
			code, body = usageCacheServe(t, h, nil)
			if code != http.StatusOK {
				t.Fatalf("legacy status=%d, want 200", code)
			}
			if _, present := body["progress"]; present {
				t.Fatal("legacy response leaked progress")
			}
		})
	}
}
