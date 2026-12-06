package protocol

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
)

// Synthetic fixtures only: the names and counters are neutral, not a claim
// that a real vendor or model produced this exchange.
const systemOneRequestFixture = `{"model":"synthetic-decision-model","state":{"message":"ping","count":3,"nested":{"flag":true,"nothing":null}},"questions":{
 "kind":{"type":"choice","instructions":"Pick one.","criteria":{"a":"first","b":"second"}},
 "quality":{"type":"score","instructions":"Rate it.","criteria":["bad","ok","good"]},
 "risky":{"type":"noul","instructions":"Would it break?"}}}`

const systemOneResponseFixture = `{"model":"synthetic-returned-model","answers":{
 "kind":{"type":"choice","choice":"a","confidence":0.9,"probabilities":{"a":0.9,"b":0.1},"provider_extra":true},
 "quality":{"type":"score","score":2.5,"confidence":0.5},
 "risky":{"type":"noul","noul":0.2}},
 "usage":{"input_tokens":11,"output_tokens":7},"provider_extra":{"request_id":"synthetic"}}`

func TestSystemOneDescriptorContract(t *testing.T) {
	all := All()
	if len(all) != 9 {
		t.Fatalf("protocol count = %d, want 9", len(all))
	}
	conversation, decision := 0, 0
	for _, descriptor := range all {
		switch descriptor.Family {
		case FamilyConversation:
			conversation++
		case FamilyDecision:
			decision++
		default:
			t.Fatalf("protocol %s has family %q", descriptor.ID, descriptor.Family)
		}
	}
	if conversation != 5 || decision != 4 {
		t.Fatalf("families = %d conversation, %d decision", conversation, decision)
	}

	descriptor, ok := Lookup(SystemOne)
	if !ok {
		t.Fatal("System One descriptor is missing")
	}
	if descriptor.ID != SystemOne || descriptor.Family != FamilyDecision {
		t.Fatalf("System One descriptor = %+v", descriptor)
	}
	if descriptor.StreamFraming != FramingNone || descriptor.StreamContentType != "" ||
		descriptor.DefaultStream || descriptor.StreamInPath || descriptor.ModelInPath {
		t.Fatalf("System One stream facts = %+v", descriptor)
	}
	if descriptor.AuthHeader != "Authorization" || descriptor.AuthPrefix != "Bearer " {
		t.Fatalf("System One auth facts = %+v", descriptor)
	}
	if descriptor.BaseExample != "https://api.typesafe.ai/v1" {
		t.Fatalf("System One base example = %q", descriptor.BaseExample)
	}
	if descriptor.FixedHeaders != nil {
		t.Fatalf("System One fixed headers = %v", descriptor.FixedHeaders)
	}
	if got, err := Parse(string(SystemOne)); err != nil || got != SystemOne {
		t.Fatalf("canonical System One parse: id=%q err=%v", got, err)
	}
}

