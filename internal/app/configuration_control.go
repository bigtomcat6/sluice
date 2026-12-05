package app

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"

	"sluice/internal/catalog"
	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/health"
	"sluice/internal/lifecycle"
	"sluice/internal/routepolicy"
	"sluice/internal/session"
)

func configurationForControl(router *session.Router, runtime *session.Runtime, path string, templates []catalog.Template, refresh func(context.Context), trackers ...*health.Tracker) control.ConfigurationAPI {
	notify := func(ctx context.Context) {
		if refresh != nil {
			refresh(ctx)
		}
	}
	return control.ConfigurationAPI{
		Get: func(ctx context.Context) (control.ConfigDocument, error) {
			// The document and its revision come from one published snapshot.
			// MutationMu keeps a rename from racing this read; DecisionRW is not
			// held across the private file I/O, and a pending/mismatched disk is
			// reported as unavailable instead of being mixed with the old view.
			view, doc, err := router.PublishedConfiguration(ctx)
			if err != nil {
				return control.ConfigDocument{}, configurationError(err)
			}
			policy := routepolicy.Policy{Schedules: []routepolicy.Schedule{}, Groups: []routepolicy.Group{}}
			if compiled := view.Graph().RoutePolicy(); compiled != nil {
				policy = compiled.Policy()
			}
			out := control.ConfigDocument{RouterVersion: doc.Version, Revision: view.Revision(), Models: []control.ConfigModel{}, Links: slices.Clone(doc.Links), Schedules: policy.Schedules, Groups: policy.Groups, Providers: []control.ConfigProvider{}, Presets: []control.ConfigPreset{}, MaxConcurrentRequests: view.Graph().MaxConcurrentRequests(), UpstreamAccountExclusive: view.Graph().UpstreamAccountExclusive(),
				FirstTokenTimeout: doc.FirstTokenTimeout, FailoverPatienceSeconds: doc.FailoverPatienceSeconds, ImageFallback: doc.ImageFallback, Pricing: doc.Pricing}
			if report, _, ok, err := credentials.ReadConversionReport(filepath.Dir(path)); err == nil && ok {
				out.Conversion = &report
			}
			for i := range out.Links {
				out.Links[i].Providers = nil
			}
			modelLevels := make(map[string][]string, len(doc.Models))
			for _, m := range doc.Models {
				levels, known := credentials.RouterThinkingLevels(doc, m.ID)
				modelLevels[m.ID] = levels
				out.Models = append(out.Models, control.ConfigModel{ID: m.ID, Name: m.Name, ContextLimit: m.ContextLimit, OutputLimit: m.OutputLimit, Thinking: m.Thinking, ThinkingLevels: levels, ThinkingKnown: known, Capabilities: m.Capabilities, Price: m.Price})
			}
			for _, p := range doc.Providers {
				auth := publicConfigAuth(p.Auth)
				ttl := 300
				if p.CacheTTLSeconds != nil {
					ttl = *p.CacheTTLSeconds
				}
				models := make([]control.ConfigProviderModel, len(p.Models))
				for i, m := range p.Models {
					models[i] = control.ConfigProviderModel{Model: m.Model, Upstream: m.Upstream, Limits: m.Limits, Spec: m.Spec, ResponsesOnly: m.EffectiveResponsesOnly(), DeclaredCapabilities: m.DeclaredCapabilities}
					if levels := credentials.RouterTargetThinkingLevels(p, m); !slices.Equal(levels, modelLevels[m.Model]) {
						models[i].ThinkingLevels = levels
					}
				}
				out.Providers = append(out.Providers, control.ConfigProvider{ID: p.ID, Name: p.Name, Preset: p.Preset, BaseURL: p.BaseURL, CacheTTLSeconds: ttl, Protocol: p.Protocol, Auth: auth, Models: models, Limits: p.Limits, OpenRouterQuantizations: p.OpenRouterQuantizations, AmdDailyPtsLimit: amdDailyPtsLimit(p.AmdDailyPtsLimit), ThinkingStyle: p.ThinkingStyle, FirstTokenTimeoutExempt: p.FirstTokenTimeoutExempt, UpstreamStream: p.UpstreamStream, Billing: p.Billing, SystemOneUpstreamFormat: p.SystemOneUpstreamFormat, AdditionalProtocols: p.AdditionalProtocols})
			}
			for _, tpl := range templates {
				out.Presets = append(out.Presets, control.ConfigPreset{ID: tpl.ID, Name: tpl.Name, BaseURL: tpl.BaseURL, Verified: tpl.Verified, Models: []control.PresetModel{{ID: catalog.PublicModel, Upstream: tpl.WireModel, ContextLimit: tpl.Limit.Context, OutputLimit: tpl.Limit.Output}}})
			}
			return out, nil
		},
		Put: func(ctx context.Context, in control.ConfigUpdate) (control.ConfigResult, error) {
			result, err := router.PutConfig(ctx, session.ConfigUpdate{RouterVersion: in.RouterVersion, BaseRevision: in.BaseRevision, Models: in.Models, ClearModelPrices: in.ClearModelPrices, Providers: in.Providers, Links: in.Links, Schedules: in.Schedules, Groups: in.Groups, MaxConcurrentRequests: in.MaxConcurrentRequests, UpstreamAccountExclusive: in.UpstreamAccountExclusive, FirstTokenTimeout: in.FirstTokenTimeout, FailoverPatienceSeconds: in.FailoverPatienceSeconds, ImageFallback: in.ImageFallback, Pricing: in.Pricing})
			if err != nil {
				return control.ConfigResult{}, configurationError(err)
			}
			notify(ctx)
			selections := make(map[string]control.ConfigSelectionResult, len(result.Selections))
			for id, row := range result.Selections {
				selection := control.ConfigSelectionResult{Changed: row.Changed}
				if row.Provider != "" {
					selection.Provider, selection.Generation = ptrString(row.Provider), ptrInt64(row.Generation)
				}
				selections[id] = selection
			}
			return control.ConfigResult{Revision: result.Revision, Warnings: result.Warnings, Selections: selections}, nil
		},
		PreviewRouting: routingPreviewForControl(runtime, trackers...),
		SwitchModel: func(ctx context.Context, endpoint, model string) (control.ModelResult, error) {
			result, err := router.SwitchModel(ctx, endpoint, model)
			if err != nil {
				return control.ModelResult{}, configurationError(err)
			}
			notify(ctx)
			out := control.ModelResult{Endpoint: result.Endpoint, PreviousModel: result.PreviousModel, Model: result.Model, Changed: result.Changed}
			if result.Provider != "" {
				out.Provider = ptrString(result.Provider)
				out.Generation = ptrInt64(result.Generation)
			}
			if result.Revision != "" {
				out.Revision = ptrString(result.Revision)
			}
			return out, nil
		},
	}
}

