package upstream

import (
	"testing"

	"sluice/internal/configured"
	"sluice/internal/credentials"
)

// commandCodeInsufficientCreditsBody is the verified public Command Code denial
// from CommandCodeAI/command-code#1081: the billing endpoints report a healthy
// account while every completion is rejected with this exact body.
const commandCodeInsufficientCreditsBody = `{"message":"You have insufficient credits to make this request. Please purchase more credits to continue using the service.","type":"invalid_request_error","code":"BAD_REQUEST"}`

// newCommandCodeClassifier binds the production classifier to the official
// Command Code provider shape, the only configuration where the vendor-owned
// denial message is honored.
func newCommandCodeClassifier() FailureClassifier {
	return NewFailureClassifier(configured.ProviderSpec{
		ID: "commandcode", API: "openai-compatible", BaseURL: "https://api.commandcode.ai/provider/v1",
		Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "CC_SYNTHETIC"},
	})
}

func otherProviderSpec(base string) configured.ProviderSpec {
	return configured.ProviderSpec{ID: "other", API: "openai-compatible", BaseURL: base, Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "OTHER_SYNTHETIC"}}
}

// TestCommandCodeInsufficientCreditsDenial pins the vendor-owned 400 denial. It
// is not a machine quota code, so the ordinary Failure stays an ordinary
// request rejection; only the provider-scoped, exact-message signal may feed the
// repeated low-quota path.
func TestCommandCodeInsufficientCreditsDenial(t *testing.T) {
	classifier := newCommandCodeClassifier()

	observation := failureRead(t, 400, commandCodeInsufficientCreditsBody, classifier)
	// The verified body keeps a neutral Failure: no quota class, no
	// class-level fallback and no health penalty. The dispatcher's own gated
	// move is separate from this classification.
	if observation.Failure.Class == FailureQuota || observation.Failure.Class == FailureRequest {
		t.Fatalf("Command Code denial changed its classification: %+v", observation.Failure)
	}
	if observation.QuotaSignal || observation.RateLimitSignal {
		t.Fatalf("BAD_REQUEST must not be a machine throttling or quota signal: %+v", observation)
	}
	if !observation.InsufficientCredits {
		t.Fatalf("verified Command Code denial lost its signal: %+v", observation)
	}

	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{name: "another provider", status: 400, body: commandCodeInsufficientCreditsBody},
		{name: "another message", status: 400, body: `{"message":"slow down","type":"invalid_request_error","code":"BAD_REQUEST"}`},
		{name: "another code", status: 400, body: `{"message":"You have insufficient credits to make this request. Please purchase more credits to continue using the service.","type":"invalid_request_error","code":"INVALID_REQUEST"}`},
		{name: "another status", status: 429, body: commandCodeInsufficientCreditsBody},
		{name: "prose only", status: 400, body: `You have insufficient credits to make this request.`},
		{name: "other error field", status: 400, body: `{"error":{"message":"You have insufficient credits to make this request. Please purchase more credits to continue using the service.","type":"invalid_request_error","code":"BAD_REQUEST"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			other := FailureClassifier{}
			if tc.name == "another provider" {
				other = NewFailureClassifier(otherProviderSpec("https://api.example.invalid/provider/v1"))
			}
			got := failureRead(t, tc.status, tc.body, other)
			if got.InsufficientCredits {
				t.Fatalf("%s accepted as the verified denial: %+v", tc.name, got)
			}
		})
	}
}

// TestCommandCodeInsufficientCreditsNotVisibleOnOtherStatuses proves the
// provider-scoped signal never revives from a status the vendor does not use
// and never turns a 402/429 into a different classification.
func TestCommandCodeInsufficientCreditsNotVisibleOnOtherStatuses(t *testing.T) {
	classifier := newCommandCodeClassifier()
	for _, status := range []int{401, 402, 403, 404, 422, 429, 500, 503} {
		got := failureRead(t, status, commandCodeInsufficientCreditsBody, classifier)
		if got.InsufficientCredits {
			t.Fatalf("status %d carried the Command Code denial signal", status)
		}
		// The ordinary status classification is unchanged by the vendor signal.
		if status == 429 && got.Failure.Class != FailureRateLimit {
			t.Fatalf("status 429 classification = %+v", got.Failure)
		}
		if status == 402 && got.Failure.Class != FailureUnknown402 {
			t.Fatalf("status 402 classification = %+v", got.Failure)
		}
	}
	// A plain 400 from the same provider keeps the ordinary unclassified result.
	if got := failureRead(t, 400, `{}`, classifier); got.InsufficientCredits {
		t.Fatalf("empty 400 carried the denial signal: %+v", got)
	}
}
