package routepolicy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"unicode/utf8"

	"sluice/internal/jsonstrict"
	"sluice/internal/targetgroup"
)

// DecodeSchedules strictly decodes the schedules array of a route-policy
// document. Duplicate keys are rejected at every nesting level, field names
// are exact, null is never accepted, and each condition tree follows the
// target group rules.
func DecodeSchedules(raw json.RawMessage, path string) ([]Schedule, error) {
	if err := checkStrictJSON(raw, path); err != nil {
		return nil, err
	}
	items, err := rawArray(raw, path)
	if err != nil {
		return nil, err
	}
	schedules := make([]Schedule, len(items))
	for i, item := range items {
		itemPath := fmt.Sprintf("%s[%d]", path, i)
		if schedules[i], err = decodeSchedule(item, itemPath); err != nil {
			return nil, err
		}
	}
	return schedules, nil
}

// DecodeGroups strictly decodes the groups array of a route-policy document.
// Kind-specific fields are enforced at decode time: failover groups carry
// members only, rules groups carry rules and a mandatory else.
func DecodeGroups(raw json.RawMessage, path string) ([]Group, error) {
	if err := checkStrictJSON(raw, path); err != nil {
		return nil, err
	}
	items, err := rawArray(raw, path)
	if err != nil {
		return nil, err
	}
	groups := make([]Group, len(items))
	for i, item := range items {
		itemPath := fmt.Sprintf("%s[%d]", path, i)
		if groups[i], err = decodeGroup(item, itemPath); err != nil {
			return nil, err
		}
	}
	return groups, nil
}

// DecodeCards strictly decodes a list of cards. Every element must be an
// object with exactly one of the provider or group keys.
func DecodeCards(raw json.RawMessage, path string) ([]Card, error) {
	if err := checkStrictJSON(raw, path); err != nil {
		return nil, err
	}
	items, err := rawArray(raw, path)
	if err != nil {
		return nil, err
	}
	cards := make([]Card, len(items))
	for i, item := range items {
		itemPath := fmt.Sprintf("%s[%d]", path, i)
		if cards[i], err = decodeCard(item, itemPath); err != nil {
			return nil, err
		}
	}
	return cards, nil
}

func checkStrictJSON(raw json.RawMessage, path string) error {
	if len(raw) == 0 || !utf8.Valid(raw) || jsonstrict.CheckNoDuplicateKeys(raw) != nil {
		return validationError(path, "must be strict JSON")
	}
	return nil
}

func decodeSchedule(raw json.RawMessage, path string) (Schedule, error) {
	obj, err := strictObject(raw, path, []string{"id", "name", "timezone", "when"}, []string{"id", "timezone", "when"})
	if err != nil {
		return Schedule{}, err
	}
	schedule := Schedule{}
	if schedule.ID, err = decodeString(obj["id"], path+".id"); err != nil {
		return Schedule{}, err
	}
	if name, ok := obj["name"]; ok {
		if schedule.Name, err = decodeString(name, path+".name"); err != nil {
			return Schedule{}, err
		}
	}
	if schedule.Timezone, err = decodeString(obj["timezone"], path+".timezone"); err != nil {
		return Schedule{}, err
	}
	if schedule.When, err = targetgroup.DecodeCondition(obj["when"], path+".when"); err != nil {
		return Schedule{}, err
	}
	return schedule, nil
}