// withMutationLease wraps every state-changing configuration callback so the
// lifecycle mutation lease is acquired before the Router takes MutationMu and
// held through persistence, publication/snapshot refresh and response
// construction. Read-only Get is deliberately untouched.
func withMutationLease(api control.ConfigurationAPI, gate *lifecycle.Gate) control.ConfigurationAPI {
	if gate == nil {
		return api
	}
	if api.Put != nil {
		next := api.Put
		api.Put = func(ctx context.Context, in control.ConfigUpdate) (control.ConfigResult, error) {
			lease, err := gate.Enter(lifecycle.Mutation)
			if err != nil {
				return control.ConfigResult{}, mutationAdmissionError()
			}
			defer lease.End()
			return next(ctx, in)
		}
	}
	if api.SwitchModel != nil {
		next := api.SwitchModel
		api.SwitchModel = func(ctx context.Context, endpoint, model string) (control.ModelResult, error) {
			lease, err := gate.Enter(lifecycle.Mutation)
			if err != nil {
				return control.ModelResult{}, mutationAdmissionError()
			}
			defer lease.End()
			return next(ctx, endpoint, model)
		}
	}
	return api
}

// withSelectionMutationLease applies the same boundary to the pin/unpin
// callbacks before Router.Pin/Unpin reaches MutationMu.
func withSelectionMutationLease(gate *lifecycle.Gate, next control.SelectionPinner) control.SelectionPinner {
	if gate == nil || next == nil {
		return next
	}
	wrap := func(call func() (control.SelectionResult, error)) (control.SelectionResult, error) {
		lease, err := gate.Enter(lifecycle.Mutation)
		if err != nil {
			return control.SelectionResult{}, &control.SelectionError{Status: 503, Code: "store_unavailable", Message: "selection persistence is unavailable"}
		}
		defer lease.End()
		return call()
	}
	return selectionPinnerFuncs{
		pin: func(ctx context.Context, endpoint, provider, revision string) (control.SelectionResult, error) {
			return wrap(func() (control.SelectionResult, error) { return next.Pin(ctx, endpoint, provider, revision) })
		},
		unpin: func(ctx context.Context, endpoint string) (control.SelectionResult, error) {
			return wrap(func() (control.SelectionResult, error) { return next.Unpin(ctx, endpoint) })
		},
	}
}

