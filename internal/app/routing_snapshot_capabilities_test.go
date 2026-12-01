package app

import (
	"testing"

	"sluice/internal/control"
)

func TestClearProviderCapabilitiesKeepsEffectiveFlagsOnly(t *testing.T) {
	upstream, modalities := true, []string{"text", "image"}
	refreshed := "2026-11-24T10:00:00Z"
	s := control.Snapshot{Providers: []control.ProviderConfig{{Models: []control.ModelConfig{{
		Capabilities: &control.ModelCapabilities{
			Tools: true, Images: true, Reasoning: false,
			ImageUpstream: &upstream, InputModalities: &modalities,
			RefreshedAt: &refreshed, RefreshError: "HTTP 401",
		},
	}}}}}
	clearProviderCapabilityEvidence(&s)
	c := s.Providers[0].Models[0].Capabilities
	if c == nil || !c.Tools || !c.Images || c.Reasoning {
		t.Fatalf("effective flags = %+v", c)
	}
	if c.ImageUpstream != nil || c.InputModalities != nil || c.OutputModalities != nil || c.RefreshedAt != nil || c.FailedAt != nil || c.RefreshError != "" {
		t.Fatalf("optional evidence was not omitted: %+v", c)
	}
}
