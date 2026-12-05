package credentials

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"sluice/internal/protocol"
)

// additionalProtocolsRaw builds a valid custom-provider document with one
// optional additional_protocols member. A nil member omits the field; the
// primary and preset are parameterized so each case owns one constraint.
func additionalProtocolsRaw(version int, primary string, preset bool, member *string) []byte {
	protocolMember := ""
	if version >= 6 {
		protocolMember = fmt.Sprintf(`"protocol":%q,`, primary)
	}
	presetMember := `"preset":null,`
	baseMember := `"base_url":"https://api.example.invalid/v1",`
	if preset {
		presetMember = `"preset":"deepseek",`
		baseMember = ""
	}
	extra := ""
	if member != nil {
		extra = "," + *member
	}
	return []byte(fmt.Sprintf(
		`{"version":%d,"models":[{"id":"m","context_limit":100,"output_limit":10}],"providers":[{"id":"p",%s%s%s"auth":{"type":"api","key":"FAKE_ONLY"}%s,"models":[{"model":"m"}]}],"links":[{"id":"build","models":["m"],"model":"m","route":[{"provider":"p"}],"attempts":1}],"retired":{"providers":[]}}`,
		version, presetMember, baseMember, protocolMember, extra))
}

func TestRouterAdditionalProtocolsAcceptedAndRoundTrip(t *testing.T) {
	member := `"additional_protocols":["openai-responses"]`
	doc, err := ParseRouter(additionalProtocolsRaw(RouterVersionCurrent, "openai-chat", false, &member))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	want := []protocol.ID{protocol.OpenAIResponses}
	if !reflect.DeepEqual(doc.Providers[0].AdditionalProtocols, want) {
		t.Fatalf("additional = %v, want %v", doc.Providers[0].AdditionalProtocols, want)
	}
	path := filepath.Join(t.TempDir(), "router.json")
	if _, err := WriteRouter(path, doc); err != nil {
		t.Fatal(err)
	}
	again, err := ReadRouter(path)
	if err != nil || !reflect.DeepEqual(doc, again) {
		t.Fatalf("round trip changed: %v", err)
	}

	absent, err := ParseRouter(additionalProtocolsRaw(RouterVersionCurrent, "openai-chat", false, nil))
	if err != nil || absent.Providers[0].AdditionalProtocols != nil {
		t.Fatalf("absent = %v, err=%v", absent.Providers[0].AdditionalProtocols, err)
	}
	path = filepath.Join(t.TempDir(), "router.json")
	if _, err := WriteRouter(path, absent); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "additional_protocols") {
		t.Fatalf("absent list was written: %s", raw)
	}

	emptyMember := `"additional_protocols":[]`
	empty, err := ParseRouter(additionalProtocolsRaw(RouterVersionCurrent, "openai-chat", false, &emptyMember))
	if err != nil || len(empty.Providers[0].AdditionalProtocols) != 0 {
		t.Fatalf("empty = %v, err=%v", empty.Providers[0].AdditionalProtocols, err)
	}
	if raw, _ := jsonMarshalDocument(empty); strings.Contains(string(raw), "additional_protocols") {
		t.Fatalf("empty list was written: %s", raw)
	}
}

func jsonMarshalDocument(doc RouterDocument) ([]byte, error) {
	path := filepath.Join(os.TempDir(), "sluice-json-probe.json")
	if _, err := WriteRouter(path, doc); err != nil {
		return nil, err
	}
	defer os.Remove(path)
	return os.ReadFile(path)
}

func TestRouterAdditionalProtocolsRejectedShapes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		version int
		primary string
		preset  bool
		member  string
	}{
		{"duplicate primary", RouterVersionCurrent, "openai-chat", false, `"additional_protocols":["openai-chat"]`},
		{"duplicate entry", RouterVersionCurrent, "openai-chat", false, `"additional_protocols":["openai-responses","openai-responses"]`},
		{"decision protocol", RouterVersionCurrent, "openai-chat", false, `"additional_protocols":["system-one"]`},
		{"unknown protocol", RouterVersionCurrent, "openai-chat", false, `"additional_protocols":["chat"]`},
		{"too many", RouterVersionCurrent, "openai-chat", false, `"additional_protocols":["openai-responses","anthropic-messages","gemini","ollama","openai-chat"]`},
		{"preset provider", RouterVersionCurrent, "openai-chat", true, `"additional_protocols":["openai-responses"]`},
		{"decision primary", RouterVersionCurrent, "system-one", false, `"additional_protocols":["openai-chat"]`},
		{"version 5", 5, "", false, `"additional_protocols":["openai-responses"]`},
		{"null", RouterVersionCurrent, "openai-chat", false, `"additional_protocols":null`},
		{"not an array", RouterVersionCurrent, "openai-chat", false, `"additional_protocols":"openai-responses"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			member := tc.member
			_, err := ParseRouter(additionalProtocolsRaw(tc.version, tc.primary, tc.preset, &member))
			if err == nil {
				t.Fatal("accepted invalid additional_protocols")
			}
			if strings.Contains(err.Error(), "openai-responses") && strings.Contains(err.Error(), "FAKE") {
				t.Fatalf("error echoed input: %v", err)
			}
		})
	}
}
func TestBuildRouterCandidatePreservesAdditionalProtocols(t *testing.T) {
	member := `"additional_protocols":["openai-responses"]`
	doc, err := ParseRouter(additionalProtocolsRaw(RouterVersionCurrent, "openai-chat", false, &member))
	if err != nil {
		t.Fatal(err)
	}
	// A control PUT that omits the field keeps the saved list.
	omitted := slices.Clone(doc.Providers)
	omitted[0].AdditionalProtocols = nil
	next, err := BuildRouterCandidate(doc, doc.Models, omitted, doc.Links, nil, nil, nil)
	if err != nil {
		t.Fatalf("omitted build: %v", err)
	}
	if len(next.Providers[0].AdditionalProtocols) != 1 || next.Providers[0].AdditionalProtocols[0] != protocol.OpenAIResponses {
		t.Fatalf("omitted cleared the saved list: %v", next.Providers[0].AdditionalProtocols)
	}
	// An explicit empty array clears it and the private document omits it.
	cleared := slices.Clone(doc.Providers)
	cleared[0].AdditionalProtocols = []protocol.ID{}
	next, err = BuildRouterCandidate(doc, doc.Models, cleared, doc.Links, nil, nil, nil)
	if err != nil {
		t.Fatalf("clear build: %v", err)
	}
	if len(next.Providers[0].AdditionalProtocols) != 0 {
		t.Fatalf("explicit clear kept %v", next.Providers[0].AdditionalProtocols)
	}
	raw, err := json.Marshal(next)
	if err != nil || strings.Contains(string(raw), "additional_protocols") {
		t.Fatalf("cleared list written: %v %s", err, raw)
	}
}