func mutationAdmissionError() *control.ConfigError {
	return &control.ConfigError{Status: 503, Code: session.CodeConfigMutationUnavailable, Message: "configuration is unavailable"}
}

// amdDailyPtsLimit projects the optional private AMD display cap onto the
// control response: zero means no saved cap, so the field is omitted.
func amdDailyPtsLimit(value *int) int {
	if value == nil {
		return 0
	}
	return *value
}

func publicConfigAuth(in credentials.RouterAuth) control.ConfigAuth {
	out := control.ConfigAuth{Type: in.Type, Ref: in.Ref, Env: in.Env}
	if in.Type == credentials.AuthTypeAPI {
		out.HasKey = in.Key != ""
		// Apply the account mask policy: short keys disclose no suffix.
		if len(in.Key) >= 12 {
			out.KeyHint = strings.Clone(in.Key[len(in.Key)-4:])
		}
	}
	return out
}

func configurationError(err error) *control.ConfigError {
	var field *credentials.RouterValidationError
	if errors.As(err, &field) {
		return &control.ConfigError{Status: 400, Code: "config_invalid", Message: "configuration is invalid", Path: field.Path, Reason: field.Reason}
	}
	if e, ok := err.(*session.Error); ok && e != nil {
		switch e.Code {
		case session.CodeConfigConflict:
			return &control.ConfigError{Status: 409, Code: e.Code, Message: "configuration revision has changed"}
		case session.CodeConfigUpgradeRequired:
			return &control.ConfigError{Status: 409, Code: e.Code, Message: "configuration requires the version 6 shape"}
		case session.CodeRouteUnstable:
			return &control.ConfigError{Status: 503, Code: e.Code, Message: "route selection is unavailable"}
		case session.CodeConfigInvalid:
			return &control.ConfigError{Status: 400, Code: e.Code, Message: "configuration is invalid", Path: "request", Reason: "candidate configuration is invalid"}
		case session.CodeModelNotInLink:
			return &control.ConfigError{Status: 400, Code: e.Code, Message: "model is not in the link model list", Path: "model", Reason: "model is not in the link model list"}
		case "endpoint_not_found":
			return &control.ConfigError{Status: 404, Code: e.Code, Message: "endpoint is not configured"}
		case session.CodeConfigMutationUnavailable, "store_unavailable":
			return &control.ConfigError{Status: 503, Code: e.Code, Message: "configuration is unavailable"}
		}
	}
	return &control.ConfigError{Status: 500, Code: "internal_error", Message: "control operation failed"}
}
