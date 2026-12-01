package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/managedselection"
	"sluice/internal/privacy/journal"
)

// managedPrivacyBody keeps one synthetic custom-word hit in the ordinary
// Responses shape, so a prepared-but-unsent request would have had a body
// detail if the final managed authority check were mistaken for a send.
var managedPrivacyBody = json.RawMessage(`{"model":"deepseek","input":[
 {"type":"message","role":"user","content":[{"type":"input_text","text":"synthetic-prompt"}]}
],"stream":false}`)

func managedDispatchRCResult(d *Dispatcher, authority *managedselection.Authority, frozen managedselection.Frozen, rc configured.RequestContext, body json.RawMessage) (*httptest.ResponseRecorder, error) {
	recorder := httptest.NewRecorder()
	err := d.DispatchManaged(context.Background(), recorder, rc,
		http.Header{"X-Session-Id": {"managed-session"}}, body, frozen, authority)
	return recorder, err
}

// TestManagedResponsesRevokeBeforeSendRecordsUnsentPrivacyFact reproduces the
// final managed authority guard after the receipt was consumed but before the
// real RoundTrip. The request must leave a privacy fact, never a dispatch fact.
func TestManagedResponsesRevokeBeforeSendRecordsUnsentPrivacyFact(t *testing.T) {
	var calls int
	d, st, q, runtime := managedResponsesHarness(t, seams{
		resolveCredential: func(_ context.Context, ref credentials.Ref) (string, error) { return "KEY-" + ref.Env, nil },
		roundTrip: hotRoundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++
			return hotResponse(200, managedResponsesOK), nil
		}),
	})
	_, j := privacyFixture(t, d, true, "")
	authority, pair, _ := managedTestSetup(t, d, runtime)
	_, permit := managedClaimAndPermit(t, d, authority, pair, "root-responses-privacy-revoke")
	frozen := managedConsume(t, authority, permit.Receipt)
	if err := authority.Revoke(pair.Scope.ScopeID); err != nil {
		t.Fatal(err)
	}
	recorder, dispatchErr := managedDispatchRCResult(d, authority, frozen, managedResponsesRC, managedPrivacyBody)
	if dispatchErr == nil {
		t.Fatal("revoked managed Responses was admitted")
	}
	if recorder.Code != http.StatusGone && recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("revoked managed Responses = %d %s", recorder.Code, recorder.Body.String())
	}
	if calls != 0 {
		t.Fatalf("a revoked managed Responses binding sent %d times", calls)
	}
	hotShutdown(t, q, false)
	const requestID = "00000000000000000000000000000001"
	record, err := j.Get(context.Background(), requestID)
	if err != nil {
		t.Fatalf("privacy fact record: %v", err)
	}
	if record.DispatchAttempted || record.UpstreamStatus != nil || record.PayloadAvailable {
		t.Fatalf("unsent request was recorded as sent: %+v", record)
	}
	if record.Counts.Masked == 0 {
		t.Fatalf("the prepared body left no privacy accounting fact: %+v", record)
	}
	if _, err := j.Payload(context.Background(), requestID); !errors.Is(err, journal.ErrNotFound) {
		t.Fatalf("an unsent body is viewable: %v", err)
	}
	row := hotRecord(t, st, 1)
	if row.AttemptCount != 1 || row.DispatchAtMS != nil {
		t.Fatalf("unsent request got dispatch timing: %+v", row)
	}
	if row.DispatchStarted != nil && *row.DispatchStarted {
		t.Fatalf("unsent request got dispatch evidence: %+v", row)
	}
	attempts, err := st.ReadAttempts(context.Background(), requestID)
	if err != nil || len(attempts) != 1 {
		t.Fatalf("attempts = %v err=%v", attempts, err)
	}
	if attempts[0].DispatchStarted == nil || *attempts[0].DispatchStarted || attempts[0].UpstreamStatus != nil {
		t.Fatalf("unsent attempt = %+v", attempts[0])
	}
	view := runtime.Load()
	provider, ok := view.Graph().Provider(frozen.Target.Provider)
	route, routeErr := view.Graph().RouteModel(frozen.Target.Endpoint, frozen.Target.Provider, frozen.Target.Model)
	if !ok || routeErr != nil {
		t.Fatalf("health target = %v %v", ok, routeErr)
	}
	healthID := d.health.Identity(providerHealthConfig(provider), provider.ID, route.ModelID, frozen.Credential)
	if state := d.health.State(healthID); state.Requests != 0 || state.Errors != 0 {
		t.Fatalf("unsent request scored health: %+v", state)
	}
	for _, scope := range d.runtime.Capacity().Snapshot(0).Scopes {
		if scope.InFlight != 0 || scope.Waiting != 0 {
			t.Fatalf("unsent request leaked capacity: %+v", scope)
		}
		for _, rate := range scope.Rates {
			if rate.UsedUnknown || rate.Used != 0 {
				t.Fatalf("unsent request leaked a rate reservation: %+v", rate)
			}
		}
	}
}

