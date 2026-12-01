package opendesign

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"sluice/internal/platform"
)

type faultQuotaTempFile struct {
	f                           *os.File
	writeErr, syncErr, closeErr error
	afterClose                  func()
}

func (x *faultQuotaTempFile) Name() string               { return x.f.Name() }
func (x *faultQuotaTempFile) Stat() (os.FileInfo, error) { return x.f.Stat() }
func (x *faultQuotaTempFile) Write(data []byte) (int, error) {
	if x.writeErr != nil {
		return 0, x.writeErr
	}
	return x.f.Write(data)
}
func (x *faultQuotaTempFile) Sync() error {
	if x.syncErr != nil {
		return x.syncErr
	}
	return x.f.Sync()
}
func (x *faultQuotaTempFile) Hold() (*os.File, error) { return platform.HoldOpenFile(x.f) }
func (x *faultQuotaTempFile) Close() error {
	err := x.f.Close()
	if x.closeErr != nil {
		return x.closeErr
	}
	if x.afterClose != nil {
		hook := x.afterClose
		x.afterClose = nil
		hook()
	}
	return err
}

func installFaultQuotaTemp(t *testing.T, fault *faultQuotaTempFile) {
	t.Helper()
	prev := newQuotaAccountsTemp
	newQuotaAccountsTemp = func(dir string) (quotaAccountsTempFile, error) {
		f, err := platform.CreatePrivateTemp(dir, quotaAccountsTempPattern)
		if err != nil {
			return nil, err
		}
		fault.f = f
		return fault, nil
	}
	t.Cleanup(func() { newQuotaAccountsTemp = prev })
}

