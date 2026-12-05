package configured

import (
	"slices"

	"sluice/internal/catalog/thinking"
	"sluice/internal/protocol"
)

// WireProtocol returns the exact wire spelling of this route, whether or not
// it matches the provider's preferred protocol. API is authoritative when set
// on a request-local effective route; a graph route keeps API equal to its
// preferred protocol unless a caller overwrote it.
func (r Route) WireProtocol() (protocol.ID, bool) {
	if r.API == "" {
		return r.preferredProtocol()
	}
	id, ok := ProtocolForAPI(r.API)
	return id, ok
}

// preferredProtocol returns this route's primary protocol. Empty PreferredProtocol
// (legacy routes) derives from API's canonical mapping.
func (r Route) preferredProtocol() (protocol.ID, bool) {
	if r.PreferredProtocol != "" {
		return r.PreferredProtocol, true
	}
	if r.API == "" {
		return protocol.OpenAIChat, true
	}
	return ProtocolForAPI(r.API)
}

// DeclaresProtocol reports whether the provider may send protocol id through
// this target: the primary, the preferred-compiled API wire, or one of the
// additional protocols.
func (r Route) DeclaresProtocol(id protocol.ID) bool {
	if p, ok := r.preferredProtocol(); ok && p == id {
		return true
	}
	if w, ok := r.WireProtocol(); ok && w == id {
		return true
	}
	return slices.Contains(r.AdditionalProtocols, id)
}

// EffectiveProtocol selects one candidate's outbound wire protocol for an
// inbound request. The choice is deterministic and depends only on the frozen
// declaration, the inbound protocol and whether the request needs tools:
//
//  1. A model that requires Responses always uses a declared Responses wire,
//     ahead of an otherwise matching inbound protocol.
//  2. A declared inbound protocol wins, preserving same-protocol relay.
//  3. An official OpenAI Chat target whose table model cannot carry tools
//     switches to Responses only when the provider declares Responses.
//  4. Otherwise the provider's preferred (primary) protocol is used.
//
// The caller freezes the answer before credential, capacity or attempt work and
// retains it for every wait, retry and failover phase of that target.
func (r Route) EffectiveProtocol(inbound protocol.ID, needsTools bool) protocol.ID {
	source := inbound
	if source == "" {
		source = protocol.OpenAIChat
	}
	primary, ok := r.preferredProtocol()
	if !ok {
		return source
	}
	sourceDescriptor, sourceOK := protocol.Lookup(source)
	primaryDescriptor, primaryOK := protocol.Lookup(primary)
	if !sourceOK || !primaryOK || sourceDescriptor.Family != protocol.FamilyConversation || primaryDescriptor.Family != protocol.FamilyConversation {
		return primary
	}
	if r.ResponsesOnly && r.DeclaresProtocol(protocol.OpenAIResponses) {
		return protocol.OpenAIResponses
	}
	if r.DeclaresProtocol(source) && !(source == protocol.OpenAIChat && needsTools && r.officialChatToolsRequireResponses()) {
		return source
	}
	if source == protocol.OpenAIChat && needsTools && r.DeclaresProtocol(protocol.OpenAIResponses) && r.officialChatToolsRequireResponses() {
		return protocol.OpenAIResponses
	}
	return primary
}

// WithWireProtocol returns a copy of the route whose API spelling names the
// frozen wire. It reports false when the protocol is not declared, so a caller
// can never turn a stale preference into a send.
func (r Route) WithWireProtocol(id protocol.ID) (Route, bool) {
	if !r.DeclaresProtocol(id) {
		return r, false
	}
	api, ok := APIForProtocol(id)
	if !ok {
		return r, false
	}
	if r.PreferredProtocol == "" {
		if primary, ok := r.preferredProtocol(); ok {
			r.PreferredProtocol = primary
		}
	}
	r.API = api
	return r, true
}

// officialChatToolsRequireResponses reports whether the exact official Chat
// address and table model reject tool requests on Chat. An unlisted model has
// unknown capabilities and keeps its Chat declaration.
func (r Route) officialChatToolsRequireResponses() bool {
	base, err := CanonicalBaseURL(r.BaseURL)
	if err != nil {
		base, err = CanonicalModelBaseURL(r.BaseURL)
	}
	if err != nil || !thinking.OfficialAddress(thinking.ProtocolOpenAIChat, base) {
		return false
	}
	rule, known := thinking.OfficialModelRule(r.UpstreamModel)
	return known && rule.ChatTools == thinking.OfficialChatToolsUnsupported
}
