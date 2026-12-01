package control

import (
	"bytes"
	"encoding/json"
	"math"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"sluice/internal/routepolicy"
	"sluice/internal/targetgroup"
)

type DecodeError struct{ Code string }

func (e *DecodeError) Error() string { return e.Code }
func invalidSnapshot() error         { return &DecodeError{Code: "control_snapshot_invalid"} }
func buildText(s string) bool        { return s != "" && boundedText(s, 256) }
func developmentBuild(b CoreBuild) bool {
	return slices.Contains([]string{"dev", "none", "unknown"}, b.Version) || slices.Contains([]string{"dev", "none", "unknown"}, b.Commit)
}
func CheckCoreBuild(actual, expected CoreBuild) (string, error) {
	if !buildText(expected.Version) || !buildText(expected.Commit) {
		return "", invalidSnapshot()
	}
	if (actual.Version == "" || actual.Commit == "") && !developmentBuild(expected) {
		return "", &DecodeError{Code: "control_release_incompatible"}
	}
	if !buildText(actual.Version) || !buildText(actual.Commit) {
		return "", invalidSnapshot()
	}
	if developmentBuild(expected) {
		return "unverified", nil
	}
	if developmentBuild(actual) || actual != expected {
		return "", &DecodeError{Code: "control_release_incompatible"}
	}
	return "match", nil
}

func requiredObject(raw json.RawMessage, required, nonNull []string) (map[string]json.RawMessage, error) {
	var o map[string]json.RawMessage
	if json.Unmarshal(raw, &o) != nil || o == nil {
		return nil, invalidSnapshot()
	}
	for _, k := range required {
		if _, ok := o[k]; !ok {
			return nil, invalidSnapshot()
		}
	}
	for _, k := range nonNull {
		if v, ok := o[k]; !ok || bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
			return nil, invalidSnapshot()
		}
	}
	return o, nil
}

// This is the Task 8 exact-key traversal, now owned by the final decoder. Only
// declared JSON fields are traversed; additive aliases never reach encoding/json.
// It validates primitives before canonicalizing schema integers (1e0 == 1).
func snapshotKnownJSON(raw json.RawMessage, typ reflect.Type) (json.RawMessage, error) {
	v := bytes.TrimSpace(raw)
	if bytes.Equal(v, []byte("null")) {
		if typ.Kind() == reflect.Pointer {
			return v, nil
		}
		return nil, invalidSnapshot()
	}
	switch typ.Kind() {
	case reflect.Pointer:
		return snapshotKnownJSON(v, typ.Elem())
	case reflect.Struct:
		obj, err := requiredObject(v, nil, nil)
		if err != nil {
			return nil, err
		}
		known := map[string]json.RawMessage{}
		for i := 0; i < typ.NumField(); i++ {
			field := typ.Field(i)
			key := strings.Split(field.Tag.Get("json"), ",")[0]
			if key == "-" {
				continue
			}
			value, ok := obj[key]
			if !ok {
				if typ == reflect.TypeFor[Snapshot]() && key == "core" {
					continue
				}
				if typ == reflect.TypeFor[ProviderConfig]() && key == "credential_state" {
					known[key] = json.RawMessage(`"not_checked"`)
					continue
				}
				if strings.Contains(field.Tag.Get("json"), "omitempty") {
					continue
				}
				return nil, invalidSnapshot()
			}
			if typ == reflect.TypeFor[Snapshot]() && (key == "capacity" || key == "allocation_waiting") && bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
				return nil, invalidSnapshot()
			}
			// open_code_limit is presence-optional for older producers, but an
			// explicit null would erase the distinction between old and unknown.
			if typ == reflect.TypeFor[EndpointConfig]() && key == "open_code_limit" && bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
				return nil, invalidSnapshot()
			}
			if typ == reflect.TypeFor[OpenCodeLimit]() && key == "input" && bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
				return nil, invalidSnapshot()
			}
			// estimated_used is presence-optional, but an explicit null is not a
			// wire value: absence alone means exact usage has no estimate.
			if typ == reflect.TypeFor[CapacityRate]() && key == "estimated_used" && bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
				return nil, invalidSnapshot()
			}
			if typ == reflect.TypeFor[SelectionSummary]() && (key == "current" || key == "default") {
				if bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
					known[key] = json.RawMessage(`""`)
					continue
				}
				if bytes.Equal(bytes.TrimSpace(value), []byte(`""`)) {
					return nil, invalidSnapshot()
				}
			}
			if typ == reflect.TypeFor[SelectionSummary]() && key == "routing" && bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
				return nil, invalidSnapshot()
			}
			if (typ == reflect.TypeFor[SelectionSummary]() || typ == reflect.TypeFor[RoutingSession]() || typ == reflect.TypeFor[RoutingRequest]()) && key == "allocation" && bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
				return nil, invalidSnapshot()
			}
			if typ == reflect.TypeFor[NextChangeWire]() && (key == "at" || key == "checked_until") && bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
				return nil, invalidSnapshot()
			}
			known[key], err = snapshotKnownJSON(value, field.Type)
			if err != nil {
				return nil, err
			}
		}
		return json.Marshal(known)
	case reflect.Slice:
		var rows []json.RawMessage
		if json.Unmarshal(v, &rows) != nil || rows == nil {
			return nil, invalidSnapshot()
		}
		for i := range rows {
			var err error
			rows[i], err = snapshotKnownJSON(rows[i], typ.Elem())
			if err != nil {
				return nil, err
			}
		}
		return json.Marshal(rows)
	case reflect.Map:
		obj, err := requiredObject(v, nil, nil)
		if err != nil {
			return nil, err
		}
		for key, value := range obj {
			if !slugPattern.MatchString(key) {
				return nil, invalidSnapshot()
			}
			n, ok := safeJSONInteger(value)
			if !ok || n < 0 {
				return nil, invalidSnapshot()
			}
			obj[key] = json.RawMessage(strconv.FormatInt(n, 10))
		}
		return json.Marshal(obj)
	case reflect.String:
		var text string
		if len(v) == 0 || v[0] != '"' || json.Unmarshal(v, &text) != nil || !validJSONUnicode(v) {
			return nil, invalidSnapshot()
		}
	case reflect.Bool:
		if !bytes.Equal(v, []byte("true")) && !bytes.Equal(v, []byte("false")) {
			return nil, invalidSnapshot()
		}
	case reflect.Int, reflect.Int64:
		n, ok := safeJSONInteger(v)
		if !ok {
			return nil, invalidSnapshot()
		}
		return json.RawMessage(strconv.FormatInt(n, 10)), nil
	case reflect.Float32, reflect.Float64:
		var n float64
		if len(v) == 0 || !(v[0] == '-' || v[0] >= '0' && v[0] <= '9') || json.Unmarshal(v, &n) != nil || math.IsInf(n, 0) || math.IsNaN(n) {
			return nil, invalidSnapshot()
		}
	default:
		return nil, invalidSnapshot()
	}
	return v, nil
}

