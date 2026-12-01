package pii

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/platform"
)

// The pinned values below are written out again so the test fails if the
// production manifest, the fixture, or the reference table drifts.
const (
	testModelURL  = "https://huggingface.co/LocalAI-io/privacy-filter-GGUF/resolve/935d86882f4b5dc6e0eef05aae48ae5ba0a82a7a/privacy-filter-q8.gguf"
	testModelSize = int64(1637572192)
	testModelSHA  = "80efc1803eda7c095a79741d2008c07e2e0a57b01bac8825fbeb448fd097998c"
	testServeBase = "https://github.com/yetone/magpie/releases/download/pf-v2/"
)

var testHelperSHA = map[string]string{
	"darwin-amd64":  "4b68c9f06b14b909ec35e491ba58fcb06df500a5a0985465dd1115f9e7a5d753",
	"darwin-arm64":  "13ea258cc139dd0fc024f8eab70ee3566aa12ce6b5ab71f890b68bc8507159d3",
	"linux-amd64":   "ff0af5cd1a3d350e7c93ca45c0b5285088c9666340826e87fbb14e5dcb23f772",
	"linux-arm64":   "05970f7c5ba202e0e577cb22e0d12f009789c321583574a1ae1196d9522f7181",
	"windows-amd64": "f4993000cc09500c907d3dd7042d783fa0b9310f272bc0bdf323ba9d012556f0",
}

func TestPIIPinnedArtifacts(t *testing.T) {
	m := PinnedManifest()
	if m.Model.URL != testModelURL {
		t.Fatalf("case=model-url-mismatch")
	}
	if m.Model.Size != testModelSize {
		t.Fatalf("case=model-size-mismatch")
	}
	if m.Model.SHA256 != testModelSHA {
		t.Fatalf("case=model-sha-mismatch")
	}
	if m.Model.ID != "privacy-filter-q8" {
		t.Fatalf("case=model-id-mismatch")
	}
	if len(m.Helpers) != 5 {
		t.Fatalf("case=helper-count count=%d want=5", len(m.Helpers))
	}
	for target, want := range testHelperSHA {
		art, ok := m.Helpers[target]
		if !ok {
			t.Fatalf("case=helper-missing target=%s", target)
		}
		if art.SHA256 != want {
			t.Fatalf("case=helper-sha-mismatch target=%s", target)
		}
		if art.Target != target {
			t.Fatalf("case=helper-target-mismatch target=%s", target)
		}
		if art.ID != "pf-serve" {
			t.Fatalf("case=helper-id-mismatch target=%s", target)
		}
		if wantURL := testServeBase + "pf-serve-" + target + ".zip"; art.URL != wantURL {
			t.Fatalf("case=helper-url-mismatch target=%s", target)
		}
	}

	target := testTarget(t)
	identity := m.Identity()
	if identity.DetectorVersion != "privacy-detection/v2" {
		t.Fatalf("case=detector-version-mismatch")
	}
	if identity.ModelSHA256 != testModelSHA || identity.Target != target {
		t.Fatalf("case=identity-mismatch target=%s", target)
	}
	if identity.HelperArchiveSHA256 != testHelperSHA[target] {
		t.Fatalf("case=identity-helper-sha-mismatch target=%s", target)
	}

	t.Run("returned manifest is not shared state", func(t *testing.T) {
		first := PinnedManifest()
		first.Model.URL = "http://example.invalid/model"
		first.Helpers["darwin-arm64"] = Artifact{ID: "tampered"}
		delete(first.Helpers, "linux-amd64")
		second := PinnedManifest()
		if second.Model.URL != testModelURL || len(second.Helpers) != 5 {
			t.Fatal("PinnedManifest returned shared mutable state")
		}
		if second.Helpers["darwin-arm64"].SHA256 != testHelperSHA["darwin-arm64"] {
			t.Fatal("helper table was mutated through a returned manifest")
		}
	})

	t.Run("platform with no pinned artifact stays unsupported", func(t *testing.T) {
		var mu sync.Mutex
		requests := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			requests++
			mu.Unlock()
			http.NotFound(w, r)
		}))
		defer srv.Close()

		partial := Manifest{
			Model: Artifact{ID: "privacy-filter-q8", URL: srv.URL + "/model", SHA256: testModelSHA, Size: 8},
			Helpers: map[string]Artifact{
				"other-target": {ID: "pf-serve", URL: srv.URL + "/helper", SHA256: testModelSHA, Target: "other-target"},
			},
		}
		inst := newTestInstaller(t, newStateDir(t), partial, InstallDeps{})
		if got := inst.Status(); got.Supported || got.Installed || got.Downloading {
			t.Fatalf("case=unsupported-status supported=%t installed=%t downloading=%t", got.Supported, got.Installed, got.Downloading)
		}
		if _, err := inst.Start(); !hasCode(err, CodeUnsupported) {
			t.Fatalf("case=start-error-mismatch want=%s", CodeUnsupported)
		}
		if _, err := inst.Verify(context.Background()); !hasCode(err, CodeUnsupported) {
			t.Fatalf("case=verify-error-mismatch want=%s", CodeUnsupported)
		}
		mu.Lock()
		got := requests
		mu.Unlock()
		if got != 0 {
			t.Fatalf("case=unsupported-platform-request count=%d", got)
		}
	})
}

