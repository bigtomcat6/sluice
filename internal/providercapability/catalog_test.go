package providercapability

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
)

const wantCatalogError = "invalid capability catalog"

const notAssessedEvidence = "not_assessed_in_modelrouter"

// testCapabilityKeys is the approved 17-key matrix, written independently of
// production constants so a production rename or omission shows up as a test
// failure instead of silently moving both sides together.
var testCapabilityKeys = []string{
	"authentication",
	"refresh",
	"model_discovery",
	"model_metadata",
	"model_selection",
	"request_protocol",
	"streaming",
	"tools",
	"reasoning",
	"usage",
	"decision",
	"quota",
	"balance",
	"checkin",
	"pricing",
	"promotions",
	"availability",
}

// validCatalog builds the single-entry synthetic descriptor named by the task
// brief. Every capability is explicitly unverified: this fixture validates the
// offline descriptor syntax, not real upstream capability.
func validCatalog(t *testing.T) Catalog {
	t.Helper()
	capabilities := make(map[string]Capability, len(testCapabilityKeys))
	for _, key := range testCapabilityKeys {
		capabilities[key] = Capability{
			Status:   "unverified",
			Evidence: notAssessedEvidence,
		}
	}
	return Catalog{
		SchemaVersion:  1,
		SourceRevision: "fbeed7e7f",
		Entries: []Entry{{
			ID:            "synthetic",
			Group:         "api_vendor",
			Name:          "Synthetic",
			RuntimePreset: "",
			RelatedIDs:    []string{},
			Capabilities:  capabilities,
		}},
	}
}

func validCatalogJSON(t *testing.T) []byte {
	t.Helper()
	return marshalCatalogJSON(t, validCatalog(t))
}

func marshalCatalogJSON(t *testing.T, catalog Catalog) []byte {
	t.Helper()
	raw, err := json.Marshal(catalog)
	if err != nil {
		t.Fatalf("marshal fixture: %v", err)
	}
	return raw
}

func assertInvalidCatalog(t *testing.T, raw []byte) {
	t.Helper()
	_, err := Decode(raw)
	if err == nil {
		t.Fatal("Decode accepted an invalid catalog")
	}
	if err.Error() != wantCatalogError {
		t.Fatalf("Decode error = %q, want constant %q", err, wantCatalogError)
	}
}

func decodeDocument(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode fixture document: %v", err)
	}
	return doc
}

func encodeDocument(t *testing.T, doc map[string]any) []byte {
	t.Helper()
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("encode fixture document: %v", err)
	}
	return raw
}

func valueObject(t *testing.T, value any) map[string]any {
	t.Helper()
	object, ok := value.(map[string]any)
	if !ok {
		t.Fatalf("fixture value is %T, want object", value)
	}
	return object
}

func valueArray(t *testing.T, value any) []any {
	t.Helper()
	array, ok := value.([]any)
	if !ok {
		t.Fatalf("fixture value is %T, want array", value)
	}
	return array
}

func firstEntryDocument(t *testing.T, doc map[string]any) map[string]any {
	t.Helper()
	entries := valueArray(t, doc["entries"])
	if len(entries) == 0 {
		t.Fatal("fixture has no entries")
	}
	return valueObject(t, entries[0])
}

func firstCapabilityDocument(t *testing.T, entry map[string]any) map[string]any {
	t.Helper()
	capabilities := valueObject(t, entry["capabilities"])
	return valueObject(t, capabilities["authentication"])
}

func mutateValidCatalog(t *testing.T, mutate func(*testing.T, map[string]any)) []byte {
	t.Helper()
	doc := decodeDocument(t, validCatalogJSON(t))
	mutate(t, doc)
	return encodeDocument(t, doc)
}

func missingTopField(field string) func(*testing.T) []byte {
	return func(t *testing.T) []byte {
		return mutateValidCatalog(t, func(_ *testing.T, doc map[string]any) {
			delete(doc, field)
		})
	}
}

