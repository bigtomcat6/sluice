package app

import (
	"context"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/quota"
)

// TestMistralCoordinatorKeepsFreezeReadUnsupported proves the shared coordinator
// used by the account freeze keeps Mistral on the preexisting unsupported path:
// the scheduled read resolves no credential and starts no vendor query, while an
// ordinary control read still recognizes the vendor and resolves its credential.
func TestMistralCoordinatorKeepsFreezeReadUnsupported(t *testing.T) {
	coordinator := newQuotaCoordinator(nil, quota.New(), nil, nil)
	p := configured.ProviderSpec{
		ID:         "mistral",
		BaseURL:    "https://api.mistral.ai/v1",
		Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "UNSET_MISTRAL_QUOTA_TEST_KEY"},
	}
	frozen := coordinator.Query(quota.WithAwaitResult(context.Background()), p, "r1", true)
	if frozen.Status != "unsupported" || frozen.Vendor != "" || frozen.Plan != nil || len(frozen.Windows) != 0 || len(frozen.Balances) != 0 || frozen.UpdatedAt != nil {
		t.Fatalf("freeze read = %+v", frozen)
	}
	control := coordinator.Query(context.Background(), p, "r1", false)
	if control.Vendor != "mistral" || control.Status != "auth_required" || control.ErrorCode != "credential_unavailable" || len(control.Windows) != 0 || len(control.Balances) != 0 {
		t.Fatalf("control read = %+v", control)
	}
}
