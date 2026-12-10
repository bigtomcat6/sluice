package upstream

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/decisions"
	"sluice/internal/protocol"
)

func classifierForProtocol(t *testing.T, id protocol.ID) FailureClassifier {
	t.Helper()
	api, ok := configured.APIForProtocol(id)
	if !ok {
		t.Fatalf("no compiled API spelling for %s", id)
	}
	return NewFailureClassifier(configured.ProviderSpec{API: api})
}

func decisionProjector(protocolID protocol.ID, status int) FailureProjector {
	return func(unit []byte) (ProjectedFailureEvidence, error) {
		projection, err := decisions.ProjectFailure(decisions.FailureUnit{
			Protocol: protocolID,
			Origin:   decisions.FailureOriginHTTPResponse,
			Status:   status,
			Body:     unit,
		})
		if err != nil {
			return ProjectedFailureEvidence{}, err
		}
		return projectedEvidenceForTest(projection), nil
	}
}

func projectedEvidenceForTest(projection decisions.FailureProjection) ProjectedFailureEvidence {
	field := UnknownField(projection.UnknownField)
	index := 0
	if field != UnknownFieldNone {
		index = -1
	}
	if projection.UnknownFieldMessageIndex != nil {
		index = *projection.UnknownFieldMessageIndex
	}
	return ProjectedFailureEvidence{
		Class:                    FailureClass(projection.Class),
		Evidence:                 FailureEvidence(projection.Evidence),
		Ambiguous403:             projection.Ambiguous403,
		UpstreamMessage:          projection.UpstreamMessage,
		RawUsage:                 json.RawMessage(projection.RawUsage),
		ContextOverflow:          projection.ContextOverflow,
		RateLimitSignal:          projection.RateLimitSignal,
		QuotaSignal:              projection.QuotaSignal,
		ImageRefusalVeto:         projection.ImageRefusalVeto,
		RequestBodyTooLarge:      projection.RequestBodyTooLarge,
		InsufficientCreditsShape: projection.InsufficientCreditsShape,
		UnknownField: UnknownFieldSignal{
			Field:        UnknownField(projection.UnknownField),
			Location:     UnknownFieldLocation(projection.UnknownFieldLocation),
			MessageIndex: index,
		},
		InvalidEncryptedContent: projection.InvalidEncryptedContent,
	}
}

func assertProjectedObservationMatches(t *testing.T, want, got FailureObservation, wantMessage, gotMessage string) {
	t.Helper()
	if !reflect.DeepEqual(want, got) {
		t.Fatalf("observation differs:\nwant=%+v\ngot =%+v", want, got)
	}
	if gotMessage != wantMessage {
		t.Fatalf("message = %q, want %q", gotMessage, wantMessage)
	}
}

func TestReadHTTPFailureMessageProjectedMatchesCurrentGoReader(t *testing.T) {
	const synthetic = "synthetic message"
	statuses := []int{400, 401, 402, 403, 404, 408, 409, 422, 429, 500, 529, 599}
	for _, id := range []protocol.ID{
		protocol.OpenAIChat,
		protocol.OpenAIResponses,
		protocol.AnthropicMessages,
		protocol.Gemini,
		protocol.Ollama,
	} {
		classifier := classifierForProtocol(t, id)
		for _, status := range statuses {
			body := `{"error":{"message":"` + synthetic + `"}}`
			want, wantMessage, wantErr := ReadHTTPFailureMessage(strings.NewReader(body), status, classifier)
			got, gotMessage, gotErr := ReadHTTPFailureMessageProjected(
				strings.NewReader(body), status, classifier, decisionProjector(id, status),
			)
			if wantErr != nil || gotErr != nil {
				t.Fatalf("%s %d errors want=%v got=%v", id, status, wantErr, gotErr)
			}
			assertProjectedObservationMatches(t, want, got, wantMessage, gotMessage)
		}
	}
}

