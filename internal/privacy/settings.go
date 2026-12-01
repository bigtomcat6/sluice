package privacy

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"
	"unicode/utf8"

	"sluice/internal/jsonstrict"
)

// referenceCategories are the category IDs and defaults of the fixed Magpie
// reference. Categories is an override map; an absent category follows On.
var referenceCategories = map[string]bool{
	"ssn":      true,
	"passport": true,
	"iban":     true,
	"birthday": true,
	"mac":      true,
	"serial":   true,
	"home":     false,
	"userhost": false,
	"ip":       false,
	"bucket":   false,
}

// settingsWireFields is the exact required field set; the additive optional
// fields are checked separately.
var settingsWireFields = map[string]struct{}{
	"enabled": {}, "secrets": {}, "personal": {}, "categories": {},
	"words": {}, "words_any_case": {}, "rules": {}, "actions": {},
	"allow": {}, "preserve_format": {}, "model_enabled": {}, "unmasked_providers": {},
}

// allowOpaqueMediaField is an additive, optional settings field. A legacy
// document or older writer that omits it reads as false; it never inherits a
// previously saved true. Every response and every newly written document still
// includes it.
const allowOpaqueMediaField = "allow_opaque_media"

// modelEngineField and modelEngineThreadsField are additive optional settings
// fields. A legacy document or older writer that omits them reads as the Go
// default and two threads; every current response and written document includes
// both. A present value is validated exactly.
const (
	modelEngineField        = "model_engine"
	modelEngineThreadsField = "model_engine_threads"
	// modelCoresField is additive and optional. An omitted field reads as
	// "all"; only "efficiency" is ever written, so choosing the default keeps
	// the document byte-identical to an older build's.
	modelCoresField = "model_cores"
)

// DecodeSettings validates one complete settings document, including the raw
// 256 KiB request bound. It is the strict entry point for control handlers;
// encoding/json's UnmarshalJSON hook cannot observe trailing raw whitespace.
// The additive allow_opaque_media field may be absent for a legacy document or
// older writer and then reads as false. An omitted model_id is left unresolved
// for the caller to interpret against the base revision or disk version.
func DecodeSettings(raw []byte) (Settings, error) {
	if len(raw) > MaxUpdateRequestBytes {
		return Settings{}, invalidError()
	}
	return decodeSettingsJSON(raw)
}

// DecodeUpdateRequest validates one complete PUT body before decoding it. The
// raw byte bound includes surrounding JSON whitespace, unlike an UnmarshalJSON
// hook, whose input encoding/json has already trimmed.
func DecodeUpdateRequest(raw []byte) (UpdateRequest, error) {
	if len(raw) > MaxUpdateRequestBytes {
		return UpdateRequest{}, invalidError()
	}
	var out UpdateRequest
	if err := json.Unmarshal(raw, &out); err != nil {
		return UpdateRequest{}, invalidError()
	}
	return out, nil
}

// UnmarshalJSON applies the complete settings boundary: strict UTF-8, the
// shared duplicate/depth scanner, the required field set plus the additive
// optional media field, exact JSON types, and the settings size budget. Errors
// contain only a fixed code.
func (s *Settings) UnmarshalJSON(raw []byte) error {
	got, err := decodeSettingsJSON(raw)
	if err != nil {
		return err
	}
	*s = got
	return nil
}

// UnmarshalJSON is the complete PUT body boundary. It applies the same strict
// scanner and exact types to the 256 KiB update, then to its settings object.
func (u *UpdateRequest) UnmarshalJSON(raw []byte) error {
	if !utf8.Valid(raw) || len(raw) > MaxUpdateRequestBytes {
		return invalidError()
	}
	if err := jsonstrict.CheckNoDuplicateKeys(raw); err != nil {
		return invalidError()
	}
	obj, err := jsonObject(raw)
	if err != nil {
		return err
	}
	if len(obj) < 2 || len(obj) > 3 {
		return invalidError()
	}
	for name := range obj {
		if name != "base_revision" && name != "settings" && name != "repair_key" {
			return invalidError()
		}
	}
	baseRaw, ok := obj["base_revision"]
	if !ok {
		return invalidError()
	}
	base, err := jsonString(baseRaw)
	if err != nil || base == "" {
		return invalidError()
	}
	settingsRaw, ok := obj["settings"]
	if !ok {
		return invalidError()
	}
	settings, err := decodeSettingsJSON(settingsRaw)
	if err != nil {
		return err
	}
	repair := false
	if repairRaw, ok := obj["repair_key"]; ok {
		repair, err = jsonBool(repairRaw)
		if err != nil {
			return invalidError()
		}
	}
	*u = UpdateRequest{BaseRevision: base, Settings: settings, RepairKey: repair}
	return nil
}