func TestStoreAtomic(t *testing.T) {
	oldBindings := sampleQuotaBindings()[:1]
	newBindings := sampleQuotaBindings()

	t.Run("success commits private bytes", func(t *testing.T) {
		path := newQuotaTestPath(t)
		// Keep the happy path independent of whether this platform can fsync a
		// directory; that capability is covered separately as a warning.
		prev := syncQuotaAccountsDir
		syncQuotaAccountsDir = func(string) error { return nil }
		t.Cleanup(func() { syncQuotaAccountsDir = prev })

		result := mustWriteQuotaBindings(t, path, oldBindings)
		if len(result.Warnings) != 0 {
			t.Fatalf("warnings = %v", result.Warnings)
		}
		if err := platform.VerifyPrivateFile(path); err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS != "windows" {
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != 0o600 {
				t.Fatalf("mode = %#o", info.Mode().Perm())
			}
		}
		assertNoQuotaTemp(t, filepath.Dir(path))
	})

	t.Run("destination identity is captured before staging", func(t *testing.T) {
		path := newQuotaTestPath(t)
		mustWriteQuotaBindings(t, path, oldBindings)

		var events []string
		prevIdentity := quotaAccountsFileIdentity
		quotaAccountsFileIdentity = func(path string) (*platform.FileIdentity, error) {
			events = append(events, "identity")
			return prevIdentity(path)
		}
		t.Cleanup(func() { quotaAccountsFileIdentity = prevIdentity })
		prevTemp := newQuotaAccountsTemp
		newQuotaAccountsTemp = func(dir string) (quotaAccountsTempFile, error) {
			events = append(events, "staging")
			return prevTemp(dir)
		}
		t.Cleanup(func() { newQuotaAccountsTemp = prevTemp })

		mustWriteQuotaBindings(t, path, newBindings)
		if len(events) < 3 || events[0] != "identity" || events[1] != "staging" {
			t.Fatalf("identity/staging order = %v; want capture before staging", events)
		}
	})

	stageErr := errors.New("synthetic stage failure")
	for _, tc := range []struct {
		name    string
		install func(t *testing.T)
	}{
		{"write failure", func(t *testing.T) {
			installFaultQuotaTemp(t, &faultQuotaTempFile{writeErr: stageErr})
		}},
		{"sync failure", func(t *testing.T) {
			installFaultQuotaTemp(t, &faultQuotaTempFile{syncErr: stageErr})
		}},
		{"close failure", func(t *testing.T) {
			installFaultQuotaTemp(t, &faultQuotaTempFile{closeErr: stageErr})
		}},
		{"rename failure", func(t *testing.T) {
			prev := quotaAccountsRename
			quotaAccountsRename = func(string, string) error { return stageErr }
			t.Cleanup(func() { quotaAccountsRename = prev })
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := newQuotaTestPath(t)
			mustWriteQuotaBindings(t, path, oldBindings)
			before := readQuotaRaw(t, path)
			tc.install(t)

			result, err := WriteBindings(context.Background(), path, newBindings)
			if err == nil || result.Committed {
				t.Fatalf("failed stage committed: %+v, %v", result, err)
			}
			assertFixedStoreError(t, err)
			after := readQuotaRaw(t, path)
			if !bytes.Equal(before, after) {
				t.Fatal("old bytes changed on a pre-commit failure")
			}
			assertNoQuotaTemp(t, filepath.Dir(path))
		})
	}

	t.Run("target replacement during staging rejected", func(t *testing.T) {
		path := newQuotaTestPath(t)
		mustWriteQuotaBindings(t, path, oldBindings)
		decoy := quotaDocumentJSON(quotaBindingJSON(quotaRawBinding{
			Provider:       "decoy",
			BaseURL:        quotaTestBase,
			Digest:         strings.Repeat("ee", 32),
			ControlKey:     "ctl-decoy",
			UserID:         "",
			WorkspaceID:    "ws-decoy",
			MemberID:       "member-decoy",
			AccountLabel:   "D***",
			WorkspaceLabel: "Decoy",
			Revision:       strings.Repeat("3", 32),
		}))
		installFaultQuotaTemp(t, &faultQuotaTempFile{afterClose: func() {
			if err := quotaAccountsRemove(path); err != nil {
				t.Fatalf("remove target during staging: %v", err)
			}
			if err := platform.WritePrivateFile(path, []byte(decoy)); err != nil {
				t.Fatalf("replace target during staging: %v", err)
			}
		}})

		result, err := WriteBindings(context.Background(), path, newBindings)
		if err == nil || result.Committed {
			t.Fatalf("replacement during staging committed: %+v, %v", result, err)
		}
		assertFixedStoreError(t, err)
		if after := readQuotaRaw(t, path); string(after) != decoy {
			t.Fatal("replacement made during staging was overwritten")
		}
		assertNoQuotaTemp(t, filepath.Dir(path))
	})

	t.Run("target replacement race rejected", func(t *testing.T) {
		path := newQuotaTestPath(t)
		mustWriteQuotaBindings(t, path, oldBindings)
		decoy := quotaDocumentJSON(quotaBindingJSON(quotaRawBinding{
			Provider:       "decoy",
			BaseURL:        quotaTestBase,
			Digest:         strings.Repeat("ee", 32),
			ControlKey:     "ctl-decoy",
			UserID:         "",
			WorkspaceID:    "ws-decoy",
			MemberID:       "member-decoy",
			AccountLabel:   "D***",
			WorkspaceLabel: "Decoy",
			Revision:       strings.Repeat("3", 32),
		}))
		prev := newQuotaAccountsTemp
		swapped := false
		newQuotaAccountsTemp = func(dir string) (quotaAccountsTempFile, error) {
			if !swapped {
				swapped = true
				if err := os.Remove(path); err != nil {
					return nil, err
				}
				if err := platform.WritePrivateFile(path, []byte(decoy)); err != nil {
					return nil, err
				}
			}
			f, err := platform.CreatePrivateTemp(dir, quotaAccountsTempPattern)
			if err != nil {
				return nil, err
			}
			return quotaAccountsStagingFile{f}, nil
		}
		t.Cleanup(func() { newQuotaAccountsTemp = prev })

		result, err := WriteBindings(context.Background(), path, newBindings)
		if err == nil || result.Committed {
			t.Fatalf("replacement race committed: %+v, %v", result, err)
		}
		assertFixedStoreError(t, err)
		if after := readQuotaRaw(t, path); string(after) != decoy {
			t.Fatal("replacement target was overwritten")
		}
		assertNoQuotaTemp(t, filepath.Dir(path))
	})

	t.Run("creation race rejected", func(t *testing.T) {
		path := newQuotaTestPath(t)
		decoy := quotaDocumentJSON()
		prev := newQuotaAccountsTemp
		created := false
		newQuotaAccountsTemp = func(dir string) (quotaAccountsTempFile, error) {
			if !created {
				created = true
				if err := platform.WritePrivateFile(path, []byte(decoy)); err != nil {
					return nil, err
				}
			}
			f, err := platform.CreatePrivateTemp(dir, quotaAccountsTempPattern)
			if err != nil {
				return nil, err
			}
			return quotaAccountsStagingFile{f}, nil
		}
		t.Cleanup(func() { newQuotaAccountsTemp = prev })

		result, err := WriteBindings(context.Background(), path, newBindings)
		if err == nil || result.Committed {
			t.Fatalf("creation race committed: %+v, %v", result, err)
		}
		assertFixedStoreError(t, err)
		if after := readQuotaRaw(t, path); string(after) != decoy {
			t.Fatal("racing creation was overwritten")
		}
		assertNoQuotaTemp(t, filepath.Dir(path))
	})
}

