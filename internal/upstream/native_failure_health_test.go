package upstream_test

// T13 health integration: native authentication and account evidence stays on
// the existing candidate C60 scope. Only a verified business success may clear
// it, and it never grants credential-wide A300 from a native body alone.

import (
	"strings"
	"testing"
	"time"

	"sluice/internal/configured"
	"sluice/internal/health"
	"sluice/internal/upstream"
)

func nativeHealthSpec(api string) configured.ProviderSpec {
	return configured.ProviderSpec{
		ID:         "native-health",
		TemplateID: "native-health",
		Name:       "Native Health",
		API:        api,
		BaseURL:    "https://native.invalid/v1",
	}
}

func nativeHealthFailure(t *testing.T, classifier upstream.FailureClassifier, status int, body string) upstream.Failure {
	t.Helper()
	observation, err := upstream.ReadHTTPFailure(strings.NewReader(body), status, classifier)
	if err != nil {
		t.Fatalf("read failure: %v", err)
	}
	return observation.Failure
}

func TestNativeFailureAuthScopeStaysCandidate(t *testing.T) {
	for _, tc := range []struct {
		name   string
		api    string
		status int
		body   string
		want   upstream.FailureClass
	}{
		{"responses invalid_api_key", "openai-responses", 401, `{"error":{"code":"invalid_api_key"}}`, upstream.FailureUnknown401},
		{"responses authentication_error", "openai-responses", 401, `{"error":{"type":"authentication_error"}}`, upstream.FailureUnknown401},
		{"messages authentication_error", "anthropic-messages", 401, `{"type":"error","error":{"type":"authentication_error"}}`, upstream.FailureUnknown401},
		{"gemini UNAUTHENTICATED", "gemini", 401, `{"error":{"code":401,"status":"UNAUTHENTICATED"}}`, upstream.FailureUnknown401},
		{"responses account_deactivated", "openai-responses", 403, `{"error":{"type":"account_deactivated"}}`, upstream.FailureUnknown403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := nativeHealthFailure(t, upstream.NewFailureClassifier(nativeHealthSpec(tc.api)), tc.status, tc.body)
			if got.Class != tc.want || got.Evidence != upstream.EvidenceNativeProtocol ||
				got.Scope != upstream.ScopeCandidate || got.Penalty != upstream.PenaltyC60 || !got.CanFallback {
				t.Fatalf("failure = %+v, want native candidate C60 class %v", got, tc.want)
			}
		})
	}
}

func TestNativeFailureHealthCandidateRecovery(t *testing.T) {
	now := time.Unix(20000, 0)
	tracker := health.NewTracker(health.Options{Now: func() time.Time { return now }})
	tracker.ReplaceProviders(map[string]string{"p": "cfg"})
	classifier := upstream.NewFailureClassifier(nativeHealthSpec("openai-responses"))
	failure := nativeHealthFailure(t, classifier, 401, `{"error":{"code":"invalid_api_key"}}`)
	if failure.Class != upstream.FailureUnknown401 || failure.Scope != upstream.ScopeCandidate || failure.Penalty != upstream.PenaltyC60 {
		t.Fatalf("fixture failure = %+v", failure)
	}

	modelA := tracker.Identity("cfg", "p", "model-a", "key")
	modelB := tracker.Identity("cfg", "p", "model-b", "key")
	finish := func(id health.Identity, failure upstream.Failure, success bool) {
		ticket := tracker.Begin(id)
		result := health.Result{Status: 401, Failure: failure}
		if success {
			result = health.Result{
				Status:          200,
				BusinessSuccess: true,
				Recovery:        classifier.SuccessEvidence([]byte(`{"id":"resp_synthetic","status":"completed"}`)),
			}
		}
		ticket.Finish(result)
	}

	finish(modelA, failure, false)
	finish(modelA, failure, false)
	if state := tracker.State(modelA); state.State != "cooling" || state.RetryAt == nil {
		t.Fatalf("second native auth failure = %+v, want candidate C60", state)
	}
	if state := tracker.State(modelB); state.State != "unknown" {
		t.Fatalf("candidate C60 leaked to another model: %+v", state)
	}

	now = now.Add(61 * time.Second)
	if state := tracker.State(modelA); state.State != "unknown" || state.RetryAt != nil {
		t.Fatalf("expired candidate cooling = %+v", state)
	}
	finish(modelA, upstream.Failure{}, true)
	if state := tracker.State(modelA); state.State != "healthy" {
		t.Fatalf("verified business success did not recover: %+v", state)
	}
	finish(modelA, failure, false)
	if state := tracker.State(modelA); state.State == "cooling" || state.RetryAt != nil {
		t.Fatalf("first post-recovery failure cooled immediately: %+v", state)
	}
}

