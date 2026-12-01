package pii

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sluice/internal/platform"
)

// guardFixture is one synthetic guard asset set served over loopback HTTP. Its
// file bytes and digests are real; only their size and content are synthetic.
type guardFixture struct {
	state    string
	manifest guardManifest
	server   *fakeArtifacts
	dir      string
	bodies   map[string][]byte
}

func newGuardFixture(t *testing.T) *guardFixture {
	t.Helper()
	bodies := map[string][]byte{
		"int8/model_int8.onnx":      []byte("synthetic guard onnx bytes, 32 byt."),
		"int8/model_int8.onnx_data": []byte(strings.Repeat("guard sidecar data ", 4)),
		"int8/tokenizer.json":       []byte(`{"synthetic":"tokenizer probe"}`),
	}
	server := &fakeArtifacts{bodies: map[string][]byte{}}
	for rel, body := range bodies {
		server.bodies["/"+rel] = body
	}
	srv := httptest.NewServer(server)
	t.Cleanup(srv.Close)
	state := newStateDir(t)
	manifest := syntheticGuardManifest(srv.URL, bodies)
	return &guardFixture{
		state:    state,
		manifest: manifest,
		server:   server,
		dir:      guardDirectory(state),
		bodies:   bodies,
	}
}

// syntheticGuardManifest builds the production structure over synthetic bytes.
// The file order is the pinned order; sizes and digests are the fixture's own.
func syntheticGuardManifest(baseURL string, bodies map[string][]byte) guardManifest {
	rel := []string{"int8/model_int8.onnx", "int8/model_int8.onnx_data", "int8/tokenizer.json"}
	m := guardManifest{Version: guardVersion, BaseURL: baseURL}
	for _, path := range rel {
		body := bodies[path]
		sum := sha256.Sum256(body)
		m.Files = append(m.Files, guardAsset{
			Name:    filepath.Base(path),
			RelPath: path,
			Size:    int64(len(body)),
			SHA:     hex.EncodeToString(sum[:]),
		})
	}
	return m
}

func newGuardTestInstaller(t *testing.T, f *guardFixture, deps InstallDeps) *guardInstaller {
	t.Helper()
	g, err := newGuardInstaller(context.Background(), f.state, f.manifest, deps)
	if err != nil {
		t.Fatalf("case=guard-installer-failed code=%s", errorCode(err))
	}
	return g
}

func waitGuardOperation(t *testing.T, g *guardInstaller) {
	t.Helper()
	g.mu.Lock()
	op := g.op
	g.mu.Unlock()
	if op == nil {
		t.Fatal("no guard install operation was started")
	}
	select {
	case <-op.done:
	case <-time.After(60 * time.Second):
		t.Fatal("guard install did not finish")
	}
}

func startGuardAndWait(t *testing.T, g *guardInstaller) {
	t.Helper()
	receipt, err := g.Start()
	if err != nil {
		t.Fatalf("case=guard-start-failed code=%s", errorCode(err))
	}
	if receipt.State != ReceiptDownloading && receipt.State != ReceiptInstalled {
		t.Fatalf("case=guard-start-state state=%s", receipt.State)
	}
	if receipt.State == ReceiptDownloading {
		waitGuardOperation(t, g)
	}
}