func TestSystemOneNativeProfile(t *testing.T) {
	for name, body := range map[string]string{
		"all_questions":                systemOneRequestFixture,
		"empty_state":                  `{"model":"synthetic-decision-model","state":{},"questions":{"q":{"type":"noul"}}}`,
		"official_noul_string_state":   `{"model":"jev-latest","state":"I was charged twice for my subscription this month. Please refund the extra charge.","questions":{"billing":{"type":"noul","instructions":"Is this message about billing?"}}}`,
		"official_choice_string_state": `{"model":"jev-latest","state":"I was charged twice for my subscription this month. Please refund the extra charge.","questions":{"tone":{"type":"choice","instructions":"What is the tone of this message?","criteria":{"angry":"An upset or hostile message","calm":"A neutral or polite message","excited":"An enthusiastic or eager message"}}}}`,
		"official_score_string_state":  `{"model":"jev-latest","state":"I was charged twice for my subscription this month. Please refund the extra charge.","questions":{"urgency":{"type":"score","instructions":"How urgent is this message?","criteria":["Can wait","Needs attention this week","Needs attention today"]}}}`,
		"state_string":                 `{"model":"synthetic-decision-model","state":"plain text","questions":{"q":{"type":"noul"}}}`,
		"state_empty_string":           `{"model":"synthetic-decision-model","state":"","questions":{"q":{"type":"noul"}}}`,
		"state_array":                  `{"model":"synthetic-decision-model","state":["describe",{"image":"synthetic"}],"questions":{"q":{"type":"noul"}}}`,
		"state_empty_array":            `{"model":"synthetic-decision-model","state":[],"questions":{"q":{"type":"noul"}}}`,
		"noul_object_criteria": `{"model":"synthetic-decision-model","state":{},"questions":{"q":{"type":"noul",
			"criteria":{"a":"first","b":"second"}}}}`,
		"noul_criteria_null": `{"model":"synthetic-decision-model","state":{},"questions":{"q":{"type":"noul",
			"criteria":null}}}`,
		"instructions_null": `{"model":"synthetic-decision-model","state":{},"questions":{"q":{"type":"noul",
			"instructions":null}}}`,
		"instructions_object": `{"model":"synthetic-decision-model","state":{},"questions":{"q":{"type":"noul",
			"instructions":{"task":"Identify unsolicited advertising."}}}}`,
		"instructions_array": `{"model":"synthetic-decision-model","state":{},"questions":{"q":{"type":"noul",
			"instructions":["Compare the message.","Answer yes or no."]}}}`,
		"choice_single_option": `{"model":"synthetic-decision-model","state":{},"questions":{"q":{
			"type":"choice","criteria":{"a":"only"}}}}`,
		"choice_null_descriptions": `{"model":"synthetic-decision-model","state":{},"questions":{"q":{
			"type":"choice","criteria":{"a":null,"b":null}}}}`,
		"choice_option_value_kinds": `{"model":"synthetic-decision-model","state":{},"questions":{"q":{
			"type":"choice","criteria":{"a":"text","b":{"nested":true},"c":["first"],"d":null}}}}`,
		"choice_255_options": `{"model":"synthetic-decision-model","state":{},"questions":{"q":{
			"type":"choice","criteria":{` + systemOneChoiceOptions(255) + `}}}}`,
		"score_single_level": `{"model":"synthetic-decision-model","state":{},"questions":{"q":{
			"type":"score","criteria":["only"]}}}`,
		"score_ten_levels": `{"model":"synthetic-decision-model","state":{},"questions":{"q":{
			"type":"score","criteria":` + systemOneScoreLevels(10) + `}}}`,
		"score_nested_entries": `{"model":"synthetic-decision-model","state":{},"questions":{"q":{
			"type":"score","criteria":[{"rubric":[1,2]},["nested"],"text"]}}}`,
		"unicode_state": `{"model":"synthetic-decision-model","state":{"text":"你好","escaped":"\u4f60\u597d"},
			"questions":{"q":{"type":"noul"}}}`,
		"state_keeps_protocol_names": `{"model":"synthetic-decision-model","state":{"model":"inside-state",
			"stream":true,"signature":"inside-state"},"questions":{"q":{"type":"noul"}}}`,
	} {
		t.Run("valid/"+name, func(t *testing.T) {
			if err := ValidateSystemOneRequest([]byte(body)); err != nil {
				t.Fatalf("valid request rejected: %v", err)
			}
		})
	}

	invalidUTF8 := []byte(`{"model":"m","state":{"x":"`)
	invalidUTF8 = append(invalidUTF8, 0xff)
	invalidUTF8 = append(invalidUTF8, []byte(`"},"questions":{"q":{"type":"noul"}}}`)...)
	depth := strings.Repeat(`{"a":`, 65) + `1` + strings.Repeat(`}`, 65)

	for _, tc := range []struct {
		name string
		body []byte
		code string
	}{
		{"not_object", []byte(`[]`), CodeInvalidBody},
		{"malformed_json", []byte(`nope`), CodeInvalidJSON},
		{"trailing_data", []byte(`{"model":"m","state":{},"questions":{"q":{"type":"noul"}}} {}`), CodeInvalidJSON},
		{"missing_model", []byte(`{"state":{},"questions":{"q":{"type":"noul"}}}`), CodeMissingModel},
		{"null_model", []byte(`{"model":null,"state":{},"questions":{"q":{"type":"noul"}}}`), CodeMissingModel},
		{"empty_model", []byte(`{"model":"","state":{},"questions":{"q":{"type":"noul"}}}`), CodeMissingModel},
		{"model_not_string", []byte(`{"model":1,"state":{},"questions":{"q":{"type":"noul"}}}`), CodeInvalidBody},
		{"missing_state", []byte(`{"model":"m","questions":{"q":{"type":"noul"}}}`), CodeInvalidBody},
		{"null_state", []byte(`{"model":"m","state":null,"questions":{"q":{"type":"noul"}}}`), CodeInvalidBody},
		{"state_number", []byte(`{"model":"m","state":3,"questions":{"q":{"type":"noul"}}}`), CodeInvalidBody},
		{"state_boolean", []byte(`{"model":"m","state":true,"questions":{"q":{"type":"noul"}}}`), CodeInvalidBody},
		{"missing_questions", []byte(`{"model":"m","state":{}}`), CodeInvalidBody},
		{"null_questions", []byte(`{"model":"m","state":{},"questions":null}`), CodeInvalidBody},
		{"questions_array", []byte(`{"model":"m","state":{},"questions":[]}`), CodeInvalidBody},
		{"questions_empty", []byte(`{"model":"m","state":{},"questions":{}}`), CodeInvalidBody},
		{"question_not_object", []byte(`{"model":"m","state":{},"questions":{"q":[]}}`), CodeInvalidBody},
		{"question_missing_type", []byte(`{"model":"m","state":{},"questions":{"q":{}}}`), CodeInvalidBody},
		{"question_null_type", []byte(`{"model":"m","state":{},"questions":{"q":{"type":null}}}`), CodeInvalidBody},
		{"question_empty_type", []byte(`{"model":"m","state":{},"questions":{"q":{"type":""}}}`), CodeInvalidBody},
		{"question_type_not_string", []byte(`{"model":"m","state":{},"questions":{"q":{"type":1}}}`), CodeInvalidBody},
		{"question_type_unknown", []byte(`{"model":"m","state":{},"questions":{"q":{"type":"ranking"}}}`), CodeUnsupported},
		{"question_type_box", []byte(`{"model":"m","state":{},"questions":{"q":{"type":"box","instructions":"Locate."}}}`), CodeUnsupported},
		{"question_unknown_field", []byte(`{"model":"m","state":{},"questions":{"q":{"type":"noul","extra":true}}}`), CodeUnsupported},
		{"top_assets", []byte(`{"model":"m","state":{},"questions":{"q":{"type":"noul"}},"assets":{"photo":{"type":"image"}}}`), CodeUnsupported},
		{"instructions_number", []byte(`{"model":"m","state":{},"questions":{"q":{"type":"noul","instructions":1}}}`), CodeInvalidBody},
		{"instructions_boolean", []byte(`{"model":"m","state":{},"questions":{"q":{"type":"noul","instructions":false}}}`), CodeInvalidBody},
		{"criteria_scalar", []byte(`{"model":"m","state":{},"questions":{"q":{"type":"noul","criteria":true}}}`), CodeInvalidBody},
		{"noul_array_criteria", []byte(`{"model":"m","state":{},"questions":{"q":{"type":"noul","criteria":["first","second"]}}}`), CodeInvalidBody},
		{"choice_missing_criteria", []byte(`{"model":"m","state":{},"questions":{"q":{"type":"choice"}}}`), CodeInvalidBody},
		{"choice_array_criteria", []byte(`{"model":"m","state":{},"questions":{"q":{"type":"choice","criteria":["a","b"]}}}`), CodeInvalidBody},
		{"choice_empty_options", []byte(`{"model":"m","state":{},"questions":{"q":{"type":"choice","criteria":{}}}}`), CodeInvalidBody},
		{"choice_option_number", []byte(`{"model":"m","state":{},"questions":{"q":{"type":"choice","criteria":{"a":1}}}}`), CodeInvalidBody},
		{"choice_option_boolean", []byte(`{"model":"m","state":{},"questions":{"q":{"type":"choice","criteria":{"a":true}}}}`), CodeInvalidBody},
		{"choice_256_options", []byte(`{"model":"m","state":{},"questions":{"q":{"type":"choice","criteria":{` + systemOneChoiceOptions(256) + `}}}}`), CodeInvalidBody},
		{"score_missing_criteria", []byte(`{"model":"m","state":{},"questions":{"q":{"type":"score"}}}`), CodeInvalidBody},
		{"score_empty_array", []byte(`{"model":"m","state":{},"questions":{"q":{"type":"score","criteria":[ ]}}}`), CodeInvalidBody},
		{"score_malformed_array", []byte(`{"model":"m","state":{},"questions":{"q":{"type":"score","criteria":["one",]}}}`), CodeInvalidJSON},
		{"score_eleven_levels", []byte(`{"model":"m","state":{},"questions":{"q":{"type":"score","criteria":` + systemOneScoreLevels(11) + `}}}`), CodeInvalidBody},
		{"score_object_criteria", []byte(`{"model":"m","state":{},"questions":{"q":{"type":"score","criteria":{"a":"b"}}}}`), CodeInvalidBody},
		{"unknown_top_field", []byte(`{"model":"m","state":{},"questions":{"q":{"type":"noul"}},"extra":true}`), CodeUnsupported},
		{"stream_true", []byte(`{"model":"m","state":{},"questions":{"q":{"type":"noul"}},"stream":true}`), CodeUnsupported},
		{"stream_false", []byte(`{"model":"m","state":{},"questions":{"q":{"type":"noul"}},"stream":false}`), CodeUnsupported},
		{"stream_null", []byte(`{"model":"m","state":{},"questions":{"q":{"type":"noul"}},"stream":null}`), CodeUnsupported},
		{"duplicate_state_key", []byte(`{"model":"m","state":{"a":1,"a":2},"questions":{"q":{"type":"noul"}}}`), CodeInvalidJSON},
		{"duplicate_question_key", []byte(`{"model":"m","state":{},"questions":{"q":{"type":"noul","type":"score"}}}`), CodeInvalidJSON},
		{"duplicate_question_name", []byte(`{"model":"m","state":{},"questions":{"q":{"type":"noul"},"q":{"type":"score"}}}`), CodeInvalidJSON},
		{"invalid_utf8", invalidUTF8, CodeInvalidJSON},
		{"escaped_surrogate", []byte(`{"model":"m","state":{"x":"\ud800"},"questions":{"q":{"type":"noul"}}}`), CodeInvalidJSON},
		{"too_deep", []byte(`{"model":"m","state":{"x":` + depth + `},"questions":{"q":{"type":"noul"}}}`), CodeInvalidJSON},
	} {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			assertProtocolCode(t, ValidateSystemOneRequest(tc.body), tc.code)
		})
	}

	t.Run("invalid/oversized", func(t *testing.T) {
		assertProtocolCode(t, ValidateSystemOneRequest(make([]byte, maxRequestBytes+1)), CodeTooLarge)
	})

	for name, body := range map[string]string{
		"answers": systemOneResponseFixture,
		"zero_values": `{"answers":{"score":{"type":"score","score":0,"confidence":0,
			"probabilities":{"a":0,"b":1}},"noul":{"type":"noul","noul":0}}}`,
		"empty_choice_with_score": `{"answers":{"q":{"choice":"","score":0}}}`,
		"error_null":              `{"error":null,"answers":{"q":{"type":"choice","choice":"a"}}}`,
		"invalid_model_and_usage": `{"model":{},"answers":{"q":{"type":"noul","noul":0}},
			"usage":{"input_tokens":-1}}`,
		"unknown_members": `{"provider_extra":{"x":1},"answers":{"q":{"type":"choice","choice":"a",
			"extra":123456789012345678901234567890}}}`,
		"answer_type_absent": `{"answers":{"q":{"choice":"a"}}}`,
		"answer_type_null":   `{"answers":{"q":{"type":null,"choice":"a"}}}`,
		"probabilities_empty": `{"answers":{"q":{"type":"choice","choice":"a",
			"probabilities":{}}}}`,
	} {
		t.Run("valid_response/"+name, func(t *testing.T) {
			if err := ValidateSystemOneResponse([]byte(body)); err != nil {
				t.Fatalf("valid response rejected: %v", err)
			}
		})
	}

	invalidResponseUTF8 := []byte(`{"answers":{"q":{"choice":"`)
	invalidResponseUTF8 = append(invalidResponseUTF8, 0xff)
	invalidResponseUTF8 = append(invalidResponseUTF8, []byte(`"}}}`)...)
	for _, tc := range []struct {
		name string
		body []byte
		code string
	}{
		{"not_object", []byte(`[]`), CodeInvalidBody},
		{"malformed_json", []byte(`nope`), CodeInvalidJSON},
		{"error_object", []byte(`{"error":{"message":"x"},"answers":{"q":{"choice":"a"}}}`), CodeUpstreamFailed},
		{"error_string", []byte(`{"error":"boom","answers":{"q":{"choice":"a"}}}`), CodeUpstreamFailed},
		{"error_false", []byte(`{"error":false,"answers":{"q":{"choice":"a"}}}`), CodeUpstreamFailed},
		{"missing_answers", []byte(`{"model":"m"}`), CodeInvalidBody},
		{"null_answers", []byte(`{"answers":null}`), CodeInvalidBody},
		{"answers_array", []byte(`{"answers":[]}`), CodeInvalidBody},
		{"answers_empty", []byte(`{"answers":{}}`), CodeInvalidBody},
		{"answer_not_object", []byte(`{"answers":{"q":[]}}`), CodeInvalidBody},
		{"answer_null", []byte(`{"answers":{"q":null}}`), CodeInvalidBody},
		{"answer_empty", []byte(`{"answers":{"q":{}}}`), CodeInvalidBody},
		{"choice_empty_only", []byte(`{"answers":{"q":{"choice":""}}}`), CodeInvalidBody},
		{"choice_not_string", []byte(`{"answers":{"q":{"choice":1}}}`), CodeInvalidBody},
		{"type_not_string", []byte(`{"answers":{"q":{"type":1,"choice":"a"}}}`), CodeInvalidBody},
		{"score_not_number", []byte(`{"answers":{"q":{"score":"high"}}}`), CodeInvalidBody},
		{"score_overflow", []byte(`{"answers":{"q":{"score":1e999}}}`), CodeInvalidBody},
		{"noul_not_number", []byte(`{"answers":{"q":{"noul":true}}}`), CodeInvalidBody},
		{"confidence_not_number", []byte(`{"answers":{"q":{"choice":"a","confidence":{}}}}`), CodeInvalidBody},
		{"probabilities_array", []byte(`{"answers":{"q":{"choice":"a","probabilities":[]}}}`), CodeInvalidBody},
		{"probability_not_number", []byte(`{"answers":{"q":{"choice":"a","probabilities":{"a":"0.5"}}}}`), CodeInvalidBody},
		{"probability_negative", []byte(`{"answers":{"q":{"choice":"a","probabilities":{"a":-0.1}}}}`), CodeInvalidBody},
		{"probability_above_one", []byte(`{"answers":{"q":{"choice":"a","probabilities":{"a":1.1}}}}`), CodeInvalidBody},
		{"duplicate_answer_key", []byte(`{"answers":{"q":{"choice":"a","choice":"b"}}}`), CodeInvalidJSON},
		{"invalid_utf8", invalidResponseUTF8, CodeInvalidJSON},
	} {
		t.Run("invalid_response/"+tc.name, func(t *testing.T) {
			assertProtocolCode(t, ValidateSystemOneResponse(tc.body), tc.code)
		})
	}

	t.Run("invalid_response/oversized", func(t *testing.T) {
		assertProtocolCode(t, ValidateSystemOneResponse(make([]byte, maxResponseBytes+1)), CodeTooLarge)
	})
}

