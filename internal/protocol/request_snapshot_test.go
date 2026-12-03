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
	text := []byte(`{"model":"m","messages":[{"role":"user","content":"hello"}]}`)
	image := []byte(`{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://media.example.test/a.png"}}]}]}`)
	bigLimit := int64(maxRequestBytes)

	// Digest key: two different bodies do not share a result.
	cache := NewRequestAuditCache()
	if _, _, _, ok := cache.lookup(text, OpenAIChat, bigLimit); ok {
		t.Fatal("fresh cache reports a hit")
	}
	if _, _, _, ok := cache.lookup(image, OpenAIChat, bigLimit); ok {
		t.Fatal("empty cache reports a hit")
	}
	if _, sealed, err := cache.InspectPrivacy(OpenAIChat, image, bigLimit); err != nil || sealed {
		t.Fatalf("inspect image: sealed=%v err=%v", sealed, err)
	}
	// Hit for identical bytes and bound.
	if _, _, _, ok := cache.lookup(image, OpenAIChat, bigLimit); !ok {
		t.Fatal("exact body should hit")
	}
	// Different bound misses even for identical bytes.
	if _, _, _, ok := cache.lookup(image, OpenAIChat, bigLimit+1); ok {
		t.Fatal("different bound must not hit")
	}
	// Different protocol misses even for identical bytes.
	if _, _, _, ok := cache.lookup(image, OpenAIResponses, bigLimit); ok {
		t.Fatal("different protocol must not hit")
	}
	// Same length does not matter: the digest decides.
	rewritten := append([]byte(nil), image...)
	for i := range rewritten {
		rewritten[i] = 'x'
	}
	rewritten[0] = '{'
	if _, _, _, ok := cache.lookup(rewritten, OpenAIChat, bigLimit); ok {
		t.Fatal("same-length different body must not hit")
	}

	// Cached errors are returned again for exactly these bytes.
	invalid := []byte(`{"model":"m",`)
	if _, err := cache.InspectMedia(OpenAIChat, invalid, bigLimit); err == nil {
		t.Fatal("expected inspect error")
	}
	if _, err := cache.InspectMedia(OpenAIChat, invalid, bigLimit); err == nil {
		t.Fatal("expected cached inspect error")
	}

	// An invalid media body still reports media facts and repeats them on hit.
	unsupported := []byte(`{"model":"m","messages":[{"role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,AAAA"}}]}]`)
	if _, err := cache.InspectMedia(OpenAIResponses, unsupported, bigLimit); err == nil {
		t.Fatal("expected responses unsupported media error")
	}
}

// Nil-cache path must behave like no memoization.
func TestRequestAuditCacheNil(t *testing.T) {
	text := []byte(`{"model":"m","messages":[{"role":"user","content":"hello"}]}`)
	var cache *RequestAuditCache
	if _, err := cache.InspectMedia(OpenAIChat, text, maxRequestBytes); err != nil {
		t.Fatalf("nil cache must still inspect: %v", err)
	}
	if _, _, _, ok := cache.lookup(text, OpenAIChat, maxRequestBytes); ok {
		t.Fatal("nil cache must not report hits")
	}
}

// Metadata accessors.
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
	if !bytes.Equal(snapshot.Body(), body) {
		t.Fatal("body")
	}
	if len(snapshot.Top()) != 2 {
		t.Fatalf("top members: %d", len(snapshot.Top()))
	}
	if got := len(snapshot.Messages()); got != 1 {
		t.Fatalf("messages: %d", got)
	}
}