func TestPinnedGuardManifest(t *testing.T) {
	m := pinnedGuardManifest()
	if m.Version != guardVersion || !strings.HasPrefix(m.BaseURL, "https://huggingface.co/QuantumNous/astrlink-guard/resolve/") {
		t.Fatalf("case=guard-manifest-identity version=%s base_len=%d", m.Version, len(m.BaseURL))
	}
	want := []struct {
		name, rel string
		size      int64
		sha       string
	}{
		{"model_int8.onnx", "int8/model_int8.onnx", 330781, "0a070d3113615e33ba3b84d6bd486f663a377c04c4b056e7381732179f51832a"},
		{"model_int8.onnx_data", "int8/model_int8.onnx_data", 37124608, "0ba34216ceead01e0ae2dfd8e46d52b67e7aee80b04f722d9b758613a91c0067"},
		{"tokenizer.json", "int8/tokenizer.json", 1502881, "0cf3b235ef125658015a6c8026a5fe6f28088bf825101a990ec18a10200feef4"},
	}
	if len(m.Files) != len(want) {
		t.Fatalf("case=guard-manifest-file-count got=%d want=%d", len(m.Files), len(want))
	}
	for i, file := range want {
		got := m.Files[i]
		if got.Name != file.name || got.RelPath != file.rel || got.Size != file.size || got.SHA != file.sha {
			t.Fatalf("case=guard-manifest-file index=%d name=%s rel=%s size=%d", i, got.Name, got.RelPath, got.Size)
		}
	}
	if m.Size() != 330781+37124608+1502881 {
		t.Fatalf("case=guard-manifest-size got=%d", m.Size())
	}
	// The base and relative path join with exactly one slash.
	if want := guardBaseURL + m.Files[0].RelPath; m.URL(m.Files[0]) != want {
		t.Fatalf("case=guard-manifest-url len=%d", len(m.URL(m.Files[0])))
	}
	slashless := m
	slashless.BaseURL = strings.TrimSuffix(m.BaseURL, "/")
	if got, want := slashless.URL(slashless.Files[0]), m.URL(m.Files[0]); got != want {
		t.Fatalf("case=guard-manifest-url-join got_len=%d want_len=%d", len(got), len(want))
	}
	identity := m.Identity()
	if identity.ModelSHA256 != m.Digest() || identity.HelperArchiveSHA256 != "" ||
		identity.DetectorVersion != guardVersion || identity.Target != runtimeTarget() {
		t.Fatalf("case=guard-manifest-projection sha_len=%d detector=%s target=%s", len(identity.ModelSHA256), identity.DetectorVersion, identity.Target)
	}
}

func TestGuardManifestDigestIsOrderedAndComplete(t *testing.T) {
	m := syntheticGuardManifest("https://example.invalid/", map[string][]byte{
		"int8/model_int8.onnx":      []byte("onnx"),
		"int8/model_int8.onnx_data": []byte("sidecar"),
		"int8/tokenizer.json":       []byte("tokenizer"),
	})
	first := m.Digest()
	if first == "" || len(first) != 64 {
		t.Fatalf("case=guard-digest-shape len=%d", len(first))
	}
	if m.Digest() != first {
		t.Fatal("case=guard-digest-unstable")
	}
	// Any file byte change must change the manifest digest.
	m.Files[1].SHA = strings.Repeat("0", 64)
	if m.Digest() == first {
		t.Fatal("case=guard-digest-ignores-file")
	}
	// A different version is a different detector.
	m.Version = "astrlink-guard/v2"
	m.Files[1].SHA = strings.Repeat("a", 64)
	m2 := m
	m2.Version = "astrlink-guard/v1"
	if m.Digest() == m2.Digest() {
		t.Fatal("case=guard-digest-ignores-version")
	}
}

func TestGuardInstallRoundtrip(t *testing.T) {
	f := newGuardFixture(t)
	g := newGuardTestInstaller(t, f, InstallDeps{})
	startGuardAndWait(t, g)

	status := g.Status()
	if !status.Supported || !status.Installed || status.ModelID != guardModelID {
		t.Fatalf("case=guard-installed supported=%t installed=%t model=%s", status.Supported, status.Installed, status.ModelID)
	}
	if status.Size != f.manifest.Size() || status.Done != f.manifest.Size() || status.Total != f.manifest.Size() {
		t.Fatalf("case=guard-installed-size size=%d done=%d total=%d", status.Size, status.Done, status.Total)
	}
	for _, asset := range f.manifest.Files {
		path := guardAssetPath(f.dir, asset)
		info, err := privateFileIdentity(path, false)
		if err != nil || info.Size() != asset.Size {
			t.Fatalf("case=guard-asset-missing name=%s", asset.Name)
		}
		if _, err := os.Lstat(guardPartPath(f.dir, asset)); !os.IsNotExist(err) {
			t.Fatalf("case=guard-part-left name=%s", asset.Name)
		}
	}

	credential, err := g.Verify(context.Background())
	if err != nil {
		t.Fatalf("case=guard-verify-failed code=%s", errorCode(err))
	}
	raw, err := g.consume(context.Background(), credential)
	if err != nil {
		t.Fatalf("case=guard-consume-failed code=%s", errorCode(err))
	}
	for i, asset := range f.manifest.Files {
		if string(raw[i]) != string(f.bodies[asset.RelPath]) {
			t.Fatalf("case=guard-consume-bytes index=%d", i)
		}
	}
	// A credential is single use.
	if _, err := g.consume(context.Background(), credential); !hasCode(err, CodeCredentialInvalid) {
		t.Fatalf("case=guard-credential-reused code=%s", errorCode(err))
	}
}