// testTarget is the current platform, which every fixture helper is built for.
func testTarget(t *testing.T) string {
	t.Helper()
	target := runtime.GOOS + "-" + runtime.GOARCH
	if _, ok := testHelperSHA[target]; !ok {
		t.Skipf("no pinned helper fixture for %s", target)
	}
	return target
}

// newStateDir creates an exclusive private state root the way Core does, so
// the fixture works on every platform's privacy policy.
func newStateDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "state")
	if err := platform.EnsurePrivateDir(dir); err != nil {
		t.Fatalf("case=test-state-root-failed")
	}
	return dir
}

// writePrivateFixture creates a private file the same way the installer does,
// so seeded parts satisfy the OS policy on Unix and Windows.
func writePrivateFixture(t *testing.T, path string, data []byte) {
	t.Helper()
	f, err := platform.CreatePrivateTemp(filepath.Dir(path), ".fixture-*")
	if err != nil {
		t.Fatalf("case=test-fixture-create-failed")
	}
	temp := f.Name()
	cleanup := true
	defer func() {
		if cleanup {
			f.Close()
			os.Remove(temp)
		}
	}()
	if _, err := f.Write(data); err != nil {
		t.Fatalf("case=test-fixture-write-failed")
	}
	if err := f.Sync(); err != nil {
		t.Fatalf("case=test-fixture-sync-failed")
	}
	if err := f.Close(); err != nil {
		t.Fatalf("case=test-fixture-close-failed")
	}
	if err := os.Rename(temp, path); err != nil {
		t.Fatalf("case=test-fixture-publish-failed")
	}
	cleanup = false
}

func sum256(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func testModelBytes() []byte {
	b := make([]byte, 96<<10)
	for i := range b {
		b[i] = byte(i*31 + 7)
	}
	copy(b[len(b)-8:], []byte("MODELEND"))
	return b
}

type zipEntry struct {
	Name string
	Data []byte
	Mode os.FileMode
}

func buildZip(t *testing.T, entries []zipEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		hdr := &zip.FileHeader{Name: e.Name, Method: zip.Deflate, Modified: time.Unix(0, 0).UTC()}
		mode := e.Mode
		if mode == 0 {
			mode = 0o644
		}
		hdr.SetMode(mode)
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatalf("case=test-zip-entry-create-failed")
		}
		if _, err := w.Write(e.Data); err != nil {
			t.Fatalf("case=test-zip-entry-write-failed")
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("case=test-zip-close-failed")
	}
	return buf.Bytes()
}

// buildZipBomb streams zeros so the declared expanded size crosses the bound
// without the test allocating it. It keeps the canonical license entries so the
// only rejection reason is the expansion bound, not a missing member.
func buildZipBomb(t *testing.T, target string, total int64) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	hdr := &zip.FileHeader{Name: helperExeName(target), Method: zip.Deflate, Modified: time.Unix(0, 0).UTC()}
	hdr.SetMode(0o755)
	w, err := zw.CreateHeader(hdr)
	if err != nil {
		t.Fatalf("case=test-zip-bomb-create-failed")
	}
	zero := make([]byte, 1<<20)
	for written := int64(0); written < total; {
		n := int64(len(zero))
		if total-written < n {
			n = total - written
		}
		if _, err := w.Write(zero[:n]); err != nil {
			t.Fatalf("case=test-zip-bomb-write-failed")
		}
		written += n
	}
	for _, e := range []zipEntry{
		{Name: "LICENSE-privacy-filter.cpp", Data: []byte("Apache License 2.0 (synthetic fixture notice)\n"), Mode: 0o644},
		{Name: "LICENSE-ggml", Data: []byte("MIT License (synthetic fixture notice)\n"), Mode: 0o644},
	} {
		hdr := &zip.FileHeader{Name: e.Name, Method: zip.Deflate, Modified: time.Unix(0, 0).UTC()}
		hdr.SetMode(e.Mode)
		entry, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatalf("case=test-zip-bomb-license-create-failed")
		}
		if _, err := entry.Write(e.Data); err != nil {
			t.Fatalf("case=test-zip-bomb-license-write-failed")
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("case=test-zip-bomb-close-failed")
	}
	return buf.Bytes()
}