func TestReadHTTPFailureMessageProjectedPreservesFiniteEvidence(t *testing.T) {
	for _, tc := range []struct {
		name   string
		id     protocol.ID
		status int
		body   string
	}{
		{name: "chat context", id: protocol.OpenAIChat, status: 413, body: `{"error":{"code":"context_length_exceeded","message":"synthetic"}}`},
		{name: "chat context prose", id: protocol.OpenAIChat, status: 413, body: `{"error":{"message":"maximum context length synthetic"}}`},
		{name: "chat body size", id: protocol.OpenAIChat, status: 413, body: `{"error":{"code":"request_too_large","message":"request body too large"}}`},
		{name: "chat rate signal", id: protocol.OpenAIChat, status: 429, body: `{"error":{"code":"rate_limit_exceeded","message":"synthetic"}}`},
		{name: "chat quota signal", id: protocol.OpenAIChat, status: 429, body: `{"error":{"code":"insufficient_quota","message":"synthetic"}}`},
		{name: "nested quota wins", id: protocol.OpenAIChat, status: 429, body: `{"code":"rate_limit_exceeded","error":{"code":"billing_hard_limit_reached"}}`},
		{name: "unknown field top", id: protocol.OpenAIChat, status: 400, body: `{"error":{"type":"extra_forbidden","loc":["body","store"]}}`},
		{name: "unknown field assistant", id: protocol.OpenAIChat, status: 422, body: `{"detail":[{"type":"extra_forbidden","loc":["body","messages",3,"reasoning_content"]}]}`},
		{name: "invalid encrypted", id: protocol.OpenAIChat, status: 400, body: `{"error":{"code":"invalid_encrypted_content","message":"synthetic"}}`},
		{name: "image veto", id: protocol.OpenAIChat, status: 400, body: `{"error":{"code":"content_policy_violation","message":"synthetic"}}`},
		{name: "responses rate", id: protocol.OpenAIResponses, status: 429, body: `{"error":{"type":"rate_limit_error","code":"rate_limit_exceeded","message":"synthetic"}}`},
		{name: "responses quota", id: protocol.OpenAIResponses, status: 402, body: `{"error":{"code":"insufficient_quota","message":"synthetic"}}`},
		{name: "messages permission", id: protocol.AnthropicMessages, status: 403, body: `{"type":"error","error":{"type":"permission_error","message":"synthetic"}}`},
		{name: "messages billing", id: protocol.AnthropicMessages, status: 402, body: `{"type":"error","error":{"type":"billing_error","message":"synthetic"}}`},
		{name: "gemini unavailable", id: protocol.Gemini, status: 500, body: `{"error":{"code":500,"status":"UNAVAILABLE","message":"synthetic"}}`},
		{name: "gemini resource exhausted", id: protocol.Gemini, status: 429, body: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"synthetic"}}`},
		{name: "ollama plain", id: protocol.Ollama, status: 401, body: `{"error":"synthetic"}`},
		{name: "explicit null usage", id: protocol.OpenAIChat, status: 429, body: `{"error":{"message":"synthetic"},"usage":null}`},
		{name: "lexical raw usage", id: protocol.OpenAIChat, status: 429, body: `{"error":{"message":"synthetic"},"usage":{"prompt_tokens":1e400,"total_tokens": 2}}`},
		{name: "malformed body", id: protocol.OpenAIChat, status: 500, body: `{"error":`},
		{name: "duplicate key", id: protocol.OpenAIChat, status: 500, body: `{"error":{},"error":{}}`},
		{name: "non object", id: protocol.OpenAIChat, status: 400, body: `[1,2]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			classifier := classifierForProtocol(t, tc.id)
			want, wantMessage, wantErr := ReadHTTPFailureMessage(strings.NewReader(tc.body), tc.status, classifier)
			got, gotMessage, gotErr := ReadHTTPFailureMessageProjected(
				strings.NewReader(tc.body), tc.status, classifier, decisionProjector(tc.id, tc.status),
			)
			if wantErr != nil || gotErr != nil {
				t.Fatalf("errors want=%v got=%v", wantErr, gotErr)
			}
			assertProjectedObservationMatches(t, want, got, wantMessage, gotMessage)
		})
	}
}

// The exact structured body-size marker travels through both bounded readers as
// its own fact. It stays true for the finite marker vocabulary and false for a
// content veto, context prose and an unrelated rejection, so the dispatcher can
// keep only body size terminal.
func TestProjectedRequestBodyTooLargeStaysSeparateFromImageVeto(t *testing.T) {
	for _, tc := range []struct {
		name   string
		id     protocol.ID
		status int
		body   string
		want   bool
	}{
		{name: "chat code", id: protocol.OpenAIChat, status: 400, body: `{"error":{"code":"request_too_large","message":"synthetic"}}`, want: true},
		{name: "chat type", id: protocol.OpenAIChat, status: 413, body: `{"error":{"type":"payload_too_large","message":"synthetic"}}`, want: true},
		{name: "responses 422", id: protocol.OpenAIResponses, status: 422, body: `{"error":{"code":"request_too_large","message":"synthetic"}}`, want: true},
		{name: "content stays separate", id: protocol.OpenAIChat, status: 400, body: `{"error":{"code":"content_policy_violation","message":"synthetic"}}`, want: false},
		{name: "context prose stays separate", id: protocol.OpenAIChat, status: 400, body: `{"error":{"message":"maximum context length synthetic"}}`, want: false},
		{name: "plain rejection", id: protocol.OpenAIChat, status: 400, body: `{"error":{"message":"synthetic"}}`, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			classifier := classifierForProtocol(t, tc.id)
			want, wantMessage, wantErr := ReadHTTPFailureMessage(strings.NewReader(tc.body), tc.status, classifier)
			got, gotMessage, gotErr := ReadHTTPFailureMessageProjected(
				strings.NewReader(tc.body), tc.status, classifier, decisionProjector(tc.id, tc.status),
			)
			if wantErr != nil || gotErr != nil {
				t.Fatalf("errors want=%v got=%v", wantErr, gotErr)
			}
			if want.RequestBodyTooLarge != tc.want || got.RequestBodyTooLarge != tc.want {
				t.Fatalf("body-size want=%t go=%t projected=%t observation=%+v", tc.want, want.RequestBodyTooLarge, got.RequestBodyTooLarge, got)
			}
			assertProjectedObservationMatches(t, want, got, wantMessage, gotMessage)
		})
	}
}

