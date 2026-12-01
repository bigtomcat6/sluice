package credentials

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"sluice/internal/platform"
)

// Keep the real write/fsync/close pipeline; only the precise fault boundary is
// controlled. These hooks are restored and tests never run them in parallel.
type cutAccountsTemp struct {
	*os.File
	afterSync func()
}

// AccountsDirectorySyncWriterForTest bridges the existing private filesystem
// seam into the external Core integration test, without any production hook.
func AccountsDirectorySyncWriterForTest(cut func(string) error) func(context.Context, string, AccountFile) (AccountWriteResult, error) {
	return func(ctx context.Context, path string, doc AccountFile) (AccountWriteResult, error) {
		prev := syncAccountsDir
		syncAccountsDir = cut
		defer func() { syncAccountsDir = prev }()
		return WriteAccountsContext(ctx, path, doc)
	}
}

func (f *cutAccountsTemp) Sync() error {
	if err := f.File.Sync(); err != nil {
		return err
	}
	f.afterSync()
	return nil
}

func (f *cutAccountsTemp) Hold() (*os.File, error) { return platform.HoldOpenFile(f.File) }

func TestAccountsRealStageCancellation(t *testing.T) {
	path := newAccountsPath(t)
	mustWriteAccounts(t, path, sampleAccountFile())
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	prev := newAccountsTemp
	newAccountsTemp = func(dir string) (accountsTempFile, error) {
		f, err := platform.CreatePrivateTemp(dir, accountsTempPattern)
		if err != nil {
			return nil, err
		}
		return &cutAccountsTemp{File: f, afterSync: cancel}, nil
	}
	t.Cleanup(func() { newAccountsTemp = prev })
	doc := sampleAccountFile()
	doc.Retired = append(doc.Retired, "cut-retired")
	result, err := WriteAccountsContext(ctx, path, doc)
	if !errors.Is(err, context.Canceled) || result.Committed || !result.CommittedAt.IsZero() {
		t.Fatal("cancel during real staging committed")
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("real staging cancel changed source", err)
	}
	assertNoAccountsTemp(t, filepath.Dir(path))
}

func TestAccountsRenameTimestampBeforeDirectorySync(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "sync succeeds", true: "sync fails"}[fail], func(t *testing.T) {
			path := newAccountsPath(t)
			mustWriteAccounts(t, path, sampleAccountFile())
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var dirSyncEntered time.Time
			prev := syncAccountsDir
			syncAccountsDir = func(dir string) error {
				dirSyncEntered = time.Now()
				if doc := readAccountsFile(t, path); !slices.Contains(doc.Retired, "cut-retired") {
					t.Fatal("directory sync ran before actual rename")
				}
				cancel() // Real rename complete; writer has NOT returned.
				if fail {
					return errors.New("directory sync cut")
				}
				return syncDirectory(dir)
			}
			t.Cleanup(func() { syncAccountsDir = prev })
			doc := sampleAccountFile()
			doc.Retired = append(doc.Retired, "cut-retired")
			start := time.Now()
			result, err := WriteAccountsContext(ctx, path, doc)
			if err != nil || !result.Committed || result.CommittedAt.Before(start) || result.CommittedAt.After(dirSyncEntered) {
				t.Fatal("commit timestamp not at rename boundary", err)
			}
			want := []string{}
			if fail {
				want = []string{accountsDirSyncWarning}
			}
			if !slices.Equal(result.Warnings, want) {
				t.Fatal(result.Warnings)
			}
			assertNoAccountsTemp(t, filepath.Dir(path))
		})
	}
}

// A process exit is not a returned fake success. At staging-sync the old source
// survives; after real rename (before dirsync) the new source is authoritative
// for process restart. This does not model power loss or promise fsync durability.
func TestAccountsPhysicalCrashCuts(t *testing.T) {
	if cut := os.Getenv("FIX1_ACCOUNTS_CRASH_CUT"); cut != "" {
		path := os.Getenv("FIX1_ACCOUNTS_CRASH_PATH")
		doc, err := ReadAccounts(path)
		if err != nil {
			t.Fatal(err)
		}
		doc.Retired = append(doc.Retired, "cut-retired")
		if cut == "staging-sync" {
			newAccountsTemp = func(dir string) (accountsTempFile, error) {
				f, err := platform.CreatePrivateTemp(dir, accountsTempPattern)
				if err != nil {
					return nil, err
				}
				return &cutAccountsTemp{File: f, afterSync: func() { os.Exit(73) }}, nil
			}
		} else if cut == "rename-before-dirsync" {
			syncAccountsDir = func(string) error { os.Exit(73); return nil }
		} else {
			t.Fatal("unknown crash cut")
		}
		_, _ = WriteAccounts(path, doc)
		t.Fatal("crash cut did not execute")
	}
	for _, cut := range []string{"staging-sync", "rename-before-dirsync"} {
		t.Run(cut, func(t *testing.T) {
			path := newAccountsPath(t)
			mustWriteAccounts(t, path, sampleAccountFile())
			cmd := exec.Command(os.Args[0], "-test.run=^TestAccountsPhysicalCrashCuts$")
			cmd.Env = append(os.Environ(), "FIX1_ACCOUNTS_CRASH_CUT="+cut, "FIX1_ACCOUNTS_CRASH_PATH="+path)
			err := cmd.Run()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 73 {
				t.Fatal("missing physical crash cut", err)
			}
			doc := readAccountsFile(t, path)
			if slices.Contains(doc.Retired, "cut-retired") != (cut == "rename-before-dirsync") {
				t.Fatal("restart saw wrong side of actual rename")
			}
			if cut == "rename-before-dirsync" {
				assertNoAccountsTemp(t, filepath.Dir(path))
			}
			// A staging crash can leave an owned private temp behind. The strict
			// reader ignores it; parent TempDir cleanup owns its eventual removal.
		})
	}
}
