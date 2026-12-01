package verify

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"hard-audit-v3-go/internal/contract"
	"hard-audit-v3-go/internal/testfixture"
	"testing"
)

func FuzzBundle(f *testing.F) {
	c := testfixture.GoBoundary(1)
	var o Observation
	if err := json.Unmarshal(c.Observation, &o); err != nil {
		f.Fatal(err)
	}
	r, code := NewRegistry(c.Registry, sha256.Sum256(c.Registry), o)
	if code != "" {
		f.Fatal(code)
	}
	for _, seed := range [][]byte{nil, []byte("{}"), testfixture.Synthetic().Bundle, testfixture.Incident().Bundle, c.Bundle, testfixture.GoBoundary(2).Bundle, testfixture.GoBoundary(3).Bundle, append(append([]byte(nil), c.Bundle...), '\n')} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) > contract.WireMax+1 {
			return
		}
		p := VerifyBundle(raw, r)
		one, code := EncodeReport(p)
		if code != "" {
			t.Fatal("unencodable report", code)
		}
		two, code := EncodeReport(VerifyBundle(raw, r))
		if code != "" || !bytes.Equal(one, two) {
			t.Fatal("nondeterministic report")
		}
		if p.Result == "ENGINE_ERROR" || p.Result == "PASS" && !bytes.Equal(raw, c.Bundle) {
			t.Fatal("mutated corpus unexpectedly accepted or panicked", p.ErrorCodes)
		}
		if _, code := contract.ParseCJ2(one, contract.ReportLimits); code != "" {
			t.Fatal(code)
		}
	})
}
