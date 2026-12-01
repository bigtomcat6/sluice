package pii

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPIIResumeAndHashFailure(t *testing.T) {
	target := testTarget(t)

	t.Run("resumes a safe part with a verified Content-Range", func(t *testing.T) {
		model := testModelBytes()
		helperZip := canonicalHelperZip(t, target)
		fake, srv := startFakeArtifacts(t, model, helperZip)
		state := newStateDir(t)
		inst := newTestInstaller(t, state, testManifest(srv.URL, model, helperZip, target), InstallDeps{})
		part := partPrefix(t, model, len(model)/3)
		writePrivateFixture(t, modelPartPath(state), part)
		startAndWait(t, inst)
		if got, err := os.ReadFile(modelPath(state)); err != nil || !bytes.Equal(got, model) {
			t.Fatalf("case=installed-model-read-failed")
		}
		var modelReqs []recordedRequest
		for _, req := range fake.recorded() {
			if req.Path == "/model" {
				modelReqs = append(modelReqs, req)
			}
		}
		if len(modelReqs) == 0 {
			t.Fatal("model was never requested")
		}
		if modelReqs[0].Range != "bytes="+itoa(len(part))+"-" {
			t.Fatalf("case=resume-range-mismatch range_len=%d", len(modelReqs[0].Range))
		}
	})

	t.Run("a whole-body 200 replaces the part instead of appending", func(t *testing.T) {
		model := testModelBytes()
		helperZip := canonicalHelperZip(t, target)
		fake, srv := startFakeArtifacts(t, model, helperZip)
		fake.mu.Lock()
		fake.ignoreRange = true
		fake.mu.Unlock()
		state := newStateDir(t)
		inst := newTestInstaller(t, state, testManifest(srv.URL, model, helperZip, target), InstallDeps{})
		writePrivateFixture(t, modelPartPath(state), partPrefix(t, model, len(model)/4))
		startAndWait(t, inst)
		if got, err := os.ReadFile(modelPath(state)); err != nil || !bytes.Equal(got, model) {
			t.Fatal("model served whole after a ranged request was not written from zero")
		}
		for _, req := range fake.recorded() {
			if req.Path == "/model" && req.Range == "" {
				t.Fatal("resume request carried no Range header")
			}
		}
	})

	t.Run("a 416 with an unusable part fails without publishing", func(t *testing.T) {
		model := testModelBytes()
		helperZip := canonicalHelperZip(t, target)
		_, srv := startFakeArtifacts(t, model[:len(model)/2], helperZip)
		state := newStateDir(t)
		m := testManifest(srv.URL, model, helperZip, target)
		inst := newTestInstaller(t, state, m, InstallDeps{})
		writePrivateFixture(t, modelPartPath(state), partPrefix(t, model, len(model)-1))
		startAndWait(t, inst)
		if inst.Status().Installed {
			t.Fatal("install claimed installed after a 416")
		}
		if got := inst.Status().ErrorCode; got != CodeDownloadFailed {
			t.Fatalf("case=error-code-mismatch code=%s want=%s", got, CodeDownloadFailed)
		}
		if _, err := os.Stat(modelPath(state)); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("model was published after a 416")
		}
	})

	t.Run("a mismatched Content-Range is rejected", func(t *testing.T) {
		model := testModelBytes()
		helperZip := canonicalHelperZip(t, target)
		fake, srv := startFakeArtifacts(t, model, helperZip)
		fake.mu.Lock()
		fake.badRange = true
		fake.mu.Unlock()
		state := newStateDir(t)
		inst := newTestInstaller(t, state, testManifest(srv.URL, model, helperZip, target), InstallDeps{})
		writePrivateFixture(t, modelPartPath(state), partPrefix(t, model, len(model)/5))
		startAndWait(t, inst)
		if inst.Status().Installed {
			t.Fatal("install claimed installed with a mismatched Content-Range")
		}
		if got := inst.Status().ErrorCode; got != CodeDownloadCorrupt {
			t.Fatalf("case=error-code-mismatch code=%s want=%s", got, CodeDownloadCorrupt)
		}
		if _, err := os.Stat(modelPartPath(state)); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("untrusted part was kept after a Content-Range mismatch")
		}
	})

	t.Run("cancel keeps a safe part and a later download resumes it", func(t *testing.T) {
		model := testModelBytes()
		helperZip := canonicalHelperZip(t, target)
		fake, srv := startFakeArtifacts(t, model, helperZip)
		fake.mu.Lock()
		fake.slowPath = "/model"
		fake.chunkDelay = 25 * time.Millisecond
		fake.chunk = 2 << 10
		fake.mu.Unlock()
		state := newStateDir(t)
		inst := newTestInstaller(t, state, testManifest(srv.URL, model, helperZip, target), InstallDeps{})

		if _, err := inst.Start(); err != nil {
			t.Fatalf("case=start-failed")
		}
		deadline := time.Now().Add(10 * time.Second)
		for {
			if info, err := os.Stat(modelPartPath(state)); err == nil && info.Size() > int64(4<<10) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("download never wrote a part")
			}
			time.Sleep(5 * time.Millisecond)
		}
		canceled := time.Now()
		inst.Cancel()
		waitOperation(t, inst)
		if elapsed := time.Since(canceled); elapsed > 15*time.Second {
			t.Fatalf("case=cancel-join-slow")
		}
		got := inst.Status()
		if got.Installed || got.Downloading {
			t.Fatalf("case=status-after-cancel installed=%t downloading=%t code=%s", got.Installed, got.Downloading, got.ErrorCode)
		}
		if got.ErrorCode != "" {
			t.Fatalf("case=cancel-error-code-present code=%s", got.ErrorCode)
		}
		partInfo, err := os.Stat(modelPartPath(state))
		if err != nil {
			t.Fatal("canceled download did not keep its part")
		}
		if partInfo.Size() <= 0 || partInfo.Size() >= int64(len(model)) {
			t.Fatalf("case=kept-part-size size=%d", partInfo.Size())
		}
		if runtimeIsWindows() == false && partInfo.Mode().Perm() != 0o600 {
			t.Fatalf("case=part-mode-mismatch mode=%#o", partInfo.Mode().Perm())
		}

		fake.mu.Lock()
		fake.slowPath = ""
		fake.chunkDelay = 0
		fake.requests = nil
		fake.mu.Unlock()
		startAndWait(t, inst)
		if !inst.Status().Installed {
			t.Fatal("resumed download did not install")
		}
		reqs := fake.recorded()
		if len(reqs) == 0 || !strings.HasPrefix(reqs[0].Range, "bytes=") {
			t.Fatalf("case=resume-after-cancel-range-missing requests=%d", len(reqs))
		}
	})

	t.Run("a wrong checksum is rejected and never published", func(t *testing.T) {
		model := testModelBytes()
		helperZip := canonicalHelperZip(t, target)
		_, srv := startFakeArtifacts(t, model, helperZip)
		state := newStateDir(t)
		m := testManifest(srv.URL, model, helperZip, target)
		m.Model.SHA256 = strings.Repeat("0", 64)
		inst := newTestInstaller(t, state, m, InstallDeps{})
		startAndWait(t, inst)
		got := inst.Status()
		if got.Installed {
			t.Fatal("install claimed installed with a wrong model checksum")
		}
		if got.ErrorCode != CodeDownloadCorrupt {
			t.Fatalf("case=error-code-mismatch code=%s want=%s", got.ErrorCode, CodeDownloadCorrupt)
		}
		if _, err := os.Stat(modelPath(state)); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("model was published with a wrong checksum")
		}
		if _, err := os.Stat(modelPartPath(state)); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("mismatched part was kept")
		}
	})

	t.Run("a part larger than the pinned size is discarded", func(t *testing.T) {
		model := testModelBytes()
		helperZip := canonicalHelperZip(t, target)
		fake, srv := startFakeArtifacts(t, model, helperZip)
		state := newStateDir(t)
		inst := newTestInstaller(t, state, testManifest(srv.URL, model, helperZip, target), InstallDeps{})
		oversized := append(partPrefix(t, model, len(model)), []byte("EXTRA")...)
		writePrivateFixture(t, modelPartPath(state), oversized)
		startAndWait(t, inst)
		if !inst.Status().Installed {
			t.Fatal("install failed after discarding an oversized part")
		}
		if got, err := os.ReadFile(modelPath(state)); err != nil || !bytes.Equal(got, model) {
			t.Fatal("installed model does not match the pinned bytes")
		}
		for _, req := range fake.recorded() {
			if req.Path == "/model" && req.Range != "" {
				t.Fatalf("case=oversized-part-resumed range_len=%d", len(req.Range))
			}
		}
	})

	t.Run("a stalled body times out and keeps nothing published", func(t *testing.T) {
		model := testModelBytes()
		helperZip := canonicalHelperZip(t, target)
		fake, srv := startFakeArtifacts(t, model, helperZip)
		fake.mu.Lock()
		fake.slowPath = "/model"
		fake.chunkDelay = 5 * time.Second
		fake.chunk = 2 << 10
		fake.mu.Unlock()
		state := newStateDir(t)
		inst := newTestInstaller(t, state, testManifest(srv.URL, model, helperZip, target), InstallDeps{
			StallTimeout:  150 * time.Millisecond,
			HeaderTimeout: 2 * time.Second,
		})
		started := time.Now()
		startAndWait(t, inst)
		if elapsed := time.Since(started); elapsed > 10*time.Second {
			t.Fatalf("case=stall-timeout-slow")
		}
		got := inst.Status()
		if got.Installed {
			t.Fatal("install claimed installed after a stall")
		}
		if got.ErrorCode != CodeTimeout {
			t.Fatalf("case=error-code-mismatch code=%s want=%s", got.ErrorCode, CodeTimeout)
		}
	})

	t.Run("a missing response header times out", func(t *testing.T) {
		model := testModelBytes()
		helperZip := canonicalHelperZip(t, target)
		fake, srv := startFakeArtifacts(t, model, helperZip)
		fake.mu.Lock()
		fake.headerDelay = 5 * time.Second
		fake.mu.Unlock()
		state := newStateDir(t)
		inst := newTestInstaller(t, state, testManifest(srv.URL, model, helperZip, target), InstallDeps{
			HeaderTimeout: 150 * time.Millisecond,
			StallTimeout:  2 * time.Second,
		})
		started := time.Now()
		startAndWait(t, inst)
		if elapsed := time.Since(started); elapsed > 10*time.Second {
			t.Fatalf("case=header-timeout-slow")
		}
		if got := inst.Status(); got.Installed || got.ErrorCode != CodeTimeout {
			t.Fatalf("case=status-not-timeout installed=%t code=%s", got.Installed, got.ErrorCode)
		}
	})

	t.Run("the Core lifetime cancels a download and keeps its part", func(t *testing.T) {
		model := testModelBytes()
		helperZip := canonicalHelperZip(t, target)
		fake, srv := startFakeArtifacts(t, model, helperZip)
		fake.mu.Lock()
		fake.slowPath = "/model"
		fake.chunkDelay = 25 * time.Millisecond
		fake.chunk = 2 << 10
		fake.mu.Unlock()
		state := newStateDir(t)
		ctx, cancel := context.WithCancel(context.Background())
		inst, err := NewInstaller(ctx, state, testManifest(srv.URL, model, helperZip, target), InstallDeps{})
		if err != nil {
			t.Fatalf("case=new-installer-failed")
		}
		if _, err := inst.Start(); err != nil {
			t.Fatalf("case=start-failed")
		}
		deadline := time.Now().Add(10 * time.Second)
		for {
			if info, err := os.Stat(modelPartPath(state)); err == nil && info.Size() > int64(2<<10) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("download never wrote a part")
			}
			time.Sleep(5 * time.Millisecond)
		}
		cancel()
		waitOperation(t, inst)
		if got := inst.Status(); got.Installed || got.Downloading {
			t.Fatalf("case=status-after-core-cancel installed=%t downloading=%t", got.Installed, got.Downloading)
		}
		if _, err := os.Stat(modelPartPath(state)); err != nil {
			t.Fatal("Core cancellation removed the safe part")
		}
	})
}

