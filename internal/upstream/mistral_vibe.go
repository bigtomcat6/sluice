package upstream

import (
	"bytes"
	"encoding/json"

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

// withVibeAttribution replaces or adds the top-level metadata object on a final
// Mistral Chat body. The four values are written in Vibe's pydantic field order
// rather than through a Go map, and every other member keeps its raw bytes.
// A client that already identifies itself as Vibe by carrying call_source is
// left completely untouched.
func withVibeAttribution(body json.RawMessage, limit int64) (json.RawMessage, bool, error) {
	top, err := parseObject(body)
	if err != nil {
		return nil, false, err
	}
	if existing, ok := top["metadata"]; ok && metadataHasCallSource(existing) {
		return body, false, nil
	}
	top["metadata"] = vibeAttributionMetadata(vibeCallType(top["messages"]))
	out, err := finishChatBody(top, limit)
	if err != nil {
		return nil, false, err
	}
	return out, true, nil
}

// metadataHasCallSource reports whether the client's metadata is an object
// that already carries a call_source member, which marks it as the Vibe client.
func metadataHasCallSource(raw json.RawMessage) bool {
	var metadata map[string]json.RawMessage
	if json.Unmarshal(raw, &metadata) != nil {
		return false
	}
	_, ok := metadata["call_source"]
	return ok
}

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

// vibeAttributionMetadata emits Vibe's four members in its serialized order.
func vibeAttributionMetadata(callType string) json.RawMessage {
	var out bytes.Buffer
	out.WriteString(`{"version":`)
	out.Write(mustJSONString(mistralVibeVersion))
	out.WriteString(`,"call_type":`)
	out.Write(mustJSONString(callType))
	out.WriteString(`,"call_source":`)
	out.Write(mustJSONString(mistralVibeCallSource))
	out.WriteString(`,"host_kind":`)
	out.Write(mustJSONString(mistralVibeHostKind))
	out.WriteByte('}')
	return out.Bytes()
}

// mistralMetadataOverridden reports whether any configured body layer owns the
// top-level metadata field. Configuration wins and suppresses attribution.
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
