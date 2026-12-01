package credentials

import (
	"encoding/json"
	"errors"
	"fmt"

	"sluice/internal/routepolicy"
)

// RouterVersionCurrent is the highest router document version this build reads
// and writes. Versions 1-5 are read for upgrade; version 6 adds the explicit
// per-provider protocol.
const RouterVersionCurrent = 6

// Legacy upgrades stop at v6; explicit instance saves select v7.
const RouterVersionInstances = 7

// RouterProviderModels maps every provider of the document to the set of
// public model IDs it serves.
func RouterProviderModels(doc RouterDocument) routepolicy.ProviderModels {
	models := make(routepolicy.ProviderModels, len(doc.Providers))
	for _, p := range doc.Providers {
		set := make(map[string]bool, len(p.Models))
		for _, m := range p.Models {
			set[m.Model] = true
		}
		models[p.ID] = set
	}
	return models
}

// CompileRouterPolicy compiles the document's schedules and groups against its
// providers. In ModeLoad a schedule that fails to compile is recorded as
// broken instead of failing the document.
func CompileRouterPolicy(doc RouterDocument, mode routepolicy.Mode) (*routepolicy.Compiled, error) {
	return routepolicy.Compile(routepolicy.Policy{
		Schedules: doc.Schedules,
		Groups:    doc.Groups,
	}, RouterProviderModels(doc), mode)
}

// parseRouterPolicy applies the version-owned route-policy rules after the
// generic document decode: version 5 strictly decodes schedules, groups and
// route lists; load mode checks structure while save mode also validates
// provider references and model compatibility. Versions 1-4 reject the new
// keys.
func parseRouterPolicy(raw []byte, envelope map[string]json.RawMessage, version int, doc *RouterDocument, load bool) error {
	if version >= 5 {
		return parseRouterPolicyV5(raw, envelope, doc, load)
	}
	return parseRouterPolicyLegacy(raw, envelope, version, doc)
}

func parseRouterPolicyV5(raw []byte, envelope map[string]json.RawMessage, doc *RouterDocument, load bool) error {
	var top map[string]json.RawMessage
	if json.Unmarshal(raw, &top) != nil || top == nil {
		return routerError("router", "invalid JSON")
	}
	if _, ok := top["target_groups"]; ok {
		return routerError("target_groups", "not allowed in version 5")
	}
	if rawSchedules, ok := envelope["schedules"]; ok {
		schedules, err := routepolicy.DecodeSchedules(rawSchedules, "schedules")
		if err != nil {
			return routePolicyError(err)
		}
		doc.Schedules = schedules
	}
	if rawGroups, ok := envelope["groups"]; ok {
		groups, err := routepolicy.DecodeGroups(rawGroups, "groups")
		if err != nil {
			return routePolicyError(err)
		}
		doc.Groups = groups
	}
	if rawLinks, ok := envelope["links"]; ok {
		var items []json.RawMessage
		if json.Unmarshal(rawLinks, &items) != nil {
			return routerError("links", "must be an array")
		}
		for i, item := range items {
			if i >= len(doc.Links) {
				break
			}
			if err := parseRouterLinkPolicyV5(item, i, &doc.Links[i]); err != nil {
				return err
			}
		}
	}
	mode := routepolicy.ModeSave
	if err := validatePolicyInstanceVersion(doc.Version, *doc); err != nil {
		return err
	}
	if load {
		mode = routepolicy.ModeLoad
	}
	compiled, err := CompileRouterPolicy(*doc, mode)
	if err != nil {
		return routePolicyError(err)
	}
	if err := validateRouterInstanceScopes(*doc, compiled); err != nil {
		return err
	}
	for i := range doc.Links {
		path := fmt.Sprintf("links[%d].route", i)
		if load {
			if err := compiled.ValidateRouteStructureMode(path,
				doc.Links[i].Route, doc.Links[i].Attempts, doc.Links[i].SpecMode); err != nil {
				return routePolicyError(err)
			}
			continue
		}
		if err := compiled.ValidateRouteMode(path,
			doc.Links[i].Route, doc.Links[i].Attempts, doc.Links[i].SpecMode, doc.Links[i].Model); err != nil {
			return routePolicyError(err)
		}
	}
	return nil
}

func parseRouterLinkPolicyV5(raw json.RawMessage, i int, link *RouterLink) error {
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil || obj == nil {
		return routerError(fmt.Sprintf("links[%d]", i), "must be an object")
	}
	path := fmt.Sprintf("links[%d]", i)
	if value, present := obj["spec_mode"]; present {
		var mode string
		if json.Unmarshal(value, &mode) != nil {
			return routerError(path+".spec_mode", "must be min or max")
		}
		var ok bool
		if link.SpecMode, ok = routepolicy.ParseSpecMode(mode); !ok {
			return routerError(path+".spec_mode", "must be min or max")
		}
	}
	for _, legacy := range []string{"failover", "target_group", "providers"} {
		if _, ok := obj[legacy]; ok {
			return routerError(path+"."+legacy, "not allowed in version 5")
		}
	}
	if rawRoute, ok := obj["route"]; ok {
		cards, err := routepolicy.DecodeCards(rawRoute, path+".route")
		if err != nil {
			return routePolicyError(err)
		}
		link.Route = cards
	}
	rawAttempts, ok := obj["attempts"]
	if !ok {
		return routerError(path+".attempts", "required field")
	}
	var attempts int
	if err := json.Unmarshal(rawAttempts, &attempts); err != nil {
		return routerError(path+".attempts", "must be an integer")
	}
	link.Attempts = attempts
	return nil
}

func parseRouterPolicyLegacy(raw []byte, envelope map[string]json.RawMessage, version int, doc *RouterDocument) error {
	for _, key := range []string{"schedules", "groups"} {
		if _, ok := envelope[key]; ok {
			return routerError(key, "requires version 5")
		}
	}
	rawLinks, ok := envelope["links"]
	if !ok {
		return nil
	}
	var items []json.RawMessage
	if json.Unmarshal(rawLinks, &items) != nil {
		return nil
	}
	for i, item := range items {
		var obj map[string]json.RawMessage
		if json.Unmarshal(item, &obj) != nil || obj == nil {
			continue
		}
		path := fmt.Sprintf("links[%d]", i)
		for _, key := range []string{"route", "attempts", "spec_mode"} {
			if _, ok := obj[key]; ok {
				return routerError(path+"."+key, "requires version 5")
			}
		}
	}
	return nil
}

// routePolicyError projects a routepolicy validation error into the router
// document's error type, keeping the schema path and fixed reason.
func routePolicyError(err error) error {
	var ve *routepolicy.ValidationError
	if errors.As(err, &ve) {
		return routerError(ve.Path, ve.Reason)
	}
	return routerError("router", "invalid route policy")
}