func decodeSettingsJSON(raw []byte) (Settings, error) {
	if !utf8.Valid(raw) || len(raw) > MaxUpdateRequestBytes {
		return Settings{}, invalidError()
	}
	if err := jsonstrict.CheckNoDuplicateKeys(raw); err != nil {
		return Settings{}, invalidError()
	}
	obj, err := jsonObject(raw)
	if err != nil {
		return Settings{}, err
	}
	for name := range settingsWireFields {
		if _, ok := obj[name]; !ok {
			return Settings{}, invalidError()
		}
	}
	for name := range obj {
		if _, ok := settingsWireFields[name]; ok || name == allowOpaqueMediaField || name == modelEngineField || name == modelEngineThreadsField || name == modelCoresField || name == "model_id" {
			continue
		}
		return Settings{}, invalidError()
	}

	enabled, err := jsonBool(obj["enabled"])
	if err != nil {
		return Settings{}, invalidError()
	}
	secrets, err := jsonBool(obj["secrets"])
	if err != nil {
		return Settings{}, invalidError()
	}
	personal, err := jsonBool(obj["personal"])
	if err != nil {
		return Settings{}, invalidError()
	}
	wordsAnyCase, err := jsonBool(obj["words_any_case"])
	if err != nil {
		return Settings{}, invalidError()
	}
	preserveFormat, err := jsonBool(obj["preserve_format"])
	if err != nil {
		return Settings{}, invalidError()
	}
	modelEnabled, err := jsonBool(obj["model_enabled"])
	if err != nil {
		return Settings{}, invalidError()
	}
	var modelID string
	if rawID, ok := obj["model_id"]; ok {
		modelID, err = jsonString(rawID)
		if err != nil || !ValidModelID(modelID) {
			return Settings{}, invalidError()
		}
	}
	var modelCores string
	rawCores, coresPresent := obj[modelCoresField]
	if coresPresent {
		modelCores, err = jsonString(rawCores)
		if err != nil || !ValidModelCores(modelCores) {
			return Settings{}, invalidError()
		}
	}
	allowOpaqueMedia := false
	if rawAllow, ok := obj[allowOpaqueMediaField]; ok {
		allowOpaqueMedia, err = jsonBool(rawAllow)
		if err != nil {
			return Settings{}, invalidError()
		}
	}
	modelEngine := DefaultModelEngine
	rawEngine, enginePresent := obj[modelEngineField]
	if enginePresent {
		modelEngine, err = jsonModelEngine(rawEngine)
		if err != nil {
			return Settings{}, invalidError()
		}
	}
	modelEngineThreads := DefaultModelEngineThreads
	rawThreads, threadsPresent := obj[modelEngineThreadsField]
	if threadsPresent {
		modelEngineThreads, err = jsonModelEngineThreads(rawThreads)
		if err != nil {
			return Settings{}, invalidError()
		}
	}
	categories, err := settingsJSONCategories(obj["categories"])
	if err != nil {
		return Settings{}, err
	}
	words, err := settingsJSONStrings(obj["words"])
	if err != nil {
		return Settings{}, err
	}
	allow, err := settingsJSONStrings(obj["allow"])
	if err != nil {
		return Settings{}, err
	}
	unmasked, err := settingsJSONStrings(obj["unmasked_providers"])
	if err != nil {
		return Settings{}, err
	}
	rules, err := settingsJSONRules(obj["rules"])
	if err != nil {
		return Settings{}, err
	}
	actions, err := settingsJSONActions(obj["actions"])
	if err != nil {
		return Settings{}, err
	}
	return Settings{
		Enabled:            enabled,
		Secrets:            secrets,
		Personal:           personal,
		Categories:         categories,
		Words:              words,
		WordsAnyCase:       wordsAnyCase,
		Rules:              rules,
		Actions:            actions,
		Allow:              allow,
		PreserveFormat:     preserveFormat,
		ModelEnabled:       modelEnabled,
		ModelID:            modelID,
		ModelEngine:        modelEngine,
		ModelEngineThreads: modelEngineThreads,
		ModelCores:         modelCores,
		UnmaskedProviders:  unmasked,
		AllowOpaqueMedia:   allowOpaqueMedia,

		modelEngineOmitted:        !enginePresent,
		modelEngineThreadsOmitted: !threadsPresent,
		modelCoresOmitted:         !coresPresent,
	}, nil
}

