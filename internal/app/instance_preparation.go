package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sluice/internal/configured"
	"sluice/internal/gateway"
	"sluice/internal/privacy"
	"sluice/internal/protocol"
	"sluice/internal/requestbudget"
	"sluice/internal/session"
	"sluice/internal/upstream"
	"time"
	"unicode/utf8"
)

var errCandidateMismatch = gateway.OutputBudgetExceeded()

func (d *Dispatcher) prepareInstanceCandidate(ctx context.Context, sel *session.RequestSelection, route configured.Route, body json.RawMessage, stream bool, key string) (prepared upstream.PreparedRequest, restorer *privacy.Restorer, elapsed time.Duration, returned error) {
	defer func() {
		if errors.Is(returned, errCandidateMismatch) {
			if state, _ := ctx.Value(privacyDispatchKey{}).(*privacyDispatch); state != nil && state.prepared != nil {
				state.prepared.Close()
				state.prepared = nil
				d.observePrivacy("close")
			}
		}
	}()
	fail := func() error { return &Error{Code: "internal_error", Status: http.StatusInternalServerError} }
	prepared, err := d.prepareBody(ctx, route, body, stream, key, sel.SessionHMAC)
	if err != nil {
		if status, code, message, ok := budgetRefusal(err); ok {
			return prepared, nil, 0, &Error{Code: code, Status: status, Message: message}
		}
		return prepared, nil, 0, fail()
	}
	id, ok := configured.ProtocolForAPI(route.API)
	if !ok {
		return prepared, nil, 0, fail()
	}
	selection := *sel
	selection.Route = route
	var started time.Time
	if d.privacyService != nil {
		started = time.Now()
	}
	prepared.Body, restorer, err = d.preparePrivacy(ctx, &selection, prepared.URL, id, prepared.Body, prepared.VibeAttribution)
	if !started.IsZero() {
		elapsed = time.Since(started)
	}
	if err != nil {
		// This candidate never obtained an attempt row or a transport send. The
		// caller records the request-level refusal after Begin returns, because
		// this preparation runs while the session's attempt lock is held. The
		// cause is retained only in memory so the fixed privacy branch survives
		// the wrapper; never capture from inside this callback.
		code := privacy.CodeConfigurationUnavailable
		var pe *privacy.Error
		if errors.As(err, &pe) {
			code = pe.Code
		}
		return prepared, nil, elapsed, &Error{Code: code, Status: privacy.StatusCode(err), cause: err}
	}
	if !utf8.Valid(prepared.Body) || !json.Valid(prepared.Body) {
		return prepared, nil, elapsed, fail()
	}
	limit := requestbudget.LimitsFrom(ctx).HardCapLimit()
	cache := protocol.RequestAuditCacheFrom(ctx)
	if err := gateway.AuditInstanceBodyWithinCache(cache, id, prepared.Body, limit); err != nil {
		return prepared, nil, elapsed, err
	}
	if err := gateway.CheckRouteBodyCapabilitiesWithinCache(cache, route, prepared.Body, limit); err != nil {
		return prepared, nil, elapsed, err
	}
	if prepared.ExpectedStream != stream || upstream.ValidateNativeBodyWithin(id, prepared.Body, stream, limit) != nil {
		return prepared, nil, elapsed, fail()
	}
	budget, ok := sel.RequestBudget()
	if !ok {
		return prepared, nil, elapsed, fail()
	}
	fit, err := gateway.CheckCandidateBodyWithinCache(cache, prepared.Body, route, budget, limit)
	if err != nil {
		return prepared, nil, elapsed, err
	}
	if fit.HardMismatch() != "" {
		return prepared, nil, elapsed, errCandidateMismatch
	}
	return prepared, restorer, elapsed, nil
}
