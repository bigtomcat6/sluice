package protocol

// ToolName is one reversible flattening of a namespaced Responses function, a
// Responses custom tool or an ordinary Messages tool name shortened for a
// Chat or Responses target. Alias is the flat target spelling; Namespace and
// Name are the original pair the client must see again. Custom marks a custom
// tool, whose response item is `custom_tool_call` rather than a function call.
// An ordinary Messages alias has an empty Namespace and Custom false.
type ToolName struct {
	Alias     string
	Namespace string
	Name      string
	Custom    bool
}

// ToolNameMap is one immutable attempt-local alias table. A nil map is empty;
// callers must not mutate the entries after construction. The Rust request
// conversion builds the same table, and this Go copy travels with the selected
// attempt so a retry can never restore another attempt's names.
type ToolNameMap struct {
	entries []ToolName
}

// NewToolNameMap copies one flat entry list. It returns nil when there is
// nothing to restore, so the ordinary path carries no allocation.
func NewToolNameMap(entries []ToolName) *ToolNameMap {
	if len(entries) == 0 {
		return nil
	}
	copied := append([]ToolName(nil), entries...)
	return &ToolNameMap{entries: copied}
}

// Len reports the exact number of reversible aliases.
func (m *ToolNameMap) Len() int {
	if m == nil {
		return 0
	}
	return len(m.entries)
}

// Entries returns a copy of the entries in source order.
func (m *ToolNameMap) Entries() []ToolName {
	if m == nil {
		return nil
	}
	return append([]ToolName(nil), m.entries...)
}

// Restore returns the original namespace and function name for one flat alias.
func (m *ToolNameMap) Restore(alias string) (namespace, name string, ok bool) {
	if m == nil || alias == "" {
		return "", "", false
	}
	for _, entry := range m.entries {
		if entry.Alias == alias {
			return entry.Namespace, entry.Name, true
		}
	}
	return "", "", false
}

// RestoreCustom returns the original namespace and custom name for one flat
// alias only when that alias names a Responses custom tool.
func (m *ToolNameMap) RestoreCustom(alias string) (namespace, name string, ok bool) {
	if m == nil || alias == "" {
		return "", "", false
	}
	for _, entry := range m.entries {
		if entry.Alias == alias && entry.Custom {
			return entry.Namespace, entry.Name, true
		}
	}
	return "", "", false
}

// messagesToolNamesNeedAlias reports whether any ordinary Messages tool
// declaration, named tool_choice or replayed tool_use history carries a name
// that a Chat or Responses target must shorten. The scan allocates nothing.
func messagesToolNamesNeedAlias(req *Request) bool {
	for i := range req.Tools {
		if !req.Tools[i].Custom && longOrdinaryToolName(req.Tools[i].Name) {
			return true
		}
	}
	if req.ToolChoice != nil && req.ToolChoice.Mode == ToolChoiceTool && longOrdinaryToolName(req.ToolChoice.Name) {
		return true
	}
	for mi := range req.Messages {
		for pi := range req.Messages[mi].Parts {
			p := req.Messages[mi].Parts[pi]
			if p.Kind == PartToolCall && !p.Custom && longOrdinaryToolName(p.Name) {
				return true
			}
		}
	}
	return false
}

// collectOrdinaryToolName records one ordinary tool identity in the source
// order it first appears. Long names map to their deterministic alias; every
// other name is a literal that a generated alias must not match.
func collectOrdinaryToolName(aliases map[string]string, literals map[string]bool, order *[]string, name string) {
	if alias, shortened := shortenOrdinaryToolName(name); shortened {
		if _, exists := aliases[name]; !exists {
			aliases[name] = alias
			*order = append(*order, name)
		}
		return
	}
	literals[name] = true
}

// shortenMessagesOrdinaryToolNames rewrites ordinary Messages function names
// of 65..128 bytes to the deterministic flat alias for a Chat or Responses
// target. Definitions, a named tool_choice and replayed tool_use history
// share one attempt-local map, using the ordinary empty-namespace, non-custom
// entry shape. A generated alias that matches any other tool identity in the
// request is refused rather than conflating two names. A request without a
// long ordinary name returns nil without allocating.
func shortenMessagesOrdinaryToolNames(req *Request) (*ToolNameMap, error) {
	if !messagesToolNamesNeedAlias(req) {
		return nil, nil
	}
	aliases := make(map[string]string)
	literals := make(map[string]bool)
	var order []string
	for i := range req.Tools {
		if !req.Tools[i].Custom {
			collectOrdinaryToolName(aliases, literals, &order, req.Tools[i].Name)
		}
	}
	if req.ToolChoice != nil && req.ToolChoice.Mode == ToolChoiceTool {
		collectOrdinaryToolName(aliases, literals, &order, req.ToolChoice.Name)
	}
	for mi := range req.Messages {
		for pi := range req.Messages[mi].Parts {
			p := req.Messages[mi].Parts[pi]
			if p.Kind == PartToolCall && !p.Custom {
				collectOrdinaryToolName(aliases, literals, &order, p.Name)
			}
		}
	}
	seenAliases := make(map[string]bool, len(aliases))
	for _, original := range order {
		alias := aliases[original]
		if literals[alias] || seenAliases[alias] {
			return nil, unsupportedFieldf("tools", "long tool names collide with an existing tool name")
		}
		seenAliases[alias] = true
	}
	for i := range req.Tools {
		if req.Tools[i].Custom {
			continue
		}
		if alias, ok := aliases[req.Tools[i].Name]; ok {
			req.Tools[i].Name = alias
		}
	}
	if req.ToolChoice != nil && req.ToolChoice.Mode == ToolChoiceTool {
		if alias, ok := aliases[req.ToolChoice.Name]; ok {
			req.ToolChoice.Name = alias
		}
	}
	for mi := range req.Messages {
		for pi := range req.Messages[mi].Parts {
			p := &req.Messages[mi].Parts[pi]
			if p.Kind != PartToolCall || p.Custom {
				continue
			}
			if alias, ok := aliases[p.Name]; ok {
				p.Name = alias
			}
		}
	}
	entries := make([]ToolName, 0, len(order))
	for _, original := range order {
		entries = append(entries, ToolName{Alias: aliases[original], Name: original})
	}
	return &ToolNameMap{entries: entries}, nil
}

// restoreOrdinary returns the original name for one ordinary empty-namespace
// non-custom alias. Other map entries never restore through this path.
func (m *ToolNameMap) restoreOrdinary(alias string) (string, bool) {
	if m == nil || alias == "" {
		return "", false
	}
	for _, entry := range m.entries {
		if entry.Alias == alias && entry.Namespace == "" && !entry.Custom {
			return entry.Name, true
		}
	}
	return "", false
}

// restoreResponseToolNames restores ordinary Messages aliases in one complete
// response before it is encoded for Messages or Responses. A nil map, any
// other target or a response with no restored call returns the input response
// pointer unchanged.
func restoreResponseToolNames(to ID, resp *Response, names *ToolNameMap) *Response {
	if names == nil || resp == nil || (to != AnthropicMessages && to != OpenAIResponses) {
		return resp
	}
	var restored *Response
	for i := range resp.Parts {
		p := resp.Parts[i]
		if p.Kind != PartToolCall || p.Custom || p.Namespace != "" {
			continue
		}
		name, ok := names.restoreOrdinary(p.Name)
		if !ok || name == p.Name {
			continue
		}
		if restored == nil {
			copied := *resp
			copied.Parts = append([]Part(nil), resp.Parts...)
			restored = &copied
		}
		restored.Parts[i].Name = name
	}
	if restored == nil {
		return resp
	}
	return restored
}
