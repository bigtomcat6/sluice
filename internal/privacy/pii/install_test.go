package pii

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/lifecycle"
	"sluice/internal/platform"
	"sluice/internal/privacy"
)

// installFixture performs one successful install from a local fake server and
// returns the private state root, installer, credential and pinned bytes.
func installFixture(t *testing.T) (string, *Installer, *VerifiedArtifacts, []byte, []byte) {
	t.Helper()
	target := testTarget(t)
	model := testModelBytes()
	helperZip := canonicalHelperZip(t, target)
	_, srv := startFakeArtifacts(t, model, helperZip)
	state := newStateDir(t)
	inst := newTestInstaller(t, state, testManifest(srv.URL, model, helperZip, target), InstallDeps{})
	startAndWait(t, inst)
	cred, err := inst.Verify(context.Background())
	if err != nil {
		t.Fatalf("case=verify-failed")
	}
	return state, inst, cred, model, helperZip
}

func TestReuseEpochAdvancesAtPrivacyFilterPublication(t *testing.T) {
	_, inst, _, model, helper := installFixture(t)
	target := testTarget(t)
	modelPart, archivePart := partName(filepath.Join(inst.cacheDir, modelFilename())), partName(filepath.Join(inst.cacheDir, archiveFilename(target)))
	stage := filepath.Join(inst.cacheDir, stagingDirectoryName(target))
	writePrivateFixture(t, modelPart, model)
	writePrivateFixture(t, archivePart, helper)
	if err := platform.EnsurePrivateDir(stage); err != nil {
		t.Fatal("could not stage helper fixture")
	}
	ctx := context.Background()
	proof, err := inst.extractHelper(ctx, archivePart, stage, target)
	if err != nil {
		t.Fatal("could not extract helper fixture")
	}
	old := inst.reuseGeneration()
	if err := inst.publish(ctx, inst.currentOp(), modelPart, int64(len(model)), archivePart, stage, proof); err != nil {
		t.Fatal("republication fixture failed")
	}
	// The operation's terminal bookkeeping has not run yet.
	if inst.InstalledPresenceAt(old) || !inst.InstalledPresenceAt(inst.reuseGeneration()) {
		t.Fatal("publication did not fence the previous install epoch")
	}
}

func startAndExpectError(t *testing.T, inst *Installer, code string) {
	t.Helper()
	if _, err := inst.Start(); err != nil {
		t.Fatalf("case=start-failed")
	}
	waitOperation(t, inst)
	got := inst.Status()
	if got.Installed || got.Downloading {
		t.Fatalf("case=status-after-failed-install installed=%t downloading=%t code=%s", got.Installed, got.Downloading, got.ErrorCode)
	}
	if got.ErrorCode != code {
		t.Fatalf("case=error-code-mismatch code=%s want=%s", got.ErrorCode, code)
	}
}

func writeTestFile(t *testing.T, path string, data []byte, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, data, mode); err != nil {
		t.Fatalf("case=test-write-failed name_len=%d", len(filepath.Base(path)))
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatalf("case=test-chmod-failed name_len=%d", len(filepath.Base(path)))
	}
}

func copyTestDir(t *testing.T, from, to string) {
	t.Helper()
	entries, err := os.ReadDir(from)
	if err != nil {
		t.Fatalf("case=test-read-failed name_len=%d", len(filepath.Base(from)))
	}
	if err := platform.EnsurePrivateDir(to); err != nil {
		t.Fatalf("case=test-mkdir-failed name_len=%d", len(filepath.Base(to)))
	}
	for _, entry := range entries {
		data, err := os.ReadFile(filepath.Join(from, entry.Name()))
		if err != nil {
			t.Fatalf("case=test-entry-read-failed name_len=%d", len(entry.Name()))
		}
		mode := os.FileMode(0o600)
		if strings.HasPrefix(entry.Name(), "pf-serve") {
			mode = 0o700
		}
		writeTestFile(t, filepath.Join(to, entry.Name()), data, mode)
	}
}

func consumeErr(t *testing.T, inst *Installer, cred *VerifiedArtifacts) error {
	t.Helper()
	_, err := inst.consume(context.Background(), cred)
	return err
}

