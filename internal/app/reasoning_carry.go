package app

import (
	"context"
	"net/http"

	"sluice/internal/gateway"
	"sluice/internal/session"
)

type reasoningCarryKey struct{}

func (d *Dispatcher) admitReasoningCarry(ctx context.Context, request *gateway.ValidatedRequest, endpoint string, header http.Header, frozenHash string) (context.Context, error) {
	err := gateway.AdmitReasoningCarry(request, d.reasoningCarry, endpoint, func(issuing string) (string, error) {
		chain, err := session.IdentifyEndpoint(header, issuing, d.secret)
		if err == nil && frozenHash != "" && issuing == endpoint && chain != frozenHash {
			return "", &gateway.Error{Code: gateway.CodeCarryState, Detail: "inbound session does not match the frozen turn session"}
		}
		return chain, err
	})
	if err != nil || request.Carry == nil {
		return ctx, err
	}
	if facts, _ := ctx.Value(requestLogKey{}).(*requestFacts); facts != nil && request.Carry.ExplicitChainChange() {
		facts.reasoningCarry = "explicit_chain_change"
	}
	return context.WithValue(ctx, reasoningCarryKey{}, request.Carry), nil
}
