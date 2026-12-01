package pii

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"sluice/internal/privacy"
)

// guardAssetDir is the opt-in pinned model directory. The default test run
// skips everything that needs the publisher's bytes: they are not redistributed
// with this repository and are never downloaded by a test.
func guardAssetDir(t *testing.T) string {
	t.Helper()
	d := os.Getenv("MODELROUTER_ASTRLINK_GUARD")
	if d == "" {
		t.Skip("MODELROUTER_ASTRLINK_GUARD is not set")
	}
	return d
}

// guardRoundtripBackend serves the publisher's exact bytes over loopback, installs
// them with the production installer, re-verifies them through the credential and
// returns the production backend. Only the transport endpoint is local. It skips
// (returning nil) when the pinned bytes are not available.
func guardRoundtripBackend(t *testing.T) *GuardBackend {
	t.Helper()
	dir := guardAssetDir(t)
	manifest := pinnedGuardManifest()
	server := &fakeArtifacts{bodies: map[string][]byte{}}
	for _, asset := range manifest.Files {
		body, err := os.ReadFile(filepath.Join(dir, asset.Name))
		if err != nil {
			t.Fatalf("case=guard-asset-read-failed name=%s", asset.Name)
		}
		if int64(len(body)) != asset.Size {
			t.Fatalf("case=guard-asset-size-mismatch name=%s got=%d want=%d", asset.Name, len(body), asset.Size)
		}
		server.bodies["/"+asset.RelPath] = body
	}
	srv := httptest.NewServer(server)
	t.Cleanup(srv.Close)
	manifest.BaseURL = srv.URL

	state := newStateDir(t)
	installer, err := newGuardInstaller(context.Background(), state, manifest, InstallDeps{})
	if err != nil {
		t.Fatalf("case=guard-installer-failed code=%s", errorCode(err))
	}
	startGuardAndWait(t, installer)
	if status := installer.Status(); !status.Installed {
		t.Fatalf("case=guard-pinned-install-failed code=%s", status.ErrorCode)
	}
	// The installed bytes are exactly the pinned ones, re-checked from disk.
	for _, asset := range manifest.Files {
		digest, _, size, err := hashPrivateFile(context.Background(), guardAssetPath(guardDirectory(state), asset), asset.Size, false)
		if err != nil || size != asset.Size || digest != asset.SHA {
			t.Fatalf("case=guard-installed-digest-mismatch name=%s", asset.Name)
		}
	}
	backend, err := NewGuardBackend(context.Background(), state, GuardDeps{})
	if err != nil {
		t.Fatalf("case=guard-backend-open-failed code=%s", errorCode(err))
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = backend.Close(ctx)
	})
	return backend
}

// TestGuardRoundtripPinnedAssets is the local end-to-end smoke: the publisher's
// exact bytes are served over loopback, installed by the production installer,
// re-verified through the credential, parsed by the production loader and run by
// the production backend. Only the transport endpoint is local; the bytes,
// sizes and digests are the pin.
func TestGuardRoundtripPinnedAssets(t *testing.T) {
	backend := guardRoundtripBackend(t)

	// Synthetic contact text: a Chinese name, a phone number and an email. The
	// engine's mapping turns email, phone and person into its own labels.
	text := "联系人：张三，电话 13800001234，邮箱 zhangsan@example.com。"
	result, err := backend.Find(context.Background(), []string{text}, privacy.RequestPriority, backend.ArtifactIdentity())
	if err != nil {
		t.Fatalf("case=guard-detect-failed code=%s", errorCode(err))
	}
	got := map[string]string{}
	for _, span := range result.Matches[0] {
		if span.End > len(text) || span.Start >= span.End {
			t.Fatalf("case=guard-span-out-of-range start=%d end=%d", span.Start, span.End)
		}
		got[text[span.Start:span.End]] = span.Label
	}
	if got["zhangsan@example.com"] != "private_email" {
		t.Fatalf("case=guard-email-missing spans=%d", len(result.Matches[0]))
	}
	if got["张三"] != "private_person" {
		t.Fatalf("case=guard-person-missing spans=%d", len(result.Matches[0]))
	}
	if got["13800001234"] != "private_phone" {
		t.Fatalf("case=guard-phone-missing spans=%d", len(result.Matches[0]))
	}
	if status := backend.Status(); !status.Running || status.Device != privacy.ModelDeviceCPU || status.GPU {
		t.Fatalf("case=guard-status-after-detect running=%t cpu=%t", status.Running, status.Device == privacy.ModelDeviceCPU)
	}
}