func TestGuardPublishFencesCredentialsBeforeUnlock(t *testing.T) {
	f := newGuardFixture(t)
	g := newGuardTestInstaller(t, f, InstallDeps{})
	startGuardAndWait(t, g)
	ctx := context.Background()
	old, err := g.Verify(ctx)
	if err != nil {
		t.Fatalf("case=guard-verify-old code=%s", errorCode(err))
	}
	for _, asset := range f.manifest.Files {
		writePrivateFixture(t, guardPartPath(g.dir, asset), f.bodies[asset.RelPath])
	}
	// Observe the exact boundary a concurrent verifier sees: the replacement
	// files are published, but the operation's run epilogue has not executed.
	op := &guardOperation{running: true}
	g.op = op
	if err := g.publish(ctx, op); err != nil {
		t.Fatalf("case=guard-publish-replacements code=%s", errorCode(err))
	}
	fresh, err := g.Verify(ctx)
	if err != nil {
		t.Fatalf("case=guard-verify-published code=%s", errorCode(err))
	}
	if _, err := g.consume(ctx, old); !hasCode(err, CodeCredentialInvalid) {
		t.Fatalf("case=guard-published-old-credential code=%s", errorCode(err))
	}
	if _, err := g.consume(ctx, fresh); err != nil {
		t.Fatalf("case=guard-published-fresh-credential code=%s", errorCode(err))
	}
}

func TestGuardInstallResumesVerifiedPart(t *testing.T) {
	f := newGuardFixture(t)
	g := newGuardTestInstaller(t, f, InstallDeps{})
	first := f.manifest.Files[0]
	part := guardPartPath(f.dir, first)
	half := f.bodies[first.RelPath][:len(f.bodies[first.RelPath])/2]
	if err := ensureGuardDir(f.dir); err != nil {
		t.Fatalf("case=guard-dir-failed")
	}
	writePrivateFixture(t, part, half)

	startGuardAndWait(t, g)
	status := g.Status()
	if !status.Installed {
		t.Fatalf("case=guard-resume-not-installed installed=%t code=%s", status.Installed, status.ErrorCode)
	}
	recorded := f.server.recorded()
	resumed := false
	for _, req := range recorded {
		if req.Path == "/"+first.RelPath && req.Range != "" && strings.HasPrefix(req.Range, "bytes=") {
			resumed = true
		}
	}
	if !resumed {
		t.Fatalf("case=guard-resume-no-range requests=%d", len(recorded))
	}
}

func TestGuardInstallRefusesWrongBytes(t *testing.T) {
	f := newGuardFixture(t)
	f.server.mu.Lock()
	f.server.bodies["/"+f.manifest.Files[0].RelPath] = []byte(strings.Repeat("x", int(f.manifest.Files[0].Size)))
	f.server.mu.Unlock()
	g := newGuardTestInstaller(t, f, InstallDeps{})
	startGuardAndWait(t, g)
	status := g.Status()
	if status.Installed || status.ErrorCode != CodeDownloadCorrupt {
		t.Fatalf("case=guard-wrong-bytes installed=%t code=%s", status.Installed, status.ErrorCode)
	}
	for _, asset := range f.manifest.Files {
		if _, err := os.Lstat(guardAssetPath(f.dir, asset)); !os.IsNotExist(err) {
			t.Fatalf("case=guard-wrong-bytes-published name=%s", asset.Name)
		}
	}
}

