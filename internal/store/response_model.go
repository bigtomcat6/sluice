package store

import (
	"encoding/json"
	"sluice/internal/jsonstrict"
	"sluice/internal/responsemodel"
)

func responseModelValue(o *responsemodel.Observation) any {
	if o == nil {
		return nil
	}
	raw, _ := json.Marshal(o)
	return string(raw)
}

func validResponseModelJSON(raw string) bool {
	if len(raw) > 4096 || jsonstrict.CheckNoDuplicateKeys([]byte(raw)) != nil {
		return false
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal([]byte(raw), &fields) != nil || len(fields) != 3 {
		return false
	}
	for _, key := range []string{"returned_model", "conflicting_model", "invalid"} {
		if len(fields[key]) == 0 || string(fields[key]) == "null" {
			return false
		}
	}
	var o responsemodel.Observation
	return json.Unmarshal([]byte(raw), &o) == nil && o.Valid()
}

// scanHotRow has already validated the bounded, non-null JSON value.
func responseModelFromValue(v any) *responsemodel.Observation {
	if v == nil {
		return nil
	}
	var o responsemodel.Observation
	_ = json.Unmarshal([]byte(v.(string)), &o)
	return &o
}