func jsonObject(raw []byte) (map[string]json.RawMessage, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) < 2 || raw[0] != '{' {
		return nil, invalidError()
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return nil, invalidError()
	}
	return obj, nil
}

func jsonBool(raw []byte) (bool, error) {
	raw = bytes.TrimSpace(raw)
	if bytes.Equal(raw, []byte("null")) {
		return false, invalidError()
	}
	var value bool
	if err := json.Unmarshal(raw, &value); err != nil {
		return false, invalidError()
	}
	return value, nil
}

func jsonString(raw []byte) (string, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) < 2 || raw[0] != '"' {
		return "", invalidError()
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", invalidError()
	}
	return value, nil
}

func jsonModelEngine(raw []byte) (string, error) {
	value, err := jsonString(raw)
	if err != nil || !ValidModelEngine(value) {
		return "", invalidError()
	}
	return value, nil
}

func jsonModelEngineThreads(raw []byte) (int, error) {
	raw = bytes.TrimSpace(raw)
	if bytes.Equal(raw, []byte("null")) {
		return 0, invalidError()
	}
	var value int
	if err := json.Unmarshal(raw, &value); err != nil || value < 0 || value > MaxModelEngineThreads {
		return 0, invalidError()
	}
	if value == 0 {
		return DefaultModelEngineThreads, nil
	}
	return value, nil
}

func jsonStringArray(raw []byte) ([]string, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) < 2 || raw[0] != '[' {
		return nil, invalidError()
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil || items == nil {
		return nil, invalidError()
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		value, err := jsonString(item)
		if err != nil {
			return nil, invalidError()
		}
		out = append(out, value)
	}
	return out, nil
}

func settingsJSONCategories(raw []byte) (map[string]bool, error) {
	obj, err := jsonObject(raw)
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(obj))
	for name, valueRaw := range obj {
		value, err := jsonBool(valueRaw)
		if err != nil {
			return nil, invalidError()
		}
		out[name] = value
	}
	return out, nil
}

func settingsJSONStrings(raw []byte) ([]string, error) {
	return jsonStringArray(raw)
}

func settingsJSONRules(raw []byte) ([]Rule, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) < 2 || raw[0] != '[' {
		return nil, invalidError()
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil || items == nil {
		return nil, invalidError()
	}
	out := make([]Rule, 0, len(items))
	for _, item := range items {
		obj, err := jsonObject(item)
		if err != nil {
			return nil, err
		}
		if len(obj) == 0 || len(obj) > 3 {
			return nil, invalidError()
		}
		var rule Rule
		for name, valueRaw := range obj {
			switch name {
			case "kind":
				rule.Kind, err = jsonString(valueRaw)
			case "prefix":
				rule.Prefix, err = jsonString(valueRaw)
			case "regex":
				rule.Regex, err = jsonString(valueRaw)
			default:
				return nil, invalidError()
			}
			if err != nil {
				return nil, invalidError()
			}
		}
		out = append(out, rule)
	}
	return out, nil
}

func settingsJSONActions(raw []byte) (map[string]string, error) {
	obj, err := jsonObject(raw)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(obj))
	for name, valueRaw := range obj {
		value, err := jsonString(valueRaw)
		if err != nil {
			return nil, invalidError()
		}
		out[name] = value
	}
	return out, nil
}