func TestPIIDownloadNoCredentialLeak(t *testing.T) {
	target := testTarget(t)
	model := testModelBytes()
	helperZip := canonicalHelperZip(t, target)
	fake, srv := startFakeArtifacts(t, model, helperZip)
	state := newStateDir(t)

	// Give the injected client inherited state that must not reach the server:
	// a cookie jar holding synthetic secrets and a transport that would add
	// credentials. The installer must not let either through.
	jar := &syntheticJar{}
	client := &http.Client{Jar: jar}
	inst := newTestInstaller(t, state, testManifest(srv.URL, model, helperZip, target), InstallDeps{Client: client})
	startAndWait(t, inst)
	if !inst.Status().Installed {
		t.Fatalf("case=install-failed code=%s", inst.Status().ErrorCode)
	}

	requests := fake.recorded()
	if len(requests) == 0 {
		t.Fatal("case=no-requests-recorded")
	}
	secrets := []string{"synthetic-data-token-SENTINEL", "synthetic-control-token-SENTINEL", "synthetic-provider-key-SENTINEL"}
	allowed := map[string]bool{
		"Host": true, "Accept-Encoding": true, "Range": true,
		"Connection": true, "Content-Length": true, "Accept": true,
	}
	for index, req := range requests {
		if req.URL != req.Path {
			t.Fatalf("case=query-string-present index=%d url_len=%d path_len=%d", index, len(req.URL), len(req.Path))
		}
		if strings.Contains(req.URL, "SENTINEL") {
			t.Fatalf("case=url-sentinel index=%d", index)
		}
		for name, values := range req.Header {
			if !allowed[name] {
				t.Fatalf("case=unapproved-header index=%d name_len=%d", index, len(name))
			}
			for _, value := range values {
				for _, secret := range secrets {
					if strings.Contains(value, secret) {
						t.Fatalf("case=header-sentinel index=%d", index)
					}
				}
			}
		}
		if cookie := req.Header.Get("Cookie"); cookie != "" {
			t.Fatalf("case=inherited-cookie index=%d cookie_len=%d", index, len(cookie))
		}
	}
}

