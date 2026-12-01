package jsonstrict

import "testing"

func TestNumberInZeroToTwo(t *testing.T) {
	for _, s := range []string{"0", "-0", "2", "2.0000", "200e-2", "0.2e1", "1.999999999999999999999", "1e-999999999999999999999", "0e999999999999999999999", " 1.23 "} {
		if !NumberInZeroToTwo([]byte(s)) {
			t.Fatalf("valid number rejected: %s", s)
		}
	}
	for _, s := range []string{"2.0000000000000000000001", "-1e-999", "1e999999999999999999999", "3", "20", "0.21e1", `"1"`, "null", "NaN", "+1", "01", ""} {
		if NumberInZeroToTwo([]byte(s)) {
			t.Fatalf("invalid number accepted: %s", s)
		}
	}
}
