package control

import (
	"encoding/json"
	"testing"
)

func openCodeLimitSnapshotFixture() Snapshot {
	s := staticSnapshot()
	input := int64(4096)
	s.Endpoints[0].OpenCodeLimit = &OpenCodeLimit{Context: 8192, Input: &input, Output: 4096}
	return s
}

func TestOpenCodeLimitDecodeRoundTrip(t *testing.T) {
	s := openCodeLimitSnapshotFixture()
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeSnapshot(raw, s.CoreBuild)
	if err != nil {
		t.Fatal(err)
	}
	got := decoded.Endpoints[0].OpenCodeLimit
	if got == nil || got.Context != 8192 || got.Output != 4096 || got.Input == nil || *got.Input != 4096 {
		t.Fatalf("decoded open_code_limit = %+v", got)
	}
}

func TestOpenCodeLimitDecodeAcceptsAbsentAndRejectsMalformed(t *testing.T) {
	s := openCodeLimitSnapshotFixture()
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatal(err)
	}
	var endpoints []map[string]json.RawMessage
	if err := json.Unmarshal(root["endpoints"], &endpoints); err != nil {
		t.Fatal(err)
	}

	// An older producer simply omits the additive object.
	delete(endpoints[0], "open_code_limit")
	root["endpoints"], _ = json.Marshal(endpoints)
	absent, _ := json.Marshal(root)
	decoded, err := DecodeSnapshot(absent, s.CoreBuild)
	if err != nil || decoded.Endpoints[0].OpenCodeLimit != nil {
		t.Fatalf("absent open_code_limit: %+v err=%v", decoded.Endpoints[0].OpenCodeLimit, err)
	}

	cases := []struct {
		name  string
		limit string
	}{
		{"null object", `null`},
		{"null input", `{"context":8192,"input":null,"output":4096}`},
		{"zero context", `{"context":0,"output":4096}`},
		{"input above context", `{"context":8192,"input":8193,"output":4096}`},
		{"output above context", `{"context":8192,"output":8193}`},
		{"fractional", `{"context":8192.5,"output":4096}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			endpoints[0]["open_code_limit"] = json.RawMessage(tc.limit)
			root["endpoints"], _ = json.Marshal(endpoints)
			bad, _ := json.Marshal(root)
			if _, err := DecodeSnapshot(bad, s.CoreBuild); err == nil {
				t.Fatalf("malformed open_code_limit accepted: %s", tc.limit)
			}
		})
	}
}