// The verified request-shaped denial is the red/green pair for the payload
// shape: before the projection carried it, the typed reader lost the Go
// reader's InsufficientCredits fact. The provider, actual-status and class gates
// remain in Go.
func TestProjectedInsufficientCreditsMatchesCurrentGoReader(t *testing.T) {
	classifier := newCommandCodeClassifier()
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{name: "top level denial", status: 400, body: commandCodeInsufficientCreditsBody},
		{name: "nested denial", status: 400, body: `{"error":` + commandCodeInsufficientCreditsBody + `}`},
		{name: "split denial", status: 400, body: `{"code":"BAD_REQUEST","type":"invalid_request_error","error":{"message":"You have insufficient credits to make this request. Please purchase more credits to continue using the service."}}`},
		{name: "wrong code", status: 400, body: `{"code":"INVALID_REQUEST","type":"invalid_request_error","message":"You have insufficient credits to make this request. Please purchase more credits to continue using the service."}`},
		{name: "class veto wins", status: 400, body: `{"code":"BAD_REQUEST","type":"invalid_request_error","message":"You have insufficient credits to make this request. Please purchase more credits to continue using the service.","error":{"code":"context_length_exceeded"}}`},
		{name: "prose only", status: 400, body: `You have insufficient credits to make this request.`},
		{name: "402 keeps the status class", status: 402, body: commandCodeInsufficientCreditsBody},
		{name: "422 keeps the request mapping", status: 422, body: commandCodeInsufficientCreditsBody},
		{name: "429 keeps the rate class", status: 429, body: commandCodeInsufficientCreditsBody},
		{name: "500 keeps the temporary class", status: 500, body: commandCodeInsufficientCreditsBody},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want, wantMessage, wantErr := ReadHTTPFailureMessage(strings.NewReader(tc.body), tc.status, classifier)
			got, gotMessage, gotErr := ReadHTTPFailureMessageProjected(
				strings.NewReader(tc.body), tc.status, classifier, decisionProjector(protocol.OpenAIChat, tc.status),
			)
			if wantErr != nil || gotErr != nil {
				t.Fatalf("errors want=%v got=%v", wantErr, gotErr)
			}
			assertProjectedObservationMatches(t, want, got, wantMessage, gotMessage)
		})
	}

	t.Run("another provider keeps the shape below the gate", func(t *testing.T) {
		other := NewFailureClassifier(otherProviderSpec("https://relay-a.example/provider/v1"))
		want, wantMessage, wantErr := ReadHTTPFailureMessage(strings.NewReader(commandCodeInsufficientCreditsBody), 400, other)
		got, gotMessage, gotErr := ReadHTTPFailureMessageProjected(
			strings.NewReader(commandCodeInsufficientCreditsBody), 400, other, decisionProjector(protocol.OpenAIChat, 400),
		)
		if wantErr != nil || gotErr != nil {
			t.Fatalf("errors want=%v got=%v", wantErr, gotErr)
		}
		if want.InsufficientCredits || got.InsufficientCredits {
			t.Fatalf("provider gate leaked: want=%t got=%t", want.InsufficientCredits, got.InsufficientCredits)
		}
		assertProjectedObservationMatches(t, want, got, wantMessage, gotMessage)
	})
}