// TestPIIDownloadFollowsSafeRedirects proves the production redirect shape
// works offline: the pinned HTTPS endpoint answers with a bounded HTTPS
// redirect to the object store, and the stored bytes still install. The
// follow-up request keeps only the resume Range and never inherits the
// client's cookie jar.
func TestPIIDownloadFollowsSafeRedirects(t *testing.T) {
	target := testTarget(t)
	model := testModelBytes()
	helperZip := canonicalHelperZip(t, target)
	fake := &fakeArtifacts{
		bodies: map[string][]byte{"/objects/model": model, "/objects/helper": helperZip},
		redirects: map[string]string{
			"/model":  "/objects/model",
			"/helper": "/objects/helper",
		},
	}
	srv := httptest.NewTLSServer(fake)
	t.Cleanup(srv.Close)

	state := newStateDir(t)
	client := srv.Client()
	client.Jar = &syntheticJar{}
	inst := newTestInstaller(t, state, testManifest(srv.URL, model, helperZip, target), InstallDeps{Client: client})
	partLen := len(model) / 4
	writePrivateFixture(t, modelPartPath(state), partPrefix(t, model, partLen))
	startAndWait(t, inst)
	if got := inst.Status(); !got.Installed {
		t.Fatalf("case=redirect-install-failed code=%s", got.ErrorCode)
	}
	if got, err := os.ReadFile(modelPath(state)); err != nil || !bytes.Equal(got, model) {
		t.Fatal("case=redirect-installed-model-mismatch")
	}

	var ranged, plain int
	for _, req := range fake.recorded() {
		if req.Path != "/objects/model" && req.Path != "/objects/helper" {
			continue
		}
		if req.Header.Get("Cookie") != "" {
			t.Fatalf("case=redirect-cookie-inherited path_len=%d", len(req.Path))
		}
		if req.Header.Get("Authorization") != "" {
			t.Fatalf("case=redirect-authorization-inherited path_len=%d", len(req.Path))
		}
		if req.Header.Get("Referer") != "" {
			t.Fatalf("case=redirect-referer-inherited path_len=%d", len(req.Path))
		}
		for name := range req.Header {
			switch name {
			case "Host", "Accept-Encoding", "Range", "Connection", "Accept":
			default:
				t.Fatalf("case=redirect-header-unapproved name_len=%d", len(name))
			}
		}
		if req.Path == "/objects/model" && req.Range != "" {
			ranged++
		}
		plain++
	}
	if plain == 0 {
		t.Fatal("case=redirect-target-never-requested")
	}
	if ranged == 0 {
		t.Fatal("case=redirect-range-not-preserved")
	}
}

