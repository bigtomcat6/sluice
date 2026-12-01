package integration

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"

	"sluice/internal/control"
)

func TestUsageCacheFixedRouteReadEnvelope(t *testing.T) {
	f := newConfiguredCoreFixture(t, hotConfigTemplate)
	_, stop := startConfiguredCore(t, f)
	defer stop()
	body := []byte(`{"filters":{"endpoint":{"mode":"all"},"provider":{"mode":"all"},"model":{"mode":"all"}},"timezone":"UTC","action":"read"}`)
	status, raw, err := c2HTTP(f, http.MethodPost, control.UsageCachePath, body)
	if err != nil || status != http.StatusOK {
		t.Fatalf("cache read %d %v %s", status, err, raw)
	}
	var out control.UsageCacheStatus
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if len(out.CacheKey) != 64 || out.StatsVersion != 1 || out.CurrentTimezone != "UTC" ||
		out.Storage.BudgetBytes != 1<<30 || out.Ranges.Today == "" || len(out.Days) == 0 {
		t.Fatalf("cache envelope = %+v", out)
	}
	// Polling is the same fixed POST with action read; GET is not a cache route.
	status, _, err = c2HTTP(f, http.MethodGet, control.UsageCachePath, nil)
	if err != nil || status != http.StatusMethodNotAllowed {
		t.Fatalf("cache GET = %d %v", status, err)
	}
}

// usageCacheOptInRead performs the fixed cache read with the native detail
// opt-in header. c2HTTP carries no extra headers, so only this one request is
// built here; the legacy call still goes through c2HTTP.
func usageCacheOptInRead(t *testing.T, f *configuredCoreFixture, body []byte) (int, []byte, error) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, "http://"+f.ControlAddr+control.UsageCachePath, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+t16ControlToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-ModelRouter-Usage-Details", "1")
	resp, err := f.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	return resp.StatusCode, raw, err
}

// legacyUsageCacheEnvelope rejects every optional detail key on a response
// that did not opt in and returns the decoded baseline envelope. The raw map
// check sees field absence, which struct decoding cannot distinguish from a
// nil pointer.
func legacyUsageCacheEnvelope(t *testing.T, stage string, raw []byte) control.UsageCacheStatus {
	t.Helper()
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(raw, &envelope); err != nil {
		t.Fatalf("%s: cache envelope: %v %s", stage, err, raw)
	}
	legacyKeys := []string{
		"server_epoch", "cache_key", "generation", "stats_version", "cache_timezone",
		"current_timezone", "state", "days", "ranges", "storage",
	}
	for _, key := range legacyKeys {
		if _, ok := envelope[key]; !ok {
			t.Fatalf("%s: legacy envelope lost %s: %s", stage, key, raw)
		}
	}
	if _, ok := envelope["progress"]; ok {
		t.Fatalf("%s: non opt-in envelope gained progress: %s", stage, raw)
	}
	if len(envelope) != len(legacyKeys) {
		t.Fatalf("%s: non opt-in envelope keys = %v", stage, envelope)
	}
	var storage map[string]json.RawMessage
	if err := json.Unmarshal(envelope["storage"], &storage); err != nil {
		t.Fatalf("%s: cache storage: %v %s", stage, err, raw)
	}
	for _, key := range []string{"budget_bytes", "used_bytes", "state"} {
		if _, ok := storage[key]; !ok {
			t.Fatalf("%s: legacy storage lost %s: %s", stage, key, raw)
		}
	}
	for _, key := range []string{"recent_bytes", "compressed_bytes", "unknown_bytes"} {
		if _, ok := storage[key]; ok {
			t.Fatalf("%s: non opt-in storage gained %s: %s", stage, key, raw)
		}
	}
	if len(storage) != 3 {
		t.Fatalf("%s: non opt-in storage keys = %v", stage, storage)
	}
	var status control.UsageCacheStatus
	if err := json.Unmarshal(raw, &status); err != nil {
		t.Fatalf("%s: cache status: %v %s", stage, err, raw)
	}
	if len(status.CacheKey) != 64 || status.StatsVersion != 1 || status.CurrentTimezone != "UTC" ||
		status.Storage.BudgetBytes != 1<<30 || status.Storage.State == "" {
		t.Fatalf("%s: cache baseline status = %+v", stage, status)
	}
	return status
}

// TestUsageCacheOptInDetailsKeepLegacyEnvelope exercises the real control route
// on an empty fixture. The legacy request must keep the previous status shape
// before and after the opt-in measurement runs; the opt-in request may need a
// poll or two because attribution is asynchronous, but it must then expose the
// measured storage categories reconciled with used_bytes.
func TestUsageCacheOptInDetailsKeepLegacyEnvelope(t *testing.T) {
	f := newConfiguredCoreFixture(t, hotConfigTemplate)
	_, stop := startConfiguredCore(t, f)
	defer stop()
	body := []byte(`{"filters":{"endpoint":{"mode":"all"},"provider":{"mode":"all"},"model":{"mode":"all"}},"timezone":"UTC","action":"read"}`)

	status, raw, err := c2HTTP(f, http.MethodPost, control.UsageCachePath, body)
	if err != nil || status != http.StatusOK {
		t.Fatalf("legacy cache read %d %v %s", status, err, raw)
	}
	if before := legacyUsageCacheEnvelope(t, "before opt-in", raw); before.Storage.UsedBytes == nil {
		t.Fatalf("legacy cache storage used_bytes = nil: %s", raw)
	}

	// The project's SQLite build has dbstat, so an empty fixture can still
	// attribute pages. First opt-in may only carry the total; poll briefly.
	deadline := time.Now().Add(waitBudget(5 * time.Second))
	var detailed control.UsageCacheStatus
	for {
		status, raw, err = usageCacheOptInRead(t, f, body)
		if err != nil || status != http.StatusOK {
			t.Fatalf("opt-in cache read %d %v %s", status, err, raw)
		}
		if err := json.Unmarshal(raw, &detailed); err != nil {
			t.Fatalf("opt-in cache status: %v %s", err, raw)
		}
		if detailed.Storage.UsedBytes != nil && detailed.Storage.RecentBytes != nil &&
			detailed.Storage.CompressedBytes != nil && detailed.Storage.UnknownBytes != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("opt-in cache details never measured: %s", raw)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(detailed.CacheKey) != 64 || detailed.StatsVersion != 1 || detailed.CurrentTimezone != "UTC" ||
		detailed.Storage.BudgetBytes != 1<<30 || detailed.Ranges.Today == "" || detailed.State == "" {
		t.Fatalf("opt-in cache baseline status = %+v", detailed)
	}
	storage := detailed.Storage
	total := *storage.RecentBytes + *storage.CompressedBytes + *storage.UnknownBytes
	if *storage.RecentBytes < 0 || *storage.CompressedBytes < 0 || *storage.UnknownBytes < 0 || total != *storage.UsedBytes {
		t.Fatalf("opt-in storage split = %+v", storage)
	}

	// The attribution is now cached in Core; a caller that did not opt in must
	// still receive the previous envelope without the measured details.
	status, raw, err = c2HTTP(f, http.MethodPost, control.UsageCachePath, body)
	if err != nil || status != http.StatusOK {
		t.Fatalf("legacy cache re-read %d %v %s", status, err, raw)
	}
	legacyUsageCacheEnvelope(t, "after details populated", raw)
}
