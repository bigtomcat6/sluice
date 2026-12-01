package tokenestimate

import "unicode/utf8"

// Text is the shared coarse estimate: ASCII characters count one quarter of a
// token, every non-ASCII rune counts one token, and the total rounds up. It is
// deliberately not a model tokenizer and never inspects binary image data.
func Text(s string) int {
	ascii := 0
	other := 0
	for len(s) > 0 {
		r, size := utf8.DecodeRuneInString(s)
		if r < utf8.RuneSelf {
			ascii++
		} else {
			other++
		}
		s = s[size:]
	}
	tokens := other + (ascii+3)/4
	return tokens
}

// ContentPart is one decoded content member. Image marks a media part whose
// payload is never counted as text.
type ContentPart struct {
	Text  string
	Image bool
}

// Message is one decoded conversation message. ToolCalls carries only the
// textual arguments; ToolResult is the textual tool output.
type Message struct {
	Parts      []ContentPart
	ToolCalls  []string
	ToolResult string
}

// Tool is one decoded tool definition.
type Tool struct {
	Description string
	Schema      string
}

// Request is the decoded text-bearing request surface shared by the routing
// estimators. It intentionally excludes base64 image payloads.
type Request struct {
	System   string
	Messages []Message
	Tools    []Tool
}

// Request sums the text-bearing request members. Image parts contribute zero.
func EstimateRequest(r Request) int {
	total := Text(r.System)
	for _, tool := range r.Tools {
		total += Text(tool.Description) + Text(tool.Schema)
	}
	for _, message := range r.Messages {
		for _, part := range message.Parts {
			if !part.Image {
				total += Text(part.Text)
			}
		}
		for _, call := range message.ToolCalls {
			total += Text(call)
		}
		total += Text(message.ToolResult)
	}
	return total
}
