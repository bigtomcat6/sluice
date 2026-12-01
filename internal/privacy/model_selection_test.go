package privacy

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestModelSelectionDiskCompatibility(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	repo := mustOpenPrivacy(t, dir)
	if got := repo.Inspect().Settings; got.ModelEnabled || got.Enabled {
		t.Fatal("first-run masking or model is enabled")
	}
	path := filepath.Join(dir, privateSettingsName)
	read := func() []byte {
		t.Helper()
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	fresh := read()
	if !bytes.Contains(fresh, []byte(`"model_id":"astrlink-guard"`)) || !bytes.Contains(fresh, []byte(`"version":1`)) {
		t.Fatal("first-run selection is not explicit Guard in disk v1")
	}
	legacy := bytes.Replace(fresh, []byte(`,"model_id":"astrlink-guard"`), nil, 1)
	if err := os.WriteFile(path, legacy, 0o600); err != nil {
		t.Fatal(err)
	}
	legacyRepo := mustOpenPrivacy(t, dir)
	snap := legacyRepo.Inspect()
	view, err := json.Marshal(snap.Settings)
	if err != nil || !snap.Available || !bytes.Contains(view, []byte(`"model_id":"privacy-filter-q8"`)) {
		t.Fatalf("legacy document did not select Q8: %v", err)
	}
	if !bytes.Equal(read(), legacy) {
		t.Fatal("reading legacy settings rewrote them")
	}
	omitted, err := DecodeSettings(bytes.Replace(view, []byte(`,"model_id":"privacy-filter-q8"`), nil, 1))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := legacyRepo.Update(context.Background(), UpdateRequest{BaseRevision: snap.Revision, Settings: omitted}); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(read(), []byte(`"model_id"`)) {
		t.Fatal("a save wrote a selector for Q8, breaking disk compatibility")
	}
	for _, bad := range []string{`null`, `""`, `"unknown"`} {
		t.Run(bad, func(t *testing.T) {
			badDisk := bytes.Replace(fresh, []byte(`"astrlink-guard"`), []byte(bad), 1)
			if _, err := parsePrivacyDocument(badDisk); err == nil {
				t.Fatal("accepted malformed selector on disk")
			}
			badWire := bytes.Replace(view, []byte(`"privacy-filter-q8"`), []byte(bad), 1)
			if _, err := DecodeSettings(badWire); err == nil {
				t.Fatal("accepted malformed selector on wire")
			}
		})
	}
}

func TestModelSelectionFrozenRequestAndPreview(t *testing.T) {
	ctx := context.Background()
	repo := mustOpenPrivacy(t, filepath.Join(t.TempDir(), "state"))
	guard := &fakeModelManager{identity: ModelIdentity{ModelSHA256: "guard"}, label: "private_person", value: "Alice Example"}
	q8 := &fakeModelManager{identity: ModelIdentity{ModelSHA256: "q8"}, label: "private_person", value: "Bob Example", verifyErr: os.ErrNotExist}
	svc, err := NewService(ctx, repo, ServiceDeps{Guard: guard, Model: q8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close(ctx) })

	doc := svc.Inspect()
	settings := doc.Settings
	settings.Enabled = true
	settings.Personal = true
	settings.ModelEnabled = true
	settings.ModelID = ""
	doc, err = svc.Update(ctx, UpdateRequest{BaseRevision: doc.Revision, Settings: settings})
	if err != nil || doc.Settings.ModelID != ModelAstrLinkGuard {
		t.Fatalf("enabling without a selector did not retain Guard: %v", err)
	}
	frozen := svc.Freeze()
	settings.ModelID = ModelPrivacyFilter
	if got, err := svc.Update(ctx, UpdateRequest{BaseRevision: doc.Revision, Settings: settings}); StatusCode(err) != 503 || got.Revision != doc.Revision {
		t.Fatalf("switch to an unavailable Q8 published a revision: %v", err)
	}
	q8.verifyErr = nil
	doc, err = svc.Update(ctx, UpdateRequest{BaseRevision: doc.Revision, Settings: settings})
	if err != nil || doc.Model.ModelID != ModelPrivacyFilter {
		t.Fatalf("verified Q8 switch failed: %v", err)
	}
	const text = "Alice Example meets Bob Example."
	prep, err := svc.Prepare(ctx, frozen, RequestMeta{SessionHMAC: "frozen-guard"}, mustPrivacyBody(t, text))
	if err != nil {
		t.Fatal(err)
	}
	defer prep.Close()
	body := prep.Body()
	if prep.Stats().ModelArtifact.ModelSHA256 != "guard" || bytes.Contains(body, []byte("Alice Example")) || !bytes.Contains(body, []byte("Bob Example")) {
		t.Fatal("old request did not retain its Guard backend and identity")
	}
	settings.ModelID = ""
	preview, err := svc.Preview(ctx, PreviewRequest{BaseRevision: doc.Revision, Text: text, Settings: &settings})
	if err != nil || bytes.Contains([]byte(preview.Text), []byte("Bob Example")) || !bytes.Contains([]byte(preview.Text), []byte("Alice Example")) {
		t.Fatalf("preview without a selector did not retain base Q8: %v", err)
	}
	status, err := svc.RemoveModel(ctx, ModelCommand{ModelID: ModelAstrLinkGuard, BaseRevision: doc.Revision})
	if after := svc.Inspect(); err != nil || status.ModelID != ModelAstrLinkGuard || after.Revision != doc.Revision || !after.Settings.ModelEnabled {
		t.Fatalf("inactive removal changed the policy: %v", err)
	}
	q8.findErr = os.ErrNotExist
	if _, err := svc.Preview(ctx, PreviewRequest{BaseRevision: doc.Revision, Text: text}); StatusCode(err) != 503 {
		t.Fatalf("unavailable Q8 preview did not fail closed: %v", err)
	}
}

func TestFrozenPolicyBindsDetectorEpochToFind(t *testing.T) {
	ctx := context.Background()
	repo := mustOpenPrivacy(t, filepath.Join(t.TempDir(), "state"))
	guard := &fakeModelManager{identity: ModelIdentity{ModelSHA256: "guard"}, label: "private_person", value: "Alice Example"}
	q8 := &fakeModelManager{identity: ModelIdentity{ModelSHA256: "q8"}, label: "private_person", value: "Bob Example"}
	svc, err := NewService(ctx, repo, ServiceDeps{Guard: guard, Model: q8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close(ctx) })

	doc := svc.Inspect()
	settings := doc.Settings
	settings.Enabled = true
	settings.Personal = true
	settings.ModelEnabled = true
	settings.ModelID = ModelAstrLinkGuard
	doc, err = svc.Update(ctx, UpdateRequest{BaseRevision: doc.Revision, Settings: settings})
	if err != nil {
		t.Fatalf("enable Guard: %v", err)
	}
	frozen := svc.Freeze()
	if frozen.DetectorEpoch() == 0 {
		t.Fatal("frozen policy carries no detector epoch")
	}

	settings.ModelID = ModelPrivacyFilter
	doc, err = svc.Update(ctx, UpdateRequest{BaseRevision: doc.Revision, Settings: settings})
	if err != nil {
		t.Fatalf("switch to Q8: %v", err)
	}
	if current := svc.Freeze().DetectorEpoch(); current == frozen.DetectorEpoch() {
		t.Fatalf("switch did not advance the epoch: %d", current)
	}

	var gotEpoch uint64
	var bound bool
	guard.findEnter = func(ctx context.Context) {
		gotEpoch, bound = DetectorEpochFromContext(ctx)
	}
	prep, err := svc.Prepare(ctx, frozen, RequestMeta{SessionHMAC: "synthetic-epoch"}, mustPrivacyBody(t, "Alice Example"))
	if err != nil {
		t.Fatalf("prepare with frozen Guard policy: %v", err)
	}
	defer prep.Close()
	if !bound || gotEpoch != frozen.DetectorEpoch() {
		t.Fatalf("find epoch bound=%t epoch=%d want=%d", bound, gotEpoch, frozen.DetectorEpoch())
	}
}

func TestModelSelectionSwitchSerializesWithRemoval(t *testing.T) {
	ctx := context.Background()
	repo := mustOpenPrivacy(t, filepath.Join(t.TempDir(), "state"))
	entered, release := make(chan struct{}), make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	removing := make(chan struct{})
	q8 := &fakeModelManager{
		verifyHook: func(context.Context) { close(entered); <-release },
		removeHook: func(context.Context) { close(removing) },
	}
	svc, err := NewService(ctx, repo, ServiceDeps{Guard: &fakeModelManager{}, Model: q8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close(ctx) })
	doc := svc.Inspect()
	settings := doc.Settings
	settings.ModelEnabled = true
	doc, err = svc.Update(ctx, UpdateRequest{BaseRevision: doc.Revision, Settings: settings})
	if err != nil {
		t.Fatal(err)
	}
	settings.ModelID = ModelPrivacyFilter
	switched, removed := make(chan error, 1), make(chan error, 1)
	go func() {
		_, err := svc.Update(ctx, UpdateRequest{BaseRevision: doc.Revision, Settings: settings})
		switched <- err
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("enabled switch did not verify the target")
	}
	go func() {
		_, err := svc.RemoveModel(ctx, ModelCommand{ModelID: ModelPrivacyFilter, BaseRevision: doc.Revision})
		removed <- err
	}()
	waitFor(t, "remove is waiting for the target verification", func() bool {
		select {
		case <-removing:
			return true
		default:
			return svc.isRemoving(ModelPrivacyFilter)
		}
	})
	select {
	case <-removing:
		t.Error("deletion overlapped verification")
	default:
	}
	close(release)
	if err := <-switched; StatusCode(err) != 503 {
		t.Fatalf("a concurrent removal did not refuse the enabled switch: %v", err)
	}
	if err := <-removed; err != nil {
		t.Fatal(err)
	}
	if latest := svc.Inspect(); latest.Revision != doc.Revision || latest.Settings.ModelID != ModelAstrLinkGuard || !latest.Settings.ModelEnabled {
		t.Fatal("deleting the inactive target changed the enabled policy")
	}
}