func missingEntryField(field string) func(*testing.T) []byte {
	return func(t *testing.T) []byte {
		return mutateValidCatalog(t, func(t *testing.T, doc map[string]any) {
			delete(firstEntryDocument(t, doc), field)
		})
	}
}

func missingCapabilityField(field string) func(*testing.T) []byte {
	return func(t *testing.T) []byte {
		return mutateValidCatalog(t, func(t *testing.T, doc map[string]any) {
			delete(firstCapabilityDocument(t, firstEntryDocument(t, doc)), field)
		})
	}
}

func nullTopField(field string) func(*testing.T) []byte {
	return topField(field, nil)
}

func nullEntryField(field string) func(*testing.T) []byte {
	return entryField(field, nil)
}

func nullCapabilityField(field string) func(*testing.T) []byte {
	return capabilityField(field, nil)
}

func topField(field string, value any) func(*testing.T) []byte {
	return func(t *testing.T) []byte {
		return mutateValidCatalog(t, func(_ *testing.T, doc map[string]any) {
			doc[field] = value
		})
	}
}

func entryField(field string, value any) func(*testing.T) []byte {
	return func(t *testing.T) []byte {
		return mutateValidCatalog(t, func(t *testing.T, doc map[string]any) {
			firstEntryDocument(t, doc)[field] = value
		})
	}
}

func capabilityField(field string, value any) func(*testing.T) []byte {
	return func(t *testing.T) []byte {
		return mutateValidCatalog(t, func(t *testing.T, doc map[string]any) {
			firstCapabilityDocument(t, firstEntryDocument(t, doc))[field] = value
		})
	}
}

func replaceFixtureOnce(t *testing.T, old, replacement string) []byte {
	t.Helper()
	fixture := string(validCatalogJSON(t))
	if !strings.Contains(fixture, old) {
		t.Fatalf("fixture does not contain %q", old)
	}
	return []byte(strings.Replace(fixture, old, replacement, 1))
}

func catalogJSONWithEntries(t *testing.T, count int) []byte {
	t.Helper()
	catalog := validCatalog(t)
	base := catalog.Entries[0]
	entries := make([]Entry, 0, count)
	for i := 0; i < count; i++ {
		entry := base
		entry.ID = fmt.Sprintf("synthetic-%d", i)
		entries = append(entries, entry)
	}
	catalog.Entries = entries
	return marshalCatalogJSON(t, catalog)
}

func catalogJSONWithRelatedIDs(t *testing.T, count int) []byte {
	t.Helper()
	catalog := validCatalog(t)
	hub := catalog.Entries[0]
	hub.ID = "hub"
	hub.RelatedIDs = make([]string, 0, count)
	entries := []Entry{hub}
	for i := 0; i < count; i++ {
		id := fmt.Sprintf("related-%d", i)
		hub.RelatedIDs = append(hub.RelatedIDs, id)
		referenced := catalog.Entries[0]
		referenced.ID = id
		referenced.RelatedIDs = []string{}
		entries = append(entries, referenced)
	}
	entries[0] = hub
	catalog.Entries = entries
	return marshalCatalogJSON(t, catalog)
}