func DecodeSnapshot(raw []byte, expected CoreBuild) (Snapshot, error) {
	fail := func() (Snapshot, error) { return Snapshot{}, invalidSnapshot() }
	if len(raw) > MaxSnapshotBytes || !utf8.Valid(raw) {
		return fail()
	}
	root, err := requiredObject(raw, nil, nil)
	if err != nil {
		return fail()
	}
	if _, ok := root["api_version"]; !ok {
		return Snapshot{}, &DecodeError{Code: "control_legacy_core_incompatible"}
	}
	major, ok := safeJSONInteger(root["api_version"])
	if !ok {
		return fail()
	}
	if major != APIVersion {
		return Snapshot{}, &DecodeError{Code: "control_api_incompatible"}
	}
	for _, key := range []string{"core_build", "providers", "endpoints", "selections"} {
		if _, ok := root[key]; !ok {
			return Snapshot{}, &DecodeError{Code: "control_legacy_core_incompatible"}
		}
	}
	build, err := requiredObject(root["core_build"], nil, nil)
	if err != nil {
		return fail()
	}
	for _, key := range []string{"version", "commit"} {
		if _, ok := build[key]; !ok {
			return Snapshot{}, &DecodeError{Code: "control_release_incompatible"}
		}
	}
	if err := validateRawAllocationSnapshot(raw); err != nil {
		return fail()
	}
	known, err := snapshotKnownJSON(raw, reflect.TypeFor[Snapshot]())
	if err != nil {
		return fail()
	}
	var s Snapshot
	if json.Unmarshal(known, &s) != nil {
		return fail()
	}
	if _, err := CheckCoreBuild(s.CoreBuild, expected); err != nil {
		return Snapshot{}, err
	}
	seq, err := strconv.ParseInt(s.Sequence, 10, 64)
	if err != nil || seq < 0 || strconv.FormatInt(seq, 10) != s.Sequence || !uuidPattern.MatchString(s.ServerEpoch) || !utcTimestamp(s.GeneratedAt) || !oneOf(s.DataState, "ready", "unavailable") || !validSnapshotMetadata(s) || !validCapacityMetadata(s) || !validAllocationObservations(s) {
		return fail()
	}
	if s.DataState == "unavailable" && (len(s.RouteStats) != 0 || s.Truncated.RouteStats || len(s.Sessions)+len(s.RecentRequests) != 0 || s.Counts.SessionsTotal != nil || s.Counts.RequestsRetainedTotal != nil || s.UsageTodayUTC != nil || s.Truncated.Sessions || s.Truncated.Requests || s.AllocationWaiting != nil) {
		return fail()
	}
	if s.AllocationWaiting != nil && !validAllocationWaiting(s.AllocationWaiting) {
		return fail()
	}
	for _, selection := range s.Selections {
		if !ValidSelectionRouting(selection.Routing) {
			return fail()
		}
		// Allocation is the replacement branch, not a second parallel plan.
		if selection.Allocation != nil && (selection.Routing != nil || !validAllocationPreview(selection.Allocation)) {
			return fail()
		}
	}
	return s, nil
}

