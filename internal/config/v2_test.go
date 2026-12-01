package config_test

import (
	"errors"
	"strconv"
	"strings"
	"testing"

	"sluice/internal/config"
)

func TestDocumentLegacyErrorsDoNotEcho(t *testing.T) {
	raw := []byte("schema_version = 1\nPRIVATE_UNKNOWN = \"PRIVATE_VALUE_SENTINEL\"\n")
	_, err := config.ParseSchema3(raw)
	if err == nil || strings.Contains(err.Error(), "PRIVATE_VALUE_SENTINEL") {
		t.Fatal("legacy input accepted or value echoed")
	}
}

// Product schema2 must be rejected outright: there is no compatibility branch.
func TestDocumentSchemaVariantsAreExclusive(t *testing.T) {
	raw := string(example(t))
	for _, version := range []string{"1", "2", "\"3\"", "3.0", "true"} {
		if _, err := config.ParseSchema3([]byte(strings.Replace(raw, "schema_version = 3", "schema_version = "+version, 1))); err == nil {
			t.Fatal("unsupported schema accepted", version)
		}
	}
	for _, table := range []string{"providers", "model", "models", "offerings", "routing", "targets", "prices", "session", "PRIVATE_UNKNOWN_TABLE"} {
		if _, err := config.ParseSchema3(append([]byte(raw), []byte("\n["+table+"]\n")...)); err == nil {
			t.Fatal("legacy or unknown empty table accepted", table)
		}
	}
}

// Presence, closed-schema and scalar-type boundaries of the schema-3
// declaration. The provider/model/upstream/limit cases of the old schema-2
// suite are relocation rows: they are compiler inputs now
// (configured.TestRelocatedConfigGraphValidation and
// configured.TestHotGraphDiagnosticModelPaths).
func TestSchema3PresenceUnknownAndTypes(t *testing.T) {
	raw := string(example(t))
	edits := [][2]string{
		{"schema_version = 3\n", ""},
		{"data_addr = \"127.0.0.1:8787\"\n", ""},
		{"model = \"deepseek-v4.1-flash\"\n", ""},
		{"data_addr = \"127.0.0.1:8787\"", "data_addr = 8787"},
		{"path_prefix = \"/plan\"", "path_prefix = 5"},
		{"model = \"deepseek-v4.1-flash\"", "model = \"other\""},
		{"[server]", "[server]\nprivate_unknown = \"SECRET_SENTINEL\""},
		{"[endpoints.plan]", "[endpoints.plan]\nenabled = 0"},
		{"schema_version = 3", "schema_version = 3\n[unknown_private_table]"},
		{"schema_version = 3", "schema_version = 3\n[providers.cloud-chat.unknown_private_table]"},
	}
	for n, edit := range edits {
		t.Run(strconv.Itoa(n), func(t *testing.T) {
			changed := strings.Replace(raw, edit[0], edit[1], 1)
			if changed == raw {
				t.Fatal("edit did not touch fixture")
			}
			_, err := config.ParseSchema3([]byte(changed))
			var ce *config.Error
			if err == nil || !errors.As(err, &ce) {
				t.Fatal("invalid input accepted or nonconfig error", err)
			}
			if strings.Contains(err.Error(), "SECRET_SENTINEL") {
				t.Fatal("input value echoed")
			}
		})
	}
	for _, suffix := range []string{"\n[endpoints.plan]\n", "\n[endpoints.plan]\npath_prefix = \"/duplicate\"\n", "\ndefault = \"duplicate\"\n"} {
		if _, err := config.ParseSchema3([]byte(raw + suffix)); err == nil {
			t.Fatal("duplicate accepted")
		}
	}
	if _, err := config.ParseSchema3(make([]byte, (1<<20)+1)); err == nil {
		t.Fatal("file cap ignored")
	}
}

// Declaration revisions are normalized: TOML comments and inline-table spacing
// are byte-different but not revision-relevant, while a public declaration field
// change is. Schema-3 declarations carry no private credential fields, so the
// old "private reference excluded from public revision" assertion is now a
// key-free View contract:
// configured.TestViewRevisionKeyFreeAndReferenceSensitive.
func TestSchema3DeclarationRevisionNormalization(t *testing.T) {
	raw := string(example(t))
	a, err := config.ParseSchema3([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	spaced := strings.Replace(raw, "body = { temperature = 0.2 }", "body={ temperature=0.2 }", 1)
	if spaced == raw {
		t.Fatal("edit did not touch fixture")
	}
	b, err := config.ParseSchema3([]byte("# comment\n" + spaced))
	if err != nil || a.Graph.PublicRevision() != b.Graph.PublicRevision() || a.Graph.PrivateRevision() != b.Graph.PrivateRevision() {
		t.Fatal("normalized revision", err)
	}
	c, err := config.ParseSchema3([]byte(strings.Replace(raw, "path_prefix = \"/plan\"", "path_prefix = \"/plans\"", 1)))
	if err != nil || a.Graph.PublicRevision() != c.Graph.PublicRevision() || c.LegacyPathPrefixes["plan"] != "/plans" {
		t.Fatal("legacy path affected runtime revision or was not retained for migration", err)
	}
}