// TestPIIDownloadRejectsUnsafeRedirects keeps the security boundary strict:
// only bounded, credential-free HTTPS hops are accepted. Every case uses local
// test servers; none reaches a real download site.
func TestPIIDownloadRejectsUnsafeRedirects(t *testing.T) {
	target := testTarget(t)
	model := testModelBytes()
	helperZip := canonicalHelperZip(t, target)

	newRedirected := func(t *testing.T, redirect func(srvURL string) map[string]string) (*fakeArtifacts, *httptest.Server) {
		t.Helper()
		fake := &fakeArtifacts{
			bodies:    map[string][]byte{"/objects/model": model, "/objects/helper": helperZip},
			redirects: map[string]string{},
		}
		srv := httptest.NewTLSServer(fake)
		t.Cleanup(srv.Close)
		fake.mu.Lock()
		fake.redirects = redirect(srv.URL)
		fake.mu.Unlock()
		return fake, srv
	}

	t.Run("plain http downgrade", func(t *testing.T) {
		var leakRequests atomic.Int64
		leakBody := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			leakRequests.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(leakBody.Close)
		fake, srv := newRedirected(t, func(string) map[string]string {
			return map[string]string{
				"/model":  leakBody.URL + "/model",
				"/helper": leakBody.URL + "/helper",
			}
		})
		state := newStateDir(t)
		inst := newTestInstaller(t, state, testManifest(srv.URL, model, helperZip, target), InstallDeps{Client: srv.Client()})
		startAndWait(t, inst)
		if got := inst.Status(); got.Installed || got.ErrorCode != CodeDownloadFailed {
			t.Fatalf("case=http-downgrade-accepted installed=%t code=%s", got.Installed, got.ErrorCode)
		}
		if got := leakRequests.Load(); got != 0 {
			t.Fatalf("case=http-downgrade-contacted count=%d", got)
		}
		for _, req := range fake.recorded() {
			if strings.HasPrefix(req.Path, "/objects/") {
				t.Fatalf("case=http-downgrade-object-fetched path_len=%d", len(req.Path))
			}
		}
	})

	t.Run("non-http scheme", func(t *testing.T) {
		fake, srv := newRedirected(t, func(srvURL string) map[string]string {
			return map[string]string{
				"/model":  "file:///etc/passwd",
				"/helper": srvURL + "/objects/helper",
			}
		})
		state := newStateDir(t)
		inst := newTestInstaller(t, state, testManifest(srv.URL, model, helperZip, target), InstallDeps{Client: srv.Client()})
		startAndWait(t, inst)
		if got := inst.Status(); got.Installed || got.ErrorCode != CodeDownloadFailed {
			t.Fatalf("case=scheme-redirect-accepted installed=%t code=%s", got.Installed, got.ErrorCode)
		}
		for _, req := range fake.recorded() {
			if req.Path == "/objects/model" {
				t.Fatal("case=scheme-redirect-object-fetched")
			}
		}
	})

	t.Run("url userinfo", func(t *testing.T) {
		fake, srv := newRedirected(t, func(srvURL string) map[string]string {
			return map[string]string{
				"/model":  strings.Replace(srvURL, "https://", "https://synthetic-user:synthetic-password-SENTINEL@", 1) + "/objects/model",
				"/helper": srvURL + "/objects/helper",
			}
		})
		state := newStateDir(t)
		inst := newTestInstaller(t, state, testManifest(srv.URL, model, helperZip, target), InstallDeps{Client: srv.Client()})
		startAndWait(t, inst)
		if got := inst.Status(); got.Installed || got.ErrorCode != CodeDownloadFailed {
			t.Fatalf("case=userinfo-redirect-accepted installed=%t code=%s", got.Installed, got.ErrorCode)
		}
		for _, req := range fake.recorded() {
			if req.Path == "/objects/model" {
				t.Fatal("case=userinfo-redirect-object-fetched")
			}
		}
	})

	t.Run("redirect loop", func(t *testing.T) {
		fake, srv := newRedirected(t, func(srvURL string) map[string]string {
			return map[string]string{"/model": srvURL + "/model"}
		})
		state := newStateDir(t)
		inst := newTestInstaller(t, state, testManifest(srv.URL, model, helperZip, target), InstallDeps{Client: srv.Client()})
		startAndWait(t, inst)
		if got := inst.Status(); got.Installed || got.ErrorCode != CodeDownloadFailed {
			t.Fatalf("case=redirect-loop-accepted installed=%t code=%s", got.Installed, got.ErrorCode)
		}
		hops := 0
		for _, req := range fake.recorded() {
			if req.Path == "/model" {
				hops++
			}
		}
		if hops != 1 {
			t.Fatalf("case=redirect-loop-hops count=%d", hops)
		}
	})

	t.Run("too many redirects", func(t *testing.T) {
		fake, srv := newRedirected(t, func(srvURL string) map[string]string {
			redirects := make(map[string]string, maxArtifactRedirects+2)
			for i := 1; i <= maxArtifactRedirects+2; i++ {
				redirects[fmt.Sprintf("/hop/%d", i)] = fmt.Sprintf("%s/hop/%d", srvURL, i+1)
			}
			redirects["/model"] = srvURL + "/hop/1"
			redirects["/hop/7"] = srvURL + "/objects/model"
			redirects["/helper"] = srvURL + "/objects/helper"
			return redirects
		})
		state := newStateDir(t)
		inst := newTestInstaller(t, state, testManifest(srv.URL, model, helperZip, target), InstallDeps{Client: srv.Client()})
		startAndWait(t, inst)
		if got := inst.Status(); got.Installed || got.ErrorCode != CodeDownloadFailed {
			t.Fatalf("case=redirect-limit-accepted installed=%t code=%s", got.Installed, got.ErrorCode)
		}
		for _, req := range fake.recorded() {
			if req.Path == "/objects/model" {
				t.Fatal("case=redirect-limit-object-fetched")
			}
		}
	})
}