func helperExeName(target string) string {
	if strings.HasPrefix(target, "windows-") {
		return "pf-serve.exe"
	}
	return "pf-serve"
}

func fixtureVulkanName(target string) string {
	switch target {
	case "linux-amd64":
		return "pf-serve-vulkan"
	case "windows-amd64":
		return "pf-serve-vulkan.exe"
	}
	return ""
}

func canonicalHelperEntries(target string) []zipEntry {
	entries := []zipEntry{
		{Name: helperExeName(target), Data: []byte("#!/bin/sh\n# synthetic pf-serve fixture\n"), Mode: 0o755},
		{Name: "LICENSE-privacy-filter.cpp", Data: []byte("Apache License 2.0 (synthetic fixture notice)\n"), Mode: 0o644},
		{Name: "LICENSE-ggml", Data: []byte("MIT License (synthetic fixture notice)\n"), Mode: 0o644},
	}
	if v := fixtureVulkanName(target); v != "" {
		entries = append(entries, zipEntry{Name: v, Data: []byte("#!/bin/sh\n# synthetic pf-serve-vulkan fixture\n"), Mode: 0o755})
	}
	return entries
}

func canonicalHelperZip(t *testing.T, target string) []byte {
	t.Helper()
	return buildZip(t, canonicalHelperEntries(target))
}

func testManifest(baseURL string, model, helperZip []byte, target string) Manifest {
	return Manifest{
		Model: Artifact{
			ID:     "privacy-filter-q8",
			URL:    baseURL + "/model",
			SHA256: sum256(model),
			Size:   int64(len(model)),
		},
		Helpers: map[string]Artifact{
			target: {
				ID:     "pf-serve",
				URL:    baseURL + "/helper",
				SHA256: sum256(helperZip),
				Target: target,
			},
		},
	}
}

type recordedRequest struct {
	Path   string
	Header http.Header
	Range  string
	URL    string
}

// fakeArtifacts serves synthetic model/helper bytes with configurable Range
// behavior and records every request it receives.
type fakeArtifacts struct {
	mu          sync.Mutex
	bodies      map[string][]byte
	redirects   map[string]string
	ignoreRange bool
	badRange    bool
	status      int
	slowPath    string
	chunkDelay  time.Duration
	chunk       int
	headerDelay time.Duration
	requests    []recordedRequest
}

func (f *fakeArtifacts) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.requests = append(f.requests, recordedRequest{
		Path: r.URL.Path, Header: r.Header.Clone(), Range: r.Header.Get("Range"), URL: r.URL.String(),
	})
	body, ok := f.bodies[r.URL.Path]
	target, redirect := f.redirects[r.URL.Path]
	ignoreRange, badRange, status := f.ignoreRange, f.badRange, f.status
	slow, delay, chunk := f.slowPath == r.URL.Path, f.chunkDelay, f.chunk
	headerDelay := f.headerDelay
	f.mu.Unlock()
	if redirect && target != "" {
		http.Redirect(w, r, target, http.StatusFound)
		return
	}
	if headerDelay > 0 {
		select {
		case <-r.Context().Done():
			return
		case <-time.After(headerDelay):
		}
	}
	if !ok {
		http.NotFound(w, r)
		return
	}
	if status != 0 {
		w.WriteHeader(status)
		return
	}
	if rangeHeader := r.Header.Get("Range"); rangeHeader != "" && !ignoreRange {
		start, err := parseRangeStart(rangeHeader)
		if err != nil {
			http.Error(w, "bad range", http.StatusBadRequest)
			return
		}
		if start >= len(body) {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", len(body)))
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		reported := start
		if badRange {
			reported = start + 1
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", reported, len(body)-1, len(body)))
		w.Header().Set("Content-Length", strconv.Itoa(len(body)-start))
		w.WriteHeader(http.StatusPartialContent)
		f.writeBody(w, r, body[start:], slow, delay, chunk)
		return
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	f.writeBody(w, r, body, slow, delay, chunk)
}

func (f *fakeArtifacts) writeBody(w http.ResponseWriter, r *http.Request, body []byte, slow bool, delay time.Duration, chunk int) {
	flusher, _ := w.(http.Flusher)
	if !slow || delay <= 0 {
		_, _ = w.Write(body)
		return
	}
	if chunk <= 0 {
		chunk = 4 << 10
	}
	for off := 0; off < len(body); off += chunk {
		end := off + chunk
		if end > len(body) {
			end = len(body)
		}
		if _, err := w.Write(body[off:end]); err != nil {
			return
		}
		if flusher != nil {
			flusher.Flush()
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(delay):
		}
	}
}

func parseRangeStart(h string) (int, error) {
	const prefix = "bytes="
	if !strings.HasPrefix(h, prefix) || !strings.HasSuffix(h, "-") {
		return 0, fmt.Errorf("unsupported range header")
	}
	start, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(h, prefix), "-"))
	if err != nil || start < 0 {
		return 0, fmt.Errorf("unsupported range header")
	}
	return start, nil
}