func requireCredentialRejected(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("credential was accepted")
	}
	if !hasCode(err, CodeCredentialInvalid) {
		t.Fatalf("case=credential-accepted want=%s", CodeCredentialInvalid)
	}
}

// TestPIIArchivePathIdentity rejects an archive that is not exactly the pinned
// helper layout and proves a verified credential cannot be copied onto replaced
// files, directories or another installer.
func TestPIIArchivePathIdentity(t *testing.T) {
	target := testTarget(t)

	badArchives := []struct {
		name    string
		entries []zipEntry
	}{
		{
			name: "symlink member",
			entries: append(canonicalHelperEntries(target),
				zipEntry{Name: "pf-serve-link", Data: []byte(helperExeName(target)), Mode: os.ModeSymlink | 0o777}),
		},
		{
			name:    "zip slip member",
			entries: append(canonicalHelperEntries(target), zipEntry{Name: "../escape", Data: []byte("x"), Mode: 0o644}),
		},
		{
			name:    "absolute member",
			entries: append(canonicalHelperEntries(target), zipEntry{Name: "/tmp/escape", Data: []byte("x"), Mode: 0o644}),
		},
		{
			name:    "backslash member",
			entries: append(canonicalHelperEntries(target), zipEntry{Name: `..\escape`, Data: []byte("x"), Mode: 0o644}),
		},
		{
			name:    "chinese member",
			entries: append(canonicalHelperEntries(target), zipEntry{Name: "说明.txt", Data: []byte("x"), Mode: 0o644}),
		},
		{
			name:    "unexpected member",
			entries: append(canonicalHelperEntries(target), zipEntry{Name: "run.sh", Data: []byte("x"), Mode: 0o755}),
		},
		{
			name:    "duplicate member",
			entries: append(canonicalHelperEntries(target), zipEntry{Name: "LICENSE-ggml", Data: []byte("x"), Mode: 0o644}),
		},
		{
			name: "missing executable",
			entries: []zipEntry{
				{Name: "LICENSE-privacy-filter.cpp", Data: []byte("apache"), Mode: 0o644},
				{Name: "LICENSE-ggml", Data: []byte("mit"), Mode: 0o644},
			},
		},
		{
			name:    "too many members",
			entries: append(canonicalHelperEntries(target), manyEntries(16)...),
		},
	}
	for _, tc := range badArchives {
		t.Run(tc.name, func(t *testing.T) {
			model := testModelBytes()
			helperZip := buildZip(t, tc.entries)
			_, srv := startFakeArtifacts(t, model, helperZip)
			state := newStateDir(t)
			inst := newTestInstaller(t, state, testManifest(srv.URL, model, helperZip, target), InstallDeps{})
			startAndExpectError(t, inst, CodeDownloadCorrupt)
			if _, err := os.Stat(helperDir(state, target)); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("helper directory was published from a rejected archive")
			}
			if _, err := os.Stat(helperArchivePath(state, target)); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("helper archive was published from a rejected archive")
			}
		})
	}

	t.Run("expanded size bomb", func(t *testing.T) {
		model := testModelBytes()
		helperZip := buildZipBomb(t, target, 129<<20)
		_, srv := startFakeArtifacts(t, model, helperZip)
		state := newStateDir(t)
		inst := newTestInstaller(t, state, testManifest(srv.URL, model, helperZip, target), InstallDeps{})
		startAndExpectError(t, inst, CodeDownloadCorrupt)
		if _, err := os.Stat(helperDir(state, target)); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("helper directory was published from a zip bomb")
		}
	})

	t.Run("installed permissions", func(t *testing.T) {
		state, _, _, _, _ := installFixture(t)
		if runtime.GOOS == "windows" {
			return
		}
		if got := fileMode(t, modelPath(state)); got != 0o600 {
			t.Fatalf("case=model-mode-mismatch mode=%#o", got)
		}
		if got := fileMode(t, helperArchivePath(state, target)); got != 0o600 {
			t.Fatalf("case=archive-mode-mismatch mode=%#o", got)
		}
		if got := fileMode(t, exePath(state, target)); got != 0o700 {
			t.Fatalf("case=executable-mode-mismatch mode=%#o", got)
		}
		for _, name := range []string{"LICENSE-privacy-filter.cpp", "LICENSE-ggml"} {
			if got := fileMode(t, filepath.Join(helperDir(state, target), name)); got != 0o600 {
				t.Fatalf("case=mode-mismatch name_len=%d mode=%#o", len(name), got)
			}
		}
	})

	t.Run("verified executable replaced in place", func(t *testing.T) {
		state, inst, cred, _, _ := installFixture(t)
		path := exePath(state, target)
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("case=stat-executable-failed")
		}
		writeTestFile(t, path, []byte(strings.Repeat("X", int(info.Size()))), 0o700)
		requireCredentialRejected(t, consumeErr(t, inst, cred))
	})

	t.Run("verified executable replaced by a same-size file", func(t *testing.T) {
		state, inst, cred, _, _ := installFixture(t)
		path := exePath(state, target)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("case=read-executable-failed")
		}
		replacement := filepath.Join(helperDir(state, target), ".replacement")
		writeTestFile(t, replacement, data, 0o700)
		if err := os.Rename(replacement, path); err != nil {
			t.Fatalf("case=replace-executable-failed")
		}
		requireCredentialRejected(t, consumeErr(t, inst, cred))
	})

	t.Run("forged digest sidecar cannot rescue a tampered executable", func(t *testing.T) {
		state, inst, cred, _, _ := installFixture(t)
		path := exePath(state, target)
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("case=stat-executable-failed")
		}
		writeTestFile(t, path, []byte(strings.Repeat("Y", int(info.Size()))), 0o700)
		writeTestFile(t, path+".sha256", []byte(strings.Repeat("0", 64)), 0o600)
		requireCredentialRejected(t, consumeErr(t, inst, cred))
	})

	t.Run("fresh verification derives the executable from the pinned archive", func(t *testing.T) {
		state, inst, _, _, _ := installFixture(t)
		path := exePath(state, target)
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("case=stat-executable-failed")
		}
		writeTestFile(t, path, []byte(strings.Repeat("Q", int(info.Size()))), 0o700)
		writeTestFile(t, path+".sha256", []byte(strings.Repeat("0", 64)), 0o600)
		if _, err := inst.Verify(context.Background()); !hasCode(err, CodeVerificationFailed) {
			t.Fatalf("case=verify-accepted-replacement want=%s", CodeVerificationFailed)
		}
		if got := inst.Status(); got.Installed {
			t.Fatalf("case=status-after-replacement installed=%t code=%s", got.Installed, got.ErrorCode)
		}
	})

	t.Run("verified model replaced by a same-size file", func(t *testing.T) {
		state, inst, cred, model, _ := installFixture(t)
		writeTestFile(t, modelPath(state), []byte(strings.Repeat("Z", len(model))), 0o600)
		requireCredentialRejected(t, consumeErr(t, inst, cred))
	})

	t.Run("verified helper directory replaced with identical files", func(t *testing.T) {
		state, inst, cred, _, _ := installFixture(t)
		old := helperDir(state, target)
		moved := old + ".moved"
		if err := os.Rename(old, moved); err != nil {
			t.Fatalf("case=move-helper-dir-failed")
		}
		copyTestDir(t, moved, old)
		requireCredentialRejected(t, consumeErr(t, inst, cred))
	})

	t.Run("zero credential is rejected", func(t *testing.T) {
		_, inst, _, _, _ := installFixture(t)
		var zero VerifiedArtifacts
		requireCredentialRejected(t, consumeErr(t, inst, &zero))
	})

	t.Run("fabricated credential is rejected", func(t *testing.T) {
		_, inst, _, _, _ := installFixture(t)
		requireCredentialRejected(t, consumeErr(t, inst, &VerifiedArtifacts{owner: inst}))
	})

	t.Run("credential is single use even when copied", func(t *testing.T) {
		_, inst, cred, _, _ := installFixture(t)
		copied := *cred
		if _, err := inst.consume(context.Background(), &copied); err != nil {
			t.Fatalf("case=first-consume-failed")
		}
		requireCredentialRejected(t, consumeErr(t, inst, cred))
	})

	t.Run("start callback holds the operation lock", func(t *testing.T) {
		_, inst, cred, _, _ := installFixture(t)
		called := false
		err := cred.withCredential(context.Background(), func(files verifiedFiles) error {
			called = true
			if files.ModelPath == "" || files.ModelSHA == "" ||
				files.CPUExecutable == "" || files.CPUExecutableSHA == "" ||
				files.GPUExecutable == "" || files.GPUExecutableSHA == "" {
				t.Error("verified launch material is incomplete")
			}
			if inst.mu.TryLock() {
				inst.mu.Unlock()
				t.Error("operation lock was released before start returned")
			}
			return nil
		})
		if err != nil {
			t.Fatalf("case=with-credential-failed")
		}
		if !called {
			t.Fatal("start callback was not called")
		}
	})

	t.Run("credential belongs to one installer", func(t *testing.T) {
		state, inst, cred, _, _ := installFixture(t)
		other := newTestInstaller(t, state, inst.manifest, InstallDeps{})
		requireCredentialRejected(t, consumeErr(t, other, cred))
	})

	t.Run("credential expires after remove", func(t *testing.T) {
		state, inst, cred, _, _ := installFixture(t)
		if err := inst.Remove(context.Background()); err != nil {
			t.Fatalf("case=remove-failed")
		}
		requireCredentialRejected(t, consumeErr(t, inst, cred))
		if _, err := os.Stat(modelPath(state)); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("model remained after Remove")
		}
		if _, err := os.Stat(helperDir(state, target)); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("helper directory remained after Remove")
		}
		if got := inst.Status(); got.Installed || got.Downloading {
			t.Fatalf("case=status-after-remove installed=%t downloading=%t", got.Installed, got.Downloading)
		}
	})
}