func TestSystemOneScoreCriteriaScanDoesNotAllocate(t *testing.T) {
	raw := []byte(`[
		{"rubric": [1, 2]}, ["nested", {"label": "quote: \", brackets: [ ], { }, slash: \\"}],
		"text, ]", null, true, 1e1000
	]`)
	if count, err := decodeArrayCount(raw, 10, "score criteria"); err != nil || count != 6 {
		t.Fatalf("score criteria count = %d, err = %v; want 6 entries", count, err)
	}
	if allocs := testing.AllocsPerRun(20, func() {
		_, _ = decodeArrayCount(raw, 10, "score criteria")
	}); allocs != 0 {
		t.Fatalf("counting score criteria allocated %.1f times; want zero", allocs)
	}
}

// Score criteria rejection must not allocate once per array entry.
func TestSystemOneScoreCriteriaScanIsBounded(t *testing.T) {
	body := func(entries int) []byte {
		return []byte(`{"model":"m","state":{},"questions":{"q":{"type":"score","criteria":` +
			systemOneScoreLevels(entries) + `}}}`)
	}
	small, large := body(11), body(256)
	allocs := func(raw []byte) float64 {
		var err error
		n := testing.AllocsPerRun(20, func() { err = ValidateSystemOneRequest(raw) })
		if err == nil {
			t.Fatal("oversized score criteria were accepted")
		}
		assertProtocolCode(t, err, CodeInvalidBody)
		return n
	}
	smallAllocs, largeAllocs := allocs(small), allocs(large)
	if largeAllocs > smallAllocs+16 {
		t.Fatalf("256-entry rejection allocated %.1f times vs %.1f at 11 entries; want a bounded scan", largeAllocs, smallAllocs)
	}
}

