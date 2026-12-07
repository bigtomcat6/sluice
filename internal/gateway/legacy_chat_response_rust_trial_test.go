//go:build sluice_f2b_rust_response

package gateway

import (
	"context"
	"net/http/httptest"
	"reflect"
	"testing"
)

func TestLegacyChatRustTrialTagSelectsRustBackend(t *testing.T) {
	codec := legacyChatResponseRustFactory(&relayRun{})
	if codec == nil {
		t.Fatal("trial tag did not install the legacy Chat Rust backend")
	}
	if _, ok := codec.(rustLegacyChatResponseCodec); !ok {
		t.Fatalf("trial tag selected %T, want the Rust legacy Chat backend", codec)
	}
}

// TestLegacyChatRustTrialObserverIsRequestScoped proves the evidence hook is
// bound to one admitted request and records only operations that actually
// entered the linked Rust boundary.
func TestLegacyChatRustTrialObserverIsRequestScoped(t *testing.T) {
	body := wireFixture(t, "go/nonstream-response.json")
	var operations []string
	ctx := WithNativeResponseRustTrialObserver(context.Background(), func(operation, source, target string) {
		operations = append(operations, operation+" "+source+"->"+target)
	})
	rec := httptest.NewRecorder()
	result, err := Relay(ctx, rec, jsonResponse(body), relayOpts("", testRequestID, false))
	if err != nil || result.TerminalState != TerminalCompleted {
		t.Fatalf("tagged legacy Chat relay failed: terminal=%s error=%q err=%v", result.TerminalState, result.ErrorCode, err)
	}
	want := []string{
		"response-events-decode openai-chat->openai-chat",
		"response-events-encode openai-chat->openai-chat",
	}
	if !reflect.DeepEqual(operations, want) {
		t.Fatalf("request-scoped operations = %v, want %v", operations, want)
	}

	// A request without the hook runs the same Rust operations but must not
	// inherit another request's evidence sink.
	rec2 := httptest.NewRecorder()
	if _, err := Relay(context.Background(), rec2, jsonResponse(body), relayOpts("", testRequestID, false)); err != nil {
		t.Fatalf("unobserved tagged legacy Chat relay failed: %v", err)
	}
	if len(operations) != len(want) {
		t.Fatalf("an unobserved request added evidence: %v", operations)
	}
}