func TestNativeFailureOldSuccessDoesNotClearNewerFailure(t *testing.T) {
	now := time.Unix(21000, 0)
	tracker := health.NewTracker(health.Options{Now: func() time.Time { return now }})
	tracker.ReplaceProviders(map[string]string{"p": "cfg"})
	classifier := upstream.NewFailureClassifier(nativeHealthSpec("openai-responses"))
	failure := nativeHealthFailure(t, classifier, 401, `{"error":{"code":"invalid_api_key"}}`)
	id := tracker.Identity("cfg", "p", "model", "key")

	oldSuccess := tracker.Begin(id)
	newerFailure := tracker.Begin(id)
	newerFailure.Finish(health.Result{Status: 401, Failure: failure})
	oldSuccess.Finish(health.Result{
		Status:          200,
		BusinessSuccess: true,
		Recovery:        classifier.SuccessEvidence([]byte(`{"id":"resp_synthetic","status":"completed"}`)),
	})
	if state := tracker.State(id); state.State == "healthy" {
		t.Fatalf("older success cleared newer native failure: %+v", state)
	}
	// The newer failure's terminal count must survive the older success fence,
	// so the next same-class failure still triggers candidate C60.
	tracker.Begin(id).Finish(health.Result{Status: 401, Failure: failure})
	if state := tracker.State(id); state.State != "cooling" || state.RetryAt == nil {
		t.Fatalf("older success reset the newer failure count: %+v", state)
	}
}

func TestNativeFailureHTTP200NoRecoveryOrFallback(t *testing.T) {
	classifier := upstream.NewFailureClassifier(nativeHealthSpec("openai-responses"))
	for _, tc := range []struct {
		name string
		body string
		want upstream.FailureClass
	}{
		{"error", `{"type":"error","sequence_number":0,"code":"server_error","message":"synthetic"}`, upstream.FailureTemporary},
		{"created", `{"type":"response.created","sequence_number":0,"response":{"id":"resp_synthetic","status":"in_progress"}}`, upstream.FailureNone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := classifier.ClassifyErrorEnvelope(upstream.EnvelopeResponses, 200, []byte(tc.body))
			if got.Class != tc.want || got.CanFallback {
				t.Fatalf("HTTP 200 %s = %+v, want class %v without fallback", tc.name, got, tc.want)
			}

			now := time.Unix(22000, 0)
			tracker := health.NewTracker(health.Options{Now: func() time.Time { return now }})
			tracker.ReplaceProviders(map[string]string{"p": "cfg"})
			id := tracker.Identity("cfg", "p", "model", "key")
			tracker.Begin(id).Finish(health.Result{Status: 200, Failure: got})
			if state := tracker.State(id); state.State == "healthy" {
				t.Fatalf("HTTP 200 %s recovered health: %+v", tc.name, state)
			}
		})
	}
}

// TestNativePermission403IsClientScoped proves requirement 2 across the real
// parser and the health boundary: an Anthropic permission_error or Gemini
// PERMISSION_DENIED HTTP 403 does not cool a target that still serves another
// client, while an explicit account 403 keeps the existing shared cooldown.
func TestNativePermission403IsClientScoped(t *testing.T) {
	for _, tc := range []struct {
		name   string
		api    string
		body   string
		scoped bool
	}{
		{name: "messages permission", api: "anthropic-messages",
			body: `{"type":"error","error":{"type":"permission_error","message":"synthetic"}}`, scoped: true},
		{name: "gemini permission denied", api: "gemini",
			body: `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"synthetic"}}`, scoped: true},
		{name: "responses permission", api: "openai-responses",
			body: `{"error":{"code":"permission_error","message":"synthetic"}}`, scoped: true},
		{name: "responses account deactivated", api: "openai-responses",
			body: `{"error":{"type":"account_deactivated","message":"synthetic"}}`},
		{name: "responses permission and explicit account code", api: "openai-responses",
			body: `{"error":{"type":"permission_error","code":"account_deactivated"}}`},
		{name: "gemini unauthenticated", api: "gemini",
			body: `{"error":{"code":401,"status":"UNAUTHENTICATED","message":"synthetic"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(23000, 0)
			tracker := health.NewTracker(health.Options{Now: func() time.Time { return now }})
			tracker.ReplaceProviders(map[string]string{"p": "cfg"})
			classifier := upstream.NewFailureClassifier(nativeHealthSpec(tc.api))
			failure := nativeHealthFailure(t, classifier, 403, tc.body)
			if failure.Class != upstream.FailureUnknown403 && tc.api != "gemini" {
				t.Fatalf("fixture failure = %+v, want the existing 403 class", failure)
			}
			clientA, clientB := tracker.ClientDigest("agent-a"), tracker.ClientDigest("agent-b")
			id := tracker.Identity("cfg", "p", "model", "key")
			tracker.Begin(id).Finish(health.Result{Status: 200, BusinessSuccess: true, ClientDigest: clientA})

			for i := 0; i < 2; i++ {
				tracker.Begin(id).Finish(health.Result{Status: 403, Failure: failure, ClientDigest: clientB})
			}
			state := tracker.State(id)
			if tc.scoped && state.State == "cooling" {
				t.Fatalf("ambiguous native 403 cooled a target still serving another client: %+v", state)
			}
			if !tc.scoped && state.State != "cooling" {
				t.Fatalf("explicit failure lost its shared cooldown: %+v", state)
			}
		})
	}
}
