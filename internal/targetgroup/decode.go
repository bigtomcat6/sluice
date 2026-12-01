package targetgroup

import (
	"bytes"
	"encoding/json"
	"fmt"
	"unicode/utf8"

	"sluice/internal/jsonstrict"
)

// ParseGroup strictly decodes and validates one target group declaration.
// Duplicate keys are rejected at every nesting level, field names are exact,
// null is never accepted, and a condition must contain exactly one node type.
func ParseGroup(raw []byte) (Group, error) {
	if len(raw) == 0 || !utf8.Valid(raw) || jsonstrict.CheckNoDuplicateKeys(raw) != nil {
		return Group{}, validationError("group", "must be strict JSON")
	}
	group, err := decodeGroup(raw, "group")
	if err != nil {
		return Group{}, err
	}
	if err := validateGroup(group); err != nil {
		return Group{}, err
	}
	return group, nil
}

// DecodeCondition strictly decodes one condition tree. It is the exported
// entry point reused by the route-policy decoder and shares the exact
// semantics of the internal decoder.
func DecodeCondition(raw json.RawMessage, path string) (Condition, error) {
	return decodeCondition(raw, path)
}

func decodeGroup(raw json.RawMessage, path string) (Group, error) {
	fields := []string{"id", "name", "timezone", "members", "rules", "default_target"}
	obj, err := strictObject(raw, path, fields, []string{"id", "timezone", "members", "rules", "default_target"})
	if err != nil {
		return Group{}, err
	}
	group := Group{}
	if group.ID, err = decodeString(obj["id"], path+".id"); err != nil {
		return Group{}, err
	}
	if name, ok := obj["name"]; ok {
		if group.Name, err = decodeString(name, path+".name"); err != nil {
			return Group{}, err
		}
	}
	if group.Timezone, err = decodeString(obj["timezone"], path+".timezone"); err != nil {
		return Group{}, err
	}
	if group.Members, err = decodeStringArray(obj["members"], path+".members"); err != nil {
		return Group{}, err
	}
	if group.Rules, err = decodeRules(obj["rules"], path+".rules"); err != nil {
		return Group{}, err
	}
	if group.DefaultTarget, err = decodeString(obj["default_target"], path+".default_target"); err != nil {
		return Group{}, err
	}
	return group, nil
}

func decodeRules(raw json.RawMessage, path string) ([]Rule, error) {
	items, err := rawArray(raw, path)
	if err != nil {
		return nil, err
	}
	rules := make([]Rule, len(items))
	for i, item := range items {
		rulePath := fmt.Sprintf("%s[%d]", path, i)
		obj, err := strictObject(item, rulePath, []string{"id", "name", "when", "target"}, []string{"id", "when", "target"})
		if err != nil {
			return nil, err
		}
		if rules[i].ID, err = decodeString(obj["id"], rulePath+".id"); err != nil {
			return nil, err
		}
		if name, ok := obj["name"]; ok {
			if rules[i].Name, err = decodeString(name, rulePath+".name"); err != nil {
				return nil, err
			}
		}
		if rules[i].When, err = decodeCondition(obj["when"], rulePath+".when"); err != nil {
			return nil, err
		}
		if rules[i].Target, err = decodeString(obj["target"], rulePath+".target"); err != nil {
			return nil, err
		}
	}
	return rules, nil
}

func decodeCondition(raw json.RawMessage, path string) (Condition, error) {
	obj, err := strictObject(raw, path, []string{"all", "any", "weekday", "time", "date"}, nil)
	if err != nil {
		return Condition{}, err
	}
	if len(obj) != 1 {
		return Condition{}, validationError(path, "must contain exactly one condition type")
	}
	for kind, value := range obj {
		switch kind {
		case "all", "any":
			children, err := decodeConditionArray(value, path+"."+kind)
			if err != nil {
				return Condition{}, err
			}
			if len(children) == 0 {
				return Condition{}, validationError(path+"."+kind, "must not be empty")
			}
			if kind == "all" {
				return Condition{All: children}, nil
			}
			return Condition{Any: children}, nil
		case "weekday":
			days, err := decodeIntArray(value, path+".weekday")
			if err != nil {
				return Condition{}, err
			}
			if len(days) == 0 {
				return Condition{}, validationError(path+".weekday", "must not be empty")
			}
			return Condition{Weekday: days}, nil
		case "time":
			condition, err := decodeTimeCondition(value, path+".time")
			if err != nil {
				return Condition{}, err
			}
			return Condition{Time: condition}, nil
		case "date":
			condition, err := decodeDateCondition(value, path+".date")
			if err != nil {
				return Condition{}, err
			}
			return Condition{Date: condition}, nil
		}
	}
	return Condition{}, validationError(path, "must contain exactly one condition type")
}