func TestDecodeValidCapabilityCatalog(t *testing.T) {
	got, err := Decode(validCatalogJSON(t))
	if err != nil {
		t.Fatalf("valid descriptor rejected: %v", err)
	}
	if got.SchemaVersion != 1 {
		t.Fatalf("SchemaVersion = %d, want 1", got.SchemaVersion)
	}
	if len(got.Entries) != 1 {
		t.Fatalf("len(Entries) = %d, want 1", len(got.Entries))
	}
	entry := got.Entries[0]
	if entry.ID != "synthetic" || entry.Group != "api_vendor" || entry.Name != "Synthetic" {
		t.Fatalf("entry identity = %+v", entry)
	}
	if entry.RuntimePreset != "" {
		t.Fatalf("RuntimePreset = %q, want explicit empty", entry.RuntimePreset)
	}
	if entry.RelatedIDs == nil || len(entry.RelatedIDs) != 0 {
		t.Fatalf("RelatedIDs = %#v, want non-nil empty", entry.RelatedIDs)
	}
	if len(entry.Capabilities) != len(testCapabilityKeys) {
		t.Fatalf("len(Capabilities) = %d, want %d", len(entry.Capabilities), len(testCapabilityKeys))
	}
	for _, key := range testCapabilityKeys {
		capability, ok := entry.Capabilities[key]
		if !ok {
			t.Fatalf("capability %q missing", key)
		}
		if capability.Status != "unverified" || capability.Evidence != notAssessedEvidence {
			t.Fatalf("capability %q = %+v, want unverified/not assessed", key, capability)
		}
	}

	t.Run("source revision at minimum", func(t *testing.T) {
		raw := mutateValidCatalog(t, func(t *testing.T, doc map[string]any) {
			doc["source_revision"] = "abcdef0"
		})
		if _, err := Decode(raw); err != nil {
			t.Fatalf("7-hex source revision rejected: %v", err)
		}
	})

	t.Run("source revision at maximum", func(t *testing.T) {
		raw := mutateValidCatalog(t, func(t *testing.T, doc map[string]any) {
			doc["source_revision"] = strings.Repeat("a", 40)
		})
		if _, err := Decode(raw); err != nil {
			t.Fatalf("40-hex source revision rejected: %v", err)
		}
	})

	t.Run("name and evidence at byte limits", func(t *testing.T) {
		raw := mutateValidCatalog(t, func(t *testing.T, doc map[string]any) {
			entry := firstEntryDocument(t, doc)
			entry["name"] = strings.Repeat("n", 128)
			firstCapabilityDocument(t, entry)["evidence"] = strings.Repeat("e", 512)
		})
		if _, err := Decode(raw); err != nil {
			t.Fatalf("128-byte name / 512-byte evidence rejected: %v", err)
		}
	})

	t.Run("id at minimum length", func(t *testing.T) {
		if _, err := Decode(entryField("id", "a")(t)); err != nil {
			t.Fatalf("1-byte id rejected: %v", err)
		}
	})

	t.Run("id at maximum length", func(t *testing.T) {
		raw := entryField("id", "a"+strings.Repeat("b", 63))(t) // 64 bytes
		if _, err := Decode(raw); err != nil {
			t.Fatalf("64-byte id rejected: %v", err)
		}
	})

	t.Run("128 entries", func(t *testing.T) {
		if _, err := Decode(catalogJSONWithEntries(t, 128)); err != nil {
			t.Fatalf("128 entries rejected: %v", err)
		}
	})

	t.Run("8 related ids", func(t *testing.T) {
		if _, err := Decode(catalogJSONWithRelatedIDs(t, 8)); err != nil {
			t.Fatalf("8 related ids rejected: %v", err)
		}
	})

	t.Run("input at 1 MiB", func(t *testing.T) {
		base := validCatalogJSON(t)
		const limit = 1 << 20
		if len(base) > limit {
			t.Fatalf("fixture is %d bytes, larger than the %d-byte limit", len(base), limit)
		}
		raw := append(bytes.Clone(base), bytes.Repeat([]byte(" "), limit-len(base))...)
		if len(raw) != limit {
			t.Fatalf("padded fixture is %d bytes, want %d", len(raw), limit)
		}
		if _, err := Decode(raw); err != nil {
			t.Fatalf("exactly 1 MiB rejected: %v", err)
		}
	})
}

