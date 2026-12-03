package protocol

import "testing"

func TestCheckDocumentWithinMatchesStrictBoundary(t *testing.T) {
	valid := []byte(`{"model":"m","messages":[{"role":"user","content":"x"}]}`)
	if err := CheckDocumentWithin(valid, 0); err != nil {
		t.Fatalf("valid document rejected: %v", err)
	}
	if err := CheckDocumentWithin(valid, 4); err == nil {
		t.Fatal("small limit must reject the document")
	}
	duplicate := []byte(`{"model":"m","model":"n","messages":[{"role":"user","content":"x"}]}`)
	if err := CheckDocumentWithin(duplicate, 0); err == nil {
		t.Fatal("duplicate keys must fail")
	}
	unicode := []byte(`{"model":"m","messages":[{"role":"user","content":"\ud800"}]}`)
	if err := CheckDocumentWithin(unicode, 0); err == nil {
		t.Fatal("unpaired escape must fail")
	}
	trailing := []byte(`{"model":"m","messages":[{"role":"user","content":"x"}]} {}`)
	if err := CheckDocumentWithin(trailing, 0); err == nil {
		t.Fatal("trailing value must fail")
	}
}
