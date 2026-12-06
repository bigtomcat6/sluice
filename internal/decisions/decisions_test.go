package decisions

import (
	"strings"
	"sync"
	"testing"

	"sluice/internal/protocol"
)

func requestBody() []byte {
	return []byte(`{"model":"build","state":"x","questions":{"q":{"type":"noul","instructions":"?"}}}`)
}

func TestVerifyRequiresTheExactABI(t *testing.T) {
	if err := Verify(); err != nil {
		t.Fatalf("linked ABI: %v", err)
	}
	if err := verify(ABIVersion); err != nil {
		t.Fatalf("same ABI rejected: %v", err)
	}
	err := verify(ABIVersion + 1)
	if err == nil || !strings.Contains(err.Error(), "decision ABI mismatch") || !strings.Contains(err.Error(), "rebuild") {
		t.Fatalf("mismatch error = %v", err)
	}
}

func TestTranslateRequestMapsTheExactTargetModel(t *testing.T) {
	result, err := TranslateRequest(protocol.SystemOne, protocol.OpenAIDecisions, "gpt-6-luna", Capabilities{}, requestBody())
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	if result.Status != 200 || len(result.Body) == 0 {
		t.Fatalf("result = %+v", result)
	}
	if !strings.Contains(string(result.Body), `"model":"gpt-6-luna"`) {
		t.Fatalf("body has no selected model: %s", result.Body)
	}
	if !strings.Contains(string(result.Body), `"type":"predicate"`) {
		t.Fatalf("body has no portable predicate: %s", result.Body)
	}
}

func TestTranslateRequestPreservesTheCodecCode(t *testing.T) {
	body := []byte(`{"model":"build","state":"x","questions":{"q":{"type":"noul"}},"stream":false}`)
	_, err := TranslateRequest(protocol.SystemOne, protocol.OpenAIDecisions, "gpt-6-luna", Capabilities{}, body)
	var codec *Error
	if !isDecisionError(err, &codec) || codec.Status != 400 || codec.Code != "unsupported_feature" {
		t.Fatalf("error = %v", err)
	}
}

func isDecisionError(err error, target **Error) bool {
	codec, ok := err.(*Error)
	if ok {
		*target = codec
	}
	return ok
}

func TestTranslateRequestCarriesThePublicDiagnostic(t *testing.T) {
	body := []byte(`{"model":"build","state":"x","questions":{"team":{"type":"choice","instructions":"?","criteria":{"only":"One"}}}}`)
	_, err := TranslateRequest(protocol.SystemOne, protocol.OpenAIDecisions, "gpt-6-luna", Capabilities{}, body)
	var codec *Error
	if !isDecisionError(err, &codec) {
		t.Fatalf("error = %v", err)
	}
	if codec.Status != 400 || codec.Code != "unsupported_feature" {
		t.Fatalf("error = %+v", codec)
	}
	want := `question "team" field "choices" must have 2-255 entries (got 1)`
	if codec.Detail != want {
		t.Fatalf("detail = %q want %q", codec.Detail, want)
	}
}

func TestTranslateErrorKeepsTheRealStatus(t *testing.T) {
	classified, err := TranslateError(protocol.OpenRouterDecisions, protocol.SystemOne, 429, []byte(`{"error":{"code":429,"message":"Rate limit exceeded"}}`))
	if err != nil {
		t.Fatalf("translate error: %v", err)
	}
	if classified.Status != 429 || classified.Code != "upstream_failed" {
		t.Fatalf("classified = %+v", classified)
	}
}

func TestCapabilityGrantsAreExactAndDefaultOff(t *testing.T) {
	route := Route{EndpointID: "build", ProviderID: "target", UpstreamModel: "jev-preview", Protocol: protocol.SystemOne}
	if got := CapabilitiesFor(route); got != (Capabilities{}) {
		t.Fatalf("production default = %+v", got)
	}
	restore := RegisterTestGrant(route, Capabilities{Images: true, Boxes: true})
	defer restore()
	if got := CapabilitiesFor(route); !got.Images || !got.Boxes || got.Structured || got.ExactModel {
		t.Fatalf("grant = %+v", got)
	}
	other := route
	other.ProviderID = "backup"
	if got := CapabilitiesFor(other); got != (Capabilities{}) {
		t.Fatalf("cross-target grant leaked: %+v", got)
	}
}

func TestConcurrentSuccessAndErrorAreIndependent(t *testing.T) {
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for n := 0; n < 20; n++ {
				if i%2 == 0 {
					result, err := TranslateRequest(protocol.SystemOne, protocol.OpenAIDecisions, "gpt-6-luna", Capabilities{}, requestBody())
					if err != nil || result.Status != 200 || len(result.Body) == 0 {
						t.Errorf("success %d/%d: %+v %v", i, n, result, err)
						return
					}
					continue
				}
				classified, err := TranslateError(protocol.GeminiDecisions, protocol.SystemOne, 400, []byte(`{"error":{"code":"safety","message":"blocked"}}`))
				if err != nil || classified.Status != 400 || classified.Code != "content_blocked" {
					t.Errorf("error %d/%d: %+v %v", i, n, classified, err)
					return
				}
				result, err := TranslateResponse(protocol.GeminiDecisions, protocol.SystemOne, "gemini-decision-1",
					Capabilities{ExactModel: true},
					[]byte(`{"model":"build","input":"x","questions":{"q":{"type":"noul","instructions":"?"}}}`),
					[]byte(`{"answers":{"q":{"type":"noul","noul":0.5,"confidence":0.5}}}`))
				if err != nil || result.Status != 200 || len(result.Body) == 0 {
					t.Errorf("response %d/%d: %+v %v", i, n, result, err)
					return
				}
			}
		}(i)
	}
	wg.Wait()
}
