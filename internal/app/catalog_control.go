package app

import (
	"context"
	"errors"
	"sluice/internal/catalog"
	"sluice/internal/configured"
	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/modelcatalog"
	"sluice/internal/protocol"
	"sluice/internal/session"
	"time"
)

var errPreviewCredentialInvalid = errors.New("preview credential invalid")

func catalogFailure(err error) error {
	var detail string
	var de *modelcatalog.DetailError
	if errors.As(err, &de) {
		detail = de.Detail
	}
	switch {
	case errors.Is(err, modelcatalog.ErrSelection):
		return historyFailure(400, "invalid_request")
	case errors.Is(err, modelcatalog.ErrThrottled):
		return historyFailure(429, "catalog_throttled")
	case errors.Is(err, modelcatalog.ErrCursor):
		return historyFailure(409, "catalog_cursor_expired")
	case errors.Is(err, modelcatalog.ErrInvalid):
		return historyFailureDetail(502, "catalog_invalid_response", detail)
	default:
		return historyFailureDetail(503, "catalog_unavailable", detail)
	}
}
func catalogForControl(runtime *session.Runtime, service *modelcatalog.Service, resolve func(context.Context, credentials.Ref) (string, error), templates []catalog.Template, openCodeAuthPath string) control.ModelCatalogAPI {
	if openCodeAuthPath == "" {
		openCodeAuthPath = opencodeAuthPath()
	}
	presets := make(map[string]catalog.Template, len(templates))
	for _, template := range templates {
		presets[template.ID] = template
	}
	capture := func(id string) (*configured.View, configured.ProviderSpec, error) {
		runtime.DecisionRW.RLock()
		defer runtime.DecisionRW.RUnlock()
		v := runtime.Load()
		if v == nil || v.Graph() == nil {
			return nil, configured.ProviderSpec{}, historyFailure(503, "catalog_unavailable")
		}
		p, ok := v.Graph().Provider(id)
		if !ok {
			return nil, p, historyFailure(404, "provider_not_found")
		}
		// Discovery is audited only for the Chat targets. Every other protocol is
		// refused here, before any credential resolution or upstream probe.
		if id, supported := configured.ProtocolForAPI(p.API); !supported || id != protocol.OpenAIChat {
			return nil, p, historyFailure(404, "catalog_unsupported")
		}
		return v, p, nil
	}
	valid := func(v *configured.View) bool {
		runtime.DecisionRW.RLock()
		defer runtime.DecisionRW.RUnlock()
		return runtime.Load() == v
	}
	return control.ModelCatalogAPI{
		List: func(ctx context.Context, id string, q modelcatalog.PageQuery) (control.ModelCatalogPage, error) {
			v, p, e := capture(id)
			if e != nil {
				return control.ModelCatalogPage{}, e
			}
			if ctx.Err() != nil {
				return control.ModelCatalogPage{}, historyFailure(503, "catalog_unavailable")
			}
			page, e := service.ReadCatalog(modelcatalog.ReadInput{Identity: v.Revision() + ":" + id, BaseURL: p.BaseURL, Query: q})
			if !valid(v) {
				return control.ModelCatalogPage{}, historyFailure(409, "config_changed")
			}
			if e != nil {
				return control.ModelCatalogPage{}, catalogFailure(e)
			}
			return control.ModelCatalogPage{
				Provider: id, ConfigRevision: v.Revision(), Status: page.Status, UpdatedAt: page.UpdatedAt,
				Items: page.Items, NextCursor: page.NextCursor, Total: page.Total, Truncated: page.Truncated,
				ListSource: page.ListSource, ReferenceProvider: page.ReferenceProvider,
				ReferenceUpdatedAt: page.ReferenceUpdatedAt, ReferenceVersion: page.ReferenceVersion,
				ReferenceProviders: page.ReferenceProviders,
			}, nil
		},
		RefreshProvider: func(ctx context.Context, id string) (control.ModelCatalogReceipt, error) {
			v, p, e := capture(id)
			if e != nil {
				return control.ModelCatalogReceipt{}, e
			}
			key, e := resolve(ctx, p.Credential)
			if e != nil {
				if !valid(v) {
					return control.ModelCatalogReceipt{}, historyFailure(409, "config_changed")
				}
				return control.ModelCatalogReceipt{}, historyFailure(503, "credential_unavailable")
			}
			if !valid(v) {
				return control.ModelCatalogReceipt{}, historyFailure(409, "config_changed")
			}
			receipt, e := service.RefreshProvider(ctx, modelcatalog.ProviderInput{Identity: v.Revision() + ":" + id, BaseURL: p.BaseURL, Credential: key, OfficialProvider: p.TemplateID})
			if !valid(v) {
				return control.ModelCatalogReceipt{}, historyFailure(409, "config_changed")
			}
			if e != nil {
				return control.ModelCatalogReceipt{}, catalogFailure(e)
			}
			return control.ModelCatalogReceipt{Provider: id, ConfigRevision: v.Revision(), Status: receipt.Status, UpdatedAt: receipt.UpdatedAt, Total: receipt.Total}, nil
		},
		RefreshMetadata: func(ctx context.Context) (modelcatalog.MetadataReceipt, error) {
			r, e := service.RefreshMetadata(ctx)
			if e != nil {
				return modelcatalog.MetadataReceipt{}, catalogFailure(e)
			}
			return r, nil
		},
		Preview: func(ctx context.Context, in control.ModelPreviewRequest) (control.ModelPreviewReceipt, error) {
			base, preset, official, e := previewTarget(presets, in)
			if e != nil {
				return control.ModelPreviewReceipt{}, e
			}
			key, e := previewResolveCredential(ctx, resolve, openCodeAuthPath, in.Credential)
			if e != nil {
				if errors.Is(e, errPreviewCredentialInvalid) {
					return control.ModelPreviewReceipt{}, historyFailure(400, "invalid_request")
				}
				return control.ModelPreviewReceipt{}, historyFailure(503, "credential_unavailable")
			}
			receipt, e := service.PreviewProvider(ctx, modelcatalog.PreviewInput{
				BaseURL:          base,
				Credential:       key,
				Protocol:         in.Protocol,
				Preset:           preset,
				OfficialProvider: official,
			})
			if e != nil {
				return control.ModelPreviewReceipt{}, catalogFailure(e)
			}
			return receipt, nil
		},
		// Describe resolves batch model limits from the local models.dev
		// snapshot only: no credential, no upstream request, and at most a
		// safely bounded wait for the first background download.
		Describe: func(ctx context.Context, in control.ModelDescribeRequest) (control.ModelDescribeResponse, error) {
			budget := describeFirstWait
			if deadline, ok := ctx.Deadline(); ok {
				if remaining := time.Until(deadline); remaining < budget {
					budget = remaining
				}
			}
			if budget < 0 {
				budget = 0
			}
			results, e := service.Describe(ctx, in.BaseURL, in.IDs, budget)
			if e != nil {
				return control.ModelDescribeResponse{}, catalogFailure(e)
			}
			items := make([]control.ModelDescribeItem, len(results))
			for i, r := range results {
				var match *string
				if r.Match != "" {
					value := r.Match
					match = &value
				}
				items[i] = control.ModelDescribeItem{
					ID:              r.ID,
					ContextLimit:    r.ContextLimit,
					OutputLimit:     r.OutputLimit,
					Match:           match,
					OutputDefaulted: r.OutputDefaulted,
				}
			}
			return control.ModelDescribeResponse{Items: items}, nil
		},
	}
}

