package jsonstrict

import (
	"errors"
	"strings"
	"testing"
)

// TestDecodedKeysUseJSONReplacementSemantics pins the key identity rules the
// hand scanner must preserve from encoding/json on Go 1.25: unpaired UTF-16
// surrogates and invalid UTF-8 bytes both decode to U+FFFD before comparison.
func TestDecodedKeysUseJSONReplacementSemantics(t *testing.T) {
	duplicates := []string{
		`{"\ud800":1,"\ud801":2}`,
		`{"\ud800":1,"\udbff":2}`,
		`{"\udfff":1,"\ud800":2}`,
		`{"\ud800":1,"\ufffd":2}`,
		`{"\ud800\ud800":1,"\udbff\udbff":2}`,
		"{\"\xff\":1,\"\\ufffd\":2}",
		`{"\ud83d\ude80":1,"🚀":2}`,
		`{"\uD83D\uDE80":1,"\ud83d\ude80":2}`,
	}
	for _, body := range duplicates {
		if err := CheckNoDuplicateKeys([]byte(body)); !errors.Is(err, ErrDuplicateKey) {
			t.Fatalf("%s: err = %v, want ErrDuplicateKey", body, err)
		}
	}

	distinct := []string{
		`{"\ud800\udc00":1,"\ud800":2}`,
		`{"\ud83d\ude80":1,"\ud83d\ude81":2}`,
		`{"\u0061":1,"\u0062":2}`,
	}
	for _, body := range distinct {
		if err := CheckNoDuplicateKeys([]byte(body)); err != nil {
			t.Fatalf("%s: unexpected error: %v", body, err)
		}
	}
}

// TestDecodedKeysHandleEveryEscapePair checks each JSON escape against its
// decoded form, including a raw UTF-8 key and its \u form.
func TestDecodedKeysHandleEveryEscapePair(t *testing.T) {
	bodies := []string{
		`{"\"":1,"\u0022":2}`,
		`{"\\":1,"\u005c":2}`,
		`{"\/":1,"/":2}`,
		`{"\b":1,"\u0008":2}`,
		`{"\f":1,"\u000c":2}`,
		`{"\n":1,"\u000a":2}`,
		`{"\r":1,"\u000d":2}`,
		`{"\t":1,"\u0009":2}`,
		`{"é":1,"\u00e9":2}`,
		`{"🚀":1,"\ud83d\ude80":2}`,
		`{"\ud800\u0061":1,"\ufffda":2}`,
		`{"\ud800x":1,"\ufffdx":2}`,
		`{"é\u0061":1,"éa":2}`,
		"{\"\xff\\u0061\":1,\"\\ufffda\":2}",
	}
	for _, body := range bodies {
		if err := CheckNoDuplicateKeys([]byte(body)); !errors.Is(err, ErrDuplicateKey) {
			t.Fatalf("%s: err = %v, want ErrDuplicateKey", body, err)
		}
	}
}

// TestKeySetHandlesObjectsLargerThanInline exercises the map overflow path and
// proves keys seen before the spill are still checked for duplicates.
func TestKeySetHandlesObjectsLargerThanInline(t *testing.T) {
	valid := `{"k0":0,"k1":1,"k2":2,"k3":3,"k4":4,"k5":5,"k6":6,"k7":7,"k8":8,"k9":9}`
	if err := CheckNoDuplicateKeys([]byte(valid)); err != nil {
		t.Fatalf("larger object rejected: %v", err)
	}
	for name, body := range map[string]string{
		"duplicate-inline":   valid[:len(valid)-1] + `,"k0":10}`,
		"duplicate-overflow": valid[:len(valid)-1] + `,"k9":10}`,
	} {
		if err := CheckNoDuplicateKeys([]byte(body)); !errors.Is(err, ErrDuplicateKey) {
			t.Fatalf("%s: err = %v, want ErrDuplicateKey", name, err)
		}
	}
}

// TestCheckNoDuplicateKeysDoesNotAllocateValues proves a large string value is
// validated in place: growing the value by a megabyte must not add an
// allocation.
func TestCheckNoDuplicateKeysDoesNotAllocateValues(t *testing.T) {
	small := []byte(`{"key":"x"}`)
	large := []byte(`{"key":"` + strings.Repeat("x", 1<<20) + `"}`)
	count := func(body []byte) float64 {
		return testing.AllocsPerRun(20, func() {
			if err := CheckNoDuplicateKeys(body); err != nil {
				panic(err)
			}
		})
	}
	smallAllocs := count(small)
	largeAllocs := count(large)
	if largeAllocs > smallAllocs {
		t.Fatalf("large value allocations = %v, small value allocations = %v", largeAllocs, smallAllocs)
	}
}

// TestScanErrorsDoNotEchoInput ensures every failure class uses fixed text,
// including generic syntax errors that the legacy decoder filled with a byte.
func TestScanErrorsDoNotEchoInput(t *testing.T) {
	const sentinel = "TEST_ONLY_INPUT_SENTINEL_0123456789"
	bodies := []string{
		`{"` + sentinel + `":1} x`,
		`{"` + sentinel + `":1,}`,
		`{"` + sentinel + `":1`,
		`{"` + sentinel + `":1 "b":2}`,
		`[` + sentinel + `]`,
		`{"a":` + sentinel + `}`,
	}
	for _, body := range bodies {
		err := CheckNoDuplicateKeys([]byte(body))
		if err == nil {
			t.Fatalf("%s: expected an error", body)
		}
		if strings.Contains(err.Error(), sentinel) {
			t.Fatalf("%s: error leaked input: %v", body, err)
		}
	}
}
