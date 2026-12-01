package session

import (
	"context"
	"crypto/sha256"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/credentials"
)

// TestQuotaSequenceForHashesResolvedCredential proves attempt evidence uses the
// already-resolved credential value and never retains it. A rotated key or
// retargeted account cannot match the previous scope.
func TestQuotaSequenceForHashesResolvedCredential(t *testing.T) {
	ref := credentials.Ref{Kind: credentials.KindEnv, Env: "QUOTA_ATTEMPT_KEY"}
	route := configured.Route{ProviderID: "account", BaseURL: "https://api.commandcode.ai/provider/v1", Credential: ref}
	var routeArg configured.Route
	var orderArg uint64
	var digestArg [32]byte
	r := &Router{quotaSequence: func(_ context.Context, route configured.Route, digest [32]byte, order uint64) int64 {
		routeArg, digestArg, orderArg = route, digest, order
		return 9
	}}
	ctx := context.Background()
	if got := r.quotaSequenceFor(ctx, route, "synthetic-key", 8); got != 9 {
		t.Fatalf("sequence = %d", got)
	}
	if routeArg.ProviderID != route.ProviderID || routeArg.BaseURL != route.BaseURL || routeArg.Credential != ref || digestArg != sha256.Sum256([]byte("synthetic-key")) || orderArg != 8 {
		t.Fatal("attempt evidence did not receive the resolved account and resolution order")
	}
	if got := r.quotaSequenceFor(ctx, route, "", 8); got != 0 {
		t.Fatalf("empty credential sequence = %d", got)
	}
	var nilRouter *Router
	if got := nilRouter.quotaSequenceFor(ctx, route, "synthetic-key", 8); got != 0 {
		t.Fatalf("nil router sequence = %d", got)
	}
}
