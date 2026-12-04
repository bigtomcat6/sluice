package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"sluice/internal/gateway"
	"sluice/internal/privacy"
	"sluice/internal/privacy/journal"
	"sluice/internal/protocol"
	"sluice/internal/session"
)

// attachPrivacy is startup-only: an unavailable service is still mandatory.
func (d *Dispatcher) attachPrivacy(s *privacy.Service, j *journal.Journal) error {
	if d == nil || s == nil || j == nil || d.privacyService != nil || d.privacyJournal != nil {
		return &privacy.Error{Code: privacy.CodeInvalidAssembly}
	}
	d.privacyService, d.privacyJournal = s, j
	return nil
}

type privacyPolicyKey struct{}
type privacyDispatchKey struct{}
type privacyDispatch struct {
	ticket   *journal.Ticket
	prepared *privacy.Prepared
	outcome  journal.Outcome
	abort    bool
}

// Only observes actual writes; restoration remains inside Relay's commit gate.
type privacyStatusWriter struct {
	http.ResponseWriter
	status int
}

func (w *privacyStatusWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
		w.ResponseWriter.WriteHeader(status)
	}
}
func (w *privacyStatusWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(p)
}
func (w *privacyStatusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *privacyStatusWriter) Flush()                      { _ = w.FlushError() }
func (w *privacyStatusWriter) FlushError() error {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	return http.NewResponseController(w.ResponseWriter).Flush()
}

func (d *Dispatcher) beginPrivacy(ctx context.Context, w http.ResponseWriter, sel *session.RequestSelection) (context.Context, http.ResponseWriter, func(error) error) {
	// Every audit in this request compares the exact bytes it is handed against
	// this memo, so a masked or failover-rewritten body is never replaced by an
	// earlier body's verdict. It is attached even when no privacy service exists.
	if protocol.RequestAuditCacheFrom(ctx) == nil {
		ctx = protocol.WithRequestAuditCache(ctx, protocol.NewRequestAuditCache())
	}
	if d.privacyService == nil {
		return ctx, w, func(err error) error { return err }
	}
	p, ok := ctx.Value(privacyPolicyKey{}).(privacy.Policy)
	if !ok {
		p = d.privacyService.Freeze()
	}
	meta := privacyMeta(sel, "")
	state := &privacyDispatch{ticket: d.privacyJournal.Begin(meta, p)}
	observed := &privacyStatusWriter{ResponseWriter: w}
	ctx = context.WithValue(ctx, privacyDispatchKey{}, state)
	ctx = context.WithValue(ctx, privacyPolicyKey{}, p)
	return ctx, observed, func(err error) error {
		state.outcome.FinishedAt = d.now().UTC()
		if observed.status != 0 {
			status := observed.status
			state.outcome.DownstreamStatus = &status
		}
		state.ticket.Finish(state.outcome)
		d.observePrivacy("finish")
		if state.prepared != nil {
			state.prepared.Close()
			d.observePrivacy("close")
		}
		if state.abort {
			var appErr *Error
			if !errors.As(err, &appErr) {
				appErr = &Error{Code: state.outcome.ErrorCode, Status: observed.status, RequestID: sel.RequestID}
				err = appErr
			}
			appErr.abortStream = true
		}
		return err
	}
}

func privacyMeta(sel *session.RequestSelection, url string) privacy.RequestMeta {
	return privacy.RequestMeta{RequestID: sel.RequestID, SessionHMAC: sel.SessionHMAC, LinkID: sel.Route.EndpointID, ProviderID: sel.Route.ProviderID, PublicModel: sel.Route.ModelID, BaseURL: url, Agent: "unknown", StartedAt: sel.StartedAt}
}

func (d *Dispatcher) preparePrivacy(ctx context.Context, sel *session.RequestSelection, url string, id protocol.ID, body json.RawMessage, vibeAttribution bool) (json.RawMessage, *privacy.Restorer, error) {
	state, _ := ctx.Value(privacyDispatchKey{}).(*privacyDispatch)
	if state == nil {
		return body, nil, nil
	}
	p, _ := ctx.Value(privacyPolicyKey{}).(privacy.Policy)
	meta := privacyMeta(sel, url)
	meta.VibeAttribution = vibeAttribution
	if d.privacyMetaObserve != nil {
		d.privacyMetaObserve(meta)
	}
	if state.prepared != nil {
		// A failover candidate reaches here only after the prior attempt's
		// response and durable attempt outcome have settled.
		state.prepared.Close()
		state.prepared = nil
		d.observePrivacy("close")
	}
	state.outcome.Restored = nil
	prep, err := d.privacyService.PrepareProtocol(ctx, p, meta, id, body)
	state.prepared = prep
	if prep != nil {
		state.ticket.PreparedAttempt(meta, prep)
		d.observePrivacy("prepared")
	}
	if err != nil {
		return nil, nil, err
	}
	if prep == nil {
		return nil, nil, &privacy.Error{Code: privacy.CodeInvalidAssembly}
	}
	return prep.Body(), prep.Restorer(), nil
}

func (d *Dispatcher) observePrivacy(event string) {
	if d.privacyObserve != nil {
		d.privacyObserve(event)
	}
}

func observePrivacyResult(ctx context.Context, result gateway.RelayResult) {
	if state, _ := ctx.Value(privacyDispatchKey{}).(*privacyDispatch); state != nil {
		state.outcome.ErrorCode = result.ErrorCode
		state.outcome.Restored = result.PrivacyRestored
	}
}