// describeFirstWait bounds how long describe waits for the one-time startup
// models.dev download when no cache was ever loaded.
const describeFirstWait = 10 * time.Second

// previewTarget applies the same preset/protocol pairing as saved
// configuration validation and canonicalizes a custom model base. It resolves
// no credential and returns fixed errors only.
func previewTarget(presets map[string]catalog.Template, in control.ModelPreviewRequest) (base, preset, official string, err error) {
	id, e := protocol.Parse(in.Protocol)
	if e != nil {
		return "", "", "", historyFailure(400, "invalid_request")
	}
	if id == protocol.SystemOne {
		return "", "", "", historyFailure(400, "unsupported_protocol")
	}
	if in.Preset != nil {
		if id != protocol.OpenAIChat || in.BaseURL != "" {
			return "", "", "", historyFailure(400, "invalid_request")
		}
		template, ok := presets[*in.Preset]
		if !ok {
			return "", "", "", historyFailure(400, "invalid_request")
		}
		canonical, e := configured.CanonicalModelBaseURL(template.BaseURL)
		if e != nil {
			return "", "", "", historyFailure(400, "invalid_request")
		}
		return canonical, template.ID, template.ID, nil
	}
	if in.BaseURL == "" {
		return "", "", "", historyFailure(400, "invalid_request")
	}
	canonical, e := configured.CanonicalModelBaseURL(in.BaseURL)
	if e != nil {
		return "", "", "", historyFailure(400, "invalid_request")
	}
	return canonical, "", "", nil
}

// previewResolveCredential accepts only the closed unsaved union. Inline api
// keys are validated at the same boundary as saved accounts; OpenCode and env
// references use the existing resolver and configured auth-file path.
func previewResolveCredential(ctx context.Context, resolve func(context.Context, credentials.Ref) (string, error), authPath string, in control.ModelPreviewCredential) (string, error) {
	switch in.Type {
	case credentials.AuthTypeAPI:
		if !credentials.ValidAccountKey(in.Key) {
			return "", errPreviewCredentialInvalid
		}
		return in.Key, nil
	case credentials.AuthTypeOpenCode:
		ref, e := credentials.ParseReference("{opencode:"+in.Ref+"}", authPath)
		if e != nil {
			return "", errPreviewCredentialInvalid
		}
		key, e := resolve(ctx, ref)
		if e != nil {
			return "", e
		}
		return key, nil
	case credentials.AuthTypeEnv:
		ref, e := credentials.ParseReference("{env:"+in.Env+"}", "")
		if e != nil {
			return "", errPreviewCredentialInvalid
		}
		key, e := resolve(ctx, ref)
		if e != nil {
			return "", e
		}
		return key, nil
	default:
		return "", errPreviewCredentialInvalid
	}
}