// TestManagedResponsesPrivacySendFacts covers both terminal shapes that have
// passed the managed guard: a real response and a transport failure. Both are
// attempted sends even when the transport produced zero bytes.
func TestManagedResponsesPrivacySendFacts(t *testing.T) {
	for _, tc := range []struct {
		name       string
		roundTrip  func(*http.Request) (*http.Response, error)
		wantStatus int
	}{
		{
			name:       "success",
			roundTrip:  func(*http.Request) (*http.Response, error) { return hotResponse(200, managedResponsesOK), nil },
			wantStatus: http.StatusOK,
		},
		{
			name:       "transport_failure",
			roundTrip:  func(*http.Request) (*http.Response, error) { return nil, errors.New("synthetic_transport") },
			wantStatus: http.StatusBadGateway,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			d, st, q, runtime := managedResponsesHarness(t, seams{
				resolveCredential: func(_ context.Context, ref credentials.Ref) (string, error) { return "KEY-" + ref.Env, nil },
				roundTrip: hotRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					calls++
					return tc.roundTrip(r)
				}),
			})
			_, j := privacyFixture(t, d, true, "")
			authority, pair, _ := managedTestSetup(t, d, runtime)
			_, permit := managedClaimAndPermit(t, d, authority, pair, "root-responses-privacy-"+tc.name)
			frozen := managedConsume(t, authority, permit.Receipt)
			recorder, dispatchErr := managedDispatchRCResult(d, authority, frozen, managedResponsesRC, managedPrivacyBody)
			if recorder.Code != tc.wantStatus {
				t.Fatalf("managed Responses = %d %s err=%v", recorder.Code, recorder.Body.String(), dispatchErr)
			}
			if calls != 1 {
				t.Fatalf("managed Responses sends = %d err=%v body=%s", calls, dispatchErr, recorder.Body.String())
			}
			hotShutdown(t, q, false)
			const requestID = "00000000000000000000000000000001"
			record, err := j.Get(context.Background(), requestID)
			if err != nil || !record.DispatchAttempted || !record.PayloadAvailable {
				t.Fatalf("sent request lost its dispatch fact: %+v err=%v", record, err)
			}
			payload, err := j.Payload(context.Background(), requestID)
			if err != nil || payload.Body == "" || strings.Contains(payload.Body, "synthetic-prompt") {
				t.Fatalf("sent request lost its masked body: %+v err=%v", payload, err)
			}
			attempts, err := st.ReadAttempts(context.Background(), requestID)
			if err != nil || len(attempts) != 1 || attempts[0].DispatchStarted == nil || !*attempts[0].DispatchStarted {
				t.Fatalf("sent attempt = %+v err=%v", attempts, err)
			}
			row := hotRecord(t, st, 1)
			if row.DispatchAtMS == nil {
				t.Fatalf("sent request lost its dispatch timing: %+v", row)
			}
			view := runtime.Load()
			provider, ok := view.Graph().Provider(frozen.Target.Provider)
			route, routeErr := view.Graph().RouteModel(frozen.Target.Endpoint, frozen.Target.Provider, frozen.Target.Model)
			if !ok || routeErr != nil {
				t.Fatalf("health target = %v %v", ok, routeErr)
			}
			healthID := d.health.Identity(providerHealthConfig(provider), provider.ID, route.ModelID, frozen.Credential)
			if state := d.health.State(healthID); state.Requests != 1 {
				t.Fatalf("sent request health = %+v", state)
			}
		})
	}
}

// TestOrdinaryPrivacySendFacts keeps the ordinary nil-preSend path on the same
// boundary: success and transport failure remain attempted and viewable.
func TestOrdinaryPrivacySendFacts(t *testing.T) {
	for _, tc := range []struct {
		name      string
		roundTrip func(*http.Request) (*http.Response, error)
	}{
		{
			name:      "success",
			roundTrip: func(*http.Request) (*http.Response, error) { return hotResponse(200, hotOK), nil },
		},
		{
			name:      "transport_failure",
			roundTrip: func(*http.Request) (*http.Response, error) { return nil, errors.New("synthetic_transport") },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			d, st, q, _ := hotHarness(t, seams{
				roundTrip: hotRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					calls++
					return tc.roundTrip(r)
				}),
			})
			_, j := privacyFixture(t, d, true, "")
			_ = hotDispatch(d, httptest.NewRecorder(), hotBody)
			if calls != 1 {
				t.Fatalf("ordinary sends = %d", calls)
			}
			hotShutdown(t, q, false)
			const requestID = "00000000000000000000000000000001"
			record, err := j.Get(context.Background(), requestID)
			if err != nil || !record.DispatchAttempted || !record.PayloadAvailable {
				t.Fatalf("ordinary dispatch fact = %+v err=%v", record, err)
			}
			payload, err := j.Payload(context.Background(), requestID)
			if err != nil || payload.Body == "" || strings.Contains(payload.Body, "synthetic-prompt") {
				t.Fatalf("ordinary masked body = %+v err=%v", payload, err)
			}
			attempts, err := st.ReadAttempts(context.Background(), requestID)
			if err != nil || len(attempts) != 1 || attempts[0].DispatchStarted == nil || !*attempts[0].DispatchStarted {
				t.Fatalf("ordinary attempt = %+v err=%v", attempts, err)
			}
			row := hotRecord(t, st, 1)
			if row.DispatchAtMS == nil {
				t.Fatalf("ordinary request lost its dispatch timing: %+v", row)
			}
			view := d.runtime.Load()
			provider, ok := view.Graph().Provider("a")
			route, routeErr := view.Graph().Route("deepseek", "a")
			if !ok || routeErr != nil {
				t.Fatalf("ordinary health target = %v %v", ok, routeErr)
			}
			healthID := d.health.Identity(providerHealthConfig(provider), provider.ID, route.ModelID, "synthetic-key")
			if state := d.health.State(healthID); state.Requests != 1 {
				t.Fatalf("ordinary health = %+v", state)
			}
			for _, scope := range d.runtime.Capacity().Snapshot(0).Scopes {
				if scope.InFlight != 0 || scope.Waiting != 0 {
					t.Fatalf("ordinary request leaked capacity: %+v", scope)
				}
			}
		})
	}
}
