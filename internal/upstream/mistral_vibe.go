package upstream

import (
	"bytes"
	"encoding/json"
	"sort"

	"sluice/internal/configured"
)

// These are the exact four request-metadata values the Mistral Vibe client
// sends for inference. The version comes from mistral-vibe 4f1f29be
// (pyproject.toml, 3.2.0); update it when Vibe publishes a newer client.
const (
	mistralVibeVersion       = "3.2.0"
	mistralVibeCallSource    = "vibe_code"
	mistralVibeHostKind      = "local"
	mistralVibeMainCall      = "main_call"
	mistralVibeSecondaryCall = "secondary_call"
)

// withVibeAttribution reserves the four direct metadata members on a final
// Mistral Chat body: it removes any client or configured copy first, then adds
// exactly the verified quartet. Unrelated metadata siblings keep their raw
// bytes. The four values are written in Vibe's pydantic field order rather than
// through a Go map.
func withVibeAttribution(body json.RawMessage, limit int64) (json.RawMessage, bool, error) {
	top, err := parseObject(body)
	if err != nil {
		return nil, false, err
	}
	var siblings map[string]json.RawMessage
	if existing, ok := top["metadata"]; ok && isJSONObject(existing) {
		siblings, err = parseObject(existing)
		if err != nil {
			return nil, false, err
		}
		for _, reserved := range vibeReservedMetadata {
			delete(siblings, reserved)
		}
	}
	top["metadata"] = vibeAttributionMetadata(vibeCallType(top["messages"]), siblings)
	out, err := finishChatBody(top, limit)
	if err != nil {
		return nil, false, err
	}
	return out, true, nil
}

// vibeReservedMetadata are the direct metadata members this exception owns.
// Any incoming or configured copy is removed before the verified values are
// written, so a client cannot choose or duplicate them.
var vibeReservedMetadata = [...]string{"version", "call_type", "call_source", "host_kind"}

// vibeCallType approximates Vibe's request_call_type from the final Chat body:
// a user tail is the first main-call turn, while a tool result or assistant
// prefill belongs to a later iteration. Sluice cannot distinguish a compaction
// request, so a compaction that ends in a user message is reported as
// main_call even though Vibe reports secondary_call.
func vibeCallType(rawMessages json.RawMessage) string {
	var messages []json.RawMessage
	if json.Unmarshal(rawMessages, &messages) != nil || len(messages) == 0 {
		return mistralVibeSecondaryCall
	}
	last, err := parseObject(messages[len(messages)-1])
	if err != nil || roleOf(last) != "user" {
		return mistralVibeSecondaryCall
	}
	return mistralVibeMainCall
}

// vibeAttributionMetadata emits Vibe's four members in its serialized order,
// followed by every unrelated sibling in deterministic key order.
func vibeAttributionMetadata(callType string, siblings map[string]json.RawMessage) json.RawMessage {
	var out bytes.Buffer
	out.WriteString(`{"version":`)
	out.Write(mustJSONString(mistralVibeVersion))
	out.WriteString(`,"call_type":`)
	out.Write(mustJSONString(callType))
	out.WriteString(`,"call_source":`)
	out.Write(mustJSONString(mistralVibeCallSource))
	out.WriteString(`,"host_kind":`)
	out.Write(mustJSONString(mistralVibeHostKind))
	keys := make([]string, 0, len(siblings))
	for key := range siblings {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		out.WriteByte(',')
		out.Write(mustJSONString(key))
		out.WriteByte(':')
		out.Write(siblings[key])
	}
	out.WriteByte('}')
	return out.Bytes()
}

// mistralMetadataOverridden reports whether any configured body layer owns the
// top-level metadata field. It keeps target-only metadata out of a source
// conversion; the attribution itself now reserves and rewrites those members.
func mistralMetadataOverridden(route configured.Route) bool {
	for _, overlay := range []map[string]json.RawMessage{route.ProviderBody, route.ModelBody, route.EndpointBody} {
		if _, ok := overlay["metadata"]; ok {
			return true
		}
	}
	return false
}

// ApplyConfiguredMistralMetadataWithin replaces the final Mistral Chat body's
// top-level metadata with the highest-priority configured scope. A converted
// source body cannot carry the target-only member through its own decoder, so
// the conversion reapplies it here, before the final size and strict-JSON
// checks. An empty object stays an empty object; non-object and null values are
// preserved exactly as configuration supplied them.
func ApplyConfiguredMistralMetadataWithin(route configured.Route, body json.RawMessage, limit int64) (json.RawMessage, error) {
	if !IsMistralChat(route) {
		return body, nil
	}
	var metadata json.RawMessage
	configured := false
	for _, overlay := range []map[string]json.RawMessage{route.ProviderBody, route.ModelBody, route.EndpointBody} {
		if raw, ok := overlay["metadata"]; ok {
			metadata, configured = raw, true
		}
	}
	if !configured {
		return body, nil
	}
	top, err := strictBodyObject(body)
	if err != nil {
		return nil, err
	}
	top["metadata"] = metadata
	return finishChatBody(top, limit)
}