func TestDecodeRejectsMalformedCapabilityCatalog(t *testing.T) {
	tests := []struct {
		name string
		raw  func(*testing.T) []byte
	}{
		{"empty input", func(*testing.T) []byte { return nil }},
		{"malformed json", func(*testing.T) []byte { return []byte("{") }},
		{"nonobject array", func(*testing.T) []byte { return []byte("[]") }},
		{"nonobject null", func(*testing.T) []byte { return []byte("null") }},
		{"nonobject string", func(*testing.T) []byte { return []byte(`"catalog"`) }},
		{"nonobject number", func(*testing.T) []byte { return []byte("1") }},
		{"nonobject boolean", func(*testing.T) []byte { return []byte("true") }},
		{"trailing object", func(t *testing.T) []byte {
			return append(validCatalogJSON(t), []byte(`{"second":true}`)...)
		}},
		{"duplicate top-level key", func(t *testing.T) []byte {
			return replaceFixtureOnce(t, `"schema_version":1`, `"schema_version":1,"schema_version":1`)
		}},
		{"duplicate entry key", func(t *testing.T) []byte {
			return replaceFixtureOnce(t, `"id":"synthetic"`, `"id":"synthetic","id":"synthetic"`)
		}},
		{"duplicate capability key", func(t *testing.T) []byte {
			return replaceFixtureOnce(t, `"status":"unverified"`, `"status":"unverified","status":"unverified"`)
		}},
		{"unknown top-level field", func(t *testing.T) []byte {
			return mutateValidCatalog(t, func(_ *testing.T, doc map[string]any) { doc["extra"] = true })
		}},
		{"unknown entry field", entryField("extra", true)},
		{"unknown capability field", func(t *testing.T) []byte {
			return mutateValidCatalog(t, func(t *testing.T, doc map[string]any) {
				firstCapabilityDocument(t, firstEntryDocument(t, doc))["extra"] = true
			})
		}},
		{"case-variant entry field", entryField("ID", "synthetic")},

		{"missing schema_version", missingTopField("schema_version")},
		{"missing source_revision", missingTopField("source_revision")},
		{"missing entries", missingTopField("entries")},
		{"missing entry id", missingEntryField("id")},
		{"missing entry group", missingEntryField("group")},
		{"missing entry name", missingEntryField("name")},
		{"missing entry runtime_preset", missingEntryField("runtime_preset")},
		{"missing entry related_ids", missingEntryField("related_ids")},
		{"missing entry capabilities", missingEntryField("capabilities")},
		{"missing capability status", missingCapabilityField("status")},
		{"missing capability evidence", missingCapabilityField("evidence")},

		{"null schema_version", nullTopField("schema_version")},
		{"null source_revision", nullTopField("source_revision")},
		{"null entries", nullTopField("entries")},
		{"null entry id", nullEntryField("id")},
		{"null entry group", nullEntryField("group")},
		{"null entry name", nullEntryField("name")},
		{"null entry runtime_preset", nullEntryField("runtime_preset")},
		{"null entry related_ids", nullEntryField("related_ids")},
		{"null entry capabilities", nullEntryField("capabilities")},
		{"null capability status", nullCapabilityField("status")},
		{"null capability evidence", nullCapabilityField("evidence")},

		{"schema_version string", topField("schema_version", "1")},
		{"schema_version float", topField("schema_version", 1.5)},
		{"schema_version zero", topField("schema_version", 0)},
		{"schema_version future", topField("schema_version", 2)},
		{"entries object", topField("entries", map[string]any{})},
		{"entries empty", topField("entries", []any{})},
		{"entry not object", topField("entries", []any{"synthetic"})},
		{"entry null", topField("entries", []any{nil})},
		{"related_ids not array", entryField("related_ids", "synthetic")},
		{"capabilities not object", entryField("capabilities", []any{})},
		{"capability value null", func(t *testing.T) []byte {
			return mutateValidCatalog(t, func(t *testing.T, doc map[string]any) {
				capabilities := valueObject(t, firstEntryDocument(t, doc)["capabilities"])
				capabilities["authentication"] = nil
			})
		}},

		{"source revision empty", topField("source_revision", "")},
		{"source revision uppercase", topField("source_revision", "FBEED7E7F")},
		{"source revision nonhex", topField("source_revision", "fbeed7efz")},
		{"source revision too short", topField("source_revision", "fbeed7")},
		{"source revision too long", topField("source_revision", strings.Repeat("a", 41))},

		{"name empty", entryField("name", "")},
		{"name too long", entryField("name", strings.Repeat("n", 129))},
		{"name control", entryField("name", "Synthetic\u0007")},
		{"name del control", entryField("name", "Synthetic\u007f")},
		{"evidence empty", capabilityField("evidence", "")},
		{"evidence too long", capabilityField("evidence", strings.Repeat("e", 513))},
		{"evidence control", capabilityField("evidence", "evidence\u0000")},

		{"invalid utf8", func(t *testing.T) []byte {
			fixture := validCatalogJSON(t)
			raw := bytes.Replace(fixture, []byte("Synthetic"), []byte("Synth\xffetic"), 1)
			if bytes.Equal(raw, fixture) {
				t.Fatal("fixture did not contain the replacement target")
			}
			return raw
		}},
		{"input over 1 MiB", func(t *testing.T) []byte {
			base := validCatalogJSON(t)
			const limit = (1 << 20) + 1
			if len(base) > limit {
				t.Fatalf("fixture is %d bytes, larger than the %d-byte oversized case", len(base), limit)
			}
			return append(bytes.Clone(base), bytes.Repeat([]byte(" "), limit-len(base))...)
		}},
		{"129 entries", func(t *testing.T) []byte { return catalogJSONWithEntries(t, 129) }},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assertInvalidCatalog(t, test.raw(t))
		})
	}
}

