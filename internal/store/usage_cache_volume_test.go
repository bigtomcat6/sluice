package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

type usageMeasurementRead struct {
	volume map[string]int64
	err    error
}

// TestUsageCacheVolumeCountsLocalDayRows verifies that one requested local
// date counts exactly the parent/attempt and archived group/unit rows
// BuildUsageDay would scan. A moment just before local midnight stays outside
// the day even though it falls on the same UTC date as other counted rows, and
// an unpopulated date is represented by an explicit zero rather than absence.
func TestUsageCacheVolumeCountsLocalDayRows(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	dayA := time.Date(2023, 11, 15, 0, 0, 0, 0, loc)
	dayADB := dayA.Format(time.DateOnly)
	dayBDB := dayA.AddDate(0, 0, 1).Format(time.DateOnly)
	dayEmptyDB := dayA.AddDate(0, 0, 5).Format(time.DateOnly)
	archiveAt := time.Date(2023, 10, 1, 0, 30, 0, 0, loc)
	archiveDB := archiveAt.Format(time.DateOnly)

	// Archive an old parent first: the helper requires no surviving detail.
	usageArchiveEligible(t, s, 9001, archiveAt.UnixMilli(), 10, 4, 3)

	// Two attempt rows plus their parent, and one attempt-free parent, all on
	// local day A. One more parent sits one hour before local midnight; it must
	// not leak into day A.
	usageAddAttemptChain(t, s, 2, "volume-endpoint", "volume-model", dayA.Add(time.Hour).UnixMilli(), "used")
	usageAddCompatParent(t, s, 9002, "volume-endpoint", "volume-provider", "volume-model",
		dayA.Add(2*time.Hour).UnixMilli(), boolPtr(true), usageCompleteUsage(ptrI(10), ptrI(2), ptrI(5), "complete"))
	usageAddCompatParent(t, s, 9003, "volume-endpoint", "volume-provider", "volume-model",
		dayA.Add(-time.Hour).UnixMilli(), boolPtr(true), usageCompleteUsage(ptrI(10), ptrI(2), ptrI(5), "complete"))

	nowMS := time.Date(2023, 11, 20, 12, 0, 0, 0, time.UTC).UnixMilli()
	days := []string{dayADB, dayADB, dayBDB, archiveDB, dayEmptyDB}
	got, err := s.UsageCacheVolume(ctx, "Asia/Shanghai", days, nowMS)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int64{
		dayADB:     4, // parent + two attempts + attempt-free parent
		dayBDB:     0,
		archiveDB:  2, // one archived group and its unit
		dayEmptyDB: 0,
	}
	if len(got) != len(want) {
		t.Fatalf("volume keys = %v, want %v", got, want)
	}
	for day, units := range want {
		if got[day] != units {
			t.Fatalf("volume %s = %d, want %d (all %v)", day, got[day], units, got)
		}
	}

	// Every active day must be representable; an empty request is an empty map.
	if empty, err := s.UsageCacheVolume(ctx, "UTC", nil, nowMS); err != nil || len(empty) != 0 {
		t.Fatalf("empty volume = %v %v", empty, err)
	}
	// Invalid dates fail before any read, and the fallback day count is bounded.
	if _, err := s.UsageCacheVolume(ctx, "UTC", []string{"2023-02-30"}, nowMS); err == nil {
		t.Fatal("invalid date accepted")
	}
	tooMany := make([]string, 0, usageVolumeMaxDays+1)
	at := time.Date(2022, 1, 1, 0, 0, 0, 0, time.UTC)
	for len(tooMany) <= usageVolumeMaxDays {
		tooMany = append(tooMany, at.Format(time.DateOnly))
		at = at.AddDate(0, 0, 1)
	}
	if _, err := s.UsageCacheVolume(ctx, "UTC", tooMany, nowMS); err == nil {
		t.Fatal("unbounded day count accepted")
	}
}

// TestUsageMeasurementsUseIsolatedReadConnection keeps every normal read
// connection busy while both optional measurements run. If either used the
// shared snapshot pool, the volume read would wait out its budget and the
// dbstat attribution would fail; they must instead use their own single
// bounded connection and never block normal readers.
func TestUsageMeasurementsUseIsolatedReadConnection(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	nowMS := time.Date(2023, 11, 20, 12, 0, 0, 0, time.UTC).UnixMilli()
	release := holdUsageReadPool(t, s)
	defer release()
	if s.measureDB.Stats().MaxOpenConnections != 1 {
		t.Fatalf("measurement pool max connections = %d", s.measureDB.Stats().MaxOpenConnections)
	}

	volumeDone := make(chan usageMeasurementRead, 1)
	go func() {
		volume, err := s.UsageCacheVolume(ctx, "UTC", []string{"2023-11-15"}, nowMS)
		volumeDone <- usageMeasurementRead{volume: volume, err: err}
	}()
	select {
	case got := <-volumeDone:
		if got.err != nil || got.volume["2023-11-15"] != 0 {
			t.Fatalf("isolated volume = %v %v", got.volume, got.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("volume waited for the normal read pool")
	}

	storage := s.UsageStorage()
	if storage.UsedBytes == nil {
		t.Fatalf("storage unavailable: %+v", storage)
	}
	recent, compressed, unknown, ok := s.UsageStorageBreakdown(ctx, *storage.UsedBytes)
	if !ok || recent < 0 || compressed < 0 || unknown < 0 || recent+compressed+unknown != *storage.UsedBytes {
		t.Fatalf("isolated storage breakdown = %d/%d/%d ok=%v", recent, compressed, unknown, ok)
	}
}