func decodeConditionArray(raw json.RawMessage, path string) ([]Condition, error) {
	items, err := rawArray(raw, path)
	if err != nil {
		return nil, err
	}
	children := make([]Condition, len(items))
	for i, item := range items {
		if children[i], err = decodeCondition(item, fmt.Sprintf("%s[%d]", path, i)); err != nil {
			return nil, err
		}
	}
	return children, nil
}

func decodeTimeCondition(raw json.RawMessage, path string) (*TimeCondition, error) {
	obj, err := strictObject(raw, path, []string{"start", "end"}, []string{"start", "end"})
	if err != nil {
		return nil, err
	}
	condition := &TimeCondition{}
	if condition.Start, err = decodeString(obj["start"], path+".start"); err != nil {
		return nil, err
	}
	if condition.End, err = decodeString(obj["end"], path+".end"); err != nil {
		return nil, err
	}
	return condition, nil
}

func decodeDateCondition(raw json.RawMessage, path string) (*DateCondition, error) {
	obj, err := strictObject(raw, path, []string{"op", "values"}, []string{"op", "values"})
	if err != nil {
		return nil, err
	}
	condition := &DateCondition{}
	if condition.Op, err = decodeString(obj["op"], path+".op"); err != nil {
		return nil, err
	}
	if condition.Values, err = decodeStringArray(obj["values"], path+".values"); err != nil {
		return nil, err
	}
	return condition, nil
}

func strictObject(raw json.RawMessage, path string, allowed, required []string) (map[string]json.RawMessage, error) {
	if isJSONNull(raw) {
		return nil, validationError(path, "null is not permitted")
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return nil, validationError(path, "must be an object")
	}
	permitted := make(map[string]struct{}, len(allowed))
	for _, field := range allowed {
		permitted[field] = struct{}{}
	}
	for field := range obj {
		if _, ok := permitted[field]; !ok {
			return nil, validationError(path, "unknown field")
		}
	}
	for _, field := range required {
		if _, ok := obj[field]; !ok {
			return nil, validationError(path+"."+field, "required field")
		}
	}
	return obj, nil
}

func decodeString(raw json.RawMessage, path string) (string, error) {
	if isJSONNull(raw) {
		return "", validationError(path, "null is not permitted")
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", validationError(path, "must be a string")
	}
	return value, nil
}

func decodeStringArray(raw json.RawMessage, path string) ([]string, error) {
	items, err := rawArray(raw, path)
	if err != nil {
		return nil, err
	}
	values := make([]string, len(items))
	for i, item := range items {
		if values[i], err = decodeString(item, fmt.Sprintf("%s[%d]", path, i)); err != nil {
			return nil, err
		}
	}
	return values, nil
}

func decodeIntArray(raw json.RawMessage, path string) ([]int, error) {
	items, err := rawArray(raw, path)
	if err != nil {
		return nil, err
	}
	values := make([]int, len(items))
	for i, item := range items {
		itemPath := fmt.Sprintf("%s[%d]", path, i)
		if isJSONNull(item) {
			return nil, validationError(itemPath, "null is not permitted")
		}
		if err := json.Unmarshal(item, &values[i]); err != nil {
			return nil, validationError(itemPath, "must be an integer")
		}
	}
	return values, nil
}

func rawArray(raw json.RawMessage, path string) ([]json.RawMessage, error) {
	if isJSONNull(raw) {
		return nil, validationError(path, "null is not permitted")
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil, validationError(path, "must be an array")
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, validationError(path, "must be an array")
	}
	if items == nil {
		items = []json.RawMessage{}
	}
	return items, nil
}

func isJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}
