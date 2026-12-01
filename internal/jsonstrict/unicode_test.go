package jsonstrict

import "testing"

func TestValidUnicode(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
		valid     bool
	}{
		{name: "ASCII", raw: `{"text":"router"}`, valid: true},
		{name: "UTF8 replacement", raw: `"�"`, valid: true},
		{name: "escaped replacement", raw: `"\ufffd"`, valid: true},
		{name: "UTF8 supplementary", raw: `"🚀"`, valid: true},
		{name: "surrogate pair", raw: `{"text":"\ud83d\ude80"}`, valid: true},
		{name: "uppercase pair", raw: `"\uD83D\uDE80"`, valid: true},
		{name: "surrogate boundaries", raw: `["\ud800\udc00","\udbff\udfff"]`, valid: true},
		{name: "escaped backslash", raw: `"\\ud800"`, valid: true},
		{name: "escaped quote", raw: `"\"\ud83d\ude80"`, valid: true},
		{name: "invalid UTF8", raw: "\"\xff\""},
		{name: "invalid UTF8 key", raw: "{\"\xff\":1}"},
		{name: "unpaired high", raw: `"\ud800"`},
		{name: "unpaired low", raw: `"\udfff"`},
		{name: "high then scalar", raw: `"\ud800\u0061"`},
		{name: "high then high", raw: `"\ud800\ud800"`},
		{name: "unpaired key", raw: `{"\ud800":1}`},
		{name: "truncated escape", raw: `"\ud80`},
		{name: "truncated pair", raw: `"\ud800\udc0`},
		{name: "invalid hex", raw: `"\uxxxx"`},
		{name: "trailing backslash", raw: `"\`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ValidUnicode([]byte(tc.raw)); got != tc.valid {
				t.Fatalf("ValidUnicode = %t, want %t", got, tc.valid)
			}
		})
	}
}
