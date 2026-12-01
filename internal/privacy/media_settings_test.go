package privacy

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// mediaSettingsJSON is one complete new-format settings document.
func mediaSettingsJSON(t *testing.T, allow bool) []byte {
	t.Helper()
	settings := privacySettingsFixture()
	settings.AllowOpaqueMedia = allow
	raw, err := json.Marshal(settings)
	if err != nil {
		t.Fatal("marshal media settings fixture")
	}
	return raw
}

// legacySettingsJSON is the settings document written before the additive
// media permission and model-engine preference existed.
func legacySettingsJSON(t *testing.T) []byte {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(mediaSettingsJSON(t, false), &fields); err != nil {
		t.Fatal("decode media settings fixture")
	}
	delete(fields, allowOpaqueMediaField)
	delete(fields, modelEngineField)
	delete(fields, modelEngineThreadsField)
	raw, err := json.Marshal(fields)
	if err != nil {
		t.Fatal("marshal legacy settings fixture")
	}
	return raw
}

func mediaUpdateJSON(t *testing.T, revision string, settings []byte) []byte {
	t.Helper()
	base, err := json.Marshal(revision)
	if err != nil {
		t.Fatal("marshal media revision fixture")
	}
	out := make([]byte, 0, len(base)+len(settings)+32)
	out = append(out, `{"base_revision":`...)
	out = append(out, base...)
	out = append(out, `,"settings":`...)
	out = append(out, settings...)
	out = append(out, '}')
	return out
}

func mediaDocumentJSON(t *testing.T, revision string, settings []byte) []byte {
	t.Helper()
	base, err := json.Marshal(revision)
	if err != nil {
		t.Fatal("marshal media revision fixture")
	}
	out := make([]byte, 0, len(base)+len(settings)+32)
	out = append(out, `{"version":1,"revision":`...)
	out = append(out, base...)
	out = append(out, `,"settings":`...)
	out = append(out, settings...)
	out = append(out, '}')
	return out
}

