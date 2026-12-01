package app

import (
	"sluice/internal/configured"
	"sluice/internal/control"
	"sluice/internal/imagecapability"
)

// providerModelCapabilities projects the actually effective capability plus the
// verified startup-refreshed upstream row for one provider model. A nil store
// is an older/focused composition and omits the additive field. The projection
// never resolves a credential; it reads only an already verified overlay. Every
// upstream-provided value is a finite enum or a boolean, so no provider string
// reaches the WebView.
func providerModelCapabilities(provider configured.ProviderSpec, model configured.ModelSpec, store *imagecapability.Store) *control.ModelCapabilities {
	if store == nil {
		return nil
	}
	return providerModelCapabilitiesFor(imagecapability.IdentityFor(provider), model, store)
}

// providerModelCapabilitiesFor is the per-provider variant used by a snapshot
// projection that already derived the provider identity once; deriving it per
// model would re-hash the whole configured model list for every row.
func providerModelCapabilitiesFor(identity imagecapability.Identity, model configured.ModelSpec, store *imagecapability.Store) *control.ModelCapabilities {
	if store == nil {
		return nil
	}
	effective := model.EffectiveSpec()
	evidence, refreshedAt, failedAt, failure, _ := store.Model(identity, model.WireModel)
	return &control.ModelCapabilities{
		Tools:            effective.Tools,
		Images:           model.ImageSetting.ResolveWithFallback(evidence.Image, false),
		Reasoning:        effective.Reasoning,
		ImageUpstream:    evidence.Image,
		InputModalities:  modalityStrings(evidence.InputModalities),
		OutputModalities: modalityStrings(evidence.OutputModalities),
		RefreshedAt:      timePointer(refreshedAt),
		FailedAt:         timePointer(failedAt),
		RefreshError:     failure,
	}
}

// modalityStrings widens the finite stored vocabulary for the control wire. The
// values still come only from the closed enum.
func modalityStrings(values *[]imagecapability.Modality) *[]string {
	if values == nil {
		return nil
	}
	out := make([]string, len(*values))
	for i, value := range *values {
		out[i] = string(value)
	}
	return &out
}

func timePointer(value string) *string {
	if value == "" {
		return nil
	}
	valueCopy := value
	return &valueCopy
}