func TestReadHTTPFailureMessageProjectedReadSemantics(t *testing.T) {
	body := []byte(`{"error":{"message":"synthetic"}}`)
	classifier := FailureClassifier{}

	t.Run("exact bound", func(t *testing.T) {
		exact := bytes.Repeat([]byte{' '}, maxFailureObservationBytes)
		want, wantMessage, wantErr := ReadHTTPFailureMessage(bytes.NewReader(exact), 402, classifier)
		got, gotMessage, gotErr := ReadHTTPFailureMessageProjected(
			bytes.NewReader(exact), 402, classifier, decisionProjector(protocol.OpenAIChat, 402),
		)
		if wantErr != nil || gotErr != nil {
			t.Fatalf("errors want=%v got=%v", wantErr, gotErr)
		}
		assertProjectedObservationMatches(t, want, got, wantMessage, gotMessage)
	})

	t.Run("over bound", func(t *testing.T) {
		over := bytes.Repeat([]byte{' '}, maxFailureObservationBytes+1)
		want, _, wantErr := ReadHTTPFailureMessage(bytes.NewReader(over), 402, classifier)
		got, gotMessage, gotErr := ReadHTTPFailureMessageProjected(
			bytes.NewReader(over), 402, classifier, decisionProjector(protocol.OpenAIChat, 402),
		)
		if !errors.Is(wantErr, errFailureBodyTooLarge) || !errors.Is(gotErr, errFailureBodyTooLarge) {
			t.Fatalf("errors want=%v got=%v", wantErr, gotErr)
		}
		if !reflect.DeepEqual(want, got) || gotMessage != "" {
			t.Fatalf("over-bound observation/message = %+v/%q", got, gotMessage)
		}
	})

	for _, tc := range []struct {
		name      string
		newReader func() io.Reader
	}{
		{name: "combined read failure", newReader: func() io.Reader {
			return &failureCombinedReader{data: body, err: io.ErrUnexpectedEOF}
		}},
		{name: "tail read failure", newReader: func() io.Reader {
			return &failureTailReader{data: body, err: io.ErrUnexpectedEOF}
		}},
		{name: "canceled", newReader: func() io.Reader {
			return &failureCombinedReader{data: body, err: context.Canceled}
		}},
		{name: "nil body", newReader: func() io.Reader { return nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want, _, wantErr := ReadHTTPFailureMessage(tc.newReader(), 402, classifier)
			got, gotMessage, gotErr := ReadHTTPFailureMessageProjected(
				tc.newReader(), 402, classifier, decisionProjector(protocol.OpenAIChat, 402),
			)
			if !errors.Is(wantErr, errFailureBodyRead) || !errors.Is(gotErr, errFailureBodyRead) {
				t.Fatalf("errors want=%v got=%v", wantErr, gotErr)
			}
			if !reflect.DeepEqual(want, got) || gotMessage != "" {
				t.Fatalf("read-failure observation/message = %+v/%q", got, gotMessage)
			}
		})
	}

	t.Run("projection failure establishes nothing", func(t *testing.T) {
		got, gotMessage, gotErr := ReadHTTPFailureMessageProjected(
			strings.NewReader(string(body)), 402, classifier,
			func([]byte) (ProjectedFailureEvidence, error) {
				return ProjectedFailureEvidence{}, errors.New("boom")
			},
		)
		if !errors.Is(gotErr, errFailureProjection) || !reflect.DeepEqual(got, FailureObservation{}) || gotMessage != "" {
			t.Fatalf("projection failure = %+v/%q/%v", got, gotMessage, gotErr)
		}
	})
}

func TestAcceptsProjectedInsufficientCreditsGates(t *testing.T) {
	official := newCommandCodeClassifier()
	other := NewFailureClassifier(otherProviderSpec("https://relay-a.example/provider/v1"))
	for _, tc := range []struct {
		name       string
		classifier FailureClassifier
		status     int
		failure    Failure
		shape      bool
		want       bool
	}{
		{name: "official verified denial", classifier: official, status: 400, shape: true, want: true},
		{name: "official but no shape", classifier: official, status: 400, shape: false, want: false},
		{name: "official wrong status", classifier: official, status: 429, shape: true, want: false},
		{name: "official context veto", classifier: official, status: 400, failure: Failure{Class: FailureContext}, shape: true, want: false},
		{name: "official request veto", classifier: official, status: 400, failure: Failure{Class: FailureRequest}, shape: true, want: true},
		{name: "official content veto", classifier: official, status: 400, failure: Failure{Class: FailureContent}, shape: true, want: false},
		{name: "official quota", classifier: official, status: 400, failure: Failure{Class: FailureQuota}, shape: true, want: false},
		{name: "official temporary is allowed", classifier: official, status: 400, failure: Failure{Class: FailureTemporary}, shape: true, want: true},
		{name: "other provider", classifier: other, status: 400, shape: true, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.classifier.AcceptsProjectedInsufficientCredits(tc.status, tc.failure, tc.shape); got != tc.want {
				t.Fatalf("gate = %t, want %t", got, tc.want)
			}
		})
	}
}