// TestSystemOneRawNumberValidation keeps raw tokens untouched. The validator
// reports only an error; comparing the caller's buffer proves it did not
// decode and re-encode state, criteria, answers or extra members.
func TestSystemOneRawNumberValidation(t *testing.T) {
	request := []byte(`{"model":"synthetic-decision-model","state":{
		"big":123456789012345678901234567890,"tiny":1e-1000,"negzero":-0.0,
		"model":"inside-state","signature":"inside-state"},
		"questions":{
		 "kind":{"type":"choice","criteria":{"a":{"big":123456789012345678901234567890},"b":["1e-1000"]}},
		 "quality":{"type":"score","criteria":[123456789012345678901234567890,1e-1000]}}}`)
	before := append([]byte(nil), request...)
	if err := ValidateSystemOneRequest(request); err != nil {
		t.Fatalf("raw request rejected: %v", err)
	}
	if !bytes.Equal(request, before) {
		t.Fatal("request was rewritten")
	}
	for _, token := range []string{
		"123456789012345678901234567890", "1e-1000", "-0.0",
		`"model":"inside-state"`, `"signature":"inside-state"`,
	} {
		if !bytes.Contains(request, []byte(token)) {
			t.Fatalf("request token %q was lost", token)
		}
	}

	response := []byte(`{"model":"synthetic-returned-model","answers":{
		"quality":{"type":"score","score":123456789012345678901234567890,
			"confidence":0.0000001,"probabilities":{"a":0.123456789012345678901234567890,"b":0}},
		"zero":{"type":"score","score":0},
		"kind":{"type":"choice","choice":"a","extra":123456789012345678901234567890}},
		"usage":{"input_tokens":11,"output_tokens":7}}`)
	before = append([]byte(nil), response...)
	if err := ValidateSystemOneResponse(response); err != nil {
		t.Fatalf("raw response rejected: %v", err)
	}
	if !bytes.Equal(response, before) {
		t.Fatal("response was rewritten")
	}
	for _, token := range []string{
		"123456789012345678901234567890", "0.0000001",
		"0.123456789012345678901234567890", `"score":0`,
	} {
		if !bytes.Contains(response, []byte(token)) {
			t.Fatalf("response token %q was lost", token)
		}
	}
}

