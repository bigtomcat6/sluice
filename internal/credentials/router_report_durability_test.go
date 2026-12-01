package credentials

import (
	"bytes"
	"errors"
	"testing"
	"time"
)

func TestRouterReportDurabilityBarrier(t *testing.T) {
	t.Run("persistent directory sync failure is not durable success", func(t *testing.T) {
		dir := t.TempDir()
		oldSync := syncAccountsDir
		syncCalls := 0
		syncAccountsDir = func(string) error {
			syncCalls++
			return errors.New("synthetic directory sync failure")
		}
		t.Cleanup(func() { syncAccountsDir = oldSync })

		report := reportRetryFixture(t)
		if err := EnsureConversionReport(dir, report); err == nil {
			t.Fatal("missing report was accepted without a confirmed directory sync")
		}
		if syncCalls < 2 {
			t.Fatalf("report barrier sync calls = %d, want an initial write plus retry", syncCalls)
		}
		read, raw, ok, err := ReadConversionReport(dir)
		if err != nil || !ok || len(raw) == 0 {
			t.Fatalf("committed report facts: ok=%v err=%v", ok, err)
		}
		if !read.ConvertedAt.Equal(report.ConvertedAt) || read.FromVersion != report.FromVersion {
			t.Fatalf("report identity: %+v", read)
		}
	})

	t.Run("direct write returns unconfirmed when the retry also fails", func(t *testing.T) {
		dir := t.TempDir()
		oldSync := syncAccountsDir
		syncAccountsDir = func(string) error { return errors.New("synthetic directory sync failure") }
		t.Cleanup(func() { syncAccountsDir = oldSync })

		if err := WriteConversionReport(dir, reportRetryFixture(t)); err == nil {
			t.Fatal("write returned durable success with a failed directory sync")
		}
		if _, raw, ok, err := ReadConversionReport(dir); err != nil || !ok || len(raw) == 0 {
			t.Fatalf("committed report unreadable: ok=%v err=%v", ok, err)
		}
	})

	t.Run("transient sync failure recovers without rewriting report", func(t *testing.T) {
		dir := t.TempDir()
		oldSync := syncAccountsDir
		failures := 1
		syncAccountsDir = func(dir string) error {
			if failures > 0 {
				failures--
				return errors.New("synthetic transient directory sync failure")
			}
			return oldSync(dir)
		}
		t.Cleanup(func() { syncAccountsDir = oldSync })

		report := reportRetryFixture(t)
		if err := EnsureConversionReport(dir, report); err != nil {
			t.Fatalf("retry did not confirm the report barrier: %v", err)
		}
		rawBefore := readConversionReportRaw(t, dir)

		retry := report
		retry.ConvertedAt = report.ConvertedAt.Add(41 * time.Minute)
		if err := EnsureConversionReport(dir, retry); err != nil {
			t.Fatalf("matching retry: %v", err)
		}
		if rawAfter := readConversionReportRaw(t, dir); !bytes.Equal(rawBefore, rawAfter) {
			t.Fatal("matching retry rewrote report bytes")
		}
		read, _, _, err := ReadConversionReport(dir)
		if err != nil {
			t.Fatal(err)
		}
		if !read.ConvertedAt.Equal(report.ConvertedAt) {
			t.Fatalf("retry time = %v, want %v", read.ConvertedAt, report.ConvertedAt)
		}
	})
}