func decodeGroup(raw json.RawMessage, path string) (Group, error) {
	obj, err := strictObject(raw, path, []string{"id", "name", "kind", "mode", "spec_mode", "members", "rules", "else"}, []string{"id", "kind"})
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
	if group.Kind, err = decodeString(obj["kind"], path+".kind"); err != nil {
		return Group{}, err
	}
	if rawMode, ok := obj["spec_mode"]; ok {
		mode, err := decodeString(rawMode, path+".spec_mode")
		if err != nil {
			return Group{}, err
		}
		if group.SpecMode, ok = ParseSpecMode(mode); !ok {
			return Group{}, validationError(path+".spec_mode", "must be min or max")
		}
	}
	switch group.Kind {
	case KindFailover:
		if _, ok := obj["mode"]; ok {
			return Group{}, validationError(path+".mode", "not allowed for this kind")
		}
		if _, ok := obj["rules"]; ok {
			return Group{}, validationError(path+".rules", "not allowed for this kind")
		}
		if _, ok := obj["else"]; ok {
			return Group{}, validationError(path+".else", "not allowed for this kind")
		}
		if _, ok := obj["members"]; !ok {
			return Group{}, validationError(path+".members", "required field")
		}
		if group.Members, err = decodeCards(obj["members"], path+".members"); err != nil {
			return Group{}, err
		}
		for j := range group.Members {
			if group.Members[j].Weight != nil {
				return Group{}, validationError(fmt.Sprintf("%s.members[%d].weight", path, j), "not allowed unless the group mode is weighted")
			}
		}
	case KindRules:
		if _, ok := obj["mode"]; ok {
			return Group{}, validationError(path+".mode", "not allowed for this kind")
		}
		if _, ok := obj["members"]; ok {
			return Group{}, validationError(path+".members", "not allowed for this kind")
		}
		// A rules group may have zero "if" branches (only else). An absent key
		// is the canonical encoding of that empty list.
		group.Rules = []Rule{}
		if raw, ok := obj["rules"]; ok {
			if group.Rules, err = decodeRules(raw, path+".rules"); err != nil {
				return Group{}, err
			}
		}
		for j := range group.Rules {
			if group.Rules[j].Then.Weight != nil {
				return Group{}, validationError(fmt.Sprintf("%s.rules[%d].then.weight", path, j), "not allowed here")
			}
		}
		if _, ok := obj["else"]; !ok {
			return Group{}, validationError(path+".else", "required field")
		}
		card := &Card{}
		if *card, err = decodeCard(obj["else"], path+".else"); err != nil {
			return Group{}, err
		}
		if card.Weight != nil {
			return Group{}, validationError(path+".else.weight", "not allowed here")
		}
		group.Else = card
	case KindAllocation:
		if _, ok := obj["rules"]; ok {
			return Group{}, validationError(path+".rules", "not allowed for this kind")
		}
		if _, ok := obj["else"]; ok {
			return Group{}, validationError(path+".else", "not allowed for this kind")
		}
		if _, ok := obj["mode"]; !ok {
			return Group{}, validationError(path+".mode", "required field")
		}
		if group.Mode, err = decodeString(obj["mode"], path+".mode"); err != nil {
			return Group{}, err
		}
		if group.Mode != "sequential" && group.Mode != "balanced" && group.Mode != "quota_first" && group.Mode != "pace" && group.Mode != "fastest" && group.Mode != "weighted" {
			return Group{}, validationError(path+".mode", "unknown mode")
		}
		if _, ok := obj["members"]; !ok {
			return Group{}, validationError(path+".members", "required field")
		}
		if group.Members, err = decodeCards(obj["members"], path+".members"); err != nil {
			return Group{}, err
		}
		if group.Mode != ModeWeighted {
			for j := range group.Members {
				if group.Members[j].Weight != nil {
					return Group{}, validationError(fmt.Sprintf("%s.members[%d].weight", path, j), "not allowed unless the group mode is weighted")
				}
			}
		}
		if group.SpecMode.Instance() {
			// The instance allocation scheduler selects real (provider, model)
			// leaves directly. Grouped members belong to the legacy allocation
			// scheduler and are not part of this first release.
			for j := range group.Members {
				memberPath := fmt.Sprintf("%s.members[%d]", path, j)
				if group.Members[j].Group != "" {
					return Group{}, validationError(memberPath, "not allowed for this kind")
				}
				if group.Members[j].Model == "" {
					return Group{}, validationError(memberPath, "instance card requires a model")
				}
			}
		}
	default:
		return Group{}, validationError(path+".kind", "unknown kind")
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
		obj, err := strictObject(item, rulePath, []string{"id", "if", "then"}, []string{"id", "if", "then"})
		if err != nil {
			return nil, err
		}
		if rules[i].ID, err = decodeString(obj["id"], rulePath+".id"); err != nil {
			return nil, err
		}
		if rules[i].If, err = decodeString(obj["if"], rulePath+".if"); err != nil {
			return nil, err
		}
		if rules[i].Then, err = decodeCard(obj["then"], rulePath+".then"); err != nil {
			return nil, err
		}
	}
	return rules, nil
}

func decodeCards(raw json.RawMessage, path string) ([]Card, error) {
	items, err := rawArray(raw, path)
	if err != nil {
		return nil, err
	}
	cards := make([]Card, len(items))
	for i, item := range items {
		itemPath := fmt.Sprintf("%s[%d]", path, i)
		if cards[i], err = decodeCard(item, itemPath); err != nil {
			return nil, err
		}
	}
	return cards, nil
}

func decodeCard(raw json.RawMessage, path string) (Card, error) {
	if isJSONNull(raw) {
		return Card{}, validationError(path, "null is not permitted")
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return Card{}, validationError(path, "must be an object")
	}
	_, hasProvider := obj["provider"]
	_, hasModel := obj["model"]
	_, hasGroup := obj["group"]
	if hasProvider == hasGroup {
		return Card{}, validationError(path, "must contain exactly one of provider or group")
	}
	if hasModel && !hasProvider {
		return Card{}, validationError(path+".model", "requires a provider")
	}
	fields := make([]string, 0, len(obj))
	for field := range obj {
		if field != "provider" && field != "model" && field != "group" && field != "weight" {
			fields = append(fields, field)
		}
	}
	sort.Strings(fields)
	if len(fields) > 0 {
		return Card{}, validationError(path+"."+fields[0], "unknown field")
	}
	card := Card{}
	var err error
	if hasProvider {
		if card.Provider, err = decodeString(obj["provider"], path+".provider"); err != nil {
			return Card{}, err
		}
		if hasModel {
			if card.Model, err = decodeString(obj["model"], path+".model"); err != nil {
				return Card{}, err
			}
			if card.Model == "" {
				return Card{}, validationError(path+".model", "must not be empty")
			}
		}
		if rawWeight, ok := obj["weight"]; ok {
			if rawWeight == nil || isJSONNull(rawWeight) {
				return Card{}, validationError(path+".weight", "must be an integer from 1 through 100")
			}
			var weight int
			if json.Unmarshal(rawWeight, &weight) != nil || weight < 1 || weight > 100 {
				return Card{}, validationError(path+".weight", "must be an integer from 1 through 100")
			}
			card.Weight = &weight
		}
		return card, nil
	}
	if _, ok := obj["weight"]; ok {
		return Card{}, validationError(path+".weight", "requires a provider")
	}
	if card.Group, err = decodeString(obj["group"], path+".group"); err != nil {
		return Card{}, err
	}
	return card, nil
}

// strictObject mirrors the target group decoder: reject null, non-objects,
// unknown fields and missing required fields, without echoing any value.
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
