package testfixture

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
)

func object(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	if len(raw) == 0 {
		t.Fatal("missing expected fixture members and identities")
	}
	var v map[string]any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestFixtureIntegrity(t *testing.T) {
	cases := []Case{Synthetic(), Incident(), GoBoundary(1), GoBoundary(2), GoBoundary(3)}
	corpusRaw, err := os.ReadFile("../../testdata/corpus.cj2")
	if err != nil {
		t.Fatal(err)
	}
	corpus := object(t, corpusRaw)
	if corpus["fixture_scope"] != "PUBLIC_SYNTHETIC_NOT_OPERATIONAL_AUTHORITY" {
		t.Fatal("unlabelled synthetic corpus")
	}
	corpusCases := corpus["cases"].([]any)
	if len(corpusCases) != len(cases) {
		t.Fatal("corpus count mismatch")
	}
	wants := []string{"2b9c1c800a857de624234e8c1f742786d58003e3ecb77e05a0b5fac3157e973e", "b4f9382630e739b19b9989ce3b4fa2e05928a55679115b66ae46e56daf2c7508", "f86ce9c0f425b4f536d9feb2e9480145bf9972544443319368a9a690cc56d4b7", "4cd595041729d72d86ca59b1361dbaa85110fbc8ff6aa1b8b22397b98fe800e8", "70f1a9c7eed66fc8daf6d689e01f18b778e47d0b395f244c09e2da4455769043"}
	seed, _ := hex.DecodeString("c5aa8df43f9f837bedb7442f31dcb7b166d38535076f094b85ce3a2e0b4458f7") // Published RFC8032 TEST3, not a private key.
	private := ed25519.NewKeyFromSeed(seed)
	wantPublic, _ := hex.DecodeString("fc51cd8e6218a1a38da47ed00230f0580816ed13ba3303ac5deb911548908025")
	if !bytes.Equal(private.Public().(ed25519.PublicKey), wantPublic) {
		t.Fatal("RFC public vector mismatch")
	}
	for i, c := range cases {
		row := corpusCases[i].(map[string]any)
		for field, raw := range map[string][]byte{"Bundle": c.Bundle, "Registry": c.Registry, "Observation": c.Observation, "ExpectedProjection": c.ExpectedProjection} {
			data, err := base64.StdEncoding.Strict().DecodeString(row[field].(string))
			if err != nil {
				t.Fatal(err)
			}
			sha := sha256.Sum256(raw)
			if !bytes.Equal(data, raw) || row[field+"_sha256"] != hex.EncodeToString(sha[:]) {
				t.Fatal("independent corpus byte/hash mismatch", field)
			}
		}
		m, mm := members(t, c)
		h := sha256.Sum256(c.Bundle)
		if hex.EncodeToString(h[:]) != wants[i] {
			t.Fatal("independent reference byte pin mismatch", i)
		}
		p := object(t, c.ExpectedProjection)
		r := object(t, c.Registry)
		var wire struct{ Manifest json.RawMessage }
		if err := json.Unmarshal(c.Bundle, &wire); err != nil {
			t.Fatal(err)
		}
		manifestSHA := sha256.Sum256(wire.Manifest)
		if r["manifest_sha256"] != hex.EncodeToString(manifestSHA[:]) || p["manifest_sha256"] != r["manifest_sha256"] {
			t.Fatal("independent manifest SHA mismatch")
		}
		build, _ := json.Marshal(r["expected_build"])
		observed, _ := json.Marshal(object(t, c.Observation))
		if !bytes.Equal(build, observed) {
			t.Fatal("literal synthetic build/observation mismatch")
		}
		input := sha256.Sum256(append([]byte("HARD_AUDIT_BYTE_BUNDLE_V2\x00"), c.Bundle...))
		if p["input_digest"] != hex.EncodeToString(input[:]) || r["input_sha256"] != p["input_digest"] {
			t.Fatal("input domain mismatch")
		}
		for _, v := range m["files"].([]any) {
			entry := v.(map[string]any)
			raw := mm[entry["logical_name"].(string)]
			sha := sha256.Sum256(raw)
			if entry["byte_size"] != float64(len(raw)) || entry["sha256"] != hex.EncodeToString(sha[:]) {
				t.Fatal("member byte binding mismatch")
			}
		}
		checks := p["checks"].(map[string]any)
		for j, name := range []string{"CANONICAL_WIRE", "EXACT_MEMBERS", "SCHEMAS", "ARTIFACT_PINS", "NEW_GO_ED25519", "PRIOR_RECEIPTS", "PROVIDER_GO_GATE", "TIME_BOUNDARY"} {
			want := "NOT_APPLICABLE"
			if i >= 2 || j < 4 || i == 1 && j == 5 {
				want = "PASS"
			}
			if checks[name] != want {
				t.Fatal("independent check predicate mismatch", i, name)
			}
		}
		if len(p["error_codes"].([]any)) != 0 {
			t.Fatal("positive projection errors")
		}
		if i < 2 {
			continue
		}
		signatures := object(t, mm["signatures.json"])
		binding := r["signature_binding"].(map[string]any)
		provenance := r["signer_provenance"].(map[string]any)
		b1, _ := json.Marshal(binding)
		b2, _ := json.Marshal(provenance["public_binding"])
		if !bytes.Equal(b1, b2) || len(binding) != 11 || len(provenance) != 7 {
			t.Fatal("signer full public provenance mismatch")
		}
		for _, v := range corpus["fixture_signer_receipts"].([]any) {
			receipt := v.(map[string]any)
			body := receipt["receipt"].(map[string]any)
			if body["fixture_scope"] != "SYNTHETIC_PUBLIC_RFC8032_NOT_REAL_GENERATION" {
				t.Fatal("real signer receipt masquerade")
			}
			pubBinding, _ := json.Marshal(body["public_binding"])
			if !bytes.Equal(pubBinding, b1) || receipt["sha256"] != provenance[body["kind"].(string)+"_sha256"] {
				t.Fatal("synthetic source receipt public binding mismatch")
			}
		}
		for _, row := range signatures["proofs"].([]any) {
			proof := row.(map[string]any)
			payload := mm[proof["payload_name"].(string)]
			message := append([]byte("T18_GO_SIGNED_PAYLOAD_V2\x00"), payload...)
			sig, err := base64.StdEncoding.Strict().DecodeString(proof["signature"].(string))
			if err != nil {
				t.Fatal(err)
			}
			pub, err := base64.StdEncoding.Strict().DecodeString(proof["public_key"].(string))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(pub, wantPublic) || !ed25519.Verify(pub, message, sig) || !bytes.Equal(sig, ed25519.Sign(private, message)) {
				t.Fatal("Go stdlib public-vector signature mismatch")
			}
		}
	}
}

func TestFixtureMutations(t *testing.T) {
	c := Synthetic()
	for _, d := range []string{"wire-trailing-lf", "wire-bool-version", "registry-extra-key", "observation-missing"} {
		t.Run(d, func(t *testing.T) {
			m := Mutate(c, d)
			if len(m.Bundle) == 0 || len(m.Registry) == 0 {
				t.Fatal("mutation erased fixture instead of changing one dimension")
			}
			if len(m.ExpectedProjection) != 0 {
				t.Fatal("mutated fixture borrowed positive expected projection")
			}
			switch d {
			case "wire-trailing-lf":
				if !bytes.Equal(m.Bundle, append(append([]byte(nil), c.Bundle...), '\n')) {
					t.Fatal("wrong LF mutation")
				}
			case "wire-bool-version":
				if !bytes.Contains(m.Bundle, []byte(`"version":true`)) {
					t.Fatal("wrong bool mutation")
				}
			case "registry-extra-key":
				v := object(t, m.Registry)
				canonical, err := json.Marshal(v) // TEST ONLY: these literal registries use ASCII keys/strings.
				if err != nil || !bytes.Equal(canonical, m.Registry) {
					t.Fatal("unknown-key mutation also changed canonical encoding")
				}
				if v["aaa_extra"] != true {
					t.Fatal("missing canonical-only unknown registry key")
				}
				delete(v, "aaa_extra")
				original, _ := json.Marshal(v)
				if !bytes.Equal(original, c.Registry) || !bytes.Equal(m.Bundle, c.Bundle) || !bytes.Equal(m.Observation, c.Observation) {
					t.Fatal("unknown-key mutation changed other inputs")
				}
			case "observation-missing":
				if string(m.Observation) != "null" {
					t.Fatal("wrong missing observation mutation")
				}
			}
		})
	}
	for _, c := range []Case{Synthetic(), Incident(), GoBoundary(1), GoBoundary(2), GoBoundary(3)} {
		m := Mutate(c, "registry-extra-key")
		v := object(t, m.Registry)
		canonical, _ := json.Marshal(v)
		if !bytes.Equal(canonical, m.Registry) {
			t.Fatal("noncanonical registry mutation for a full profile")
		}
		delete(v, "aaa_extra")
		original, _ := json.Marshal(v)
		if !bytes.Equal(original, c.Registry) || !bytes.Equal(m.Bundle, c.Bundle) || !bytes.Equal(m.Observation, c.Observation) {
			t.Fatal("registry mutation changed another profile/input dimension")
		}
	}
	for _, fn := range []func(){func() { GoBoundary(0) }, func() { GoBoundary(4) }, func() { Mutate(c, "arbitrary") }} {
		func() {
			defer func() {
				if recover() == nil {
					t.Error("unsupported fixture dimension/attempt accepted")
				}
			}()
			fn()
		}()
	}
	copy := Synthetic()
	copy.Bundle[0] = 'x'
	copy.Registry[0] = 'x'
	copy.Observation[0] = 'x'
	copy.ExpectedProjection[0] = 'x'
	if !bytes.Equal(Synthetic().Bundle, c.Bundle) || !bytes.Equal(Synthetic().Registry, c.Registry) || !bytes.Equal(Synthetic().Observation, c.Observation) || !bytes.Equal(Synthetic().ExpectedProjection, c.ExpectedProjection) {
		t.Fatal("mutable fixture storage borrowed")
	}
}

func members(t *testing.T, c Case) (map[string]any, map[string][]byte) {
	t.Helper()
	e := object(t, c.Bundle)
	if e["format"] != "HARD_AUDIT_BYTE_BUNDLE" || e["version"] != float64(2) || len(e) != 4 {
		t.Fatal("wrong V2 envelope")
	}
	m := e["manifest"].(map[string]any)
	if m["candidate"] != strings.Repeat("dd", 20) || m["package_sha256"] != strings.Repeat("cc", 32) || m["audit_id"] != "AUDIT-"+strings.Repeat("22", 16) {
		t.Fatal("not synthetic identities")
	}
	out := map[string][]byte{}
	last := ""
	for _, row := range e["members"].([]any) {
		r := row.(map[string]any)
		name := r["logical_name"].(string)
		if name <= last || len(r) != 2 {
			t.Fatal("unsorted or extra member fields")
		}
		last = name
		raw, err := base64.StdEncoding.Strict().DecodeString(r["data_base64"].(string))
		if err != nil {
			t.Fatal(err)
		}
		out[name] = raw
	}
	return m, out
}

func TestFixtureIdentities(t *testing.T) {
	var history []byte
	preds := map[string]bool{}
	cases := []struct {
		name, profile string
		c             Case
		count         int
	}{
		{"synthetic", "SYNTHETIC", Synthetic(), 2}, {"incident", "INCIDENT", Incident(), 5},
		{"go1", "GO_BOUNDARY", GoBoundary(1), 8}, {"go2", "GO_BOUNDARY", GoBoundary(2), 8}, {"go3", "GO_BOUNDARY", GoBoundary(3), 8},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, mm := members(t, tc.c)
			if m["profile"] != tc.profile || len(mm) != tc.count || m["total_files"] != float64(tc.count) {
				t.Fatal("wrong role count")
			}
			r := object(t, tc.c.Registry)
			o := object(t, tc.c.Observation)
			p := object(t, tc.c.ExpectedProjection)
			if r["schema_id"] != "HAI_GO_REGISTRY_V3" || len(r) != 18 || len(o) != 10 || len(p) != 5 {
				t.Fatal("missing closed context")
			}
			if tc.profile == "SYNTHETIC" {
				if string(mm["approved-a.json"]) != `{"fixture":"a"}` || string(mm["approved-b.json"]) != `{"fixture":"b"}` {
					t.Fatal("wrong independent literal payloads")
				}
			} else {
				for _, name := range []string{"candidate-identity.json", "provider-provenance.json", "historical-index.json", "incident-closure.json", "source-clock-provenance.json"} {
					if len(mm[name]) == 0 {
						t.Fatal("missing role", name)
					}
				}
				if history != nil && !bytes.Equal(history, mm["historical-index.json"]) {
					t.Fatal("rewritten immutable history")
				}
				history = mm["historical-index.json"]
				if len(object(t, history)["entries"].([]any)) != 9 {
					t.Fatal("missing nine immutable receipts")
				}
			}
			if tc.profile == "GO_BOUNDARY" {
				goDoc := object(t, mm["go-boundary.json"])
				if goDoc["pair_attempt"] != float64(i-1) {
					t.Fatal("wrong attempt")
				}
				pred := r["ledger_predecessor"].(map[string]any)["ledger_sha256"].(string)
				if preds[pred] || pred != strings.Repeat(fmt.Sprintf("f%d", i-1), 32) {
					t.Fatal("wrong/distinct predecessor missing")
				}
				preds[pred] = true
				if r["ledger_history_anchor"].(map[string]any)["ledger_sha256"] != strings.Repeat("b0", 32) {
					t.Fatal("history baseline substituted")
				}
				if len(r["legacy_anchors"].([]any)) != 9 || len(r["request_receipts"].([]any)) != 2 {
					t.Fatal("missing external receipts")
				}
			}
		})
	}
}
