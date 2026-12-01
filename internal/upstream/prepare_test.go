package upstream

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"

	"sluice/internal/configured"
)

func TestCredentialsRemainBoundToTheirTargets(t *testing.T) {
	for _, id := range []string{"a", "b"} {
		r := configured.Route{API: "openai-compatible", BaseURL: "https://" + id + ".example.invalid/v1", UpstreamModel: "model-" + id, Headers: map[string]string{"X-Session": "{session}"}}
		body, err := AssembleBody(r, json.RawMessage(`{"model":"router","messages":[{"role":"user","content":"hi"}]}`))
		if err != nil {
			t.Fatal(err)
		}
		p, err := PrepareRequest(r, body, "KEY_"+id, "synthetic-hmac")
		if err != nil || p.URL != r.BaseURL+"/chat/completions" || p.Header.Get("Authorization") != "Bearer KEY_"+id || p.Header.Get("X-Session") != "synthetic-hmac" || !bytes.Contains(p.Body, []byte(`"model":"model-`+id+`"`)) {
			t.Fatal("cross-target credential/body", err)
		}
	}
}

func TestEndpointIsolationUnderParallelism(t *testing.T) {
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			base := fmt.Sprintf("https://p%d.example.invalid/v1", i)
			r := configured.Route{API: "openai-compatible", BaseURL: base, UpstreamModel: "same-model"}
			body, err := AssembleBody(r, json.RawMessage(`{"model":"router","messages":[{"role":"user","content":"hi"}]}`))
			if err != nil {
				t.Error(err)
				return
			}
			p, err := PrepareRequest(r, body, fmt.Sprintf("KEY_%d", i), "")
			if err != nil || p.URL != base+"/chat/completions" || p.Header.Get("Authorization") != fmt.Sprintf("Bearer KEY_%d", i) {
				t.Error("mutable endpoint/credential state", err)
			}
		}(i)
	}
	wg.Wait()
}

func TestPrepareErrorsDoNotLeakSentinels(t *testing.T) {
	const sentinel = "TEST_ONLY_PRIVATE_SENTINEL"
	r := configured.Route{API: "openai-compatible", BaseURL: "https://a.example.invalid/v1"}
	for _, body := range []string{`"` + sentinel + `"`, `{"` + sentinel + `":1,"` + sentinel + `":2}`, `{"secret":"` + sentinel + `"} garbage`} {
		_, err := PrepareRequest(r, json.RawMessage(body), sentinel, "")
		if err == nil || strings.Contains(err.Error(), sentinel) {
			t.Fatal("unsafe preparation error", err)
		}
	}
}