func TestGuardInstallCancelKeepsPart(t *testing.T) {
	f := newGuardFixture(t)
	f.server.slowPath = "/" + f.manifest.Files[0].RelPath
	f.server.chunkDelay = 5 * time.Millisecond
	f.server.chunk = 4
	g := newGuardTestInstaller(t, f, InstallDeps{})
	receipt, err := g.Start()
	if err != nil || receipt.State != ReceiptDownloading {
		t.Fatalf("case=guard-cancel-start state=%s op_len=%d", receipt.State, len(receipt.OperationID))
	}
	part := guardPartPath(f.dir, f.manifest.Files[0])
	deadline := time.Now().Add(5 * time.Second)
	for {
		if info, err := os.Lstat(part); err == nil && info.Size() > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("case=guard-cancel-no-part")
		}
		time.Sleep(2 * time.Millisecond)
	}
	g.Cancel()
	waitGuardOperation(t, g)
	status := g.Status()
	if status.Installed || status.Downloading {
		t.Fatalf("case=guard-cancel-status installed=%t downloading=%t", status.Installed, status.Downloading)
	}
	if status.ErrorCode != "" {
		t.Fatalf("case=guard-cancel-reported-error code=%s", status.ErrorCode)
	}
	info, err := os.Lstat(part)
	if err != nil || info.Size() == 0 || info.Size() > f.manifest.Files[0].Size {
		t.Fatalf("case=guard-cancel-part-lost")
	}
	// Resuming from the retained part completes the install.
	f.server.mu.Lock()
	f.server.slowPath = ""
	f.server.mu.Unlock()
	startGuardAndWait(t, g)
	if !g.Status().Installed {
		t.Fatal("case=guard-cancel-resume-not-installed")
	}
}

// A part whose bytes are not durable must never be published by name: the
// rename could survive a crash while the contents did not. Both the part just
// written by this run and a part completed by an earlier run are flushed before
// publish, and a failed flush is a fixed disk failure with nothing published.
func TestGuardInstallSyncFailurePublishesNothing(t *testing.T) {
	for _, tc := range []struct {
		name   string
		resume bool
	}{
		{name: "fresh download", resume: false},
		{name: "complete resumed part", resume: true},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			f := newGuardFixture(t)
			g := newGuardTestInstaller(t, f, InstallDeps{
				Sync: func(*os.File) error { return errDiskFull },
			})
			first := f.manifest.Files[0]
			part := guardPartPath(f.dir, first)
			if tc.resume {
				writePrivateFixture(t, part, f.bodies[first.RelPath])
			}
			startGuardAndWait(t, g)
			status := g.Status()
			if status.Installed || status.ErrorCode != CodeDiskFull {
				t.Fatalf("case=guard-sync-failure installed=%t code=%s", status.Installed, status.ErrorCode)
			}
			for _, asset := range f.manifest.Files {
				if _, err := os.Lstat(guardAssetPath(f.dir, asset)); !os.IsNotExist(err) {
					t.Fatalf("case=guard-sync-failure-published name=%s", asset.Name)
				}
			}
			if tc.resume {
				// The verified part stays for a later attempt that can flush it.
				if info, err := privateFileIdentity(part, false); err != nil || info.Size() != first.Size {
					t.Fatalf("case=guard-sync-failure-part-lost name=%s", first.Name)
				}
			}
		})
	}
}

func TestGuardInstallerRemoveFencesCredentials(t *testing.T) {
	f := newGuardFixture(t)
	g := newGuardTestInstaller(t, f, InstallDeps{})
	startGuardAndWait(t, g)
	credential, err := g.Verify(context.Background())
	if err != nil {
		t.Fatalf("case=guard-verify-failed code=%s", errorCode(err))
	}
	if err := g.Remove(context.Background()); err != nil {
		t.Fatalf("case=guard-remove-failed code=%s", errorCode(err))
	}
	if g.Status().Installed {
		t.Fatal("case=guard-remove-still-installed")
	}
	for _, asset := range f.manifest.Files {
		if _, err := os.Lstat(guardAssetPath(f.dir, asset)); !os.IsNotExist(err) {
			t.Fatalf("case=guard-remove-left name=%s", asset.Name)
		}
	}
	if _, err := g.consume(context.Background(), credential); !hasCode(err, CodeCredentialInvalid) {
		t.Fatalf("case=guard-remove-credential code=%s", errorCode(err))
	}
}

func ensureGuardDir(dir string) error { return platform.EnsurePrivateDir(dir) }