func (f *fakeArtifacts) recorded() []recordedRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]recordedRequest, len(f.requests))
	copy(out, f.requests)
	return out
}

func startFakeArtifacts(t *testing.T, model, helperZip []byte) (*fakeArtifacts, *httptest.Server) {
	t.Helper()
	f := &fakeArtifacts{bodies: map[string][]byte{"/model": model, "/helper": helperZip}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, srv
}

// startTLSFakeArtifacts is the HTTPS variant used only by the redirect tests:
// the pinned endpoints deliver bytes after an HTTPS redirect, so the fixture
// must speak TLS and expose a client that trusts its ephemeral certificate.
func startTLSFakeArtifacts(t *testing.T, model, helperZip []byte) (*fakeArtifacts, *httptest.Server) {
	t.Helper()
	f := &fakeArtifacts{bodies: map[string][]byte{"/model": model, "/helper": helperZip}}
	srv := httptest.NewTLSServer(f)
	t.Cleanup(srv.Close)
	return f, srv
}

func newTestInstaller(t *testing.T, state string, m Manifest, deps InstallDeps) *Installer {
	t.Helper()
	inst, err := NewInstaller(context.Background(), state, m, deps)
	if err != nil {
		t.Fatalf("case=new-installer-failed")
	}
	return inst
}

// waitOperation joins the operation the installer published and returns after
// its goroutine has finished.
func waitOperation(t *testing.T, inst *Installer) {
	t.Helper()
	op := inst.currentOp()
	if op == nil {
		t.Fatal("no install operation was started")
	}
	select {
	case <-op.done:
	case <-time.After(60 * time.Second):
		t.Fatal("install operation did not finish")
	}
}

// startAndWait starts the operation and joins it. It deliberately does not
// assert success: failure-path tests use it too and inspect Status themselves.
func startAndWait(t *testing.T, inst *Installer) {
	t.Helper()
	receipt, err := inst.Start()
	if err != nil {
		t.Fatalf("case=start-failed")
	}
	if receipt.State != ReceiptDownloading && receipt.State != ReceiptInstalled {
		t.Fatalf("case=start-state-mismatch state=%s", receipt.State)
	}
	if receipt.State == ReceiptDownloading {
		waitOperation(t, inst)
	}
}

func hasCode(err error, code string) bool {
	if err == nil {
		return false
	}
	var e *Error
	if !errors.As(err, &e) || e == nil {
		return false
	}
	return e.Code == code
}

func cacheDir(state string) string {
	return filepath.Join(state, "privacy", "model-cache")
}

func modelPath(state string) string {
	return filepath.Join(cacheDir(state), "privacy-filter-q8.gguf")
}

func modelPartPath(state string) string {
	return modelPath(state) + ".part"
}

func helperDir(state, target string) string {
	return filepath.Join(cacheDir(state), "pf-serve-"+target)
}

func helperArchivePath(state, target string) string {
	return filepath.Join(cacheDir(state), "pf-serve-"+target+".zip")
}

func exePath(state, target string) string {
	return filepath.Join(helperDir(state, target), helperExeName(target))
}

func fileMode(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("case=test-stat-failed name_len=%d", len(filepath.Base(path)))
	}
	return info.Mode().Perm()
}