func ValidSelectionRouting(routing *SelectionRouting) bool {
	if routing == nil {
		return true
	}
	if !routepolicy.ValidAttempts(routing.Attempts) || routing.Plan == nil || routing.Unavailable == nil || routing.ScheduleErrors == nil || !oneOf(routing.Primary.By, "pin", "plan") || routing.Primary.Provider != "" && !slugPattern.MatchString(routing.Primary.Provider) {
		return false
	}
	seen := map[string]bool{}
	for _, item := range routing.Plan {
		key := item.TargetKey()
		if !slugPattern.MatchString(item.Provider) || item.Model != "" && !slugPattern.MatchString(item.Model) || seen[key] || len(item.Source) == 0 || len(item.Source) > 1+2*routepolicy.MaxDepth {
			return false
		}
		seen[key] = true
		for _, step := range item.Source {
			if !oneOf(step.Kind, "route", "group", "member", "rule", "else") || step.Index < 0 || step.Index > 31 || step.ID != "" && !slugPattern.MatchString(step.ID) {
				return false
			}
		}
	}
	if routing.Pin != nil && !validRoutingPin(routing.Pin) {
		return false
	}
	if routing.Primary.By == "pin" && (routing.Pin == nil || routing.Pin.Provider != routing.Primary.Provider) {
		return false
	}
	for _, item := range routing.Unavailable {
		if !slugPattern.MatchString(item.Provider) || !routingErrorCodePattern.MatchString(item.Reason) {
			return false
		}
	}
	for _, item := range routing.ScheduleErrors {
		if !slugPattern.MatchString(item.Schedule) || !slugPattern.MatchString(item.Group) || item.Reason != "schedule_unavailable" {
			return false
		}
	}
	return routing.NextChange == nil || validSnapshotNextChange(*routing.NextChange)
}

func validSnapshotNextChange(next NextChangeWire) bool {
	check := func(value *string) bool {
		if value == nil {
			return true
		}
		_, err := targetgroup.ParseInstant(*value)
		return err == nil
	}
	if !check(next.At) || !check(next.CheckedUntil) {
		return false
	}
	switch next.State {
	case "known":
		return next.At != nil && next.CheckedUntil == nil && next.Reason == ""
	case "none_until":
		return next.CheckedUntil != nil && next.At == nil && next.Reason == ""
	case "unavailable":
		return next.At == nil && next.CheckedUntil == nil && oneOf(next.Reason, "search_limit", "time_calculation_unavailable")
	default:
		return false
	}
}

func safeJSONInteger(raw json.RawMessage) (int64, bool) {
	var n float64
	v := bytes.TrimSpace(raw)
	if len(v) == 0 || !(v[0] == '-' || v[0] >= '0' && v[0] <= '9') || json.Unmarshal(v, &n) != nil || math.Trunc(n) != n || math.Abs(n) > 9007199254740991 {
		return 0, false
	}
	return int64(n), true
}

// Reject unpaired UTF-16 escapes rather than accepting encoding/json replacement.
func validJSONUnicode(raw json.RawMessage) bool {
	v := bytes.TrimSpace(raw)
	for i := 1; i < len(v)-1; i++ {
		if v[i] != '\\' {
			continue
		}
		i++
		if i >= len(v)-1 {
			return false
		}
		if v[i] != 'u' {
			continue
		}
		if i+5 > len(v)-1 {
			return false
		}
		code, err := strconv.ParseUint(string(v[i+1:i+5]), 16, 16)
		if err != nil {
			return false
		}
		i += 4
		if code >= 0xdc00 && code <= 0xdfff {
			return false
		}
		if code >= 0xd800 && code <= 0xdbff {
			if i+7 > len(v)-1 || v[i+1] != '\\' || v[i+2] != 'u' {
				return false
			}
			low, err := strconv.ParseUint(string(v[i+3:i+7]), 16, 16)
			if err != nil || low < 0xdc00 || low > 0xdfff {
				return false
			}
			i += 6
		}
	}
	return true
}