func TestDecodeRejectsInvalidCapabilityIdentityAndStatus(t *testing.T) {
	t.Run("valid", func(t *testing.T) {
		t.Run("302ai id", func(t *testing.T) {
			if _, err := Decode(entryField("id", "302ai")(t)); err != nil {
				t.Fatalf("302ai id rejected: %v", err)
			}
		})
		t.Run("all groups", func(t *testing.T) {
			for _, group := range []string{
				"api_vendor",
				"relay",
				"native_auth",
				"decision_only",
				"partner_snapshot",
				"retired_subscription",
			} {
				t.Run(group, func(t *testing.T) {
					if _, err := Decode(entryField("group", group)(t)); err != nil {
						t.Fatalf("group %q rejected: %v", group, err)
					}
				})
			}
		})
		t.Run("all runtime presets", func(t *testing.T) {
			for _, preset := range []string{"opencode-go", "commandcode", "deepseek", "openrouter"} {
				t.Run(preset, func(t *testing.T) {
					raw := mutateValidCatalog(t, func(t *testing.T, doc map[string]any) {
						entry := firstEntryDocument(t, doc)
						entry["id"] = preset
						entry["runtime_preset"] = preset
					})
					if _, err := Decode(raw); err != nil {
						t.Fatalf("matching runtime preset %q rejected: %v", preset, err)
					}
				})
			}
		})
		t.Run("all statuses with concrete evidence syntax", func(t *testing.T) {
			// Syntax-valid only: these fixtures do not assert that any claimed
			// upstream capability is real or usable.
			for _, status := range []string{"supported", "unsupported", "not_applicable", "unverified"} {
				t.Run(status, func(t *testing.T) {
					raw := mutateValidCatalog(t, func(t *testing.T, doc map[string]any) {
						capability := firstCapabilityDocument(t, firstEntryDocument(t, doc))
						capability["status"] = status
						capability["evidence"] = "synthetic offline fixture claim"
					})
					got, err := Decode(raw)
					if err != nil {
						t.Fatalf("%s with concrete evidence rejected: %v", status, err)
					}
					if got.Entries[0].Capabilities["authentication"].Status != status {
						t.Fatalf("status = %q, want %q", got.Entries[0].Capabilities["authentication"].Status, status)
					}
				})
			}
		})
	})

	t.Run("invalid", func(t *testing.T) {
		tests := []struct {
			name string
			raw  func(*testing.T) []byte
		}{
			{"duplicate id", func(t *testing.T) []byte {
				doc := decodeDocument(t, validCatalogJSON(t))
				entries := valueArray(t, doc["entries"])
				doc["entries"] = append(entries, entries[0])
				return encodeDocument(t, doc)
			}},
			{"dangling related id", entryField("related_ids", []any{"missing"})},
			{"duplicate related id", func(t *testing.T) []byte {
				raw := catalogJSONWithRelatedIDs(t, 1)
				doc := decodeDocument(t, raw)
				firstEntryDocument(t, doc)["related_ids"] = []any{"related-0", "related-0"}
				return encodeDocument(t, doc)
			}},
			{"self related id", entryField("related_ids", []any{"synthetic"})},
			{"9 related ids", func(t *testing.T) []byte { return catalogJSONWithRelatedIDs(t, 9) }},
			{"invalid group", entryField("group", "local")},
			{"empty group", entryField("group", "")},
			{"path-like id", entryField("id", "../302ai")},
			{"slash id", entryField("id", "302ai/models")},
			{"uppercase id", entryField("id", "Synthetic")},
			{"leading hyphen id", entryField("id", "-synthetic")},
			{"underscore id", entryField("id", "synthetic_id")},
			{"65-byte id", entryField("id", "a"+strings.Repeat("b", 64))},
			{"mismatched runtime preset", entryField("runtime_preset", "opencode-go")},
			{"unknown runtime preset", func(t *testing.T) []byte {
				raw := mutateValidCatalog(t, func(t *testing.T, doc map[string]any) {
					entry := firstEntryDocument(t, doc)
					entry["id"] = "custom"
					entry["runtime_preset"] = "custom"
				})
				return raw
			}},
			{"conflicting runtime preset", func(t *testing.T) []byte {
				raw := mutateValidCatalog(t, func(t *testing.T, doc map[string]any) {
					entry := firstEntryDocument(t, doc)
					entry["id"] = "deepseek"
					entry["runtime_preset"] = "commandcode"
				})
				return raw
			}},
			{"missing capability key", func(t *testing.T) []byte {
				return mutateValidCatalog(t, func(t *testing.T, doc map[string]any) {
					delete(valueObject(t, firstEntryDocument(t, doc)["capabilities"]), "availability")
				})
			}},
			{"extra capability key", func(t *testing.T) []byte {
				return mutateValidCatalog(t, func(t *testing.T, doc map[string]any) {
					valueObject(t, firstEntryDocument(t, doc)["capabilities"])["not_a_capability"] =
						map[string]any{"status": "unverified", "evidence": notAssessedEvidence}
				})
			}},
			{"unknown status", capabilityField("status", "verified")},
			{"empty status", capabilityField("status", "")},
			{"supported with not assessed evidence", capabilityField("status", "supported")},
			{"unsupported with not assessed evidence", capabilityField("status", "unsupported")},
			{"not applicable with not assessed evidence", capabilityField("status", "not_applicable")},
		}

		for _, test := range tests {
			t.Run(test.name, func(t *testing.T) {
				assertInvalidCatalog(t, test.raw(t))
			})
		}
	})
}

