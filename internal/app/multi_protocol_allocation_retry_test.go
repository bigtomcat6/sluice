package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/configured"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
)

const allocationResponsesOK = `{"id":"resp_1","object":"response","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}]}`

// Both real sends of one allocation 429 retry stay on the wire selected for the
// first send. The second subtest starts from Chat but the model requires
// Responses, so it also proves the frozen requirement, not the inbound address,
// owns the retry wire.
func TestAllocation429RetryKeepsResponsesWire(t *testing.T) {
	for _, responsesOnly := range []bool{false, true} {
		name := "inbound"
		if responsesOnly {
			name = "responses_only"
		}
		t.Run(name, func(t *testing.T) {
			doc := allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2)
			for i := range doc.Providers {
				doc.Providers[i].AdditionalProtocols = []protocol.ID{protocol.OpenAIResponses}
				for j := range doc.Providers[i].Models {
					if responsesOnly {
						value := true
						doc.Providers[i].Models[j].ResponsesOnly = &value
					}
				}
			}
			f := newAllocationAppFixture(t, doc, 2*time.Second, allocationRealClock)
			var mu sync.Mutex
			var paths []string
			var aCalls atomic.Int32
			f.transport.set(func(r *http.Request) (*http.Response, error) {
				mu.Lock()
				paths = append(paths, r.URL.Path)
				mu.Unlock()
				if r.URL.Host == "a.invalid" && aCalls.Add(1) == 1 {
					return allocation429Response("1", ""), nil
				}
				return hotResponse(http.StatusOK, allocationResponsesOK), nil
			})
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			w := httptest.NewRecorder()
			raw := json.RawMessage(`{"model":"build","input":"allocation","stream":false}`)
			rc := configured.RequestContext{EndpointID: "build", Resource: string(protocol.OpenAIResponses), Protocol: protocol.OpenAIResponses}
			if responsesOnly {
				raw = json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"allocation"}],"stream":false}`)
				rc = configured.RequestContext{EndpointID: "build", Resource: "chat", Protocol: protocol.OpenAIChat}
			}
			err := f.d.DispatchRequest(ctx, w, rc, http.Header{"X-Session-Id": []string{"retry-" + name}}, raw)
			if err != nil {
				t.Fatalf("dispatch: %v", err)
			}
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
			}
			waitCompletionIdle(t, f.d.queue)
			mu.Lock()
			got := append([]string(nil), paths...)
			mu.Unlock()
			if len(got) != 2 || got[0] != "/v1/responses" || got[1] != "/v1/responses" {
				t.Fatalf("retry paths = %v, want two /v1/responses sends", got)
			}
			if f.transport.count("a.invalid") != 2 {
				t.Fatalf("sends = %v", f.transport.hosts)
			}
		})
	}
}