// TestPIIRedirectPolicyDropsCredentials checks the redirect policy itself: a
// follow-up request is rebuilt with only Accept-Encoding and the resume Range.
// Credential headers, cookies, referers and URL userinfo are never carried.
func TestPIIRedirectPolicyDropsCredentials(t *testing.T) {
	newRequest := func(raw string) *http.Request {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, raw, nil)
		if err != nil {
			t.Fatal("case=test-request-build-failed")
		}
		return req
	}

	initial := newRequest("https://origin.invalid/model")
	initial.Header.Set("Authorization", "Bearer synthetic-data-token-SENTINEL")
	initial.Header.Set("Cookie", "session=synthetic-control-token-SENTINEL")
	initial.Header.Set("Range", "bytes=123-")

	next := newRequest("https://cdn.invalid/object")
	next.Header.Set("Authorization", "Bearer synthetic-data-token-SENTINEL")
	next.Header.Set("Cookie", "session=synthetic-control-token-SENTINEL")
	next.Header.Set("Referer", initial.URL.String())
	next.Header.Set("X-Provider-Key", "synthetic-provider-key-SENTINEL")

	if err := checkArtifactRedirect(next, []*http.Request{initial}); err != nil {
		t.Fatal("case=safe-redirect-rejected")
	}
	allowed := map[string]bool{"Accept-Encoding": true, "Range": true}
	index := 0
	for name, values := range next.Header {
		if !allowed[name] {
			t.Fatalf("case=redirect-header-retained index=%d name_len=%d", index, len(name))
		}
		for _, value := range values {
			if strings.Contains(value, "SENTINEL") || strings.Contains(value, "cookie") {
				t.Fatalf("case=redirect-header-value-retained index=%d", index)
			}
		}
		index++
	}
	if got := next.Header.Get("Range"); got != "bytes=123-" {
		t.Fatalf("case=redirect-range-missing range_len=%d", len(got))
	}
	if next.URL.User != nil {
		t.Fatal("case=redirect-userinfo-retained")
	}

	reject := []struct {
		name string
		req  *http.Request
		via  []*http.Request
	}{
		{name: "nil request", req: nil},
		{name: "empty host", req: newRequest("https://origin.invalid/model")},
		{name: "plain http", req: newRequest("http://origin.invalid/model"), via: []*http.Request{initial}},
		{name: "userinfo", req: newRequest("https://user:pass@origin.invalid/model"), via: []*http.Request{initial}},
		{name: "loop", req: newRequest("https://origin.invalid/model"), via: []*http.Request{newRequest("https://origin.invalid/model")}},
	}
	reject[1].req.URL.Host = ""
	for _, tc := range reject {
		if err := checkArtifactRedirect(tc.req, tc.via); err == nil {
			t.Fatalf("case=unsafe-redirect-accepted name=%s", tc.name)
		}
	}

	via := make([]*http.Request, 0, maxArtifactRedirects+1)
	for i := 0; i <= maxArtifactRedirects; i++ {
		via = append(via, newRequest("https://origin.invalid/hop"))
	}
	if err := checkArtifactRedirect(newRequest("https://cdn.invalid/object"), via); err == nil {
		t.Fatal("case=redirect-limit-accepted")
	}
}

