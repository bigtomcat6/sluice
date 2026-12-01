package credentials

import (
	"encoding/json"
	"fmt"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
)

const MaxRouterInstanceLimit int64 = 1<<53 - 1

// CapabilityValues is one tri-state capability declaration. A nil member is
// inherited from the next source in the fixed precedence; false is an explicit
// off. Text itself is always supported and has no flag.
type CapabilityValues struct {
	Tools     *bool `json:"tools,omitempty"`
	Images    *bool `json:"images,omitempty"`
	Reasoning *bool `json:"reasoning,omitempty"`
}

// RouterInstanceSpec declares one provider/local-model instance, not a global
// model. Numeric limits and capabilities are separate declarations; neither is
// derived from RouterLimits, a live catalog, or the model name. Images is a
// tri-state declaration: nil follows the refreshed upstream model list, while
// true/false is an explicit user answer. It remains metadata for advertisement
// and routing; strict media accounting has its own admission boundary.
type RouterInstanceSpec struct {
	ContextLimit int64 `json:"context_limit"`
	OutputLimit  int64 `json:"output_limit"`
	// InputLimit is the optional per-instance prompt budget. Nil means the
	// provider does not declare one; it is never inferred from the context
	// limit, a live catalog, or a model name.
	InputLimit *int64 `json:"input_limit,omitempty"`
	Tools      bool   `json:"tools,omitempty"`
	// Images is the instance's image-input declaration. Nil is inherited from
	// the refreshed upstream list or the next source; a missing member in an
	// existing spec now means follow-upstream, never an explicit false.
	Images *bool `json:"images,omitempty"`
	// Reasoning is the instance's reasoning declaration. Nil is inherited, so a
	// missing or null member never becomes an explicit false.
	Reasoning *bool `json:"reasoning,omitempty"`
}

// RouterEffectiveSpec is the resolved declaration of one instance: numeric
// limits plus every capability as a concrete boolean. It is read-only output of
// EffectiveInstanceSpec and is never written back to the document.
type RouterEffectiveSpec struct {
	ContextLimit, OutputLimit int64
	InputLimit                *int64
	Tools, Images, Reasoning  bool
}

// LegacyInstanceSpec projects the compatibility defaults and numeric limits
// into an explicit declaration. Capability resolution itself uses the raw
// optional spec so an absent declaration stays inherited.
// Reasoning stays undeclared so the global override, a catalog snapshot, or the
// fixed default still decides it.
func LegacyInstanceSpec(m RouterModel) RouterInstanceSpec {
	return RouterInstanceSpec{ContextLimit: m.ContextLimit, OutputLimit: m.OutputLimit, Tools: true}
}

// capability decides one resolved flag. Precedence: an explicit global false
// closes the capability for every instance; an explicit instance answer wins
// next; an explicit global true; a declared catalog snapshot; the fixed
// compatibility default. An older explicit spec that omits tools is an
// explicit false, while a missing spec leaves it undeclared.
func capability(global, instance, declared *bool, fallback bool) bool {
	if global != nil && !*global {
		return false
	}
	if instance != nil {
		return *instance
	}
	if global != nil {
		return true
	}
	if declared != nil {
		return *declared
	}
	return fallback
}

type ResolvedCapabilities struct{ Tools, Images, Reasoning bool }

// ResolveCapabilities keeps the existing routing and advertisement policy.
// The final image answer additionally consults verified upstream evidence in
// the runtime graph; this function reports the static user fallback used when
// that evidence is unknown. The imported catalog snapshot is display-only for
// images and never becomes an instance image declaration.
func ResolveCapabilities(global *CapabilityValues, spec *RouterInstanceSpec, declared *CapabilityValues) ResolvedCapabilities {
	if global == nil {
		global = &CapabilityValues{}
	}
	if declared == nil {
		declared = &CapabilityValues{}
	}
	var tools, images, reasoning *bool
	if spec != nil {
		tools, images, reasoning = &spec.Tools, spec.Images, spec.Reasoning
	}
	return ResolvedCapabilities{
		Tools:     capability(global.Tools, tools, declared.Tools, true),
		Images:    capability(global.Images, images, nil, false),
		Reasoning: capability(global.Reasoning, reasoning, declared.Reasoning, false),
	}
}

// InstanceImageSetting is the effective user image override. Its zero value
// follows verified startup evidence, defaulting off; the resolved answer feeds
// admission, advertisement and the provider-detail view.
type InstanceImageSetting uint8

const (
	imageFollowsUpstream InstanceImageSetting = iota
	imageOff
	imageOn
)

func ImageSetting(global *CapabilityValues, spec *RouterInstanceSpec) InstanceImageSetting {
	if global != nil && global.Images != nil && !*global.Images || spec != nil && spec.Images != nil && !*spec.Images {
		return imageOff
	}
	if global != nil && global.Images != nil || spec != nil && spec.Images != nil {
		return imageOn
	}
	return imageFollowsUpstream
}

func (s InstanceImageSetting) Resolve(upstream *bool) bool {
	return s == imageOn || s == imageFollowsUpstream && upstream != nil && *upstream
}

