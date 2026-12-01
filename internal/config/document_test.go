package config_test

import (
	"os"
	"reflect"
	"strings"
	"testing"

	"sluice/internal/config"
	"sluice/internal/configured"
	"sluice/internal/credentials"
)

func example(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile("../../configs/example-v2.toml")
	if err != nil {
		t.Fatal("fixture read failed", err)
	}
	return b
}

func TestDocumentSchema3ClosedSchema(t *testing.T) {
	raw := example(t)
	loaded, err := config.ParseSchema3(raw)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Graph == nil || loaded.SchemaVersion != 3 || len(loaded.Graph.Endpoints()) != 3 || len(loaded.Graph.Providers()) != 0 {
		t.Fatal("loaded graph differs")
	}
	for _, ep := range loaded.Graph.Endpoints() {
		if ep.Model != "deepseek-v4.1-flash" || ep.Limit != config.DeclarationLimit || ep.Default != "" || len(ep.Upstreams) != 0 {
			t.Fatal("endpoint declaration differs", ep)
		}
	}
	for _, edit := range [][2]string{
		{`model = "deepseek-v4.1-flash"`, ""},
		{`model = "deepseek-v4.1-flash"`, `model = "other-model"`},
		{`path_prefix = "/plan"`, `path_prefix = 5`},
		{`schema_version = 3`, `schema_version = 2`},
		{`schema_version = 3`, `schema_version = true`},
		{`[server]`, "[server]\nprivate_unknown = \"PRIVATE_SENTINEL\""},
		{`[endpoints.plan]`, "[endpoints.plan]\nenabled = true"},
		{`data_addr = "127.0.0.1:8787"`, `data_addr = "127.0.0.1:08787"`},
		{`body = { temperature = 0.2 }`, `body = { model = "x" }`},
		{`body = { temperature = 0.2 }`, `body = { n = 2 }`},
	} {
		changed := strings.Replace(string(raw), edit[0], edit[1], 1)
		if changed == string(raw) {
			t.Fatal("edit did not touch the fixture")
		}
		_, err := config.ParseSchema3([]byte(changed))
		if err == nil {
			t.Fatal("invalid edit accepted", edit)
		}
		if strings.Contains(err.Error(), "PRIVATE_SENTINEL") || strings.Contains(err.Error(), "EXAMPLE_") {
			t.Fatal("error echoed private input")
		}
	}
}

// A schema-3 declaration has no private provider route fields (URL, credential
// reference, headers, provider/model bodies). Its public projection is
// normalized across comments and follows public declaration fields. The
// credential-reference privacy half is the key-free View contract
// configured.TestViewRevisionKeyFreeAndReferenceSensitive.
func TestPublicRevisionExcludesPrivateRouteFields(t *testing.T) {
	raw := example(t)
	a, err := config.ParseSchema3(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Graph.Providers()) != 0 {
		t.Fatal("schema3 declaration must not carry providers")
	}
	commented, err := config.ParseSchema3([]byte("# comment\n" + string(raw)))
	if err != nil || a.Graph.PublicRevision() != commented.Graph.PublicRevision() || a.Graph.PrivateRevision() != commented.Graph.PrivateRevision() {
		t.Fatal("comment changed declaration revision", err)
	}
	body, err := config.ParseSchema3([]byte(strings.Replace(string(raw), "temperature = 0.2", "temperature = 0.7", 1)))
	if err != nil || a.Graph.PublicRevision() == body.Graph.PublicRevision() {
		t.Fatal("endpoint body missing from public declaration revision", err)
	}
}

// TestConfiguredGraphCopiesInputs is the declaration->compiler boundary: the
// parsed declaration endpoints must be copied and must survive account-backed
// View injection without alias. The provider/model/body ownership cases of the
// old schema-2 graph suite live in configured.TestHotGraphDeepIsolation,
// configured.TestGraphCopiesAndSortsAllValues and
// configured.TestViewImmutableAndEmptyAccounts.
func TestConfiguredGraphCopiesInputs(t *testing.T) {
	loaded, err := config.ParseSchema3(example(t))
	if err != nil {
		t.Fatal(err)
	}
	eps := loaded.Graph.Endpoints()
	rev := loaded.Graph.PublicRevision()
	for i := range eps {
		eps[i].ID = "changed"
		eps[i].Body = nil
	}
	if loaded.Graph.PublicRevision() != rev {
		t.Fatal("declaration leaked through Endpoints()")
	}
	if ep, _ := loaded.Graph.Endpoint("plan"); ep.ID != "plan" {
		t.Fatal("declaration endpoint mutated")
	}

	const model = "deepseek-v4.1-flash"
	in := configured.GraphInput{
		DataAddr: loaded.Server.DataAddr, ControlAddr: loaded.Server.ControlAddr, DefaultLimit: config.DeclarationLimit,
		Providers: []configured.ProviderSpec{{
			ID: "acct", Name: "Account", API: "openai-compatible", BaseURL: "https://api.example.invalid/v1",
			Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "ACCT_KEY"},
			Models:     map[string]configured.ModelSpec{model: {WireModel: "deepseek/" + model, Limit: configured.Limit{Context: 1_000_000, Output: 384_000}}},
		}},
		Endpoints: loaded.Graph.Endpoints(),
	}
	accounts := []configured.AccountMetadata{{ID: "acct", Provider: "acct", AuthType: credentials.AuthTypeEnv, Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "ACCT_KEY"}}}
	v, err := configured.CompileView(in, accounts, strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	r, err := v.Graph().Route("code", "acct")
	if err != nil || r.UpstreamModel != "deepseek/"+model || string(r.EndpointBody["temperature"]) != "0.2" {
		t.Fatalf("declaration endpoint lost through View injection: %#v %v", r, err)
	}
	in.Endpoints[0].ID = "changed"
	in.Providers[0].BaseURL = "https://changed.example.invalid/v1"
	again, err := v.Graph().Route("code", "acct")
	if err != nil || !reflect.DeepEqual(r, again) {
		t.Fatal("view aliases compiler input", again, err)
	}
}