// testInventoryGroups is the approved appendix A order. The expected fixture
// was hand-checked from that appendix, not generated from the production
// catalog JSON.
var testInventoryGroups = []string{
	"api_vendor",
	"relay",
	"native_auth",
	"decision_only",
	"partner_snapshot",
	"retired_subscription",
}

var testInventoryCounts = map[string]int{
	"api_vendor":           32,
	"relay":                16,
	"native_auth":          6,
	"decision_only":        5,
	"partner_snapshot":     6,
	"retired_subscription": 13,
}

func loadExpectedInventory(t *testing.T) map[string][]string {
	t.Helper()
	raw, err := os.ReadFile("testdata/expected-inventory.json")
	if err != nil {
		t.Fatalf("read expected inventory: %v", err)
	}
	var inventory map[string][]string
	if err := json.Unmarshal(raw, &inventory); err != nil {
		t.Fatalf("decode expected inventory: %v", err)
	}
	if len(inventory) != len(testInventoryGroups) {
		t.Fatalf("expected inventory has %d groups, want %d", len(inventory), len(testInventoryGroups))
	}
	for _, group := range testInventoryGroups {
		ids, ok := inventory[group]
		if !ok {
			t.Fatalf("expected inventory is missing group %q", group)
		}
		if len(ids) != testInventoryCounts[group] {
			t.Fatalf("expected %q has %d ids, want %d", group, len(ids), testInventoryCounts[group])
		}
	}
	return inventory
}

