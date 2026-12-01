package pkgbuild

import "testing"

func TestBunVersionSupported(t *testing.T) {
	for _, tc := range []struct {
		version string
		want    bool
	}{
		{"1.3.0", true},
		{"1.3.14", true},
		{"1.4.2", true},
		{"2.0.0", true},
		{"1.4.3-canary.12+abc", true},
		{"1.2.20", false},
		{"0.9.9", false},
		{"", false},
		{"v1.4.2", false},
		{"1.4", false},
		{"1.4.x", false},
		{"1.4.2.1", false},
	} {
		if got := BunVersionSupported(tc.version); got != tc.want {
			t.Errorf("BunVersionSupported(%q) = %v, want %v", tc.version, got, tc.want)
		}
	}
}