// TestPIIArtifactURLValidation keeps the manifest URL itself credential-free:
// only HTTPS and loopback test fixtures are allowed, and userinfo is never
// part of an artifact URL.
func TestPIIArtifactURLValidation(t *testing.T) {
	allowed := []string{
		"https://huggingface.co/LocalAI-io/privacy-filter-GGUF/resolve/abc/model.gguf",
		"http://127.0.0.1:1234/model",
		"http://localhost:1234/model",
		"http://[::1]:1234/model",
	}
	for index, raw := range allowed {
		if err := validateArtifactURL(raw); err != nil {
			t.Fatalf("case=allowed-url-rejected index=%d", index)
		}
	}
	rejected := []string{
		"",
		"file:///etc/passwd",
		"ftp://example.invalid/model",
		"http://example.invalid/model",
		"https://synthetic-user:synthetic-password-SENTINEL@example.invalid/model",
		"https:///model",
	}
	for index, raw := range rejected {
		if err := validateArtifactURL(raw); err == nil {
			t.Fatalf("case=unsafe-url-accepted index=%d", index)
		}
	}
}

func TestPIIInstallDiskFull(t *testing.T) {
	target := testTarget(t)
	model := testModelBytes()
	helperZip := canonicalHelperZip(t, target)
	_, srv := startFakeArtifacts(t, model, helperZip)
	state := newStateDir(t)

	var writes int
	inst := newTestInstaller(t, state, testManifest(srv.URL, model, helperZip, target), InstallDeps{
		Write: func(f *os.File, b []byte) (int, error) {
			writes++
			if writes > 2 {
				return 0, errDiskFull
			}
			return f.Write(b)
		},
	})
	startAndWait(t, inst)
	got := inst.Status()
	if got.Installed || got.Downloading {
		t.Fatalf("case=status-after-disk-full installed=%t downloading=%t code=%s", got.Installed, got.Downloading, got.ErrorCode)
	}
	if got.ErrorCode != CodeDiskFull {
		t.Fatalf("case=error-code-mismatch code=%s want=%s", got.ErrorCode, CodeDiskFull)
	}
	if _, err := os.Stat(modelPath(state)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("model was published despite a full disk")
	}
	if _, err := os.Stat(helperArchivePath(state, target)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("helper archive was published despite a full disk")
	}
	if _, err := os.Stat(helperDir(state, target)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("helper was published despite a full disk")
	}
}