func loadCatalog(t *testing.T) Catalog {
	t.Helper()
	catalog, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return catalog
}

func catalogEntryByID(t *testing.T, catalog Catalog, id string) Entry {
	t.Helper()
	for _, entry := range catalog.Entries {
		if entry.ID == id {
			return entry
		}
	}
	t.Fatalf("catalog is missing entry %q", id)
	return Entry{}
}

func TestLoadCanonicalInventory(t *testing.T) {
	expected := loadExpectedInventory(t)
	catalog := loadCatalog(t)

	if catalog.SchemaVersion != 1 {
		t.Fatalf("SchemaVersion = %d, want 1", catalog.SchemaVersion)
	}
	if catalog.SourceRevision != "fbeed7e7f" {
		t.Fatalf("SourceRevision = %q, want fbeed7e7f", catalog.SourceRevision)
	}
	if len(catalog.Entries) != 78 {
		t.Fatalf("len(Entries) = %d, want 78", len(catalog.Entries))
	}

	seen := make(map[string]struct{}, len(catalog.Entries))
	at := 0
	for _, group := range testInventoryGroups {
		for _, id := range expected[group] {
			if at >= len(catalog.Entries) {
				t.Fatalf("catalog ended before expected entry %q", id)
			}
			entry := catalog.Entries[at]
			if entry.ID != id {
				t.Fatalf("Entries[%d].ID = %q, want %q", at, entry.ID, id)
			}
			if entry.Group != group {
				t.Fatalf("entry %q group = %q, want %q", id, entry.Group, group)
			}
			if _, duplicate := seen[entry.ID]; duplicate {
				t.Fatalf("duplicate catalog id %q", entry.ID)
			}
			seen[entry.ID] = struct{}{}
			at++
		}
	}
	if at != len(catalog.Entries) {
		t.Fatalf("catalog has %d entries beyond the expected inventory", len(catalog.Entries)-at)
	}

	for _, excluded := range []string{"ollama", "lmstudio", "omlx", "mlx-serve", "remote-magpie"} {
		if _, ok := seen[excluded]; ok {
			t.Fatalf("catalog includes excluded local source %q", excluded)
		}
	}
}

func TestLoadDoesNotClaimAdaptersImplemented(t *testing.T) {
	catalog := loadCatalog(t)
	presets := make(map[string]string)
	for _, entry := range catalog.Entries {
		if entry.RuntimePreset != "" {
			presets[entry.ID] = entry.RuntimePreset
		}
		if len(entry.Capabilities) != len(testCapabilityKeys) {
			t.Fatalf("entry %q has %d capabilities, want %d", entry.ID, len(entry.Capabilities), len(testCapabilityKeys))
		}
		for _, key := range testCapabilityKeys {
			capability, ok := entry.Capabilities[key]
			if !ok {
				t.Fatalf("entry %q is missing capability %q", entry.ID, key)
			}
			if capability.Status != "unverified" {
				t.Fatalf("entry %q capability %q status = %q, want unverified", entry.ID, key, capability.Status)
			}
			if capability.Evidence != notAssessedEvidence {
				t.Fatalf("entry %q capability %q evidence = %q, want %q", entry.ID, key, capability.Evidence, notAssessedEvidence)
			}
		}
	}

	wantPresets := map[string]string{
		"opencode-go": "opencode-go",
		"commandcode": "commandcode",
		"deepseek":    "deepseek",
		"openrouter":  "openrouter",
	}
	if !reflect.DeepEqual(presets, wantPresets) {
		t.Fatalf("runtime presets = %#v, want %#v", presets, wantPresets)
	}

	distinctPairs := []struct {
		left, leftGroup   string
		right, rightGroup string
	}{
		{"commandcode", "relay", "commandcode-plan", "retired_subscription"},
		{"xiaomi", "api_vendor", "mimo-app", "retired_subscription"},
		{"xai", "api_vendor", "grok", "retired_subscription"},
	}
	for _, pair := range distinctPairs {
		left := catalogEntryByID(t, catalog, pair.left)
		right := catalogEntryByID(t, catalog, pair.right)
		if left.Group != pair.leftGroup {
			t.Fatalf("%q group = %q, want %q", left.ID, left.Group, pair.leftGroup)
		}
		if right.Group != pair.rightGroup {
			t.Fatalf("%q group = %q, want %q", right.ID, right.Group, pair.rightGroup)
		}
	}
}

