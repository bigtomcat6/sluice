package control

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestProtocolSnapshotAPIs(t *testing.T) {
	accepted := []string{"openai-compatible", "openai-responses", "anthropic-messages", "gemini", "ollama", "system-one"}
	for _, api := range accepted {
		t.Run(api, func(t *testing.T) {
			s := staticSnapshot()
			s.Providers[0].API = api
			blob, err := marshalSnapshot(s)
			if err != nil {
				t.Fatal(err)
			}
			decoded, err := DecodeSnapshot(blob, s.CoreBuild)
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			if len(decoded.Providers) != 1 || decoded.Providers[0].API != api {
				t.Fatalf("api lost: %#v", decoded.Providers)
			}
			round, err := json.Marshal(decoded)
			if err != nil || !bytes.Contains(round, []byte(`"api":"`+api+`"`)) {
				t.Fatalf("round trip: %s %v", round, err)
			}
		})
	}
	for _, api := range []string{"", "openai-chat", "openai-compatible ", "OpenAI-Completions", "systemone", "System-One", "system-one ", "unsupported"} {
		t.Run("reject_"+api, func(t *testing.T) {
			s := staticSnapshot()
			s.Providers[0].API = api
			blob, err := json.Marshal(s)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := DecodeSnapshot(blob, s.CoreBuild); err == nil {
				t.Fatalf("accepted api %q", api)
			}
		})
	}
	s := staticSnapshot()
	blob, err := marshalSnapshot(s)
	if err != nil {
		t.Fatal(err)
	}
	oversize := append(blob, bytes.Repeat([]byte(" "), MaxSnapshotBytes-len(blob)+1)...)
	if len(oversize) <= MaxSnapshotBytes {
		t.Fatal("test fixture did not exceed the boundary")
	}
	if _, err := DecodeSnapshot(oversize, s.CoreBuild); err == nil {
		t.Fatal("accepted a snapshot over 512 KiB")
	}
}
