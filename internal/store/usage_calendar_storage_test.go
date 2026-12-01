package store

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// measureCalendarStorage writes 50,000 longest-ID groups with `units` units each
// through the production DDL, then reports database/WAL bytes and insertion time.
// Both the two-unit baseline and the four-unit worst case call this so their
// numbers are directly comparable.
func measureCalendarStorage(t *testing.T, units int) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "router.db")
	s := openRawTestStore(t, path)
	ctx := context.Background()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	group, err := tx.Prepare("INSERT INTO usage_calendar_groups VALUES(?,?,?,?,?,?,?,?)")
	if err != nil {
		t.Fatal(err)
	}
	defer group.Close()
	args := strings.TrimSuffix(strings.Repeat("?,", 17), ",")
	unit, err := tx.Prepare("INSERT INTO usage_calendar_units VALUES(" + args + ")")
	if err != nil {
		t.Fatal(err)
	}
	defer unit.Close()
	a, b, model := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("m", 64)
	providers := []string{a, b, strings.Repeat("c", 64), strings.Repeat("d", 64)}[:units]
	signature := make([][2]string, units)
	for n, provider := range providers {
		signature[n] = [2]string{provider, model}
	}
	rawSignature, _ := json.Marshal(signature)
	total := calendarTokenTotals{input: usageTokenTotal{sum: 1000000000000, known: 1, candidate: 1}, output: usageTokenTotal{sum: 1000000, known: 1, candidate: 1}, bothKnown: 1}
	now := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)
	started := time.Now()
	for i := 0; i < 50000; i++ {
		day := now.AddDate(0, 0, -i%400).Format(time.DateOnly)
		key := sha256.Sum256([]byte(fmt.Sprint(i)))
		hash := fmt.Sprintf("%x", key)
		if _, err := group.Exec(day, key[:], a, "completed", strings.Repeat("e", 64), hash, string(rawSignature), 1); err != nil {
			t.Fatal(err)
		}
		for n, provider := range providers {
			values := append([]any{day, key[:], n, provider, model}, total.values()...)
			if _, err := unit.Exec(values...); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(started)
	if countRows(t, s, "SELECT COUNT(*) FROM usage_calendar_groups") != 50000 || countRows(t, s, "SELECT COUNT(*) FROM usage_calendar_units") != 50000*units {
		t.Fatal("storage row budget incorrect")
	}
	var pages, size, free int64
	for _, q := range []struct {
		name string
		to   *int64
	}{{"page_count", &pages}, {"page_size", &size}, {"freelist_count", &free}} {
		if err := s.db.QueryRow("PRAGMA " + q.name).Scan(q.to); err != nil {
			t.Fatal(err)
		}
	}
	wal := int64(0)
	if info, err := os.Stat(path + "-wal"); err == nil {
		wal = info.Size()
	} else if !os.IsNotExist(err) {
		t.Fatal(err)
	}
	db, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("production DDL, 50000 longest-ID %d-unit groups: rows %d; db bytes %d; db page bytes %d; wal bytes %d; free pages %d; elapsed ms %d", units, 50000*units, db.Size(), pages*size, wal, free, elapsed.Milliseconds())
	if err := validateSchemaSurface(ctx, s.db, latestVersion()); err != nil {
		t.Fatal(err)
	}
}

func TestUsageCalendarStorageFootprint(t *testing.T) {
	measureCalendarStorage(t, 2)
}

// TestUsageCalendarStorageFootprintFourUnits is the worst case for the
// four-attempt route bound: 50,000 groups × 4 units = 200,000 rows with the
// longest legal IDs. It is an explicit measurement, like the other guarded
// trial tests, so ordinary runs and verify fast do not pay for it.
func TestUsageCalendarStorageFootprintFourUnits(t *testing.T) {
	if os.Getenv("MODELROUTER_CAPACITY_MEASURE") != "1" {
		t.Skip("explicit capacity measurement only; set MODELROUTER_CAPACITY_MEASURE=1")
	}
	measureCalendarStorage(t, 4)
}
