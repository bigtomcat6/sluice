package gateway

import (
	"context"
	"net/http/httptest"
	"sluice/internal/privacy"
	"testing"
)

func TestPrivacyToolOutputRetainsSemanticTiming(t *testing.T) {
	for _, fragment := range []string{
		`{"index":0,"function":{"name":"lookup","arguments":""}}`,
		`{"index":0,"function":{"name":null,"arguments":"{"}}`,
	} {
		fixture := newPrivacyRelayFixture(t, func(settings *privacy.Settings) { settings.Words = []string{"synthetic-value"} }, "synthetic-value")
		body := []byte(`data: {"choices":[{"index":0,"delta":{"tool_calls":[` + fragment + `]}}]}` + "\n\ndata: [DONE]\n\n")
		w := httptest.NewRecorder()
		callbacks := 0
		result, err := Relay(context.Background(), w, sseResponse(body), RelayOptions{RequestID: testRequestID, ExpectedStream: true, PrivacyRestorer: fixture.restorer, OnFirstSemantic: func() { callbacks++ }})
		if err != nil || result.FirstSemanticAt == nil || callbacks != 1 || !result.BusinessSuccess || result.Recovery.Candidate == 0 {
			t.Fatalf("delivered tool output lost semantic/business evidence: %v %+v callbacks=%d", err, result, callbacks)
		}
	}
}
