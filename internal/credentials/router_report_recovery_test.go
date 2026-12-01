package credentials

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"sluice/internal/routepolicy"
)

func reportRetryFixture(t *testing.T) ConversionReport {
	t.Helper()
	return ConversionReport{
		FromVersion:     4,
		ConvertedAt:     convertTestTime(t, "2026-11-05T10:00:00+08:00"),
		DroppedMembers:  map[string][]string{"dp-peak": {"opendesign2"}},
		UnusedFailover:  map[string][]string{"implementer": {"commandcode"}},
		MergedSchedules: map[string][]ScheduleOrigin{"peak": {{Group: "dp-peak", Rule: "r1"}}},
		Routes: map[string]ConvertedRoute{
			"implementer": {Route: []routepolicy.Card{{Group: "dp-peak"}}, Attempts: 2},
			"other":       {Attempts: 1},
		},
	}
}

func readConversionReportRaw(t *testing.T, dir string) []byte {
	t.Helper()
	_, raw, ok, err := ReadConversionReport(dir)
	if err != nil || !ok {
		t.Fatalf("read report: ok=%v err=%v", ok, err)
	}
	return raw
}

func TestRouterReportRetryIdentity(t *testing.T) {
	t.Run("missing report is written once", func(t *testing.T) {
		dir := t.TempDir()
		report := reportRetryFixture(t)
		if err := EnsureConversionReport(dir, report); err != nil {
			t.Fatalf("ensure: %v", err)
		}
		read, raw, ok, err := ReadConversionReport(dir)
		if err != nil || !ok || len(raw) == 0 {
			t.Fatalf("read: ok=%v err=%v", ok, err)
		}
		if !read.ConvertedAt.Equal(report.ConvertedAt) || read.FromVersion != report.FromVersion {
			t.Fatalf("report identity: %+v", read)
		}
	})

	t.Run("matching retry keeps original bytes and time and syncs", func(t *testing.T) {
		dir := t.TempDir()
		first := reportRetryFixture(t)
		if err := EnsureConversionReport(dir, first); err != nil {
			t.Fatalf("first ensure: %v", err)
		}
		rawBefore := readConversionReportRaw(t, dir)

		oldSync := syncAccountsDir
		syncCalls := 0
		syncAccountsDir = func(dir string) error {
			syncCalls++
			return oldSync(dir)
		}
		t.Cleanup(func() { syncAccountsDir = oldSync })

		retry := reportRetryFixture(t)
		retry.ConvertedAt = first.ConvertedAt.Add(37 * time.Minute)
		retry.DroppedMembers = map[string][]string{"dp-peak": {"opendesign2"}}
		if err := EnsureConversionReport(dir, retry); err != nil {
			t.Fatalf("retry ensure: %v", err)
		}
		if syncCalls != 1 {
			t.Fatalf("retry sync calls = %d", syncCalls)
		}
		rawAfter := readConversionReportRaw(t, dir)
		if !bytes.Equal(rawBefore, rawAfter) {
			t.Fatal("matching retry rewrote report bytes")
		}
		read, _, _, err := ReadConversionReport(dir)
		if err != nil {
			t.Fatal(err)
		}
		if !read.ConvertedAt.Equal(first.ConvertedAt) {
			t.Fatalf("retry time = %v, want %v", read.ConvertedAt, first.ConvertedAt)
		}
	})

	t.Run("sync failure stops without rewriting", func(t *testing.T) {
		dir := t.TempDir()
		report := reportRetryFixture(t)
		if err := EnsureConversionReport(dir, report); err != nil {
			t.Fatalf("ensure: %v", err)
		}
		rawBefore := readConversionReportRaw(t, dir)

		oldSync := syncAccountsDir
		syncAccountsDir = func(string) error { return errors.New("injected report sync failure") }
		t.Cleanup(func() { syncAccountsDir = oldSync })
		retry := report
		retry.ConvertedAt = report.ConvertedAt.Add(time.Minute)
		if err := EnsureConversionReport(dir, retry); err == nil {
			t.Fatal("sync failure was ignored")
		}
		if rawAfter := readConversionReportRaw(t, dir); !bytes.Equal(rawBefore, rawAfter) {
			t.Fatal("sync failure rewrote report bytes")
		}
	})

	t.Run("different report is not overwritten", func(t *testing.T) {
		dir := t.TempDir()
		report := reportRetryFixture(t)
		if err := EnsureConversionReport(dir, report); err != nil {
			t.Fatalf("ensure: %v", err)
		}
		rawBefore := readConversionReportRaw(t, dir)
		conflict := report
		conflict.DroppedMembers = map[string][]string{"dp-peak": {"commandcode"}}
		if err := EnsureConversionReport(dir, conflict); err == nil {
			t.Fatal("conflicting report was accepted")
		}
		if rawAfter := readConversionReportRaw(t, dir); !bytes.Equal(rawBefore, rawAfter) {
			t.Fatal("conflicting report overwrote original")
		}
	})

	t.Run("corrupt report is not overwritten", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, ConversionReportName)
		if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := EnsureConversionReport(dir, reportRetryFixture(t)); err == nil {
			t.Fatal("corrupt report was accepted")
		}
		raw, err := os.ReadFile(path)
		if err != nil || string(raw) != "{" {
			t.Fatalf("corrupt report changed: %q err=%v", raw, err)
		}
	})

	t.Run("symlink is not overwritten", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlink permissions are not portable")
		}
		dir := t.TempDir()
		targetDir := t.TempDir()
		report := reportRetryFixture(t)
		if err := EnsureConversionReport(targetDir, report); err != nil {
			t.Fatalf("write target: %v", err)
		}
		targetRaw := readConversionReportRaw(t, targetDir)
		if err := os.Symlink(filepath.Join(targetDir, ConversionReportName), filepath.Join(dir, ConversionReportName)); err != nil {
			t.Fatal(err)
		}
		if err := EnsureConversionReport(dir, report); err == nil {
			t.Fatal("symlink report was accepted")
		}
		if raw := readConversionReportRaw(t, targetDir); !bytes.Equal(raw, targetRaw) {
			t.Fatal("symlink target changed")
		}
	})

	t.Run("insecure permissions are not overwritten", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("permission bits are not portable")
		}
		dir := t.TempDir()
		report := reportRetryFixture(t)
		if err := EnsureConversionReport(dir, report); err != nil {
			t.Fatalf("ensure: %v", err)
		}
		path := filepath.Join(dir, ConversionReportName)
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatal(err)
		}
		rawBefore, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := EnsureConversionReport(dir, report); err == nil {
			t.Fatal("insecure report was accepted")
		}
		rawAfter, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(rawBefore, rawAfter) {
			t.Fatalf("insecure report changed: err=%v", err)
		}
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0o644 {
			t.Fatalf("insecure report permissions changed: %v err=%v", info.Mode(), err)
		}
	})
}
