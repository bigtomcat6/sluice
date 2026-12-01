package privacy

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
)

// TestPrivacyJSONPathSegments prevents dot-joined keys from aliasing real
// protocol paths. Only actual path segments receive structural protection.
func TestPrivacyJSONPathSegments(t *testing.T) {
	const secret = "SYNTHETIC_SEGMENT_42"
	p := privacyTestPolicy(t, func(s *Settings) {
		s.Words = []string{secret, "SYNTHETIC_ROLE_VALUE", "SYNTHETIC_BUSINESS_ID"}
	})
	body := []byte(`{
  "model": "m",
  "messages": [{"role": "user", "content": "` + secret + `"}],
  "extensions": {
    "messages.content": "` + secret + `",
    "messages.0.content": "` + secret + `",
    "role": "SYNTHETIC_ROLE_VALUE",
    "id": "SYNTHETIC_BUSINESS_ID",
    "nested": {"messages": [{"content": "` + secret + `"}]}
  }
}`)
	prep, err := NewEngine(mustEngineStore(t), nil).MaskJSON(context.Background(), p, Scope{SessionHMAC: "synthetic-path-segments"}, body, RequestPriority)
	if err != nil {
		t.Fatalf("path segment fixture: %v", err)
	}
	defer prep.Close()
	out := prep.Body()
	if bytes.Contains(out, []byte(secret)) || bytes.Contains(out, []byte("SYNTHETIC_ROLE_VALUE")) ||
		bytes.Contains(out, []byte("SYNTHETIC_BUSINESS_ID")) {
		t.Fatal("a business string in an extension escaped scanning")
	}
	if !bytes.Contains(out, []byte(`"role": "user"`)) {
		t.Fatal("actual protocol role was not preserved")
	}
	var decoded map[string]any
	if err := json.Unmarshal(out, &decoded); err != nil {
		t.Fatal("path segment output is not valid JSON")
	}
}
