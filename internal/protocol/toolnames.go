package protocol

// ToolName is one reversible flattening of a namespaced Responses function or
// a Responses custom tool. Alias is the flat target spelling; Namespace and
// Name are the original pair the client must see again. Custom marks a custom
// tool, whose response item is `custom_tool_call` rather than a function call.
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