func TestMediaSettingsCompatibility(t *testing.T) {
	t.Run("default is denied and always on the wire", func(t *testing.T) {
		if defaultSettings().AllowOpaqueMedia {
			t.Fatal("default media permission is true")
		}
		if !cloneSettings(Settings{AllowOpaqueMedia: true}).AllowOpaqueMedia {
			t.Fatal("cloneSettings dropped the media permission")
		}
		for name, value := range map[string]any{
			"settings": defaultSettings(),
			"snapshot": Snapshot{Revision: "r1", Available: true, Settings: defaultSettings()},
			"document": PrivacyDocument{PrivacyVersion: PrivacyVersion, Revision: "r1", Available: true, Settings: defaultSettings()},
		} {
			raw, err := json.Marshal(value)
			if err != nil {
				t.Fatalf("marshal default %s", name)
			}
			if !bytes.Contains(raw, []byte(`"allow_opaque_media":false`)) {
				t.Fatalf("default %s omitted the denied permission: %s", name, raw)
			}
		}
	})

	t.Run("legacy settings document omits and defaults denied", func(t *testing.T) {
		legacy := legacySettingsJSON(t)
		if bytes.Contains(legacy, []byte(allowOpaqueMediaField)) {
			t.Fatal("legacy fixture unexpectedly contains the additive field")
		}
		got, err := DecodeSettings(legacy)
		if err != nil {
			t.Fatalf("legacy settings rejected: %v", err)
		}
		if got.AllowOpaqueMedia {
			t.Fatal("legacy settings inherited a media permission")
		}
		var viaHook Settings
		if err := json.Unmarshal(legacy, &viaHook); err != nil {
			t.Fatalf("legacy settings UnmarshalJSON rejected: %v", err)
		}
		if viaHook.AllowOpaqueMedia {
			t.Fatal("legacy UnmarshalJSON inherited a media permission")
		}
	})

	t.Run("explicit values round-trip", func(t *testing.T) {
		for _, allow := range []bool{true, false} {
			got, err := DecodeSettings(mediaSettingsJSON(t, allow))
			if err != nil {
				t.Fatalf("allow=%t rejected: %v", allow, err)
			}
			if got.AllowOpaqueMedia != allow {
				t.Fatalf("allow=%t decoded as %t", allow, got.AllowOpaqueMedia)
			}
			raw, err := json.Marshal(got)
			if err != nil {
				t.Fatalf("allow=%t marshal: %v", allow, err)
			}
			if !bytes.Contains(raw, []byte(`"allow_opaque_media":`+map[bool]string{true: "true", false: "false"}[allow])) {
				t.Fatalf("allow=%t missing from re-encoded settings: %s", allow, raw)
			}
		}
	})

	t.Run("malformed field variants are rejected", func(t *testing.T) {
		valid := mediaSettingsJSON(t, false)
		cases := []struct {
			name string
			raw  []byte
		}{
			{"null", bytes.Replace(valid, []byte(`"allow_opaque_media":false`), []byte(`"allow_opaque_media":null`), 1)},
			{"number", bytes.Replace(valid, []byte(`"allow_opaque_media":false`), []byte(`"allow_opaque_media":1`), 1)},
			{"string", bytes.Replace(valid, []byte(`"allow_opaque_media":false`), []byte(`"allow_opaque_media":"true"`), 1)},
			{"object", bytes.Replace(valid, []byte(`"allow_opaque_media":false`), []byte(`"allow_opaque_media":{}`), 1)},
			{"array", bytes.Replace(valid, []byte(`"allow_opaque_media":false`), []byte(`"allow_opaque_media":[true]`), 1)},
			{"duplicate", []byte(strings.TrimSuffix(string(valid), "}") + `,"allow_opaque_media":false}`)},
			{"case variant", bytes.Replace(valid, []byte(`"allow_opaque_media"`), []byte(`"Allow_Opaque_Media"`), 1)},
			{"upper variant", bytes.Replace(valid, []byte(`"allow_opaque_media"`), []byte(`"ALLOW_OPAQUE_MEDIA"`), 1)},
			{"camel variant", bytes.Replace(valid, []byte(`"allow_opaque_media"`), []byte(`"allowOpaqueMedia"`), 1)},
			{"unknown extra", []byte(strings.TrimSuffix(string(legacySettingsJSON(t)), "}") + `,"extra":true}`)},
		}
		for _, tc := range cases {
			if _, err := DecodeSettings(tc.raw); err == nil {
				t.Fatalf("%s: accepted malformed media settings", tc.name)
			}
		}
	})

	t.Run("omission revokes a saved true", func(t *testing.T) {
		repo := mustOpenPrivacy(t, filepath.Join(t.TempDir(), "state"))
		allowed := updateWithSettings(t, repo, repo.Inspect().Revision, func(s *Settings) {
			s.AllowOpaqueMedia = true
		})
		if !allowed.Settings.AllowOpaqueMedia {
			t.Fatal("explicit true was not published")
		}
		req, err := DecodeUpdateRequest(mediaUpdateJSON(t, allowed.Revision, legacySettingsJSON(t)))
		if err != nil {
			t.Fatalf("legacy update rejected: %v", err)
		}
		if req.Settings.AllowOpaqueMedia {
			t.Fatal("legacy update decoded as allowed")
		}
		revoked, err := repo.Update(context.Background(), req)
		if err != nil {
			t.Fatalf("legacy update: %v", err)
		}
		if revoked.Settings.AllowOpaqueMedia {
			t.Fatal("omitted field inherited a previous true")
		}
		if repo.Freeze().data.settings.AllowOpaqueMedia {
			t.Fatal("omitted field left the frozen policy allowed")
		}
	})

	t.Run("legacy persisted file is read without rewrite", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "state")
		repo := mustOpenPrivacy(t, dir)
		revision := repo.Inspect().Revision
		if err := repo.Close(); err != nil {
			t.Fatalf("close initialized repository: %v", err)
		}

		legacy := mediaDocumentJSON(t, revision, legacySettingsJSON(t))
		path := filepath.Join(dir, privateSettingsName)
		if err := os.WriteFile(path, legacy, 0o600); err != nil {
			t.Fatalf("write legacy settings document: %v", err)
		}

		repo = mustOpenPrivacy(t, dir)
		snap := repo.Inspect()
		if !snap.Available || snap.Revision != revision {
			t.Fatalf("legacy document not loaded: %+v", snap)
		}
		if snap.Settings.AllowOpaqueMedia {
			t.Fatal("legacy document granted media permission")
		}
		unchanged, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read legacy document: %v", err)
		}
		if !bytes.Equal(unchanged, legacy) {
			t.Fatal("loading a legacy document rewrote it")
		}

		allowed := updateWithSettings(t, repo, revision, func(s *Settings) {
			s.AllowOpaqueMedia = true
		})
		written, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read saved document: %v", err)
		}
		if !bytes.Contains(written, []byte(`"allow_opaque_media":true`)) {
			t.Fatalf("saved document omitted the explicit permission: %s", written)
		}
		if err := repo.Close(); err != nil {
			t.Fatalf("close allowed repository: %v", err)
		}
		repo = mustOpenPrivacy(t, dir)
		reloaded := repo.Inspect()
		if !reloaded.Available || reloaded.Revision != allowed.Revision || !reloaded.Settings.AllowOpaqueMedia {
			t.Fatalf("explicit permission did not survive reload: %+v", reloaded)
		}
	})
}

