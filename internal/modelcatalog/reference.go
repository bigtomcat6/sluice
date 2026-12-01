package modelcatalog

// OpenDesign pin: @magpie-community/opencode-opendesign-auth@0.1.13, commit
// 397da020de21218dd01916cc22500d8b92a17007. Only the exact seed IDs and
// display names from packages/opendesign/models.mjs are embedded here:
// https://raw.githubusercontent.com/magpie-community/plugins/397da020de21218dd01916cc22500d8b92a17007/packages/opendesign/models.mjs
// The runtime list endpoint is https://amr-link.open-design.ai/v1/models and
// takes the account runtime key; this adapter performs no fetch, auth flow,
// wire-API choice, limit/pricing copy or default-cap application.
const (
	OpenDesignBaseURL           = "https://amr-link.open-design.ai/v1"
	OpenDesignPluginProvider    = "opendesign"
	OpenDesignPluginVersion     = "0.1.13+commit397da020de21218dd01916cc22500d8b92a17007"
	// PublishedAt is the pinned commit time, retained as field provenance;
	// it is not a live fetch time (the page reference age stays null).
	OpenDesignPluginPublishedAt = "2026-11-13T18:05:31Z"
)

var openDesignPluginModels = []struct {
	id, name string
}{
	{"claude-haiku-5.5", "Claude Haiku 5.5"},
	{"deepseek-v4-flash", "DeepSeek V4 Flash"},
	{"deepseek-v4-flash-vision-exp", "DeepSeek V4 Flash Vision (exp)"},
	{"deepseek-v4-pro", "DeepSeek V4 Pro"},
	{"deepseek-v4.1-flash", "DeepSeek V4.1 Flash"},
	{"deepseek-v4.1-flash-eco", "DeepSeek V4.1 Flash Eco"},
	{"glm-5.3-flash", "GLM 5.3 Flash"},
	{"glm-5.3-flashx", "GLM 5.3 FlashX"},
	{"gpt-6-luna", "GPT-6 Luna"},
	{"kimi-k2.7-code", "Kimi K2.7 Code"},
	{"mimo-v2.6-flash", "MiMo V2.6 Flash"},
	{"mimo-v2.6-pro", "MiMo V2.6 Pro"},
}

// referenceItem is identity/name provenance only. It deliberately carries no
// limits, prices, capabilities, details or suggestions copied from a reference.
func referenceItem(id string, name *string, fetchedAt string, stale bool) CatalogItem {
	item := baseItem(id)
	status := "fresh"
	if stale {
		status = "stale"
	}
	item.Sources = map[string]FieldSource{}
	if fetchedAt != "" {
		item.Sources["upstream_id"] = FieldSource{Source: "catalog", Status: status, FetchedAt: fetchedAt}
		if name != nil {
			item.Sources["name"] = FieldSource{Source: "catalog", Status: status, FetchedAt: fetchedAt}
		}
	}
	if name != nil {
		item.Name = name
	}
	return item
}

func (m Metadata) referenceItems(provider, fetchedAt string, stale bool) ([]CatalogItem, bool) {
	rows, ok := m.providerRows[provider]
	if !ok {
		return nil, false
	}
	items := make([]CatalogItem, 0, len(rows))
	for _, row := range rows {
		items = append(items, referenceItem(row.item.UpstreamID, row.item.Name, fetchedAt, stale))
	}
	return items, true
}

func openDesignReferenceItems() []CatalogItem {
	items := make([]CatalogItem, 0, len(openDesignPluginModels))
	for _, model := range openDesignPluginModels {
		name := model.name
		items = append(items, referenceItem(model.id, &name, OpenDesignPluginPublishedAt, true))
	}
	return items
}
