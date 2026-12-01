package integration

import (
	"encoding/json"
	"sluice/internal/control"
	"net/http"
	"testing"
	"time"
)

func TestUsageCalendarAuthenticatedCoreFlow(t *testing.T) {
	f := newConfiguredCoreFixture(t, hotConfigTemplate)
	base, stop := startConfiguredCore(t, f)
	defer stop()
	query := []byte(`{"timezone":"UTC","endpoint":{"mode":"all"},"provider":{"mode":"all"},"model":{"mode":"all"}}`)
	read := func() control.UsageCalendar {
		t.Helper()
		status, raw, err := c2HTTP(f, http.MethodPost, control.UsageCalendarPath, query)
		if err != nil || status != 200 {
			t.Fatalf("calendar %d %v %s", status, err, raw)
		}
		var out control.UsageCalendar
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		if len(raw) > control.MaxUsageResponseBytes || len(out.Days) < 365 || len(out.Days) > 371 || out.RetentionDays != 1000 || out.MaxFilterGroups != nil || out.Source != "utc" || out.Timezone == nil || *out.Timezone != "UTC" || out.ServerEpoch == "" {
			t.Fatalf("invalid calendar metadata: %d dates, retention=%d, source=%q, timezone=%v, %d bytes", len(out.Days), out.RetentionDays, out.Source, out.Timezone, len(raw))
		}
		return out
	}
	before := read()
	for _, d := range before.Days {
		if d.LogicalRequests == nil || *d.LogicalRequests != 0 {
			t.Fatal("fixture unexpectedly had requests")
		}
	}
	from := time.Now().Add(-time.Hour)
	status, body, err := tgPostRaw(base, "calendar-isolated", `{"model":"deepseek","messages":[{"role":"user","content":"synthetic calendar request"}]}`)
	if err != nil || status != 200 {
		t.Fatalf("fake request %d %v %s", status, err, body)
	}
	_ = usageWaitSummaryTerminal(t, f, usageFixedQuery(from, time.Now()), 1)
	after := read()
	var count float64
	for _, d := range after.Days {
		if d.LogicalRequests == nil {
			t.Fatal("request count unavailable")
		}
		count += *d.LogicalRequests
	}
	if count != 1 {
		t.Fatalf("calendar logical requests=%v", count)
	}
}