// TestSystemOneNoConversationCodec pins the decision protocol out of every
// conversation request, response and stream entry point, including a same-ID
// conversion that must never be treated as a raw passthrough.
func TestSystemOneNoConversationCodec(t *testing.T) {
	if got, err := Parse(string(SystemOne)); err != nil || got != SystemOne {
		t.Fatalf("canonical System One parse: id=%q err=%v", got, err)
	}
	if _, ok := codecFor(SystemOne); ok {
		t.Fatal("System One registered a conversation codec")
	}

	request := []byte(systemOneRequestFixture)
	response := []byte(systemOneResponseFixture)
	ids := append(append([]ID(nil), conversationIDs...), SystemOne)

	assertProtocolCode(t, convertRequestError(SystemOne, SystemOne, request), CodeIncompatible)
	assertProtocolCode(t, convertResponseError(SystemOne, SystemOne, response), CodeIncompatible)
	for _, id := range ids {
		if id == SystemOne {
			continue
		}
		assertProtocolCode(t, convertRequestError(SystemOne, id, request), CodeIncompatible)
		assertProtocolCode(t, convertRequestError(id, SystemOne, request), CodeIncompatible)
		assertProtocolCode(t, convertResponseError(SystemOne, id, response), CodeIncompatible)
		assertProtocolCode(t, convertResponseError(id, SystemOne, response), CodeIncompatible)
	}
	assertProtocolCode(t, decodeRequestError(SystemOne, request), CodeIncompatible)
	assertProtocolCode(t, encodeRequestError(SystemOne), CodeIncompatible)
	assertProtocolCode(t, decodeResponseError(SystemOne, response), CodeIncompatible)
	assertProtocolCode(t, encodeResponseError(SystemOne), CodeIncompatible)
	if d, err := NewDecoder(SystemOne); err == nil || d != nil {
		t.Fatalf("System One decoder: %v %v", d, err)
	} else {
		assertProtocolCode(t, err, CodeIncompatible)
	}
	if e, err := NewEncoder(SystemOne); err == nil || e != nil {
		t.Fatalf("System One encoder: %v %v", e, err)
	} else {
		assertProtocolCode(t, err, CodeIncompatible)
	}
}

