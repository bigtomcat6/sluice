package managedselection

import (
	"encoding/json"
	"strings"
	"testing"
)

type validator interface {
	Validate() error
}

func TestTargetWireShape(t *testing.T) {
	digest := strings.Repeat("a", 64)
	api := Target{Kind: TargetAPI, Endpoint: "chat", Provider: "sluice", Model: "gpt-5.6-luna", ConfigRevision: digest}
	if err := api.Validate(); err != nil {
		t.Fatalf("valid api target: %v", err)
	}
	assertKeys(t, api, "kind", "endpoint", "provider", "model", "config_revision")

	subscription := Target{Kind: TargetSubscription, ConnectionRef: "conn_opaque", Model: "gpt-5.6-luna"}
	if err := subscription.Validate(); err != nil {
		t.Fatalf("valid subscription target: %v", err)
	}
	assertKeys(t, subscription, "kind", "connection_ref", "model")

	for name, target := range map[string]Target{
		"api with connection_ref":       {Kind: TargetAPI, Endpoint: "chat", Provider: "sluice", Model: "chat", ConfigRevision: digest, ConnectionRef: "conn"},
		"subscription with endpoint":    {Kind: TargetSubscription, ConnectionRef: "conn", Model: "chat", Endpoint: "chat"},
		"api missing revision":          {Kind: TargetAPI, Endpoint: "chat", Provider: "sluice", Model: "chat"},
		"api decimal revision":          {Kind: TargetAPI, Endpoint: "chat", Provider: "sluice", Model: "chat", ConfigRevision: "12"},
		"api short hex revision":        {Kind: TargetAPI, Endpoint: "chat", Provider: "sluice", Model: "chat", ConfigRevision: strings.Repeat("a", 63)},
		"api uppercase hex revision":    {Kind: TargetAPI, Endpoint: "chat", Provider: "sluice", Model: "chat", ConfigRevision: strings.Repeat("A", 64)},
		"api bad endpoint":              {Kind: TargetAPI, Endpoint: "Chat", Provider: "sluice", Model: "chat", ConfigRevision: digest},
		"subscription empty connection": {Kind: TargetSubscription, Model: "chat"},
		"subscription bad model":        {Kind: TargetSubscription, ConnectionRef: "conn", Model: "Chat"},
		"unknown kind":                  {Kind: "other", Model: "chat"},
	} {
		if err := target.Validate(); err == nil {
			t.Errorf("%s: accepted invalid target", name)
		}
	}
}