// TestPIIIntermediateDirectoryIdentity covers the private directory between the
// state root and the model cache. Replacing or loosening that directory while
// moving the original cache into it preserves every stored file identity, so
// only the pinned intermediate identity can reject the substitution.
func TestPIIIntermediateDirectoryIdentity(t *testing.T) {
	target := testTarget(t)

	t.Run("nonprivate intermediate is rejected before install", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Unix mode bits are the fixture")
		}
		state := newStateDir(t)
		intermediate := filepath.Join(state, "privacy")
		if err := os.Mkdir(intermediate, 0o700); err != nil {
			t.Fatalf("case=test-mkdir-intermediate-failed")
		}
		if err := os.Chmod(intermediate, 0o755); err != nil {
			t.Fatalf("case=test-chmod-intermediate-failed")
		}
		model := testModelBytes()
		helperZip := canonicalHelperZip(t, target)
		_, srv := startFakeArtifacts(t, model, helperZip)
		_, err := NewInstaller(context.Background(), state, testManifest(srv.URL, model, helperZip, target), InstallDeps{})
		if !hasCode(err, CodeVerificationFailed) {
			t.Fatalf("case=nonprivate-intermediate-accepted want=%s", CodeVerificationFailed)
		}
	})

	t.Run("replaced intermediate keeping the cache identity is rejected", func(t *testing.T) {
		state, inst, cred, _, _ := installFixture(t)
		privacy := filepath.Join(state, "privacy")
		cache := filepath.Join(privacy, "model-cache")
		cacheInfo, err := os.Stat(cache)
		if err != nil {
			t.Fatalf("case=test-stat-cache-failed")
		}
		original := privacy + ".original"
		if err := os.Rename(privacy, original); err != nil {
			t.Fatalf("case=test-move-intermediate-failed")
		}
		if err := platform.EnsurePrivateDir(privacy); err != nil {
			t.Fatalf("case=test-create-replacement-failed")
		}
		if err := os.Rename(filepath.Join(original, "model-cache"), cache); err != nil {
			t.Fatalf("case=test-move-cache-failed")
		}
		movedInfo, err := os.Stat(cache)
		if err != nil || !os.SameFile(cacheInfo, movedInfo) {
			t.Fatal("case=test-cache-identity-not-preserved")
		}

		if got := inst.Status(); got.Installed {
			t.Fatal("case=status-claims-installed-after-intermediate-replacement")
		}
		if _, err := inst.Verify(context.Background()); !hasCode(err, CodeVerificationFailed) {
			t.Fatalf("case=verify-accepted-replaced-intermediate want=%s", CodeVerificationFailed)
		}
		if got := inst.Status(); got.Installed {
			t.Fatal("case=status-claims-installed-after-intermediate-replacement")
		}
		requireCredentialRejected(t, consumeErr(t, inst, cred))
		if err := inst.Remove(context.Background()); !hasCode(err, CodeVerificationFailed) {
			t.Fatalf("case=remove-accepted-replaced-intermediate want=%s", CodeVerificationFailed)
		}
		if _, err := os.Stat(modelPath(state)); err != nil {
			t.Fatal("case=remove-modified-cache-outside-pinned-tree")
		}
		entries, err := os.ReadDir(original)
		if err != nil {
			t.Fatalf("case=test-read-old-intermediate-failed")
		}
		if len(entries) != 0 {
			t.Fatalf("case=old-intermediate-modified entries=%d", len(entries))
		}
	})

	t.Run("nonprivate intermediate after install preserves cache but is rejected", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Unix mode bits are the fixture")
		}
		state, inst, cred, _, _ := installFixture(t)
		privacy := filepath.Join(state, "privacy")
		cacheInfo, err := os.Stat(filepath.Join(privacy, "model-cache"))
		if err != nil {
			t.Fatalf("case=test-stat-cache-failed")
		}
		if err := os.Chmod(privacy, 0o755); err != nil {
			t.Fatalf("case=test-chmod-intermediate-failed")
		}
		current, err := os.Stat(filepath.Join(privacy, "model-cache"))
		if err != nil || !os.SameFile(cacheInfo, current) {
			t.Fatal("case=test-cache-identity-not-preserved")
		}
		if _, err := inst.Verify(context.Background()); !hasCode(err, CodeVerificationFailed) {
			t.Fatalf("case=verify-accepted-nonprivate-intermediate want=%s", CodeVerificationFailed)
		}
		requireCredentialRejected(t, consumeErr(t, inst, cred))
		if err := inst.Remove(context.Background()); !hasCode(err, CodeVerificationFailed) {
			t.Fatalf("case=remove-accepted-nonprivate-intermediate want=%s", CodeVerificationFailed)
		}
		if _, err := os.Stat(modelPath(state)); err != nil {
			t.Fatal("case=remove-modified-cache-outside-pinned-tree")
		}
	})

	t.Run("symlinked intermediate is rejected", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlink creation needs privileges on Windows")
		}
		state, inst, cred, _, _ := installFixture(t)
		privacy := filepath.Join(state, "privacy")
		moved := privacy + ".real"
		if err := os.Rename(privacy, moved); err != nil {
			t.Fatalf("case=test-move-intermediate-failed")
		}
		if err := os.Symlink(moved, privacy); err != nil {
			t.Fatalf("case=test-symlink-intermediate-failed")
		}
		if _, err := inst.Verify(context.Background()); !hasCode(err, CodeVerificationFailed) {
			t.Fatalf("case=verify-accepted-symlink-intermediate want=%s", CodeVerificationFailed)
		}
		requireCredentialRejected(t, consumeErr(t, inst, cred))
		if err := inst.Remove(context.Background()); !hasCode(err, CodeVerificationFailed) {
			t.Fatalf("case=remove-accepted-symlink-intermediate want=%s", CodeVerificationFailed)
		}
		if _, err := os.Stat(filepath.Join(moved, "model-cache", modelFilename())); err != nil {
			t.Fatal("case=remove-modified-cache-behind-symlink")
		}
	})
}