func TestLoadPartnerReferencesDoNotMergeIdentity(t *testing.T) {
	catalog := loadCatalog(t)
	kimi := catalogEntryByID(t, catalog, "kimi")
	if kimi.Group != "partner_snapshot" {
		t.Fatalf("kimi group = %q, want partner_snapshot", kimi.Group)
	}
	wantRelated := []string{"moonshot", "moonshot-cn", "kimi-code", "kimi-code-cn"}
	if !reflect.DeepEqual(kimi.RelatedIDs, wantRelated) {
		t.Fatalf("kimi related_ids = %#v, want %#v", kimi.RelatedIDs, wantRelated)
	}
	for _, id := range wantRelated {
		related := catalogEntryByID(t, catalog, id)
		if related.Group != "api_vendor" {
			t.Fatalf("%q group = %q, want api_vendor", id, related.Group)
		}
		if len(related.RelatedIDs) != 0 {
			t.Fatalf("related entry %q has related_ids %#v, want none", id, related.RelatedIDs)
		}
	}
	for _, entry := range catalog.Entries {
		if entry.ID != "kimi" && len(entry.RelatedIDs) != 0 {
			t.Fatalf("only kimi may reference related ids; %q has %#v", entry.ID, entry.RelatedIDs)
		}
	}
}

func TestLoadReturnsIndependentValues(t *testing.T) {
	first := loadCatalog(t)
	if len(first.Entries) != 78 {
		t.Fatalf("len(Entries) = %d, want 78", len(first.Entries))
	}
	originalID := first.Entries[0].ID
	originalName := first.Entries[0].Name
	originalRefresh := first.Entries[0].Capabilities["refresh"]
	kimiAt := -1
	for i, entry := range first.Entries {
		if entry.ID == "kimi" {
			kimiAt = i
			break
		}
	}
	if kimiAt < 0 {
		t.Fatal("catalog is missing kimi")
	}
	if len(first.Entries[kimiAt].RelatedIDs) == 0 {
		t.Fatal("catalog kimi has no related ids")
	}

	first.Entries[0].ID = "mutated"
	first.Entries[0].Name = "Mutated"
	first.Entries[0].Capabilities["refresh"] = Capability{Status: "supported", Evidence: "mutated"}
	delete(first.Entries[0].Capabilities, "availability")
	first.Entries[kimiAt].RelatedIDs[0] = "mutated"
	first.Entries = first.Entries[:1]

	second := loadCatalog(t)
	if len(second.Entries) != 78 {
		t.Fatalf("second Load len(Entries) = %d, want 78", len(second.Entries))
	}
	if second.Entries[0].ID != originalID {
		t.Fatalf("second Load Entries[0].ID = %q, want %q", second.Entries[0].ID, originalID)
	}
	if second.Entries[0].Name != originalName {
		t.Fatalf("second Load Entries[0].Name = %q, want %q", second.Entries[0].Name, originalName)
	}
	if got := second.Entries[0].Capabilities["refresh"]; got != originalRefresh {
		t.Fatalf("second Load refresh = %+v, want %+v", got, originalRefresh)
	}
	if len(second.Entries[0].Capabilities) != len(testCapabilityKeys) {
		t.Fatalf("second Load has %d capabilities, want %d", len(second.Entries[0].Capabilities), len(testCapabilityKeys))
	}
	secondKimi := catalogEntryByID(t, second, "kimi")
	if secondKimi.RelatedIDs[0] != "moonshot" {
		t.Fatalf("second Load kimi related_ids[0] = %q, want moonshot", secondKimi.RelatedIDs[0])
	}
}
