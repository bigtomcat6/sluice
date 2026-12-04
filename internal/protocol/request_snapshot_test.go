package protocol

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestRequestSnapshotChatFacts(t *testing.T) {
	image := []byte(`{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://media.example.test/a.png"}}]}]}`)
	plain := []byte(`{"model":"m","messages":[{"role":"user","content":"hello"}]}`)
	tooled := []byte(`{"model":"m","messages":[{"role":"user","content":"x"}],"tools":[{"type":"function","function":{"name":"x","parameters":{"type":"object"}}}]}`)
	legacy := []byte(`{"model":"m","messages":[{"role":"user","content":"x"}],"functions":[{"name":"x","parameters":{"type":"object"}}]}`)
	history := []byte(`{"model":"m","messages":[{"role":"tool","tool_call_id":"call_1","content":"x"},{"role":"user","content":"next"}]}`)

	cases := []struct {
		name string
		body []byte
	}{
		{"image", image},
		{"plain", plain},
		{"tools", tooled},
		{"functions", legacy},
		{"history", history},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			snapshot, err := NewRequestSnapshot(OpenAIChat, tc.body, maxRequestBytes)
			if err != nil {
				t.Fatalf("snapshot: %v", err)
			}
			wantMedia, err := InspectRequestMediaWithin(OpenAIChat, tc.body, maxRequestBytes)
			if err != nil {
				t.Fatalf("inspect: %v", err)
			}
			gotMedia, mediaErr := snapshot.Media()
			if mediaErr != nil {
				t.Fatalf("snapshot media: %v", mediaErr)
			}
			if gotMedia.Images != wantMedia.Images || gotMedia.Documents != wantMedia.Documents || gotMedia.Audio != wantMedia.Audio || gotMedia.Video != wantMedia.Video {
				t.Fatalf("media mismatch: got %+v want %+v", gotMedia, wantMedia)
			}
			wantTools, err := ChatBodyNeedsTools(tc.body)
			if err != nil {
				t.Fatalf("ChatBodyNeedsTools: %v", err)
			}
			gotTools, err := snapshot.NeedsTools()
			if err != nil {
				t.Fatalf("NeedsTools: %v", err)
			}
			if gotTools != wantTools {
				t.Fatalf("needsTools: got %v want %v", gotTools, wantTools)
			}
			if !snapshot.Matches(OpenAIChat, tc.body, maxRequestBytes) {
				t.Fatal("snapshot rejects its own bytes")
			}
		})
	}

	// Invalid UTF-16 escapes are rejected by a raw snapshot even though they
	// decode harmlessly; the validator must keep the strict proof before the
	// snapshot replaces the protocol parse.
	bad := []byte(`{"model":"m","messages":[{"role":"user","content":"\ud800"}]}`)
	if _, err := NewRequestSnapshot(OpenAIChat, bad, maxRequestBytes); err == nil {
		t.Fatal("expected unicode rejection from the raw snapshot")
	}
	var badTop map[string]json.RawMessage
	if err := json.Unmarshal(bad, &badTop); err != nil {
		t.Fatalf("decode tolerant top: %v", err)
	}
	if _, err := NewValidatedRequestSnapshot(OpenAIChat, bad, maxRequestBytes, badTop, nil); err == nil {
		t.Fatal("expected unicode rejection from the validated snapshot")
	}

	// Changed bytes must not match the snapshot.
	snapshot, err := NewRequestSnapshot(OpenAIChat, plain, maxRequestBytes)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	tampered := append([]byte(nil), plain...)
	tampered[len(tampered)-1] = 'x'
	if snapshot.Matches(OpenAIChat, tampered, maxRequestBytes) {
		t.Fatal("snapshot matched a different body")
	}
	if snapshot.Matches(OpenAIResponses, plain, maxRequestBytes) {
		t.Fatal("snapshot matched another protocol")
	}
	if snapshot.Matches(OpenAIChat, plain, 1) {
		t.Fatal("snapshot matched another bound")
	}
}