func TestTargetRejectsCrossKindFields(t *testing.T) {
	for name, raw := range map[string]string{
		"api connection_ref":    `{"kind":"api","endpoint":"chat","provider":"sluice","model":"chat","config_revision":"` + strings.Repeat("a", 64) + `","connection_ref":""}`,
		"subscription endpoint": `{"kind":"subscription","connection_ref":"conn","model":"chat","endpoint":""}`,
		"unknown field":         `{"kind":"api","endpoint":"chat","provider":"sluice","model":"chat","config_revision":"` + strings.Repeat("a", 64) + `","token":""}`,
		"unknown kind":          `{"kind":"other","model":"chat"}`,
		"missing kind":          `{"endpoint":"chat","provider":"sluice","model":"chat","config_revision":"` + strings.Repeat("a", 64) + `"}`,
	} {
		var target Target
		if err := json.Unmarshal([]byte(raw), &target); err == nil {
			t.Errorf("%s: accepted invalid target", name)
		}
	}
	for name, raw := range map[string]string{
		"api":          `{"kind":"api","endpoint":"chat","provider":"sluice","model":"chat","config_revision":"` + strings.Repeat("a", 64) + `"}`,
		"subscription": `{"kind":"subscription","connection_ref":"conn","model":"chat"}`,
	} {
		var target Target
		if err := json.Unmarshal([]byte(raw), &target); err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if err := target.Validate(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestScopeProjectionWireShape(t *testing.T) {
	projection := ScopeProjection{
		ScopeID:           strings.Repeat("a", 32),
		InstanceID:        "instance",
		Location:          "/tmp/opencode",
		Epoch:             "1",
		SelectionRevision: "0",
		Catalog:           []Catalog{},
		Status:            ScopeStatusActive,
		Capabilities:      Capabilities{},
	}
	raw, err := json.Marshal(projection)
	if err != nil {
		t.Fatal(err)
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{
		"scope_id", "instance_id", "location", "epoch", "selection_revision",
		"catalog", "pending", "current", "status", "capabilities",
	} {
		if _, ok := object[key]; !ok {
			t.Fatalf("scope projection is missing %q: %s", key, raw)
		}
	}
	if _, ok := object["catalog_revision"]; ok {
		t.Fatal("an empty optional catalog_revision must be omitted")
	}
	if _, ok := object["capability"]; ok {
		t.Fatal("a scope projection must never carry the native capability")
	}
	if string(object["pending"]) != "null" || string(object["current"]) != "null" {
		t.Fatalf("nullable pending/current must be explicit null: %s", raw)
	}
	if string(object["catalog"]) != "[]" {
		t.Fatalf("the multi-account catalog must be an array: %s", raw)
	}
	var capabilities map[string]bool
	if err := json.Unmarshal(object["capabilities"], &capabilities); err != nil {
		t.Fatal(err)
	}
	if len(capabilities) != 2 || capabilities["allocation_supported"] || capabilities["automatic_retry"] {
		t.Fatalf("capabilities = %v", capabilities)
	}

	pair := PairResult{Scope: projection, Capability: "opaque_capability", ExpiresAt: "2026-11-16T00:00:00Z"}
	if err := pair.Validate(); err != nil {
		t.Fatalf("valid pair result: %v", err)
	}
	assertKeys(t, pair, "scope", "capability", "expires_at")
	for name, invalidPair := range map[string]PairResult{
		"bad scope":      {Scope: ScopeProjection{ScopeID: "scope"}, Capability: "opaque_capability", ExpiresAt: "2026-11-16T00:00:00Z"},
		"bad capability": {Scope: projection, Capability: "opaque capability", ExpiresAt: "2026-11-16T00:00:00Z"},
		"bad expiry":     {Scope: projection, Capability: "opaque_capability", ExpiresAt: "tomorrow"},
	} {
		if err := invalidPair.Validate(); err == nil {
			t.Errorf("%s: accepted invalid pair result", name)
		}
	}
	var scope map[string]json.RawMessage
	scopeRaw, err := json.Marshal(pair.Scope)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(scopeRaw, &scope); err != nil {
		t.Fatal(err)
	}
	if _, ok := scope["capability"]; ok {
		t.Fatal("the capability must be a sibling of the safe scope projection, not a field of it")
	}
}

func TestCatalogValidation(t *testing.T) {
	valid := Catalog{
		ConnectionRef: "conn_opaque",
		Label:         "ChatGPT",
		Method:        MethodBrowser,
		Status:        CatalogStatusAvailable,
		Models:        []Model{{ID: "gpt-5.6-luna", Capabilities: []string{"chat", "tools"}}},
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid catalog: %v", err)
	}
	empty := Catalog{Method: MethodUnknown, Status: CatalogStatusUnknown, Models: []Model{}}
	if err := empty.Validate(); err != nil {
		t.Fatalf("empty catalog: %v", err)
	}
	for name, catalog := range map[string]Catalog{
		"bad method":           {Method: "chatgpt", Status: CatalogStatusUnknown, Models: []Model{}},
		"bad status":           {Method: MethodUnknown, Status: "ready", Models: []Model{}},
		"bad connection":       {ConnectionRef: "conn with space", Method: MethodUnknown, Status: CatalogStatusUnknown, Models: []Model{}},
		"duplicate model":      {Method: MethodUnknown, Status: CatalogStatusUnknown, Models: []Model{{ID: "chat", Capabilities: []string{}}, {ID: "chat", Capabilities: []string{}}}},
		"bad model":            {Method: MethodUnknown, Status: CatalogStatusUnknown, Models: []Model{{ID: "Chat", Capabilities: []string{}}}},
		"duplicate capability": {Method: MethodUnknown, Status: CatalogStatusUnknown, Models: []Model{{ID: "chat", Capabilities: []string{"tools", "tools"}}}},
	} {
		if err := catalog.Validate(); err == nil {
			t.Errorf("%s: accepted invalid catalog", name)
		}
	}
}

func TestRequestValidation(t *testing.T) {
	api := Target{Kind: TargetAPI, Endpoint: "chat", Provider: "sluice", Model: "chat", ConfigRevision: strings.Repeat("a", 64)}
	catalog := Catalog{
		ConnectionRef: "conn_opaque",
		Label:         "ChatGPT",
		Method:        MethodBrowser,
		Status:        CatalogStatusAvailable,
		Models:        []Model{{ID: "chat", Capabilities: []string{"chat"}}},
	}
	tests := []struct {
		name  string
		value validator
		valid bool
	}{
		{"pair", PairRequest{InstanceID: "instance", Location: "/tmp/opencode", Epoch: "1"}, true},
		{"pair leading zero epoch", PairRequest{InstanceID: "instance", Location: "/tmp/opencode", Epoch: "01"}, false},
		{"pair empty instance", PairRequest{Location: "/tmp/opencode", Epoch: "1"}, false},
		{"pair long location", PairRequest{InstanceID: "instance", Location: strings.Repeat("x", 4097), Epoch: "1"}, false},
		{"selection", SelectionRequest{SelectionRevision: "0", Target: api}, true},
		{"selection bad revision", SelectionRequest{SelectionRevision: "01", Target: api}, false},
		{"selection invalid target", SelectionRequest{SelectionRevision: "0", Target: Target{Kind: TargetAPI}}, false},
		{"catalog publish", CatalogPublishRequest{Epoch: "1", CatalogRevision: "0", Catalog: []Catalog{catalog}}, true},
		{"catalog empty array", CatalogPublishRequest{Epoch: "1", CatalogRevision: "0", Catalog: []Catalog{}}, true},
		{"catalog null", CatalogPublishRequest{Epoch: "1", CatalogRevision: "0"}, false},
		{"catalog missing connection", CatalogPublishRequest{Epoch: "1", CatalogRevision: "0", Catalog: []Catalog{{Label: "ChatGPT", Method: MethodBrowser, Status: CatalogStatusAvailable, Models: []Model{}}}}, false},
		{"catalog duplicate connection", CatalogPublishRequest{Epoch: "1", CatalogRevision: "0", Catalog: []Catalog{catalog, catalog}}, false},
		{"catalog bad revision", CatalogPublishRequest{Epoch: "1", CatalogRevision: "-1", Catalog: []Catalog{catalog}}, false},
		{"claim", ClaimRequest{SelectionRevision: "1", Session: "session", Affinity: "affinity", HumanRoot: "root"}, true},
		{"claim empty affinity", ClaimRequest{SelectionRevision: "1", Session: "session", HumanRoot: "root"}, false},
		{"claim bad revision", ClaimRequest{SelectionRevision: "1.0", Session: "session", Affinity: "affinity", HumanRoot: "root"}, false},
		{"permit", SendPermitRequest{BindingID: "binding_1", RequestID: "request_1"}, true},
		{"permit bad request", SendPermitRequest{BindingID: "binding_1", RequestID: "request 1"}, false},
		{"release", ReleaseRequest{BindingID: "binding_1", Reason: ReleaseCompleted}, true},
		{"release bad reason", ReleaseRequest{BindingID: "binding_1", Reason: "done"}, false},
	}
	for _, test := range tests {
		err := test.value.Validate()
		if (err == nil) != test.valid {
			t.Errorf("%s: err = %v, want valid %v", test.name, err, test.valid)
		}
	}
}

func TestResponseBranchValidation(t *testing.T) {
	apiTarget := Target{Kind: TargetAPI, Endpoint: "chat", Provider: "sluice", Model: "chat", ConfigRevision: strings.Repeat("a", 64)}
	subscriptionTarget := Target{Kind: TargetSubscription, ConnectionRef: "conn_opaque", Model: "gpt-5.6-luna"}

	apiClaim := ClaimResponse{Kind: KindAPIReceipt, BindingID: "binding_1", SelectionRevision: "1", Target: apiTarget, ExpiresAt: "2026-11-16T00:00:00Z"}
	if err := apiClaim.Validate(); err != nil {
		t.Fatalf("valid api claim: %v", err)
	}
	subscriptionClaim := ClaimResponse{Kind: KindSubscriptionLease, BindingID: "binding_1", SelectionRevision: "1", Target: subscriptionTarget, ExpiresAt: "2026-11-16T00:00:00Z"}
	if err := subscriptionClaim.Validate(); err != nil {
		t.Fatalf("valid subscription claim: %v", err)
	}
	for name, claim := range map[string]ClaimResponse{
		"api claim with subscription target": {Kind: KindAPIReceipt, BindingID: "binding_1", SelectionRevision: "1", Target: subscriptionTarget, ExpiresAt: "2026-11-16T00:00:00Z"},
		"subscription claim with api target": {Kind: KindSubscriptionLease, BindingID: "binding_1", SelectionRevision: "1", Target: apiTarget, ExpiresAt: "2026-11-16T00:00:00Z"},
		"unknown claim kind":                 {Kind: "other", BindingID: "binding_1", SelectionRevision: "1", Target: apiTarget, ExpiresAt: "2026-11-16T00:00:00Z"},
		"claim without RFC3339 expiry":       {Kind: KindAPIReceipt, BindingID: "binding_1", SelectionRevision: "1", Target: apiTarget, ExpiresAt: "tomorrow"},
	} {
		if err := claim.Validate(); err == nil {
			t.Errorf("%s: accepted invalid claim", name)
		}
	}

	apiPermit := SendPermitResponse{
		Kind:         KindAPIReceipt,
		BindingID:    "binding_1",
		RequestID:    "request_1",
		Receipt:      "receipt_opaque",
		DataEndpoint: "http://127.0.0.1:1/v1",
		ExpiresAt:    "2026-11-16T00:00:00Z",
	}
	if err := apiPermit.Validate(); err != nil {
		t.Fatalf("valid api permit: %v", err)
	}
	assertKeys(t, apiPermit, "kind", "binding_id", "request_id", "receipt", "data_endpoint", "expires_at")

	subscriptionPermit := SendPermitResponse{
		Kind:                 KindSubscriptionLease,
		BindingID:            "binding_1",
		RequestID:            "request_1",
		PermissionValidUntil: "2026-11-16T00:00:00Z",
	}
	if err := subscriptionPermit.Validate(); err != nil {
		t.Fatalf("valid subscription permit: %v", err)
	}
	assertKeys(t, subscriptionPermit, "kind", "binding_id", "request_id", "permission_valid_until")

	for name, permit := range map[string]SendPermitResponse{
		"api permit with permission":       {Kind: KindAPIReceipt, BindingID: "binding_1", RequestID: "request_1", Receipt: "receipt_opaque", DataEndpoint: "http://127.0.0.1:1/v1", ExpiresAt: "2026-11-16T00:00:00Z", PermissionValidUntil: "2026-11-16T00:00:00Z"},
		"api permit missing receipt":       {Kind: KindAPIReceipt, BindingID: "binding_1", RequestID: "request_1", DataEndpoint: "http://127.0.0.1:1/v1", ExpiresAt: "2026-11-16T00:00:00Z"},
		"subscription permit with receipt": {Kind: KindSubscriptionLease, BindingID: "binding_1", RequestID: "request_1", Receipt: "receipt_opaque", PermissionValidUntil: "2026-11-16T00:00:00Z"},
		"unknown permit kind":              {Kind: "other", BindingID: "binding_1", RequestID: "request_1"},
	} {
		if err := permit.Validate(); err == nil {
			t.Errorf("%s: accepted invalid permit", name)
		}
	}
}

func TestCapabilitiesRejectPromises(t *testing.T) {
	if err := (Capabilities{}).Validate(); err != nil {
		t.Fatalf("zero capabilities: %v", err)
	}
	for name, capabilities := range map[string]Capabilities{
		"allocation": {AllocationSupported: true},
		"retry":      {AutomaticRetry: true},
	} {
		if err := capabilities.Validate(); err == nil {
			t.Errorf("%s: accepted a managed capability promise", name)
		}
	}
}

func assertKeys(t *testing.T, value any, want ...string) {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(object) != len(want) {
		t.Fatalf("keys = %s, want %v", raw, want)
	}
	for _, key := range want {
		if _, ok := object[key]; !ok {
			t.Fatalf("missing key %q in %s", key, raw)
		}
	}
}
