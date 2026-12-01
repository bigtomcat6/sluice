package privacy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
)

// These helpers derive their expected values from the approved specification,
// not from the production defaults, so a wrong default cannot satisfy them.
func privacySettingsFixture() Settings {
	return Settings{
		Enabled:            false,
		Secrets:            true,
		Personal:           false,
		Categories:         map[string]bool{},
		Words:              []string{},
		WordsAnyCase:       false,
		Rules:              []Rule{},
		Actions:            map[string]string{},
		Allow:              []string{},
		PreserveFormat:     false,
		ModelEnabled:       false,
		ModelEngine:        ModelEngineGo,
		ModelEngineThreads: DefaultModelEngineThreads,
		UnmaskedProviders:  []string{},
		AllowOpaqueMedia:   false,
	}
}

func validUpdateJSON(t *testing.T, base string, settings Settings) []byte {
	t.Helper()
	raw, err := json.Marshal(UpdateRequest{BaseRevision: base, Settings: settings})
	if err != nil {
		t.Fatal("marshal update fixture")
	}
	return raw
}

func updateWithSettings(t *testing.T, repo *Repository, base string, mutate func(*Settings)) Snapshot {
	t.Helper()
	settings := repo.Inspect().Settings
	if mutate != nil {
		mutate(&settings)
	}
	got, err := repo.Update(context.Background(), UpdateRequest{BaseRevision: base, Settings: settings})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	return got
}