func TestStoreDirectorySync(t *testing.T) {
	path := newQuotaTestPath(t)
	mustWriteQuotaBindings(t, path, sampleQuotaBindings()[:1])
	newBindings := sampleQuotaBindings()

	prev := syncQuotaAccountsDir
	syncQuotaAccountsDir = func(string) error { return errors.New("synthetic directory sync failure") }
	t.Cleanup(func() { syncQuotaAccountsDir = prev })

	result, err := WriteBindings(context.Background(), path, newBindings)
	if err != nil || !result.Committed {
		t.Fatalf("post-rename failure = %+v, %v; want committed success", result, err)
	}
	if !reflect.DeepEqual(result.Warnings, []string{"quota_accounts_directory_sync_failed"}) {
		t.Fatalf("warnings = %v", result.Warnings)
	}
	got, err := ReadBindings(path)
	if err != nil || len(got) != len(newBindings) {
		t.Fatalf("new bytes not readable: %d, %v", len(got), err)
	}
	assertNoQuotaTemp(t, filepath.Dir(path))
}

func TestStoreCancel(t *testing.T) {
	t.Run("canceled before rename leaves the old document", func(t *testing.T) {
		path := newQuotaTestPath(t)
		mustWriteQuotaBindings(t, path, sampleQuotaBindings()[:1])
		before := readQuotaRaw(t, path)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		result, err := WriteBindings(ctx, path, sampleQuotaBindings())
		if !errors.Is(err, context.Canceled) || result.Committed {
			t.Fatalf("canceled write = %+v, %v", result, err)
		}
		if after := readQuotaRaw(t, path); !bytes.Equal(before, after) {
			t.Fatal("canceled write changed the old document")
		}
		assertNoQuotaTemp(t, filepath.Dir(path))
	})

	t.Run("cancellation after rename never reports an unchanged old document", func(t *testing.T) {
		path := newQuotaTestPath(t)
		mustWriteQuotaBindings(t, path, sampleQuotaBindings()[:1])
		oldRaw := readQuotaRaw(t, path)
		newBindings := sampleQuotaBindings()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		prev := quotaAccountsRename
		quotaAccountsRename = func(oldPath, newPath string) error {
			if err := prev(oldPath, newPath); err != nil {
				return err
			}
			cancel()
			return nil
		}
		t.Cleanup(func() { quotaAccountsRename = prev })

		result, err := WriteBindings(ctx, path, newBindings)
		if err != nil || !result.Committed {
			t.Fatalf("post-rename cancellation = %+v, %v; want committed success", result, err)
		}
		got, err := ReadBindings(path)
		if err != nil || len(got) != len(newBindings) {
			t.Fatalf("committed document not readable: %d, %v", len(got), err)
		}
		after := readQuotaRaw(t, path)
		if bytes.Equal(after, oldRaw) {
			t.Fatal("committed document still reports the old bytes")
		}
		assertNoQuotaTemp(t, filepath.Dir(path))
	})
}