// ResolveWithFallback completes the single image resolution. An explicit user
// answer wins; otherwise verified upstream evidence; otherwise the caller's
// fixed default. It never consults the imported catalog snapshot or runtime
// refusal evidence.
func (s InstanceImageSetting) ResolveWithFallback(upstream *bool, fallback bool) bool {
	if s == imageOn {
		return true
	}
	if s == imageOff {
		return false
	}
	if upstream != nil {
		return *upstream
	}
	return fallback
}

// EffectiveInstanceSpec returns the instance declaration after merging the
// global user override, the instance spec and the fixed compatibility defaults.
// Images follow the user declaration only; the imported catalog snapshot stays
// separate and cannot fill an absent image answer. The fallback is never
// written back.
func (d RouterDocument) EffectiveInstanceSpec(provider, model string) (RouterEffectiveSpec, bool) {
	for _, p := range d.Providers {
		if p.ID != provider {
			continue
		}
		for _, m := range p.Models {
			if m.Model != model {
				continue
			}
			var global *RouterModel
			for i := range d.Models {
				if d.Models[i].ID == model {
					global = &d.Models[i]
					break
				}
			}
			if m.Spec == nil && global == nil {
				return RouterEffectiveSpec{}, false
			}
			out := RouterEffectiveSpec{}
			if m.Spec != nil {
				out.ContextLimit, out.OutputLimit = m.Spec.ContextLimit, m.Spec.OutputLimit
				out.InputLimit = m.Spec.InputLimit
			} else {
				out.ContextLimit, out.OutputLimit = global.ContextLimit, global.OutputLimit
			}
			var globalCaps *CapabilityValues
			if global != nil {
				globalCaps = global.Capabilities
			}
			caps := ResolveCapabilities(globalCaps, m.Spec, m.DeclaredCapabilities)
			out.Tools, out.Images, out.Reasoning = caps.Tools, caps.Images, caps.Reasoning
			return out, true
		}
	}
	return RouterEffectiveSpec{}, false
}

func validateRouterInstanceSpec(path string, spec *RouterInstanceSpec) error {
	if spec.ContextLimit < 1 || spec.ContextLimit > MaxRouterInstanceLimit {
		return routerError(path+".context_limit", "must be an integer from 1 through 9007199254740991")
	}
	if spec.OutputLimit < 1 || spec.OutputLimit > MaxRouterInstanceLimit {
		return routerError(path+".output_limit", "must be an integer from 1 through 9007199254740991")
	}
	if spec.OutputLimit > spec.ContextLimit {
		return routerError(path+".output_limit", "must not exceed context_limit")
	}
	if spec.InputLimit != nil {
		if *spec.InputLimit < 1 || *spec.InputLimit > MaxRouterInstanceLimit {
			return routerError(path+".input_limit", "must be an integer from 1 through 9007199254740991")
		}
		if *spec.InputLimit > spec.ContextLimit {
			return routerError(path+".input_limit", "must not exceed context_limit")
		}
	}
	return nil
}

func ValidateRouterInstanceSpec(path string, spec *RouterInstanceSpec) error {
	return validateRouterInstanceSpec(path, spec)
}

// Saved overlays have no inbound protocol yet: inspect every conversation slot,
// never arbitrary tool schemas, URLs or strings that merely resemble media.
func ValidateInstanceOverlay(path string, body map[string]json.RawMessage) error {
	if len(body) == 0 {
		return nil
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return routerError(path, "invalid instance overlay")
	}
	for _, id := range []protocol.ID{protocol.OpenAIChat, protocol.OpenAIResponses, protocol.AnthropicMessages, protocol.Gemini, protocol.Ollama} {
		m, err := protocol.InspectRequestMedia(id, raw)
		if err != nil || m.Images+m.Documents+m.Audio+m.Video != 0 {
			return routerError(path, "strict instance routing supports text and tools only")
		}
	}
	return nil
}

func validateRouterInstanceScopes(doc RouterDocument, c *routepolicy.Compiled) error {
	providers := map[string]RouterProvider{}
	for _, p := range doc.Providers {
		providers[p.ID] = p
	}
	check := func(path string, cards []routepolicy.Card) error {
		for _, item := range c.ReachableInstances(cards) {
			if providers[item.Provider].Protocol == protocol.SystemOne {
				return routerError(path, "System One does not support strict instance routing")
			}
		}
		return nil
	}
	for i, g := range doc.Groups {
		if g.SpecMode.Instance() {
			if err := check(fmt.Sprintf("groups[%d]", i), []routepolicy.Card{{Group: g.ID}}); err != nil {
				return err
			}
		}
	}
	for i, l := range doc.Links {
		if l.SpecMode.Instance() {
			if err := check(fmt.Sprintf("links[%d].route", i), l.Route); err != nil {
				return err
			}
			if err := ValidateInstanceOverlay(fmt.Sprintf("links[%d].body", i), l.Body); err != nil {
				return err
			}
		}
	}
	return nil
}
