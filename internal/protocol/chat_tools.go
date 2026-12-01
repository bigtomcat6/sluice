package protocol

import "encoding/json"

// ChatBodyNeedsTools reports whether a Chat Completions body declares tools or
// carries tool call/result history. It is structural: callers pass a body they
// already validated, or one they will validate afterwards.
func ChatBodyNeedsTools(body []byte) (bool, error) {
	var r struct {
		Tools, Functions []json.RawMessage
		Messages         []struct {
			Role         string
			ToolCalls    []json.RawMessage `json:"tool_calls"`
			FunctionCall json.RawMessage   `json:"function_call"`
		}
	}
	if json.Unmarshal(body, &r) != nil {
		return false, invalidf("tool history is invalid")
	}
	if len(r.Tools)+len(r.Functions) > 0 {
		return true, nil
	}
	for _, m := range r.Messages {
		if m.Role == "tool" || m.Role == "function" || len(m.ToolCalls) > 0 || len(m.FunctionCall) > 0 && !isNull(m.FunctionCall) {
			return true, nil
		}
	}
	return false, nil
}