func manyEntries(n int) []zipEntry {
	out := make([]zipEntry, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, zipEntry{
			Name: "extra-" + string(rune('a'+i)),
			Data: []byte("x"),
			Mode: 0o644,
		})
	}
	return out
}

// TestPIIVerifyRejectsMissingArtifacts proves verification never treats mere
// presence as trust and reports a fixed code.
func TestPIIVerifyRejectsMissingArtifacts(t *testing.T) {
	target := testTarget(t)
	model := testModelBytes()
	helperZip := canonicalHelperZip(t, target)
	_, srv := startFakeArtifacts(t, model, helperZip)
	state := newStateDir(t)
	inst := newTestInstaller(t, state, testManifest(srv.URL, model, helperZip, target), InstallDeps{})

	if _, err := inst.Verify(context.Background()); !hasCode(err, CodeNotInstalled) {
		t.Fatalf("case=verify-before-install-accepted want=%s", CodeNotInstalled)
	}
	startAndWait(t, inst)
	if err := os.Remove(exePath(state, target)); err != nil {
		t.Fatalf("case=remove-executable-failed")
	}
	if _, err := inst.Verify(context.Background()); !hasCode(err, CodeVerificationFailed) {
		t.Fatalf("case=verify-accepted-removal want=%s", CodeVerificationFailed)
	}
	if got := inst.Status(); got.Installed {
		t.Fatalf("case=status-after-removal installed=%t code=%s", got.Installed, got.ErrorCode)
	}
}