func TestPrivacyDefaultsAndStrictSettings(t *testing.T) {
	t.Run("defaults and empty containers", func(t *testing.T) {
		repo := mustOpenPrivacy(t, filepath.Join(t.TempDir(), "state"))
		got := repo.Inspect()
		if !got.Available || got.ErrorCode != "" {
			t.Fatalf("fresh repository unavailable: %+v", got)
		}
		if got.Settings.Enabled || !got.Settings.Secrets || got.Settings.Personal || got.Settings.ModelEnabled {
			t.Fatalf("wrong enable defaults: %+v", got.Settings)
		}
		if got.Settings.PreserveFormat || got.Settings.WordsAnyCase {
			t.Fatalf("wrong format/word defaults: %+v", got.Settings)
		}
		if repo.Freeze().ModelArtifact() != (ModelIdentity{}) {
			t.Fatal("repository freeze invented a model identity")
		}
		if got.Settings.Categories == nil || len(got.Settings.Categories) != 0 ||
			got.Settings.Actions == nil || len(got.Settings.Actions) != 0 ||
			got.Settings.Words == nil || len(got.Settings.Words) != 0 ||
			got.Settings.Allow == nil || len(got.Settings.Allow) != 0 ||
			got.Settings.Rules == nil || len(got.Settings.Rules) != 0 ||
			got.Settings.UnmaskedProviders == nil || len(got.Settings.UnmaskedProviders) != 0 {
			t.Fatalf("default containers are not empty non-nil values: %+v", got.Settings)
		}
		wantCategories := map[string]bool{
			"ssn": true, "passport": true, "iban": true, "birthday": true,
			"mac": true, "serial": true, "home": false, "userhost": false,
			"ip": false, "bucket": false,
		}
		if len(referenceCategories) != len(wantCategories) {
			t.Fatalf("reference category count = %d, want %d", len(referenceCategories), len(wantCategories))
		}
		for id, want := range wantCategories {
			if got, ok := referenceCategories[id]; !ok || got != want {
				t.Fatalf("category %q default = %v (present %v), want %v", id, got, ok, want)
			}
		}
	})

	t.Run("wire names are exact", func(t *testing.T) {
		raw, err := json.Marshal(privacySettingsFixture())
		if err != nil {
			t.Fatal("marshal settings fixture")
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Fatal("decode settings fixture")
		}
		want := []string{
			"enabled", "secrets", "personal", "categories", "words", "words_any_case",
			"rules", "actions", "allow", "preserve_format", "model_enabled", "model_engine",
			"model_engine_threads", "unmasked_providers", "allow_opaque_media",
		}
		if len(fields) != len(want) {
			t.Fatalf("settings wire field count = %d, want %d", len(fields), len(want))
		}
		for _, name := range want {
			if _, ok := fields[name]; !ok {
				t.Fatalf("missing settings wire field %q", name)
			}
		}
	})

	t.Run("warning wire field is required and safe", func(t *testing.T) {
		if WarningCleanupPending != "privacy_cleanup_pending" {
			t.Fatalf("warning code = %q", WarningCleanupPending)
		}
		raw, err := json.Marshal(Snapshot{Revision: "r1", Available: true})
		if err != nil {
			t.Fatal("marshal snapshot")
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Fatal("decode snapshot")
		}
		warning, ok := fields["warning_code"]
		if !ok {
			t.Fatal("snapshot omitted warning_code")
		}
		if string(warning) != `""` {
			t.Fatalf("empty warning JSON = %s, want an empty string", warning)
		}
		raw, err = json.Marshal(Snapshot{Revision: "r1", Available: true, WarningCode: WarningCleanupPending})
		if err != nil {
			t.Fatal("marshal warning snapshot")
		}
		if !strings.Contains(string(raw), `"warning_code":"privacy_cleanup_pending"`) {
			t.Fatalf("warning snapshot JSON = %s", raw)
		}
		if strings.Contains(string(raw), `"warning_code":"`+CodeConfigurationUnavailable+`"`) {
			t.Fatal("warning reused the unavailable error code")
		}
	})

	t.Run("strict JSON", func(t *testing.T) {
		valid, err := json.Marshal(privacySettingsFixture())
		if err != nil {
			t.Fatal("marshal settings fixture")
		}
		cases := []struct {
			name string
			raw  []byte
		}{
			{"unknown field", []byte(strings.TrimSuffix(string(valid), "}") + `,"unknown":true}`)},
			{"duplicate field", []byte(strings.TrimSuffix(string(valid), "}") + `,"enabled":true}`)},
			{"invalid utf8", bytes.Replace(valid, []byte(`"words":[]`), []byte("\"words\":[\"\xff\"]"), 1)},
			{"null map", bytes.Replace(valid, []byte(`"categories":{}`), []byte(`"categories":null`), 1)},
			{"null slice", bytes.Replace(valid, []byte(`"words":[]`), []byte(`"words":null`), 1)},
			{"wrong bool", bytes.Replace(valid, []byte(`"secrets":true`), []byte(`"secrets":1`), 1)},
			{"wrong string", bytes.Replace(valid, []byte(`"words":[]`), []byte(`"words":"x"`), 1)},
			{"missing field", bytes.Replace(valid, []byte(`"secrets":true,`), nil, 1)},
			{"null settings", []byte(`null`)},
		}
		for _, tc := range cases {
			var got Settings
			if err := json.Unmarshal(tc.raw, &got); err == nil {
				t.Fatalf("%s: accepted malformed settings", tc.name)
			}
		}

		update := validUpdateJSON(t, "revision", privacySettingsFixture())
		updateWithRepair, err := json.Marshal(UpdateRequest{BaseRevision: "revision", Settings: privacySettingsFixture(), RepairKey: true})
		if err != nil {
			t.Fatal("marshal repair fixture")
		}
		updateCases := []struct {
			name string
			raw  []byte
		}{
			{"unknown envelope field", []byte(strings.TrimSuffix(string(update), "}") + `,"extra":true}`)},
			{"duplicate envelope field", []byte(strings.TrimSuffix(string(update), "}") + `,"base_revision":"other"}`)},
			{"missing settings", []byte(`{"base_revision":"revision","repair_key":false}`)},
			{"null repair flag", bytes.Replace(updateWithRepair, []byte(`"repair_key":true`), []byte(`"repair_key":null`), 1)},
			{"invalid utf8", append(append([]byte{}, update...), 0xff)},
		}
		for _, tc := range updateCases {
			if _, err := DecodeUpdateRequest(tc.raw); err == nil {
				t.Fatalf("%s: accepted malformed update", tc.name)
			}
		}
	})

	t.Run("request size boundary", func(t *testing.T) {
		base := validUpdateJSON(t, "revision", privacySettingsFixture())
		exact := append(append([]byte{}, base...), bytes.Repeat([]byte(" "), MaxUpdateRequestBytes-len(base))...)
		if len(exact) != MaxUpdateRequestBytes {
			t.Fatalf("fixture length = %d", len(exact))
		}
		if _, err := DecodeUpdateRequest(exact); err != nil {
			t.Fatalf("exactly bounded update rejected: %v", err)
		}
		over := append(append([]byte{}, exact...), ' ')
		if _, err := DecodeUpdateRequest(over); err == nil {
			t.Fatal("over-budget update accepted")
		}
	})

	t.Run("semantic boundaries", func(t *testing.T) {
		repo := mustOpenPrivacy(t, filepath.Join(t.TempDir(), "state"))
		base := repo.Inspect().Revision
		base = updateWithSettings(t, repo, base, func(s *Settings) {
			s.Words = make([]string, 200)
			for i := range s.Words {
				s.Words[i] = fmt.Sprintf("word-%03d", i)
			}
		}).Revision
		if _, err := repo.Update(context.Background(), UpdateRequest{BaseRevision: base, Settings: func() Settings {
			s := repo.Inspect().Settings
			s.Words = append(s.Words, "one-too-many")
			return s
		}()}); err == nil || StatusCode(err) != http.StatusBadRequest {
			t.Fatalf("201 words: err = %v, want 400", err)
		}

		base = updateWithSettings(t, repo, base, func(s *Settings) {
			s.Words = []string{strings.Repeat("w", 256)}
		}).Revision
		if _, err := repo.Update(context.Background(), UpdateRequest{BaseRevision: base, Settings: func() Settings {
			s := repo.Inspect().Settings
			s.Words = []string{strings.Repeat("w", 257)}
			return s
		}()}); err == nil || StatusCode(err) != http.StatusBadRequest {
			t.Fatalf("257-byte word: err = %v, want 400", err)
		}

		base = updateWithSettings(t, repo, base, func(s *Settings) {
			s.Allow = make([]string, 200)
			for i := range s.Allow {
				s.Allow[i] = fmt.Sprintf("allow-%03d@example.test", i)
			}
		}).Revision
		if _, err := repo.Update(context.Background(), UpdateRequest{BaseRevision: base, Settings: func() Settings {
			s := repo.Inspect().Settings
			s.Allow = append(s.Allow, "extra@example.test")
			return s
		}()}); err == nil || StatusCode(err) != http.StatusBadRequest {
			t.Fatalf("201 allow values: err = %v, want 400", err)
		}

		base = updateWithSettings(t, repo, base, func(s *Settings) {
			s.Rules = make([]Rule, 32)
			for i := range s.Rules {
				s.Rules[i] = Rule{Kind: fmt.Sprintf("KIND_%02d", i), Prefix: fmt.Sprintf("pre-%02d", i)}
			}
		}).Revision
		if _, err := repo.Update(context.Background(), UpdateRequest{BaseRevision: base, Settings: func() Settings {
			s := repo.Inspect().Settings
			s.Rules = append(s.Rules, Rule{Kind: "KIND_32", Prefix: "pre-32"})
			return s
		}()}); err == nil || StatusCode(err) != http.StatusBadRequest {
			t.Fatalf("33 rules: err = %v, want 400", err)
		}

		checkRule := func(name string, rule Rule, wantOK bool) {
			t.Helper()
			s := repo.Inspect().Settings
			s.Rules = []Rule{rule}
			_, err := repo.Update(context.Background(), UpdateRequest{BaseRevision: repo.Inspect().Revision, Settings: s})
			if wantOK && err != nil {
				t.Fatalf("%s rejected: %v", name, err)
			}
			if !wantOK && (err == nil || StatusCode(err) != http.StatusBadRequest) {
				t.Fatalf("%s: err = %v, want 400", name, err)
			}
		}
		checkRule("kind 24", Rule{Kind: "A" + strings.Repeat("B", 23), Prefix: "abc"}, true)
		checkRule("kind 25", Rule{Kind: "A" + strings.Repeat("B", 24), Prefix: "abc"}, false)
		checkRule("kind non-ascii", Rule{Kind: "密钥", Prefix: "abc"}, false)
		checkRule("prefix 3", Rule{Kind: "K", Prefix: "abc"}, true)
		checkRule("prefix 64", Rule{Kind: "K", Prefix: strings.Repeat("p", 64)}, true)
		checkRule("prefix 2", Rule{Kind: "K", Prefix: "ab"}, false)
		checkRule("prefix 65", Rule{Kind: "K", Prefix: strings.Repeat("p", 65)}, false)
		checkRule("prefix and regex", Rule{Kind: "K", Prefix: "abc", Regex: "abc"}, false)
		checkRule("empty rule", Rule{Kind: "K"}, false)
		checkRule("regex 300", Rule{Kind: "K", Regex: strings.Repeat("a", 300)}, true)
		checkRule("regex 301", Rule{Kind: "K", Regex: strings.Repeat("a", 301)}, false)
		checkRule("invalid regex", Rule{Kind: "K", Regex: "["}, false)
		checkRule("empty-match regex", Rule{Kind: "K", Regex: "a*"}, false)

		s := repo.Inspect().Settings
		s.Actions = map[string]string{"API_KEY": "ignore"}
		if _, err := repo.Update(context.Background(), UpdateRequest{BaseRevision: repo.Inspect().Revision, Settings: s}); err == nil || StatusCode(err) != http.StatusBadRequest {
			t.Fatalf("invalid action: err = %v, want 400", err)
		}
		for _, action := range []string{"mask", "warn", "block"} {
			base = updateWithSettings(t, repo, repo.Inspect().Revision, func(s *Settings) {
				s.Actions = map[string]string{"API_KEY": action}
			}).Revision
		}
		s = repo.Inspect().Settings
		s.Categories = map[string]bool{"not-a-category": true}
		if _, err := repo.Update(context.Background(), UpdateRequest{BaseRevision: base, Settings: s}); err == nil || StatusCode(err) != http.StatusBadRequest {
			t.Fatalf("unknown category: err = %v, want 400", err)
		}
	})

	t.Run("values are trimmed deduplicated and canonical", func(t *testing.T) {
		repo := mustOpenPrivacy(t, filepath.Join(t.TempDir(), "state"))
		s := repo.Inspect().Settings
		s.Words = []string{" alpha ", "alpha", "beta", " "}
		s.Allow = []string{" Alpha@Example.test ", "alpha@example.TEST", "beta", ""}
		s.UnmaskedProviders = []string{" local ", "local", ""}
		s.Actions = map[string]string{"api key": " WARN "}
		s.Rules = []Rule{{Kind: " gw key ", Prefix: "gw_"}, {Kind: "GW_KEY", Prefix: "gw_"}}
		got := updateWithSettings(t, repo, repo.Inspect().Revision, func(dst *Settings) { *dst = s })
		if strings.Join(got.Settings.Words, ",") != "alpha,beta" {
			t.Fatalf("words were not normalized: %v", got.Settings.Words)
		}
		if strings.Join(got.Settings.Allow, ",") != "Alpha@Example.test,beta" {
			t.Fatalf("allow values were not case-folded/deduplicated: %v", got.Settings.Allow)
		}
		if strings.Join(got.Settings.UnmaskedProviders, ",") != "local" {
			t.Fatalf("providers were not normalized: %v", got.Settings.UnmaskedProviders)
		}
		if got.Settings.Actions["API_KEY"] != "warn" {
			t.Fatalf("action key/value not canonical: %v", got.Settings.Actions)
		}
		if len(got.Settings.Rules) != 1 || got.Settings.Rules[0].Kind != "GW_KEY" {
			t.Fatalf("rules not canonicalized/deduplicated: %v", got.Settings.Rules)
		}
	})

	t.Run("caller mutation cannot change published state", func(t *testing.T) {
		repo := mustOpenPrivacy(t, filepath.Join(t.TempDir(), "state"))
		in := repo.Inspect().Settings
		in.Categories = map[string]bool{"ip": true}
		in.Actions = map[string]string{"API_KEY": "warn"}
		in.Words = []string{"ALPHA"}
		in.Allow = []string{"alpha@example.test"}
		in.Rules = []Rule{{Kind: "GW_KEY", Prefix: "gw_"}}
		got, err := repo.Update(context.Background(), UpdateRequest{BaseRevision: repo.Inspect().Revision, Settings: in})
		if err != nil {
			t.Fatalf("update: %v", err)
		}
		p := repo.Freeze()

		in.Categories["ip"] = false
		in.Categories["new"] = true
		in.Actions["API_KEY"] = "block"
		in.Words[0] = "CHANGED"
		in.Allow[0] = "changed@example.test"
		in.Rules[0].Prefix = "changed_"

		snap := repo.Inspect()
		if !snap.Settings.Categories["ip"] || snap.Settings.Actions["API_KEY"] != "warn" ||
			snap.Settings.Words[0] != "ALPHA" || snap.Settings.Allow[0] != "alpha@example.test" ||
			snap.Settings.Rules[0].Prefix != "gw_" {
			t.Fatal("caller mutation changed the repository snapshot")
		}
		if _, ok := snap.Settings.Categories["new"]; ok {
			t.Fatal("caller-added category appeared in the snapshot")
		}
		if p.data.settings.Words[0] != "ALPHA" || p.data.settings.Rules[0].Prefix != "gw_" {
			t.Fatal("caller mutation changed the frozen policy")
		}
		snap.Settings.Words[0] = "CHANGED"
		snap.Settings.Categories["ip"] = false
		if repo.Inspect().Settings.Words[0] != "ALPHA" || !repo.Inspect().Settings.Categories["ip"] {
			t.Fatal("mutating a returned snapshot changed repository state")
		}
		if got.Revision == "" {
			t.Fatal("empty revision")
		}
	})

	t.Run("safe formatting", func(t *testing.T) {
		const sentinel = "PRIVACY_FORMAT_SENTINEL_7d31"
		const revisionSentinel = "PRIVACY_REVISION_SENTINEL_9a4e"
		s := privacySettingsFixture()
		s.Words = []string{sentinel}
		s.Allow = []string{sentinel}
		s.Rules = []Rule{{Kind: "GW_KEY", Prefix: sentinel}}
		u := UpdateRequest{BaseRevision: revisionSentinel, Settings: s}
		snap := Snapshot{Revision: "r1", Available: true, Settings: s, WarningCode: sentinel}
		p := Policy{revision: "r1", data: &policyData{settings: s}}
		err := &Error{Code: CodeInvalid}
		for _, got := range []string{
			fmt.Sprintf("%v", s), fmt.Sprintf("%#v", s), fmt.Sprintf("%v", u), fmt.Sprintf("%#v", u),
			fmt.Sprintf("%v", snap), fmt.Sprintf("%#v", snap), fmt.Sprintf("%v", p), fmt.Sprintf("%#v", p),
			err.Error(), fmt.Sprintf("%#v", err),
		} {
			if strings.Contains(got, sentinel) || strings.Contains(got, revisionSentinel) {
				t.Fatal("safe formatting leaked supplied policy text")
			}
		}
		if !strings.Contains(snap.String(), `warning_code:"unknown"`) {
			t.Fatalf("unknown warning was not projected safely: %s", snap.String())
		}
		_, decodeErr := DecodeUpdateRequest([]byte(
			`{"base_revision":"` + revisionSentinel + `","settings":{},"unknown":"` + sentinel + `"}`,
		))
		if decodeErr == nil || strings.Contains(decodeErr.Error(), sentinel) || strings.Contains(decodeErr.Error(), revisionSentinel) {
			t.Fatal("fixed decode error echoed supplied policy text")
		}
	})
}