func convertRequestError(from, to ID, body []byte) error {
	_, err := ConvertRequest(from, to, body, RequestOptions{})
	return err
}

func convertResponseError(from, to ID, body []byte) error {
	_, err := ConvertResponse(from, to, body, ResponseOptions{})
	return err
}

func decodeRequestError(id ID, body []byte) error {
	_, _, err := DecodeRequest(id, body, RequestOptions{})
	return err
}

func encodeRequestError(id ID) error {
	_, _, err := EncodeRequest(id, &Request{Model: "synthetic-model"}, RequestOptions{})
	return err
}

func decodeResponseError(id ID, body []byte) error {
	_, _, err := DecodeResponse(id, body, ResponseOptions{})
	return err
}

func encodeResponseError(id ID) error {
	_, _, err := EncodeResponse(id, &Response{}, ResponseOptions{})
	return err
}

// systemOneChoiceOptions builds a synthetic choice criteria object with n
// distinct members; callers use it to probe the schema's member bound.
func systemOneChoiceOptions(n int) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `"k%d":"level %d"`, i, i)
	}
	return b.String()
}

// systemOneScoreLevels builds a synthetic score criteria array with n entries.
func systemOneScoreLevels(n int) string {
	var b strings.Builder
	b.WriteByte('[')
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `"level %d"`, i)
	}
	b.WriteByte(']')
	return b.String()
}

func TestSystemOneEncodeErrorShape(t *testing.T) {
	got := string(EncodeError(SystemOne, 400, ErrorInfo{
		Type:    "unsupported_feature",
		Message: "request is not supported",
	}))
	want := `{"error":{"code":"unsupported_feature","message":"request is not supported"}}`
	if got != want {
		t.Fatalf("System One error = %s, want %s", got, want)
	}
}
