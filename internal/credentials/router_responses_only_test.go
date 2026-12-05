package credentials

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"sluice/internal/protocol"
)

// responsesOnlyRaw builds a valid custom-provider document with one optional
// responses_only member on its only model. A nil member omits the field.
func responsesOnlyRaw(version int, primary string, additional []string, member *string) []byte {
	protocolMember := ""
	if version >= 6 {
		protocolMember = fmt.Sprintf(`"protocol":%q,`, primary)
	}
	extra := ""
	if len(additional) > 0 {
		raw, _ := json.Marshal(additional)
		extra = fmt.Sprintf(`"additional_protocols":%s,`, raw)
	}
	modelMember := ""
	if member != nil {
		modelMember = "," + *member
	}
	return []byte(fmt.Sprintf(
		`{"version":%d,"models":[{"id":"m","context_limit":100,"output_limit":10}],"providers":[{"id":"p","preset":null,"base_url":"https://api.example.invalid/v1",%s%s"auth":{"type":"api","key":"FAKE_ONLY"},"models":[{"model":"m"%s}]}],"links":[{"id":"build","models":["m"],"model":"m","route":[{"provider":"p"}],"attempts":1}],"retired":{"providers":[]}}`,
		version, protocolMember, extra, modelMember))
}

func TestRouterResponsesOnlyAcceptedAndRoundTrip(t *testing.T) {
	member := `"responses_only":true`
	for _, tc := range []struct {
		name       string
		primary    string
		additional []string
	}{
		{"declared as primary", "openai-responses", nil},
		{"declared as additional", "openai-chat", []string{"openai-responses"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc, err := ParseRouter(responsesOnlyRaw(RouterVersionCurrent, tc.primary, tc.additional, &member))
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if len(doc.Providers) != 1 || len(doc.Providers[0].Models) != 1 || doc.Providers[0].Models[0].ResponsesOnly == nil || !*doc.Providers[0].Models[0].ResponsesOnly {
				t.Fatalf("responses_only lost: %+v", doc.Providers)
			}
			raw, err := jsonMarshalDocument(doc)
			if err != nil {
				t.Fatalf("write: %v", err)
			}
			if !strings.Contains(string(raw), `"responses_only":true`) {
				t.Fatalf("true was omitted: %s", raw)
			}
			again, err := ParseRouter(raw)
			if err != nil || again.Providers[0].Models[0].ResponsesOnly == nil || !*again.Providers[0].Models[0].ResponsesOnly {
				t.Fatalf("round trip changed: %v %+v", err, again.Providers)
			}
		})
	}
}

func TestRouterResponsesOnlyValidation(t *testing.T) {
	trueMember := `"responses_only":true`
	falseMember := `"responses_only":false`
	for _, tc := range []struct {
		name       string
		version    int
		primary    string
		additional []string
		member     string
		wantErr    bool
	}{
		{"requires declared responses", RouterVersionCurrent, "openai-chat", nil, trueMember, true},
		{"version 6 requires responses", 5, "", nil, trueMember, true},
		{"false is allowed", RouterVersionCurrent, "openai-chat", nil, falseMember, false},
		{"null", RouterVersionCurrent, "openai-chat", nil, `"responses_only":null`, true},
		{"not a boolean", RouterVersionCurrent, "openai-chat", nil, `"responses_only":"true"`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			member := tc.member
			doc, err := ParseRouter(responsesOnlyRaw(tc.version, tc.primary, tc.additional, &member))
			if tc.wantErr {
				if err == nil {
					t.Fatal("accepted invalid responses_only")
				}
				if strings.Contains(err.Error(), "FAKE") {
					t.Fatalf("error echoed input: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			// Explicit false is cleared rather than persisted.
			if doc.Providers[0].Models[0].ResponsesOnly != nil {
				t.Fatalf("false was kept: %+v", doc.Providers[0].Models[0].ResponsesOnly)
			}
			raw, err := jsonMarshalDocument(doc)
			if err != nil || strings.Contains(string(raw), "responses_only") {
				t.Fatalf("false was written: %v %s", err, raw)
			}
		})
	}
}

func TestBuildRouterCandidateResponsesOnlyPresence(t *testing.T) {
	member := `"responses_only":true`
	doc, err := ParseRouter(responsesOnlyRaw(RouterVersionCurrent, "openai-chat", []string{"openai-responses"}, &member))
	if err != nil {
		t.Fatal(err)
	}
	providers := slices.Clone(doc.Providers)
	providers[0].Models = slices.Clone(providers[0].Models)
	providers[0].Models[0].ResponsesOnly = nil
	next, err := BuildRouterCandidate(doc, doc.Models, providers, doc.Links, nil, nil, nil)
	if err != nil {
		t.Fatalf("omitted build: %v", err)
	}
	if next.Providers[0].Models[0].ResponsesOnly == nil || !*next.Providers[0].Models[0].ResponsesOnly {
		t.Fatalf("omitted model cleared responses_only: %+v", next.Providers[0].Models[0])
	}

	cleared := slices.Clone(doc.Providers)
	cleared[0].Models = slices.Clone(cleared[0].Models)
	no := false
	cleared[0].Models[0].ResponsesOnly = &no
	next, err = BuildRouterCandidate(doc, doc.Models, cleared, doc.Links, nil, nil, nil)
	if err != nil {
		t.Fatalf("clear build: %v", err)
	}
	if next.Providers[0].Models[0].ResponsesOnly != nil {
		t.Fatalf("explicit false did not clear: %+v", next.Providers[0].Models[0].ResponsesOnly)
	}
	raw, err := json.Marshal(next)
	if err != nil || strings.Contains(string(raw), "responses_only") {
		t.Fatalf("cleared field written: %v %s", err, raw)
	}
}

func TestBuildRouterCandidateRejectsRemovingResponsesDeclaration(t *testing.T) {
	member := `"responses_only":true`
	doc, err := ParseRouter(responsesOnlyRaw(RouterVersionCurrent, "openai-chat", []string{"openai-responses"}, &member))
	if err != nil {
		t.Fatal(err)
	}
	providers := slices.Clone(doc.Providers)
	providers[0].Models = slices.Clone(providers[0].Models)
	providers[0].AdditionalProtocols = []protocol.ID{}
	if _, err := BuildRouterCandidate(doc, doc.Models, providers, doc.Links, nil, nil, nil); err == nil {
		t.Fatal("removed the last Responses declaration while a model requires it")
	}
}
