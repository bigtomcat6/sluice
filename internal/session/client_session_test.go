package session

import (
	"net/http"
	"strings"
	"testing"
)

func TestClientSessionFromHeader(t *testing.T) {
	valid := strings.Repeat("s", 256)
	cases := []struct {
		name   string
		header http.Header
		wantOK bool
		wantID string
	}{
		{"absent", http.Header{}, false, ""},
		{"valid", http.Header{"X-Opencode-Session-Id": {"ses_abc-123"}}, true, "ses_abc-123"},
		{"non canonical key", http.Header{"x-opencode-session-id": {"ses_raw_case"}}, true, "ses_raw_case"},
		{"content preserved verbatim", http.Header{"x-opencode-session-id": {"Ses_ABC.123:XYZ"}}, true, "Ses_ABC.123:XYZ"},
		{"max length", http.Header{"x-opencode-session-id": {valid}}, true, valid},
		{"duplicate same casing", http.Header{"X-Opencode-Session-Id": {"a", "a"}}, false, ""},
		{"duplicate mixed casing", http.Header{"X-Opencode-Session-Id": {"a"}, "x-opencode-session-id": {"a"}}, false, ""},
		{"different values", http.Header{"X-Opencode-Session-Id": {"a", "b"}}, false, ""},
		{"empty", http.Header{"X-Opencode-Session-Id": {""}}, false, ""},
		{"comma", http.Header{"X-Opencode-Session-Id": {"a,b"}}, false, ""},
		{"space", http.Header{"X-Opencode-Session-Id": {"a b"}}, false, ""},
		{"control", http.Header{"X-Opencode-Session-Id": {"a\tb"}}, false, ""},
		{"non ascii", http.Header{"X-Opencode-Session-Id": {"sés"}}, false, ""},
		{"too long", http.Header{"X-Opencode-Session-Id": {strings.Repeat("s", 257)}}, false, ""},
		{"affinity alias is not this header", http.Header{"X-Opencode-Session": {"ses_affinity"}}, false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := ClientSessionFromHeader(tc.header)
			if ok != tc.wantOK {
				t.Fatalf("ok = %t, want %t", ok, tc.wantOK)
			}
			if !ok {
				if got != nil {
					t.Fatalf("unknown header produced %+v", got)
				}
				return
			}
			if got.Client != "opencode" || got.ID != tc.wantID {
				t.Fatalf("client session = %+v", got)
			}
		})
	}
}

// The native id never becomes routing identity: a request carrying only that
// header still needs one of the existing affinity aliases.
func TestClientSessionHeaderDoesNotFeedIdentify(t *testing.T) {
	h := http.Header{"X-Opencode-Session-Id": {"ses_native_only"}}
	if _, err := IdentifyEndpoint(h, "build", []byte(strings.Repeat("k", 32))); err == nil {
		t.Fatal("native client session header satisfied the affinity identity")
	} else if e, ok := err.(*Error); !ok || e.Code != CodeSessionRequired {
		t.Fatalf("identity error = %v", err)
	}
}
