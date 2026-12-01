package credentials

import (
	"fmt"
	"slices"

	"sluice/internal/catalog/thinking"
	"sluice/internal/outbound"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
)

var savedThinkingLevels = []string{thinking.Follow, "off", "on", "low", "medium", "high", "max"}

// RouterThinkingLevels unions the levels of the configured targets. A level
// can be used when at least one otherwise eligible candidate can express it.
func RouterThinkingLevels(doc RouterDocument, modelID string) ([]string, bool) {
	public, known := thinking.Levels(modelID)
	var levels []string
	for _, p := range doc.Providers {
		for _, m := range p.Models {
			if m.Model == modelID {
				for _, level := range RouterTargetThinkingLevels(p, m) {
					if !slices.Contains(levels, level) {
						levels = append(levels, level)
					}
				}
			}
		}
	}
	if len(levels) == 0 {
		levels = public
	}
	return levels, known
}

// RouterTargetThinkingLevels projects the saved-level vocabulary, not a new
// source of wire parameters. Unknown targets retain the existing public row.
func RouterTargetThinkingLevels(p RouterProvider, m RouterProviderModel) []string {
	pub, _ := thinking.Levels(m.Model)
	target := routerThinkingTarget(p, m)
	if rule, ok := thinking.TargetRule(target); ok {
		return slices.DeleteFunc(slices.Clone(savedThinkingLevels), func(level string) bool {
			_, supported := rule.ExactChatParameters(level, p.ThinkingStyle, p.Preset != nil && *p.Preset == "openrouter")
			return level != thinking.Follow && !supported
		})
	}
	if thinking.AddressRule(target.Protocol, target.BaseURL) {
		return []string{thinking.Follow}
	}
	if rule, ok := thinking.NativeTargetRule(target); ok {
		return slices.DeleteFunc(pub, func(level string) bool {
			switch level {
			case thinking.Follow:
				return false
			case "off":
				return !rule.Off
			case "on":
				return !rule.On
			default:
				return !rule.SupportsEffort(level)
			}
		})
	}
	if thinking.OfficialAddress(target.Protocol, target.BaseURL) {
		if rule, ok := thinking.OfficialModelRule(target.Model); ok {
			levels, _ := thinking.Levels(target.Model)
			return slices.DeleteFunc(levels, func(level string) bool {
				return level == "off" && !rule.None || level == "max" && rule.Max != thinking.OfficialMaxSupported
			})
		}
	}
	return pub
}

func routerThinkingTarget(p RouterProvider, m RouterProviderModel) thinking.Target {
	id, wire := p.Protocol, m.Upstream
	if id == "" {
		id = protocol.OpenAIChat
	}
	if wire == "" {
		wire = m.Model
	}
	base, _ := outbound.CanonicalBaseURL(p.BaseURL)
	return thinking.Target{Protocol: string(id), BaseURL: base, Model: wire}
}

// On disk, keep accepting legacy public and official spellings so an old
// unsupported value can be loaded and corrected in the editor.
func routerThinkingValid(doc RouterDocument, modelID, level string) bool {
	if thinking.Valid(modelID, level) {
		return true
	}
	levels, _ := RouterThinkingLevels(doc, modelID)
	if slices.Contains(levels, level) {
		return true
	}
	for _, p := range doc.Providers {
		for _, m := range p.Models {
			if m.Model == modelID {
				target := routerThinkingTarget(p, m)
				if rule, known := thinking.TargetRule(target); known {
					if _, supported := rule.Parameters(level); supported {
						return true
					}
				}
				if thinking.OfficialAddress(target.Protocol, target.BaseURL) {
					if wireLevels, known := thinking.Levels(target.Model); known && slices.Contains(wireLevels, level) {
						return true
					}
				}
			}
		}
	}
	return false
}

func validateSavedThinking(doc RouterDocument, compiled *routepolicy.Compiled) error {
	const unsupported = "thinking level is not supported by any configured target in this scope"
	for i, model := range doc.Models {
		if model.Thinking != "" {
			levels, _ := RouterThinkingLevels(doc, model.ID)
			if !slices.Contains(levels, model.Thinking) {
				return routerError(fmt.Sprintf("models[%d].thinking", i), unsupported)
			}
		}
	}
	for i, link := range doc.Links {
		if len(link.Thinking) == 0 {
			continue
		}
		leaves := compiled.ReachableInstances(link.Route)
		for model, level := range link.Thinking {
			path := fmt.Sprintf("links[%d].thinking.%s", i, model)
			if link.SpecMode.Instance() && !slices.ContainsFunc(leaves, func(leaf routepolicy.PlanItem) bool { return leaf.Model == model }) {
				return routerError(path, "thinking override must name a reachable instance model")
			}
			if level == thinking.Follow {
				continue
			}
			found, supported := false, false
			for _, leaf := range leaves {
				id := leaf.Model
				if id == "" {
					id = model
				}
				if id != model {
					continue
				}
				for _, p := range doc.Providers {
					if p.ID != leaf.Provider {
						continue
					}
					for _, m := range p.Models {
						if m.Model == id {
							found = true
							supported = supported || slices.Contains(RouterTargetThinkingLevels(p, m), level)
						}
					}
				}
			}
			if found && !supported {
				return routerError(path, unsupported)
			}
		}
	}
	return nil
}