// TestPIIStartIsSingleOperation proves concurrent starts share one operation
// and cancellation is observable without publishing installed.
func TestPIIStartIsSingleOperation(t *testing.T) {
	target := testTarget(t)
	model := testModelBytes()
	helperZip := canonicalHelperZip(t, target)
	fake, srv := startFakeArtifacts(t, model, helperZip)
	fake.mu.Lock()
	fake.slowPath = "/model"
	fake.chunkDelay = 20 * time.Millisecond
	fake.chunk = 2 << 10
	fake.mu.Unlock()
	state := newStateDir(t)
	gate := lifecycle.NewGate(time.Now, nil, lifecycle.Startup{})
	var acquired, ended atomic.Int32
	entered, release := make(chan struct{}), make(chan struct{})
	var blockOnce, releaseOnce sync.Once
	var inst *Installer
	inst = newTestInstaller(t, state, testManifest(srv.URL, model, helperZip, target), InstallDeps{
		AcquireMutation: func() (func(), error) {
			lease, err := gate.Enter(lifecycle.Mutation)
			if err != nil {
				return nil, err
			}
			acquired.Add(1)
			return func() {
				if !inst.mu.TryLock() {
					t.Error("installation released its lifecycle lease under installer lock")
				} else {
					inst.mu.Unlock()
				}
				ended.Add(1)
				lease.End()
			}, nil
		},
		Write: func(file *os.File, raw []byte) (int, error) {
			blockOnce.Do(func() { close(entered); <-release })
			return file.Write(raw)
		},
	})
	defer func() {
		inst.Cancel()
		releaseOnce.Do(func() { close(release) })
		if inst.currentOp() != nil {
			waitOperation(t, inst)
		}
	}()

	first, err := inst.Start()
	if err != nil {
		t.Fatalf("case=first-start-failed")
	}
	second, err := inst.Start()
	if err != nil {
		t.Fatalf("case=second-start-failed")
	}
	if first.OperationID == "" || first.OperationID != second.OperationID {
		t.Fatalf("case=operation-id-mismatch first_empty=%t equal=%t", first.OperationID == "", first.OperationID == second.OperationID)
	}
	if second.State != ReceiptDownloading {
		t.Fatalf("case=second-state-mismatch state=%s", second.State)
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("installer did not reach the blocked artifact write")
	}
	_ = inst.Status()
	if acquired.Load() != 1 || ended.Load() != 0 || gate.Snapshot().ActiveMutations != 1 {
		t.Fatal("duplicate start/status changed the single active installation lease")
	}
	inst.Cancel()
	inst.Cancel()
	if gate.Snapshot().ActiveMutations != 1 {
		t.Fatal("cancel released the lease before the blocked artifact write ended")
	}
	releaseOnce.Do(func() { close(release) })
	waitOperation(t, inst)
	if got := inst.Status(); got.Installed || got.Downloading || got.ErrorCode != "" {
		t.Fatalf("case=status-after-cancel installed=%t downloading=%t code=%s", got.Installed, got.Downloading, got.ErrorCode)
	}
	if acquired.Load() != 1 || ended.Load() != 1 || gate.Snapshot().ActiveMutations != 0 {
		t.Fatal("canceled installation did not release exactly one lifecycle lease")
	}
	startAndWait(t, inst)
	if !inst.Status().Installed || acquired.Load() != 2 || ended.Load() != 2 || gate.Snapshot().ActiveMutations != 0 {
		t.Fatal("successful publication did not finish its installation lease")
	}
	if receipt, err := inst.Start(); err != nil || receipt.State != ReceiptInstalled || acquired.Load() != 2 || ended.Load() != 2 {
		t.Fatal("already-installed start acquired another lifecycle lease")
	}
}