func TestMediaPolicyFreeze(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	repo := mustOpenPrivacy(t, dir)
	allowed := updateWithSettings(t, repo, repo.Inspect().Revision, func(s *Settings) {
		s.AllowOpaqueMedia = true
	})
	frozen := repo.Freeze()
	if frozen.Revision() != allowed.Revision {
		t.Fatalf("frozen revision = %q, want %q", frozen.Revision(), allowed.Revision)
	}
	if frozen.data == nil || !frozen.data.settings.AllowOpaqueMedia {
		t.Fatal("frozen policy did not capture the permission")
	}

	denied := updateWithSettings(t, repo, allowed.Revision, func(s *Settings) {
		s.AllowOpaqueMedia = false
	})
	if denied.Revision == allowed.Revision || denied.Settings.AllowOpaqueMedia {
		t.Fatal("denial did not publish a new revision")
	}
	if frozen.Revision() != allowed.Revision || !frozen.data.settings.AllowOpaqueMedia {
		t.Fatal("a later save changed the already frozen policy")
	}
	if current := repo.Freeze(); current.Revision() != denied.Revision || current.data.settings.AllowOpaqueMedia {
		t.Fatal("new freeze did not observe the denial")
	}

	before := repo.Inspect()
	stale := before.Settings
	stale.AllowOpaqueMedia = true
	snap, err := repo.Update(context.Background(), UpdateRequest{BaseRevision: allowed.Revision, Settings: stale})
	if err == nil || StatusCode(err) != http.StatusConflict {
		t.Fatalf("stale media update: err = %v, want 409", err)
	}
	if snap.Revision != before.Revision || snap.Settings.AllowOpaqueMedia {
		t.Fatal("CAS conflict published the stale media permission")
	}
	if after := repo.Inspect(); after.Revision != before.Revision || after.Settings.AllowOpaqueMedia {
		t.Fatal("CAS conflict changed the published revision or permission")
	}
	if repo.Freeze().data.settings.AllowOpaqueMedia {
		t.Fatal("CAS conflict changed the frozen policy")
	}

	if err := repo.Close(); err != nil {
		t.Fatalf("close denied repository: %v", err)
	}
	repo = mustOpenPrivacy(t, dir)
	if reloaded := repo.Inspect(); !reloaded.Available || reloaded.Settings.AllowOpaqueMedia {
		t.Fatalf("durable denial was not preserved: %+v", reloaded)
	}
}
