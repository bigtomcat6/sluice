// Package responsemodel records bounded upstream model declarations. These are
// diagnostic metadata, never evidence of the weights used by the server.
package responsemodel

import (
	"encoding/json"
	"strings"

	"sluice/internal/protocol"
)

const MaxModelBytes = 256

// Observation retains the first declared model and the first different model.
// Invalid declarations are flagged without retaining their untrusted values.
// An empty observation means valid response frames supplied no model; nil at a
// consumer means no observation was recorded (legacy, inflight, or no response).
type Observation struct {
	ReturnedModel    string `json:"returned_model"`
	ConflictingModel string `json:"conflicting_model"`
	Invalid          bool   `json:"invalid"`
}

// ObserveJSON consumes a shape-validated chat response before any conversion.
// Missing/null/empty declarations do not erase an earlier model or conflict.
func (o *Observation) ObserveJSON(data []byte) {
	o.ObserveNative(protocol.OpenAIChat, data)
}

// ObserveNative consumes one shape-validated native response or stream frame.
// It recognizes only the model declaration owned by id; an error envelope is
// never a declaration. Missing, null or empty declarations do not erase an
// earlier model or conflict.
func (o *Observation) ObserveNative(id protocol.ID, data []byte) {
	var top map[string]json.RawMessage
	if json.Unmarshal(data, &top) != nil {
		return
	}
	if isNonNilRaw(top["error"]) {
		return
	}
	switch id {
	case protocol.OpenAIChat, protocol.Ollama:
		o.observeModel(top["model"])
	case protocol.Gemini:
		o.observeModel(top["modelVersion"])
	case protocol.AnthropicMessages:
		if isNonNilRaw(top["type"]) && rawStringEquals(top["type"], "error") {
			return
		}
		if nested, ok := rawObject(top["message"]); ok {
			o.observeModel(nested["model"])
			return
		}
		o.observeModel(top["model"])
	case protocol.OpenAIResponses:
		if rawStringEquals(top["type"], "error") || rawStringEquals(top["type"], "response.failed") ||
			rawStringEquals(top["status"], "failed") {
			return
		}
		if nested, ok := rawObject(top["response"]); ok {
			o.observeModel(nested["model"])
			return
		}
		o.observeModel(top["model"])
	case protocol.SystemOne:
		// An error envelope or invalid answers never declares a model. The
		// decision profile has no stream frames; its body must pass the same
		// strict native validation applied before this observation.
		if protocol.ValidateSystemOneResponse(data) != nil {
			return
		}
		o.observeModel(top["model"])
	}
}

func (o *Observation) observeModel(raw json.RawMessage) {
	if len(raw) == 0 || isNullRaw(raw) {
		return
	}
	var model string
	if json.Unmarshal(raw, &model) != nil {
		o.Invalid = true
		return
	}
	if model == "" {
		return
	}
	if !validModel(model) {
		o.Invalid = true
		return
	}
	if o.ReturnedModel == "" {
		o.ReturnedModel = model
		return
	}
	if model != o.ReturnedModel && o.ConflictingModel == "" {
		o.ConflictingModel = model
	}
}

func rawObject(raw json.RawMessage) (map[string]json.RawMessage, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) != nil || object == nil {
		return nil, false
	}
	return object, true
}

func rawStringEquals(raw json.RawMessage, want string) bool {
	if len(raw) == 0 {
		return false
	}
	var value string
	return json.Unmarshal(raw, &value) == nil && value == want
}

func isNonNilRaw(raw json.RawMessage) bool {
	return len(raw) > 0 && !isNullRaw(raw)
}

func isNullRaw(raw json.RawMessage) bool {
	return strings.TrimSpace(string(raw)) == "null"
}

func validModel(model string) bool {
	if len(model) == 0 || len(model) > MaxModelBytes || strings.TrimSpace(model) != model {
		return false
	}
	for i := range model {
		if model[i] < 0x20 || model[i] > 0x7e {
			return false
		}
	}
	return true
}

func (o *Observation) Valid() bool {
	return o == nil || (o.ReturnedModel == "" || validModel(o.ReturnedModel)) &&
		(o.ConflictingModel == "" || validModel(o.ConflictingModel) && o.ReturnedModel != "" && o.ConflictingModel != o.ReturnedModel)
}

func (o *Observation) Clone() *Observation {
	if o == nil {
		return nil
	}
	clone := *o
	return &clone
}