// TestPIISharedDTOWireNames fixes the parent status and receipt wire names and
// confirms the installer exposes only the approved device value. The two additive
// detector-failure fields stay optional and are omitted while zero, so the
// legacy v2 status shape is exactly the same as before the opt-in existed.
func TestPIISharedDTOWireNames(t *testing.T) {
	status := privacy.ModelStatus{Device: privacy.ModelDeviceUnknown, ErrorCode: CodeUnsupported}
	raw, err := json.Marshal(status)
	if err != nil {
		t.Fatalf("case=marshal-status-failed")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("case=unmarshal-status-failed")
	}
	for _, name := range []string{
		"supported", "installed", "downloading", "loading", "running", "gpu",
		"done", "total", "size", "waiting", "load_ms", "operation_id",
		"model_id", "device", "error_code",
	} {
		if _, ok := fields[name]; !ok {
			t.Fatalf("case=status-wire-field-missing name=%s", name)
		}
	}
	if len(fields) != 15 {
		t.Fatalf("case=status-legacy-wire-field-count count=%d", len(fields))
	}
	detailed, err := json.Marshal(privacy.ModelStatus{Device: privacy.ModelDeviceUnknown, ErrorCode: CodeUnsupported, FailureCount: 2, BackoffUntilMS: 1})
	if err != nil {
		t.Fatalf("case=marshal-detailed-status-failed")
	}
	var detailFields map[string]json.RawMessage
	if err := json.Unmarshal(detailed, &detailFields); err != nil {
		t.Fatalf("case=unmarshal-detailed-status-failed")
	}
	for _, name := range []string{"failure_count", "backoff_until_ms"} {
		if _, ok := detailFields[name]; !ok {
			t.Fatalf("case=detail-wire-field-missing name=%s", name)
		}
	}
	if len(detailFields) != 17 {
		t.Fatalf("case=status-detail-wire-field-count count=%d", len(detailFields))
	}

	receiptRaw, err := json.Marshal(privacy.DownloadReceipt{OperationID: "7", State: ReceiptDownloading})
	if err != nil {
		t.Fatalf("case=marshal-receipt-failed")
	}
	var receipt map[string]json.RawMessage
	if err := json.Unmarshal(receiptRaw, &receipt); err != nil {
		t.Fatalf("case=unmarshal-receipt-failed")
	}
	if _, ok := receipt["operation_id"]; !ok {
		t.Fatal("DownloadReceipt is missing operation_id")
	}
	if _, ok := receipt["state"]; !ok {
		t.Fatal("DownloadReceipt is missing state")
	}
	if len(receipt) != 2 {
		t.Fatalf("case=receipt-wire-field-count count=%d", len(receipt))
	}

	target := testTarget(t)
	model := testModelBytes()
	helperZip := canonicalHelperZip(t, target)
	_, srv := startFakeArtifacts(t, model, helperZip)
	inst := newTestInstaller(t, newStateDir(t), testManifest(srv.URL, model, helperZip, target), InstallDeps{})
	if got := inst.Status().Device; got != privacy.ModelDeviceUnknown {
		t.Fatalf("case=device-mismatch want=%s", privacy.ModelDeviceUnknown)
	}
}
