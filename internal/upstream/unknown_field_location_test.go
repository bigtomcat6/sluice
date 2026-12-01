package upstream

import "testing"

// A structured rejection keeps its finite location. A history field is only
// proven on the exact assistant message index it names, and a bare field name is
// ambiguous until the sent body shows one owning location.
func TestUnknownFieldSignalKeepsStructuredLocation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   UnknownFieldSignal
	}{
		{
			"top level loc",
			422,
			`{"detail":[{"type":"extra_forbidden","loc":["body","store"]}]}`,
			UnknownFieldSignal{Field: UnknownFieldStore, Location: UnknownFieldLocationTopLevel, MessageIndex: -1},
		},
		{
			"assistant history loc",
			400,
			`{"error":{"type":"extra_forbidden","loc":["body","messages",2,"reasoning_content"]}}`,
			UnknownFieldSignal{Field: UnknownFieldReasoningContent, Location: UnknownFieldLocationAssistantMessage, MessageIndex: 2},
		},
		{
			"assistant reasoning loc",
			422,
			`{"detail":[{"type":"extra_forbidden","loc":["body","messages",0,"reasoning"]}]}`,
			UnknownFieldSignal{Field: UnknownFieldReasoning, Location: UnknownFieldLocationAssistantMessage, MessageIndex: 0},
		},
		{
			"unsupported parameter is bare",
			400,
			`{"error":{"type":"api_error","code":"unsupported_parameter","param":"store"}}`,
			UnknownFieldSignal{Field: UnknownFieldStore, Location: UnknownFieldLocationBare, MessageIndex: -1},
		},
		{
			"prose is bare",
			400,
			`{"error":{"type":"invalid_request_error","message":"Unsupported parameter: store"}}`,
			UnknownFieldSignal{Field: UnknownFieldStore, Location: UnknownFieldLocationBare, MessageIndex: -1},
		},
		{
			"history-only field at top level",
			400,
			`{"error":{"type":"extra_forbidden","loc":["body","reasoning_content"]}}`,
			UnknownFieldSignal{},
		},
		{
			"assistant loc must name a history field",
			422,
			`{"detail":[{"type":"extra_forbidden","loc":["body","messages",0,"store"]}]}`,
			UnknownFieldSignal{},
		},
		{
			"assistant loc must name an index",
			422,
			`{"detail":[{"type":"extra_forbidden","loc":["body","messages","zero","reasoning_content"]}]}`,
			UnknownFieldSignal{},
		},
		{
			"negative assistant index",
			422,
			`{"detail":[{"type":"extra_forbidden","loc":["body","messages",-1,"reasoning_content"]}]}`,
			UnknownFieldSignal{},
		},
		{
			"null assistant index does not name message zero",
			422,
			`{"detail":[{"type":"extra_forbidden","loc":["body","messages",null,"reasoning_content"],"msg":"Unsupported parameter: reasoning_content"}]}`,
			UnknownFieldSignal{},
		},
		{
			"deeper nested loc",
			422,
			`{"detail":[{"type":"extra_forbidden","loc":["body","messages",0,"tool_calls",1,"reasoning_content"]}]}`,
			UnknownFieldSignal{},
		},
		// A value failure must not be re-read as unknown-field prose. The
		// structured loc disproves the claim.
		{
			"value error loc beats prose",
			422,
			`{"detail":[{"type":"value_error","loc":["body","store"],"msg":"Unsupported parameter: store"}]}`,
			UnknownFieldSignal{},
		},
		// A nested extra_forbidden must not fall back to prose in the same unit.
		{
			"nested extra forbidden beats prose",
			422,
			`{"detail":[{"type":"extra_forbidden","loc":["body","messages",0,"store"],"msg":"Unsupported parameter: store"}]}`,
			UnknownFieldSignal{},
		},
		// A non-extra structured type with a param is contradictory, not prose.
		{
			"value type with param",
			400,
			`{"error":{"type":"value_error","param":"store","message":"Unsupported parameter: store"}}`,
			UnknownFieldSignal{},
		},
		{
			"structured value failure without param beats prose",
			400,
			`{"error":{"type":"value_error","message":"Unsupported parameter: store"}}`,
			UnknownFieldSignal{},
		},
		{
			"malformed non-null param beats prose",
			400,
			`{"error":{"param":{},"message":"Unsupported parameter: store"}}`,
			UnknownFieldSignal{},
		},
		{
			"structured nested detail beats earlier prose",
			422,
			`{"detail":[{"msg":"Unsupported parameter: store"},{"type":"extra_forbidden","loc":["body","nested","store"]}]}`,
			UnknownFieldSignal{},
		},
		{
			"extra forbidden without loc",
			422,
			`{"detail":[{"type":"extra_forbidden","msg":"Unsupported parameter: store"}]}`,
			UnknownFieldSignal{},
		},
		{
			"unlisted unsupported parameter",
			400,
			`{"error":{"code":"unsupported_parameter","param":"service_tier"}}`,
			UnknownFieldSignal{},
		},
		{
			"unlisted structured loc",
			422,
			`{"detail":[{"type":"extra_forbidden","loc":["body","service_tier"],"msg":"Unsupported parameter: store"}]}`,
			UnknownFieldSignal{},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			top, _ := strictFailureObject([]byte(tc.body))
			if got := unknownFieldSignal(tc.status, top); got != tc.want {
				t.Fatalf("signal = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// The sent body is classified by owning location, so a lookalike at the other
// location never matches, and a bare field only resolves when exactly one
// location owns it.
func TestSentFieldLocations(t *testing.T) {
	body := []byte(`{"model":"m","store":false,"reasoning":"top-control","messages":[{"role":"user","content":"u","reasoning":"user-lookalike"},{"role":"assistant","content":"a","reasoning":"assistant-history","reasoning_content":"r","reasoning_details":[{"text":"d"}]}]}`)
	top, assistant := SentFieldLocations(body)
	if !top.Has(UnknownFieldStore) || !top.Has(UnknownFieldReasoning) {
		t.Fatalf("top set = %v", top.Fields())
	}
	if !assistant.Has(UnknownFieldReasoning) || !assistant.Has(UnknownFieldReasoningContent) || !assistant.Has(UnknownFieldReasoningDetails) {
		t.Fatalf("assistant set = %v", assistant.Fields())
	}
	if assistant.Has(UnknownFieldStore) {
		t.Fatalf("assistant set includes non-assistant members: %v", assistant.Fields())
	}
	if !BodyCarriesFieldAt(body, UnknownFieldSignal{Field: UnknownFieldReasoning, Location: UnknownFieldLocationTopLevel, MessageIndex: -1}) {
		t.Fatal("top-level reasoning control not carried")
	}
	if BodyCarriesFieldAt(body, UnknownFieldSignal{Field: UnknownFieldReasoningContent, Location: UnknownFieldLocationTopLevel, MessageIndex: -1}) {
		t.Fatal("history-only reasoning_content matched a top-level location")
	}
	if !BodyCarriesFieldAt(body, UnknownFieldSignal{Field: UnknownFieldReasoningContent, Location: UnknownFieldLocationAssistantMessage, MessageIndex: 1}) {
		t.Fatal("assistant reasoning_content not carried")
	}
	if BodyCarriesFieldAt(body, UnknownFieldSignal{Field: UnknownFieldStore, Location: UnknownFieldLocationAssistantMessage, MessageIndex: 1}) {
		t.Fatal("top-level store matched an assistant location")
	}
	// The direct assistant member at the exact index is required.
	if !AssistantMessageCarriesField(body, 1, UnknownFieldReasoningContent) {
		t.Fatal("assistant index 1 reasoning_content missing")
	}
	if AssistantMessageCarriesField(body, 0, UnknownFieldReasoningContent) {
		t.Fatal("user message matched an assistant history field")
	}
	if AssistantMessageCarriesField(body, 1, UnknownFieldStore) {
		t.Fatal("assistant message matched a top-level-only field")
	}
	if AssistantMessageCarriesField(body, 2, UnknownFieldReasoningContent) {
		t.Fatal("out-of-range index matched")
	}
	onlyAssistant := []byte(`{"model":"m","messages":[{"role":"assistant","content":"a","reasoning_content":"r"}]}`)
	if !BodyCarriesFieldAt(onlyAssistant, UnknownFieldSignal{Field: UnknownFieldReasoningContent, Location: UnknownFieldLocationBare, MessageIndex: -1}) {
		t.Fatal("unambiguous assistant bare field not resolved")
	}
	twoAssistants := []byte(`{"messages":[{"role":"assistant","reasoning_content":"one"},{"role":"assistant","reasoning_content":"two"}]}`)
	if BodyCarriesFieldAt(twoAssistants, UnknownFieldSignal{Field: UnknownFieldReasoningContent, Location: UnknownFieldLocationBare, MessageIndex: -1}) {
		t.Fatal("bare field matched two direct assistant members")
	}
	both := []byte(`{"model":"m","reasoning_content":"t","messages":[{"role":"assistant","content":"a","reasoning_content":"r"}]}`)
	if BodyCarriesFieldAt(both, UnknownFieldSignal{Field: UnknownFieldReasoningContent, Location: UnknownFieldLocationBare, MessageIndex: -1}) {
		t.Fatal("ambiguous bare field resolved")
	}
}

// A learnable history field on the wire may only be validated at the exact
// outbound assistant message, so an echo of another index proves nothing.
func TestAssistantMessageLocationValidation(t *testing.T) {
	body := []byte(`{"messages":[{"role":"assistant","content":"a"},{"role":"assistant","content":"b","reasoning_details":[]}]}`)
	if AssistantMessageCarriesField(body, 0, UnknownFieldReasoningDetails) {
		t.Fatal("first assistant matched a member owned by the second")
	}
	badRole := []byte(`{"messages":[{"role":"user","content":"u","reasoning_details":[]}]}`)
	if AssistantMessageCarriesField(badRole, 0, UnknownFieldReasoningDetails) {
		t.Fatal("user message matched an assistant-only history field")
	}
	if AssistantMessageCarriesField([]byte(`not json`), 0, UnknownFieldReasoningDetails) {
		t.Fatal("malformed body matched")
	}
}
