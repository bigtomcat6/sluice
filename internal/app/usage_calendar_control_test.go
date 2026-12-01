package app

import (
	"context"
	"sluice/internal/store"
	"path/filepath"
	"testing"
	"time"
)

func TestUsageCalendarControl(t *testing.T) {
	s, err := openFixtureStore(t, filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	api, err := usageForControl(s, "test-epoch", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if api.Calendar == nil {
		t.Fatal("calendar absent")
	}
	q := store.UsageCalendarQuery{Timezone: "UTC", Endpoint: store.UsageSelector{Mode: "all"}, Provider: store.UsageSelector{Mode: "all"}, Model: store.UsageSelector{Mode: "all"}}
	result, err := api.Calendar(context.Background(), q)
	if err != nil || result.ServerEpoch != "test-epoch" || len(result.Days) < 365 {
		t.Fatalf("%+v %v", result, err)
	}
}