// ChatOutputLimits copies only the two budget members: absent stays nil, a
// present JSON null stays null, and a caller cannot alias the snapshot.
func TestRequestSnapshotChatOutputLimits(t *testing.T) {
	body := []byte(`{"model":"m","max_tokens":100,"max_completion_tokens":null,"messages":[{"role":"user","content":"hi"}]}`)
	snapshot, err := NewRequestSnapshot(OpenAIChat, body, maxRequestBytes)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	maxTokens, maxCompletion := snapshot.ChatOutputLimits()
	if string(maxTokens) != `100` || string(maxCompletion) != `null` {
		t.Fatalf("tokens: %q / %q", maxTokens, maxCompletion)
	}
	maxTokens[0] = '9'
	if got, _ := snapshot.ChatOutputLimits(); string(got) != `100` {
		t.Fatalf("ChatOutputLimits aliases the snapshot: %q", got)
	}

	plain, err := NewRequestSnapshot(OpenAIChat, []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`), maxRequestBytes)
	if err != nil {
		t.Fatalf("plain snapshot: %v", err)
	}
	if a, b := plain.ChatOutputLimits(); a != nil || b != nil {
		t.Fatalf("absent members: %q / %q", a, b)
	}

	other, err := NewRequestSnapshot(OpenAIResponses, []byte(`{"model":"m","input":"x","max_tokens":5}`), maxRequestBytes)
	if err != nil {
		t.Fatalf("responses snapshot: %v", err)
	}
	if a, b := other.ChatOutputLimits(); a != nil || b != nil {
		t.Fatalf("non-Chat snapshot returned Chat members: %q / %q", a, b)
	}
	var nilSnapshot *RequestSnapshot
	if a, b := nilSnapshot.ChatOutputLimits(); a != nil || b != nil {
		t.Fatalf("nil snapshot returned members: %q / %q", a, b)
	}
}

func TestRequestSnapshotNeedsToolsError(t *testing.T) {
	// Malformed legacy functions mirror the tool-history error path.
	bad := []byte(`{"model":"m","messages":[{"role":"user","content":"x"}],"functions":{"bad":1}}`)
	var top map[string]json.RawMessage
	if err := json.Unmarshal(bad, &top); err != nil {
		t.Fatalf("decode tolerant top: %v", err)
	}
	snapshot, err := NewValidatedRequestSnapshot(OpenAIChat, bad, maxRequestBytes, top, nil)
	if err != nil {
		t.Fatalf("constructed snapshot: %v", err)
	}
	if _, err := snapshot.NeedsTools(); err == nil {
		t.Fatal("expected malformed functions to fail the tools preflight")
	}
}

func TestRequestAuditCacheExactKey(t *testing.T) {
	image := []byte(`{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://media.example.test/a.png"}}]}]}`)
	bigLimit := int64(maxRequestBytes)

	cache := NewRequestAuditCache()
	for _, bound := range []int64{bigLimit, 0} {
		if media, sealed, err := cache.InspectPrivacy(OpenAIChat, image, bound); err != nil || sealed || media.Images != 1 {
			t.Fatalf("inspect image: media=%+v sealed=%v err=%v", media, sealed, err)
		}
	}
	if cache.next != 1 {
		t.Fatal("equivalent bounds caused a second inspection")
	}
	if _, err := cache.InspectMedia(OpenAIChat, image, int64(len(image)-1)); err == nil || err.(*Error).Code != CodeTooLarge {
		t.Fatalf("different bound should refuse the image: %v", err)
	}
	if media, err := cache.InspectMedia(OpenAIResponses, image, bigLimit); err != nil || media.Images != 0 {
		t.Fatalf("Responses inherited Chat media: %+v %v", media, err)
	}
	// Same-length rewrite: a tool image must fail its own audit.
	rewritten := bytes.Replace(image, []byte(`"role":"user"`), []byte(`"role":"tool"`), 1)
	if _, err := cache.InspectMedia(OpenAIChat, rewritten, bigLimit); err == nil {
		t.Fatal("changed body borrowed the valid user's media proof")
	}

	// Cached errors are returned again for exactly these bytes.
	invalid := []byte(`{"model":"m",`)
	if _, err := cache.InspectMedia(OpenAIChat, invalid, bigLimit); err == nil {
		t.Fatal("expected inspect error")
	}
	if _, err := cache.InspectMedia(OpenAIChat, invalid, bigLimit); err == nil {
		t.Fatal("expected cached inspect error")
	}

	// An unsupported Responses media slot is rejected and the error is cached.
	// Responses reads `input`, so the fixture must use that member (a Chat-shaped
	// `messages` body would be ignored and prove nothing).
	unsupported := []byte(`{"model":"m","input":[{"type":"message","role":"assistant","content":[{"type":"input_image","image_url":"https://media.example.test/a.png"}]}]}`)
	if _, err := cache.InspectMedia(OpenAIResponses, unsupported, bigLimit); err == nil {
		t.Fatal("expected responses unsupported media error")
	}
	if _, err := cache.InspectMedia(OpenAIResponses, unsupported, bigLimit); err == nil {
		t.Fatal("expected cached responses unsupported media error")
	}
}

func TestRequestSnapshotAuditMemoRejectsChangedBytes(t *testing.T) {
	body := []byte(`{"model":"m","input":[{"type":"reasoning","encrypted_content":"opaque"}]}`)
	snapshot, err := NewRequestSnapshot(OpenAIResponses, body, 0)
	if err != nil {
		t.Fatal(err)
	}
	cache := snapshot.NewAuditCache()
	if media, sealed, err := cache.InspectPrivacy(OpenAIResponses, bytes.Clone(body), 0); err != nil || !sealed || media.Images != 0 {
		t.Fatalf("snapshot audit: %+v, sealed=%t, error=%v", media, sealed, err)
	}
	if cache.next != 0 {
		t.Fatal("exact admitted bytes required a new structural audit")
	}
	// Same size but invalid Unicode: the source snapshot cannot bless the rewrite.
	changed := bytes.Replace(body, []byte(`opaque`), []byte(`\ud800`), 1)
	if _, _, err := cache.InspectPrivacy(OpenAIResponses, changed, 0); err == nil {
		t.Fatal("changed body skipped its strict Unicode check")
	}
}

// Nil-cache path must behave like no memoization.
func TestRequestAuditCacheNil(t *testing.T) {
	text := []byte(`{"model":"m","messages":[{"role":"user","content":"hello"}]}`)
	var cache *RequestAuditCache
	if _, err := cache.InspectMedia(OpenAIChat, text, maxRequestBytes); err != nil {
		t.Fatalf("nil cache must still inspect: %v", err)
	}
}

// Metadata accessors and immutability.
func TestRequestSnapshotMetadata(t *testing.T) {
	body := []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
	snapshot, err := NewRequestSnapshot(OpenAIChat, body, maxRequestBytes)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if snapshot.ID() != OpenAIChat {
		t.Fatalf("id: %s", snapshot.ID())
	}
	if !snapshot.Chat() {
		t.Fatal("chat flag")
	}
	if snapshot.Length() != len(body) {
		t.Fatalf("length: %d", snapshot.Length())
	}
	if snapshot.Limit() != maxRequestBytes {
		t.Fatalf("limit: %d", snapshot.Limit())
	}
	if len(snapshot.Top()) != 2 {
		t.Fatalf("top members: %d", len(snapshot.Top()))
	}
	if got := len(snapshot.Messages()); got != 1 {
		t.Fatalf("messages: %d", got)
	}

	// Accessors return owned copies: a consumer cannot corrupt the snapshot or
	// make Matches claim the original bytes after changing its own view.
	top := snapshot.Top()
	top["model"] = []byte(`"tampered"`)
	top["messages"] = []byte(`[]`)
	messages := snapshot.Messages()
	messages[0] = []byte(`{"role":"user","content":"changed"}`)
	if got := snapshot.Top()["model"]; string(got) != `"m"` {
		t.Fatalf("Top alias escaped: %s", got)
	}
	if got := snapshot.Messages()[0]; string(got) == `{"role":"user","content":"changed"}` {
		t.Fatal("Messages alias escaped")
	}
	if !snapshot.Matches(OpenAIChat, body, maxRequestBytes) {
		t.Fatal("snapshot stopped matching its admitted bytes")
	}
	// A changed caller body no longer matches even at the same length.
	changed := append([]byte(nil), body...)
	changed[len(changed)-2] = 'X'
	if snapshot.Matches(OpenAIChat, changed, maxRequestBytes) {
		t.Fatal("snapshot matched a changed body")
	}

	// The validated decode path produces the same IR as the byte path.
	decodedTop, decodeErr := snapshot.DecodeChatEstimate(snapshot.Top())
	if decodeErr != nil || decodedTop == nil {
		t.Fatalf("DecodeChatEstimate: %v", decodeErr)
	}
	fromBytes, _, err := DecodeRequestValidatedWithin(OpenAIChat, body, RequestOptions{}, maxRequestBytes)
	if err != nil {
		t.Fatalf("byte decode: %v", err)
	}
	assertSameSnapshotIR(t, fromBytes, decodedTop)
	changedTop := snapshot.Top()
	changedTop["messages"] = []byte(`[{"role":"user","content":"bye"}]`)
	if _, err := snapshot.DecodeChatEstimate(changedTop); err == nil {
		t.Fatal("estimate borrowed messages for a changed payload")
	}
}

func assertSameSnapshotIR(t *testing.T, want, got *Request) {
	t.Helper()
	wantJSON, err := json.Marshal(want)
	if err != nil {
		t.Fatalf("marshal want: %v", err)
	}
	gotJSON, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal got: %v", err)
	}
	if !bytes.Equal(wantJSON, gotJSON) {
		t.Fatalf("decoded request differs:\n want=%s\n  got=%s", wantJSON, gotJSON)
	}
}

func TestValidatedSnapshotOwnsRawMembers(t *testing.T) {
	body := []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object"}}}]}`)
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		t.Fatal(err)
	}
	var messages []json.RawMessage
	if err := json.Unmarshal(top["messages"], &messages); err != nil {
		t.Fatal(err)
	}
	snapshot, err := NewValidatedRequestSnapshot(OpenAIChat, body, 0, top, messages)
	if err != nil {
		t.Fatal(err)
	}
	top["model"][1] = 'x'
	messages[0][0] = '['
	snapshot.Top()["model"][1] = 'y'
	snapshot.Messages()[0][0] = '['
	tools := snapshot.Tools()
	if len(tools) != 1 {
		t.Fatalf("got %d tools", len(tools))
	}
	tools[0][0] = '['
	if snapshot.Tools()[0][0] != '{' {
		t.Fatal("tool bytes alias the snapshot")
	}
	if got := string(snapshot.Top()["model"]); got != `"m"` || snapshot.Messages()[0][0] != '{' {
		t.Fatalf("source or accessor mutation changed snapshot: model %s", got)
	}
	original := append([]byte(nil), body...)
	body[10] = 'z'
	if snapshot.Matches(OpenAIChat, body, 0) || !snapshot.Matches(OpenAIChat, original, 0) {
		t.Fatal("snapshot identity changed with the caller's bytes")
	}
}
