package tokenestimate

import "testing"

func TestText(t *testing.T) {
	cases := []struct {
		in   string
		want int
	}{
		{"", 0},
		{"a", 1},
		{"abcd", 1},
		{"abcde", 2},
		{"中文", 2},
		{"a中", 2},
	}
	for _, tc := range cases {
		if got := Text(tc.in); got != tc.want {
			t.Fatalf("Text(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestEstimateRequestSkipsImages(t *testing.T) {
	r := Request{System: "abcd", Tools: []Tool{{Description: "efgh", Schema: "ijkl"}}, Messages: []Message{
		{Parts: []ContentPart{{Text: "mnop"}, {Text: "aGVsbG8=", Image: true}}, ToolCalls: []string{"qrst"}, ToolResult: "uvwx"},
		{ToolResult: "中文"},
	}}
	if got, want := EstimateRequest(r), 8; got != want {
		t.Fatalf("EstimateRequest = %d, want %d", got, want)
	}
}