// compileSettings normalizes and deep-copies one caller-supplied settings value
// and compiles every regular expression once. It never mutates the input.
func compileSettings(in Settings) (Settings, *policyData, error) {
	out := cloneSettings(in)
	if out.ModelID != "" && !ValidModelID(out.ModelID) {
		return Settings{}, nil, invalidError()
	}
	if out.ModelEngine == "" {
		out.ModelEngine = DefaultModelEngine
	}
	if !ValidModelEngine(out.ModelEngine) {
		return Settings{}, nil, invalidError()
	}
	if out.ModelEngineThreads == 0 {
		out.ModelEngineThreads = DefaultModelEngineThreads
	}
	if out.ModelEngineThreads < 0 || out.ModelEngineThreads > MaxModelEngineThreads {
		return Settings{}, nil, invalidError()
	}
	switch out.ModelCores {
	case "", ModelCoresAll:
		// "all" is the default and is never persisted; only efficiency is.
		out.ModelCores = ""
	case ModelCoresEfficiency:
	default:
		return Settings{}, nil, invalidError()
	}
	if out.Categories == nil {
		out.Categories = map[string]bool{}
	}
	for id := range out.Categories {
		if _, ok := referenceCategories[id]; !ok {
			return Settings{}, nil, invalidError()
		}
	}

	actions := make(map[string]string, len(out.Actions))
	for name, action := range out.Actions {
		kind, err := canonicalKind(name, false)
		if err != nil {
			return Settings{}, nil, invalidError()
		}
		action = strings.ToLower(strings.TrimSpace(action))
		switch action {
		case "mask", "warn", "block":
		default:
			return Settings{}, nil, invalidError()
		}
		if previous, exists := actions[kind]; exists && previous != action {
			return Settings{}, nil, invalidError()
		}
		actions[kind] = action
	}
	out.Actions = actions

	words, err := normalizeValues(out.Words, MaxWords, false)
	if err != nil {
		return Settings{}, nil, err
	}
	out.Words = words
	allow, err := normalizeValues(out.Allow, MaxAllow, true)
	if err != nil {
		return Settings{}, nil, err
	}
	out.Allow = allow
	for _, provider := range out.UnmaskedProviders {
		if !utf8.ValidString(provider) {
			return Settings{}, nil, invalidError()
		}
	}
	out.UnmaskedProviders = normalizeUnmaskedProviders(out.UnmaskedProviders)

	if len(out.Rules) > MaxRules {
		return Settings{}, nil, invalidError()
	}
	rules := make([]compiledRule, 0, len(out.Rules))
	normalizedRules := make([]Rule, 0, len(out.Rules))
	seenRules := make(map[Rule]struct{}, len(out.Rules))
	for _, rule := range out.Rules {
		kind, err := canonicalKind(rule.Kind, true)
		if err != nil {
			return Settings{}, nil, invalidError()
		}
		rule.Kind = kind
		rule.Prefix = strings.TrimSpace(rule.Prefix)
		rule.Regex = strings.TrimSpace(rule.Regex)
		if (rule.Prefix == "") == (rule.Regex == "") {
			return Settings{}, nil, invalidError()
		}
		var re *regexp.Regexp
		if rule.Prefix != "" {
			if !utf8.ValidString(rule.Prefix) || len(rule.Prefix) < MinPrefixBytes || len(rule.Prefix) > MaxPrefixBytes {
				return Settings{}, nil, invalidError()
			}
		} else {
			if !utf8.ValidString(rule.Regex) || len(rule.Regex) > MaxRegexBytes {
				return Settings{}, nil, invalidError()
			}
			re, err = regexp.Compile(rule.Regex)
			if err != nil || re.MatchString("") {
				return Settings{}, nil, invalidError()
			}
		}
		if _, duplicate := seenRules[rule]; duplicate {
			continue
		}
		seenRules[rule] = struct{}{}
		normalizedRules = append(normalizedRules, rule)
		rules = append(rules, compiledRule{rule: rule, re: re})
	}
	out.Rules = normalizedRules

	data := &policyData{settings: out, rules: rules}
	return out, data, nil
}

func canonicalKind(raw string, emptyCustom bool) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		if emptyCustom {
			return "CUSTOM", nil
		}
		return "", invalidError()
	}
	var b strings.Builder
	for _, r := range strings.ToUpper(raw) {
		switch {
		case r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_':
			b.WriteRune(r)
		case r == ' ' || r == '-' || r == '.':
			b.WriteByte('_')
		default:
			return "", invalidError()
		}
	}
	kind := strings.Trim(b.String(), "_")
	if kind == "" {
		if emptyCustom {
			return "CUSTOM", nil
		}
		return "", invalidError()
	}
	if kind[0] >= '0' && kind[0] <= '9' {
		kind = "CUSTOM_" + kind
	}
	if len(kind) > MaxKindBytes {
		return "", invalidError()
	}
	return kind, nil
}

func normalizeValues(in []string, limit int, foldCase bool) ([]string, error) {
	out := make([]string, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, value := range in {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if !utf8.ValidString(value) || len(value) > MaxCustomValueBytes {
			return nil, invalidError()
		}
		key := value
		if foldCase {
			key = strings.ToLower(value)
		}
		if _, duplicate := seen[key]; duplicate {
			continue
		}
		if len(out) >= limit {
			return nil, invalidError()
		}
		seen[key] = struct{}{}
		out = append(out, value)
	}
	return out, nil
}

func normalizeUnmaskedProviders(in []string) []string {
	out := make([]string, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, value := range in {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, duplicate := seen[value]; duplicate {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out
}

func settingsRequestSize(in UpdateRequest) (int, error) {
	raw, err := json.Marshal(in)
	if err != nil {
		return 0, invalidError()
	}
	return len(raw), nil
}