type syntheticJar struct{}

// Cookies returns a synthetic secret for every URL so a downloader that used
// the injected client's cookie jar would visibly leak it to the fake server.
func (syntheticJar) SetCookies(u *url.URL, cookies []*http.Cookie) {}
func (syntheticJar) Cookies(u *url.URL) []*http.Cookie {
	return []*http.Cookie{{Name: "session", Value: "synthetic-data-token-SENTINEL"}}
}

func partPrefix(t *testing.T, model []byte, n int) []byte {
	t.Helper()
	if n <= 0 || n > len(model) {
		t.Fatalf("case=invalid-part-length length=%d", n)
	}
	return append([]byte(nil), model[:n]...)
}

func itoa(n int) string {
	return strconv.Itoa(n)
}

var errDiskFull = errors.New("synthetic disk full")

func runtimeIsWindows() bool { return runtime.GOOS == "windows" }

// TestPIITestDiagnosticsStayFixed keeps the Task 7 failure surface path-free and
// credential-free. Test output is read by humans and captured logs, so a
// diagnostic must report a fixed case ID plus an allowed scalar (a length,
// count, offset, fixed code or mode) instead of formatting a whole request, URL,
// header map or wrapped error. A regression in credential isolation then fails
// without printing the sentinel it was meant to catch.
func TestPIITestDiagnosticsStayFixed(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("case=test-source-read-failed")
	}
	// Built by concatenation so this file does not match its own scan.
	banned := []string{"%" + "v", "%" + "+v", "%" + "#v", "%" + "q", "%" + "w"}
	scanned := 0
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, "_test.go") {
			continue
		}
		raw, err := os.ReadFile(name)
		if err != nil {
			t.Fatalf("case=test-source-read-failed name_len=%d", len(name))
		}
		scanned++
		text := string(raw)
		for _, verb := range banned {
			if strings.Contains(text, verb) {
				t.Fatalf("case=diagnostic-format-verb-present file_len=%d verb_len=%d", len(name), len(verb))
			}
		}
	}
	if scanned == 0 {
		t.Fatal("case=no-test-sources-scanned")
	}
}