var routingErrorCodePattern = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)
var uuidPattern = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
var decimalPattern = regexp.MustCompile(`^(0|[1-9][0-9]*)$`)
var slugPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
var timestampPattern = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]+)?Z$`)

func utcTimestamp(s string) bool {
	if len(s) > 35 || !timestampPattern.MatchString(s) {
		return false
	}
	_, err := time.Parse(time.RFC3339Nano, s)
	return err == nil
}
func nullableUTC(s *string) bool            { return s == nil || utcTimestamp(*s) }
func oneOf(s string, values ...string) bool { return slices.Contains(values, s) }
func publicText(s string) bool              { return boundedText(s, 256) }
func boundedText(s string, max int) bool {
	if len(s) > max || !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// rawJSONField preserves one object member before encoding/json's last-key-wins
// map decoding. Allocation wire objects use it for exact-key and duplicate-key
// checks that typed structs cannot express once omitempty fields are cleaned.
type rawJSONField struct {
	key   string
	value json.RawMessage
}

func rawJSONObjectFields(raw json.RawMessage) ([]rawJSONField, bool) {
	dec := json.NewDecoder(bytes.NewReader(bytes.TrimSpace(raw)))
	token, err := dec.Token()
	if err != nil {
		return nil, false
	}
	if delim, ok := token.(json.Delim); !ok || delim != '{' {
		return nil, false
	}
	fields := make([]rawJSONField, 0, 8)
	for dec.More() {
		keyToken, err := dec.Token()
		if err != nil {
			return nil, false
		}
		key, ok := keyToken.(string)
		if !ok {
			return nil, false
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, false
		}
		fields = append(fields, rawJSONField{key: key, value: value})
	}
	if _, err := dec.Token(); err != nil {
		return nil, false
	}
	return fields, true
}

// rawAllocationObject enforces the closed schema field set and required
// presence before typed decoding. A duplicate decoded key is rejected here,
// not silently collapsed by encoding/json.
func rawAllocationObject(raw json.RawMessage, allowed, required []string) (map[string]json.RawMessage, bool) {
	fields, ok := rawJSONObjectFields(raw)
	if !ok {
		return nil, false
	}
	obj := make(map[string]json.RawMessage, len(fields))
	for _, field := range fields {
		if !slices.Contains(allowed, field.key) {
			return nil, false
		}
		if _, duplicate := obj[field.key]; duplicate {
			return nil, false
		}
		obj[field.key] = field.value
	}
	for _, key := range required {
		if _, ok := obj[key]; !ok {
			return nil, false
		}
	}
	return obj, true
}

func rawAllocationArray(raw json.RawMessage) ([]json.RawMessage, bool) {
	v := bytes.TrimSpace(raw)
	if len(v) == 0 || v[0] != '[' {
		return nil, false
	}
	var items []json.RawMessage
	if json.Unmarshal(v, &items) != nil || items == nil {
		return nil, false
	}
	return items, true
}

func rawAllocationString(raw json.RawMessage) (string, bool) {
	v := bytes.TrimSpace(raw)
	if len(v) == 0 || v[0] != '"' || !validJSONUnicode(v) {
		return "", false
	}
	var value string
	if json.Unmarshal(v, &value) != nil {
		return "", false
	}
	return value, true
}

func rawAllocationNullable(raw json.RawMessage, validate func(json.RawMessage) bool) bool {
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return true
	}
	return validate(raw)
}

// validateRawAllocationSnapshot inspects only the new allocation members of
// selections, sessions and recent requests. Legacy snapshot fields keep their
// additive-unknown compatibility; the allocation branch itself is closed.
func validateRawAllocationSnapshot(raw json.RawMessage) error {
	root, ok := rawJSONObjectFields(raw)
	if !ok {
		return invalidSnapshot()
	}
	waitingSeen := false
	for _, field := range root {
		if !strings.EqualFold(field.key, "allocation_waiting") {
			continue
		}
		// A case alias or duplicate is a semantic collision, never an
		// ignorable additive key.
		if field.key != "allocation_waiting" || waitingSeen {
			return invalidSnapshot()
		}
		waitingSeen = true
		if bytes.Equal(bytes.TrimSpace(field.value), []byte("null")) || !validRawAllocationWaiting(field.value) {
			return invalidSnapshot()
		}
	}
	for _, parent := range []struct {
		name    string
		preview bool
	}{
		{name: "selections", preview: true},
		{name: "sessions"},
		{name: "recent_requests"},
	} {
		for _, field := range root {
			if field.key != parent.name {
				continue
			}
			items, ok := rawAllocationArray(field.value)
			if !ok {
				continue
			}
			for _, item := range items {
				fields, ok := rawJSONObjectFields(item)
				if !ok {
					continue
				}
				seen := false
				for _, member := range fields {
					if !strings.EqualFold(member.key, "allocation") {
						continue
					}
					// A case alias is a known semantic field, never an
					// ignorable additive unknown. Duplicate presence is not
					// resolved by last-key-wins.
					if member.key != "allocation" || seen {
						return invalidSnapshot()
					}
					seen = true
					if bytes.Equal(bytes.TrimSpace(member.value), []byte("null")) {
						return invalidSnapshot()
					}
					if parent.preview {
						if !validRawAllocationPreview(member.value) {
							return invalidSnapshot()
						}
					} else if !validRawAllocationObservation(member.value) {
						return invalidSnapshot()
					}
				}
			}
		}
	}
	return nil
}

func validRawAllocationPreview(raw json.RawMessage) bool {
	obj, ok := rawAllocationObject(raw,
		[]string{"state", "as_of", "tree", "loads", "decisions", "pin"},
		[]string{"state", "as_of", "tree", "loads", "decisions", "pin"})
	if !ok || !rawAllocationNullable(obj["tree"], validRawAllocationTree) {
		return false
	}
	loads, ok := rawAllocationArray(obj["loads"])
	if !ok {
		return false
	}
	for _, load := range loads {
		if !validRawAllocationLoad(load) {
			return false
		}
	}
	decisions, ok := rawAllocationArray(obj["decisions"])
	if !ok {
		return false
	}
	for _, decision := range decisions {
		if _, ok := rawAllocationObject(decision,
			[]string{"node_key", "member_key", "comparison"},
			[]string{"node_key", "member_key", "comparison"}); !ok {
			return false
		}
	}
	return rawAllocationNullable(obj["pin"], validRawAllocationPin)
}

func validRawAllocationTree(raw json.RawMessage) bool {
	obj, ok := rawAllocationObject(raw,
		[]string{"items", "evaluated_at", "has_allocation", "errors"},
		[]string{"items", "evaluated_at", "has_allocation", "errors"})
	if !ok {
		return false
	}
	items, ok := rawAllocationArray(obj["items"])
	if !ok {
		return false
	}
	for _, item := range items {
		if !validRawAllocationNode(item, 1, map[string]struct{}{}) {
			return false
		}
	}
	errors, ok := rawAllocationArray(obj["errors"])
	if !ok {
		return false
	}
	for _, item := range errors {
		if _, ok := rawAllocationObject(item,
			[]string{"schedule", "group", "reason"},
			[]string{"schedule", "group", "reason"}); !ok {
			return false
		}
	}
	return true
}

func validRawAllocationNode(raw json.RawMessage, depth int, ancestors map[string]struct{}) bool {
	if depth > routepolicy.MaxDepth+1 {
		return false
	}
	obj, ok := rawAllocationObject(raw,
		[]string{"key", "kind", "group_id", "mode", "card", "source", "conditions", "children"},
		[]string{"key", "kind", "card", "source", "conditions", "children"})
	if !ok {
		return false
	}
	kind, ok := rawAllocationString(obj["kind"])
	if !ok || !validRawAllocationCard(obj["card"]) {
		return false
	}
	groupID := ""
	switch kind {
	case "provider":
		if _, present := obj["group_id"]; present {
			return false
		}
		if _, present := obj["mode"]; present {
			return false
		}
	case "failover", "rules":
		if _, present := obj["mode"]; present {
			return false
		}
		groupID, ok = rawAllocationString(obj["group_id"])
		if !ok {
			return false
		}
	case "allocation":
		groupID, ok = rawAllocationString(obj["group_id"])
		if !ok {
			return false
		}
		if _, present := obj["mode"]; !present {
			return false
		}
		if _, ok := rawAllocationString(obj["mode"]); !ok {
			return false
		}
	}
	source, ok := rawAllocationArray(obj["source"])
	if !ok {
		return false
	}
	for _, step := range source {
		if !validRawAllocationStep(step) {
			return false
		}
	}
	conditions, ok := rawAllocationArray(obj["conditions"])
	if !ok {
		return false
	}
	for _, condition := range conditions {
		if !validRawAllocationCondition(condition) {
			return false
		}
	}
	children, ok := rawAllocationArray(obj["children"])
	if !ok {
		return false
	}
	if kind == "provider" && len(children) != 0 {
		return false
	}
	if groupID != "" {
		if _, cycle := ancestors[groupID]; cycle {
			return false
		}
		ancestors[groupID] = struct{}{}
		defer delete(ancestors, groupID)
	}
	for _, child := range children {
		if !validRawAllocationNode(child, depth+1, ancestors) {
			return false
		}
	}
	return true
}

func validRawAllocationCard(raw json.RawMessage) bool {
	obj, ok := rawAllocationObject(raw, []string{"provider", "group"}, nil)
	if !ok {
		return false
	}
	_, provider := obj["provider"]
	_, group := obj["group"]
	return provider != group
}

func validRawAllocationStep(raw json.RawMessage) bool {
	_, ok := rawAllocationObject(raw,
		[]string{"kind", "id", "index"},
		[]string{"kind", "index"})
	return ok
}

func validRawAllocationCondition(raw json.RawMessage) bool {
	obj, ok := rawAllocationObject(raw,
		[]string{"rule_id", "schedule_id", "state", "trace"},
		[]string{"rule_id", "schedule_id", "state", "trace"})
	return ok && rawAllocationNullable(obj["trace"], func(trace json.RawMessage) bool {
		return validRawAllocationTrace(trace, 1)
	})
}

func validRawAllocationTrace(raw json.RawMessage, depth int) bool {
	if depth > 128 {
		return false
	}
	obj, ok := rawAllocationObject(raw,
		[]string{"path", "kind", "matched", "children"},
		[]string{"path", "kind", "matched"})
	if !ok {
		return false
	}
	rawChildren, present := obj["children"]
	if !present {
		return true
	}
	children, ok := rawAllocationArray(rawChildren)
	if !ok {
		return false
	}
	for _, child := range children {
		if !validRawAllocationTrace(child, depth+1) {
			return false
		}
	}
	return true
}

func validRawAllocationLoad(raw json.RawMessage) bool {
	obj, ok := rawAllocationObject(raw,
		[]string{"node_key", "known", "provider", "model"},
		[]string{"node_key", "known", "provider", "model"})
	if !ok {
		return false
	}
	for _, key := range []string{"provider", "model"} {
		if _, ok := rawAllocationObject(obj[key],
			[]string{"concurrency", "effective"},
			[]string{"concurrency", "effective"}); !ok {
			return false
		}
	}
	return true
}

func validRawAllocationObservation(raw json.RawMessage) bool {
	obj, ok := rawAllocationObject(raw,
		[]string{"state", "scope", "reason", "path", "attempts", "waits", "revision", "generation"},
		[]string{"state", "scope", "reason", "path", "attempts", "waits", "revision", "generation"})
	if !ok || !rawAllocationNullable(obj["path"], validRawAllocationPath) {
		return false
	}
	attempts, ok := rawAllocationArray(obj["attempts"])
	if !ok {
		return false
	}
	for _, attempt := range attempts {
		item, ok := rawAllocationObject(attempt,
			[]string{"number", "scope", "path"},
			[]string{"number", "scope", "path"})
		if !ok || !rawAllocationNullable(item["path"], validRawAllocationPath) {
			return false
		}
	}
	waits, ok := rawAllocationArray(obj["waits"])
	if !ok {
		return false
	}
	for _, wait := range waits {
		if _, ok := rawAllocationObject(wait,
			[]string{"attempt", "kind", "elapsed_ms"},
			[]string{"attempt", "kind", "elapsed_ms"}); !ok {
			return false
		}
	}
	return true
}

func validRawAllocationPath(raw json.RawMessage) bool {
	obj, ok := rawAllocationObject(raw,
		[]string{"source", "nodes"},
		[]string{"source", "nodes"})
	if !ok {
		return false
	}
	source, ok := rawAllocationArray(obj["source"])
	if !ok {
		return false
	}
	for _, step := range source {
		if !validRawAllocationStep(step) {
			return false
		}
	}
	nodes, ok := rawAllocationArray(obj["nodes"])
	if !ok {
		return false
	}
	for _, node := range nodes {
		step, ok := rawAllocationObject(node,
			[]string{"node_key", "group_id", "member", "rule_epoch", "binding_revision"},
			[]string{"node_key", "group_id", "member", "rule_epoch", "binding_revision"})
		if !ok {
			return false
		}
		if _, ok := rawAllocationObject(step["member"],
			[]string{"kind", "id"},
			[]string{"kind", "id"}); !ok {
			return false
		}
	}
	return true
}

func validRawAllocationPin(raw json.RawMessage) bool {
	_, ok := rawAllocationObject(raw,
		[]string{"provider", "pinned_at", "expires_at"},
		[]string{"provider", "pinned_at", "expires_at"})
	return ok
}

// validAllocationObservations validates the optional durable observation on
// sessions and recent requests. Unknown load, waits and paths stay explicit;
// the validator never substitutes a zero or a legacy path for them.
// validRawAllocationWaiting enforces the closed two-level shape before typed
// decoding: only items/truncated, and every item only the six mandatory
// identity/time fields plus a closed observation. It is a shape gate, not a
// second semantic decoder.
func validRawAllocationWaiting(raw json.RawMessage) bool {
	obj, ok := rawAllocationObject(raw, []string{"items", "truncated"}, []string{"items", "truncated"})
	if !ok || bytes.Equal(bytes.TrimSpace(obj["items"]), []byte("null")) {
		return false
	}
	items, ok := rawAllocationArray(obj["items"])
	if !ok {
		return false
	}
	for _, item := range items {
		fields, ok := rawAllocationObject(item,
			[]string{"request_id", "session_hash", "endpoint", "model", "received_at", "allocation"},
			[]string{"request_id", "session_hash", "endpoint", "model", "received_at", "allocation"})
		if !ok || bytes.Equal(bytes.TrimSpace(fields["allocation"]), []byte("null")) || !validRawAllocationObservation(fields["allocation"]) {
			return false
		}
	}
	return true
}

func validAllocationObservations(s Snapshot) bool {
	for _, session := range s.Sessions {
		if !validAllocationObservation(session.Allocation) {
			return false
		}
	}
	for _, request := range s.RecentRequests {
		if !validAllocationObservation(request.Allocation) {
			return false
		}
	}
	return true
}

func validAllocationPreview(p *AllocationPreview) bool {
	if p == nil {
		return true
	}
	if !oneOf(p.State, "complete", "truncated", "unavailable") || !validAllocationInstant(p.AsOf) {
		return false
	}
	if p.State == "unavailable" {
		// An unavailable preview has no tree and no reference winner.
		if p.Tree != nil || len(p.Decisions) != 0 {
			return false
		}
	} else if p.State == "complete" && p.Tree == nil {
		return false
	}
	if p.Tree != nil && !validAllocationTree(p.Tree) {
		return false
	}
	for i := range p.Loads {
		if !validAllocationLoad(&p.Loads[i]) {
			return false
		}
	}
	for _, decision := range p.Decisions {
		if decision.NodeKey == "" || !boundedText(decision.NodeKey, 512) || decision.MemberKey == "" || !boundedText(decision.MemberKey, 512) || !oneOf(decision.Comparison, "ratio", "count", "ordered", "bound") {
			return false
		}
	}
	return p.Pin == nil || validRoutingPin(p.Pin)
}

func validAllocationInstant(value string) bool {
	parsed, err := targetgroup.ParseInstant(value)
	return err == nil && !parsed.IsZero()
}

func validAllocationTree(t *AllocationTreeWire) bool {
	if t == nil || !validAllocationInstant(t.EvaluatedAt) || len(t.Items) > routepolicy.MaxRouteItems {
		return false
	}
	for i := range t.Items {
		if !validAllocationNode(&t.Items[i], 1, map[string]struct{}{}) {
			return false
		}
	}
	for _, item := range t.Errors {
		if !slugPattern.MatchString(item.Schedule) || !slugPattern.MatchString(item.Group) || item.Reason != routepolicy.ScheduleErrorReason {
			return false
		}
	}
	return true
}

func validAllocationNode(n *AllocationNodeWire, depth int, ancestors map[string]struct{}) bool {
	if n == nil || depth > routepolicy.MaxDepth+1 || n.Key == "" || !boundedText(n.Key, 512) {
		return false
	}
	if !oneOf(n.Kind, "provider", "failover", "rules", "allocation") {
		return false
	}
	if n.Kind != "provider" && (depth > routepolicy.MaxDepth || !slugPattern.MatchString(n.GroupID) || n.Card.Group != n.GroupID || n.Card.Provider != "") {
		return false
	}
	if n.Kind == "provider" && (n.GroupID != "" || n.Mode != "" || n.Card.Provider == "" || !slugPattern.MatchString(n.Card.Provider) || n.Card.Group != "") {
		return false
	}
	if n.Kind == "allocation" && !oneOf(n.Mode, "sequential", "balanced") || n.Kind != "allocation" && n.Mode != "" {
		return false
	}
	if len(n.Source) == 0 || len(n.Source) > 1+2*routepolicy.MaxDepth || !validAllocationSteps(n.Source) {
		return false
	}
	if len(n.Conditions) > 32 || n.Kind != "rules" && len(n.Conditions) != 0 {
		return false
	}
	for i := range n.Conditions {
		if !validAllocationCondition(&n.Conditions[i]) {
			return false
		}
	}
	if len(n.Children) > routepolicy.MaxMembers || n.Kind == "provider" && len(n.Children) != 0 {
		return false
	}
	if n.Kind != "provider" {
		// Cycles are an ancestor-chain property. A group may legitimately
		// appear again under a sibling branch of the same frozen tree.
		if _, cycle := ancestors[n.GroupID]; cycle {
			return false
		}
		ancestors[n.GroupID] = struct{}{}
		defer delete(ancestors, n.GroupID)
	}
	for i := range n.Children {
		if !validAllocationNode(&n.Children[i], depth+1, ancestors) {
			return false
		}
	}
	return true
}

func validAllocationCondition(c *AllocationConditionWire) bool {
	if c == nil || c.RuleID == "" || !boundedText(c.RuleID, 512) || c.ScheduleID == "" || !boundedText(c.ScheduleID, 512) {
		return false
	}
	if !oneOf(c.State, "matched", "not_matched", "unavailable") {
		return false
	}
	if c.State == "unavailable" {
		return c.Trace == nil
	}
	return c.Trace != nil && validAllocationTrace(c.Trace, 1) && c.Trace.Matched == (c.State == "matched")
}

func validAllocationTrace(t *targetgroup.ConditionTrace, depth int) bool {
	if t == nil || depth > 128 || !boundedText(t.Path, 512) || t.Kind == "" || !boundedText(t.Kind, 64) || len(t.Children) > 128 {
		return false
	}
	for i := range t.Children {
		if !validAllocationTrace(&t.Children[i], depth+1) {
			return false
		}
	}
	return true
}

func validAllocationLoad(l *AllocationLoad) bool {
	if l == nil || l.NodeKey == "" || !boundedText(l.NodeKey, 512) ||
		!validAllocationScopeLoad(l.Provider) || !validAllocationScopeLoad(l.Model) {
		return false
	}
	// Known=false is an explicit unavailable observation, never a numeric
	// zero. Only Known=true may carry a measured zero (for example an
	// effective occupancy of "0").
	if !l.Known && (l.Provider.Concurrency != nil || l.Provider.Effective != nil ||
		l.Model.Concurrency != nil || l.Model.Effective != nil) {
		return false
	}
	return true
}

func validAllocationScopeLoad(l AllocationScopeLoad) bool {
	return validAllocationCount(l.Concurrency) && validAllocationCount(l.Effective)
}

func validAllocationCount(value *string) bool {
	if value == nil {
		return true
	}
	n, err := strconv.ParseUint(*value, 10, 64)
	return err == nil && n <= maxCapacityInteger && decimalPattern.MatchString(*value)
}

// validAllocationWaiting checks the read-only pre-admission collection: at most
// 50 sorted distinct items, valid frozen identity/model/receipt, and one
// allocation per item that is exactly a capacity wait before any durable
// assignment. Unknown/absent evidence stays absent; it never becomes a fake
// provider or attempt.
func validAllocationWaiting(w *AllocationWaiting) bool {
	if w == nil || len(w.Items) > controlWaitingItems {
		return false
	}
	seenRequests := make(map[string]bool, len(w.Items))
	var previousAt time.Time
	var previousID string
	for i := range w.Items {
		item := w.Items[i]
		if !requestIDPattern.MatchString(item.RequestID) || seenRequests[item.RequestID] ||
			!hash64Pattern.MatchString(item.SessionHash) || !slugPattern.MatchString(item.Endpoint) ||
			!slugPattern.MatchString(item.Model) || !utcTimestamp(item.ReceivedAt) {
			return false
		}
		at, err := time.Parse(time.RFC3339Nano, item.ReceivedAt)
		if err != nil {
			return false
		}
		if i > 0 && (at.After(previousAt) || at.Equal(previousAt) && item.RequestID <= previousID) {
			// Strict received_at descending, then request_id ascending.
			return false
		}
		previousAt, previousID = at, item.RequestID
		seenRequests[item.RequestID] = true
		allocation := item.Allocation
		if allocation.State != "waiting_capacity" || allocation.Scope != "allocation" ||
			allocation.Path != nil || len(allocation.Attempts) != 0 ||
			!validAllocationObservation(&allocation) {
			return false
		}
	}
	return true
}

const controlWaitingItems = 50

func validAllocationObservation(o *AllocationObservation) bool {
	if o == nil {
		return true
	}
	if !oneOf(o.State, "unassigned", "bound", "waiting_capacity", "waiting_429", "finalize_pending", "invalidated") ||
		!oneOf(o.Scope, "legacy", "allocation") ||
		!oneOf(o.Reason, "initial", "http_failover", "target_removed", "model_incompatible", "member_removed", "rules_changed", "record_reclaimed") ||
		!validAllocationPositive(o.Revision) || !validAllocationPositive(o.Generation) {
		return false
	}
	if o.Path != nil {
		if !validAllocationPath(o.Path) || o.Scope == "legacy" {
			return false
		}
	}
	// The durable attempt list is bounded by the frozen plan, not by the
	// numeric policy send budget: an unlimited route may record every distinct
	// candidate in one request.
	if len(o.Attempts) > routepolicy.MaxRecordedAttempts {
		return false
	}
	numbers := make(map[int64]bool, len(o.Attempts))
	for _, attempt := range o.Attempts {
		if attempt.Number < 1 || attempt.Number > routepolicy.MaxRecordedAttempts || numbers[attempt.Number] || !oneOf(attempt.Scope, "legacy", "allocation") {
			return false
		}
		numbers[attempt.Number] = true
		if attempt.Scope == "legacy" {
			if attempt.Path != nil {
				return false
			}
			continue
		}
		if attempt.Path == nil || !validAllocationPath(attempt.Path) {
			return false
		}
	}
	if len(o.Waits) > 2*routepolicy.MaxRecordedAttempts {
		return false
	}
	type waitKey struct {
		attempt int64
		kind    string
	}
	waitKinds := make(map[waitKey]bool, len(o.Waits))
	for _, wait := range o.Waits {
		if wait.Attempt < 1 || wait.Attempt > routepolicy.MaxRecordedAttempts || !oneOf(wait.Kind, "capacity", "upstream_429") {
			return false
		}
		key := waitKey{attempt: wait.Attempt, kind: wait.Kind}
		if waitKinds[key] {
			return false
		}
		waitKinds[key] = true
		if wait.ElapsedMS != nil {
			n, err := strconv.ParseInt(*wait.ElapsedMS, 10, 64)
			if err != nil || n < 0 || !decimalPattern.MatchString(*wait.ElapsedMS) {
				return false
			}
		}
	}
	return true
}

func validAllocationPath(p *AllocationPathWire) bool {
	if p == nil || len(p.Source) == 0 || len(p.Source) > 1+2*routepolicy.MaxDepth || !validAllocationSteps(p.Source) ||
		len(p.Nodes) == 0 || len(p.Nodes) > routepolicy.MaxDepth {
		return false
	}
	seenNodes := make(map[string]struct{}, len(p.Nodes))
	seenGroups := make(map[string]struct{}, len(p.Nodes))
	for _, node := range p.Nodes {
		if node.NodeKey == "" || !boundedText(node.NodeKey, 512) || !slugPattern.MatchString(node.GroupID) ||
			!oneOf(node.Member.Kind, "provider", "group") || !slugPattern.MatchString(node.Member.ID) ||
			!validAllocationPositive(node.RuleEpoch) || !validAllocationPositive(node.BindingRevision) {
			return false
		}
		// One actual path binds each allocation group once and visits each
		// frozen node key once, regardless of the member recorded there.
		if _, duplicate := seenNodes[node.NodeKey]; duplicate {
			return false
		}
		if _, duplicate := seenGroups[node.GroupID]; duplicate {
			return false
		}
		seenNodes[node.NodeKey] = struct{}{}
		seenGroups[node.GroupID] = struct{}{}
	}
	return true
}

func validAllocationSteps(steps []routepolicy.Step) bool {
	for _, step := range steps {
		if !oneOf(step.Kind, "route", "group", "member", "rule", "else") || step.Index < 0 || step.Index > 31 || step.ID != "" && !slugPattern.MatchString(step.ID) {
			return false
		}
	}
	return true
}

func validAllocationPositive(value string) bool {
	n, err := strconv.ParseInt(value, 10, 64)
	return err == nil && n > 0 && decimalPattern.MatchString(value)
}

func validRoutingPin(pin *RoutingPin) bool {
	return pin != nil && slugPattern.MatchString(pin.Provider) && utcTimestamp(pin.PinnedAt) && (pin.ExpiresAt == nil || utcTimestamp(*pin.ExpiresAt))
}
