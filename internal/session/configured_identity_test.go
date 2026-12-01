package session

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"net/http"
	"strings"
	"testing"
)

func TestConfiguredNamespaceSeparatesSharedHarnessID(t *testing.T) {
	headers := http.Header{"X-Router-Session": {"shared-harness-session"}}
	seen := map[string]bool{}
	for _, endpoint := range []string{"plan", "code", "review"} {
		got, err := IdentifyEndpoint(headers, endpoint, testSecret())
		if err != nil || seen[got] || len(got) != 64 {
			t.Fatalf("namespace collision: %v", err)
		}
		// Independent encoding oracle: three 8-byte big-endian byte lengths.
		mac := hmac.New(sha256.New, testSecret())
		for _, part := range []string{"local-llm-router/v2/endpoint-session", endpoint, "shared-harness-session"} {
			var size [8]byte
			binary.BigEndian.PutUint64(size[:], uint64(len(part)))
			mac.Write(size[:])
			mac.Write([]byte(part))
		}
		if got != hex.EncodeToString(mac.Sum(nil)) {
			t.Fatal("wrong domain/tuple encoding")
		}
		seen[got] = true
	}
}

func TestConfiguredIdentityRetainsHeaderRules(t *testing.T) {
	for _, alias := range sessionAliases {
		got, err := IdentifyEndpoint(http.Header{alias: {"valid"}}, "plan", testSecret())
		want, _ := IdentifyEndpoint(http.Header{"X-Router-Session": {"valid"}}, "plan", testSecret())
		if err != nil || got != want {
			t.Fatal("alias changed")
		}
	}
	for _, h := range []http.Header{
		{}, {"X-Router-Session": {"a", "a"}}, {"X-Router-Session": {"a"}, "X-Session-Id": {"b"}},
		{"X-Router-Session": {"a,b"}}, {"X-Router-Session": {"a b"}}, {"X-Router-Session": {"\x7f"}},
		{"X-Router-Session": {"é"}}, {"X-Router-Session": {strings.Repeat("x", 257)}},
	} {
		if _, err := IdentifyEndpoint(h, "plan", testSecret()); err == nil {
			t.Fatal("invalid header accepted")
		}
	}
}
