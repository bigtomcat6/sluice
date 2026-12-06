package integration

// Real-Core replay for the four decision protocols. Every case enters through
// production data routing, selection, translation, relay and persistence; only
// the upstream is the owned loopback fake. The trusted per-fixture capability
// manifest is the single grant source, scoped to the exact route. Production
// has no grant surface.

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"sluice/internal/decisions"
	"sluice/internal/protocol"
)

const decisionSetupPath = conformanceRoot + "/setup/decision-routes.json"

type decisionGrant struct {
	Images             bool   `json:"images"`
	Structured         bool   `json:"structured"`
	Boxes              bool   `json:"boxes"`
	GeminiServingModel string `json:"gemini_serving_model"`
}

type decisionSetup struct {
	Format   int                      `json:"format"`
	Fixtures map[string]decisionGrant `json:"fixtures"`
}

func loadDecisionSetup(t testing.TB, known map[string]bool) decisionSetup {
	t.Helper()
	raw, err := os.ReadFile(decisionSetupPath)
	if err != nil {
		t.Fatalf("read decision setup: %v", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var setup decisionSetup
	if err := decoder.Decode(&setup); err != nil {
		t.Fatalf("decision setup: %v", err)
	}
	if setup.Format != 1 {
		t.Fatalf("decision setup format=%d", setup.Format)
	}
	for id := range setup.Fixtures {
		if !known[id] {
			t.Fatalf("decision setup entry %q is not a fixture", id)
		}
	}
	return setup
}

// registerDecisionGrant binds one manifest entry to the exact provider/model/
// protocol this fixture starts. The cleanup removes it so a later case cannot
// inherit an authorization.
func registerDecisionGrant(t *testing.T, f *protocolCoreFixture, caseID string, target protocol.ID, model string) {
	t.Helper()
	known := map[string]bool{}
	for _, entry := range loadConformanceInventory(t) {
		known[entry.id] = true
	}
	grant := loadDecisionSetup(t, known).Fixtures[caseID]
	caps := decisions.Capabilities{Images: grant.Images, Structured: grant.Structured, Boxes: grant.Boxes}
	caps.ExactModel = grant.GeminiServingModel != "" && grant.GeminiServingModel == model
	if grant.GeminiServingModel != "" && target != protocol.GeminiDecisions {
		t.Fatalf("%s pins a Gemini serving model on %s", caseID, target)
	}
	for _, provider := range []string{"target", "backup"} {
		restore := decisions.RegisterTestGrant(decisions.Route{
			EndpointID: protocolRouteID, ProviderID: provider, UpstreamModel: model, Protocol: target,
		}, caps)
		t.Cleanup(restore)
	}
}

func decisionClientBody(raw json.RawMessage, t *testing.T) []byte {
	t.Helper()
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		t.Fatal("decision client_body is empty")
	}
	if trimmed[0] == '"' {
		var text string
		if err := json.Unmarshal(trimmed, &text); err != nil {
			t.Fatalf("decision client_body string: %v", err)
		}
		return []byte(text)
	}
	return append([]byte(nil), trimmed...)
}

func decisionUpstreamReply(t *testing.T, f *protocolCoreFixture, status int, body string) {
	t.Helper()
	f.Upstream.SetReply(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	})
}

func runDecisionRequest(t *testing.T, c *conformanceRequestCase) {
	t.Helper()
	f := newProtocolCoreWithModel(t, c.Inbound, c.Target, c.UpstreamModel)
	registerDecisionGrant(t, f, c.ID, c.Target, c.UpstreamModel)
	// The request fixture asserts the outbound wire. Any valid HTTP reply keeps
	// the real relay moving; its content is not part of this case.
	decisionUpstreamReply(t, f, http.StatusInternalServerError, `{"error":{"code":"synthetic","message":"synthetic"}}`)
	status, _, raw := f.SendClient(t, c.Inbound, false, protocolSessionID, decisionClientBody(c.ClientBody, t))
	_ = status
	sends := f.Upstream.Sends()
	if len(sends) != 1 {
		t.Fatalf("upstream sends=%d want 1 body=%s", len(sends), raw)
	}
	send := sends[0]
	if send.URL != c.Expect.Path {
		t.Fatalf("upstream path=%q want %q", send.URL, c.Expect.Path)
	}
	for name, want := range c.Expect.Headers {
		want = strings.ReplaceAll(want, providerKeyPlaceholder, protocolProviderKey)
		if got := send.Header.Get(name); got != want {
			t.Fatalf("upstream header %s=%q want %q", name, got, want)
		}
	}
	for _, name := range c.Expect.AbsentHeaders {
		if conformanceUnexpectedHeader(send.Header, name) {
			t.Fatalf("upstream header %s=%q must be absent", name, send.Header.Values(name))
		}
	}
	requireConformanceJSON(t, "upstream body", send.Body, c.Expect.Body)
}

func runDecisionResponse(t *testing.T, c *conformanceResponseCase) {
	t.Helper()
	f := newProtocolCoreWithModel(t, c.Client, c.Upstream, c.UpstreamModel)
	registerDecisionGrant(t, f, c.ID, c.Upstream, c.UpstreamModel)
	decisionUpstreamReply(t, f, http.StatusOK, c.UpstreamBody)
	status, header, raw := f.SendClient(t, c.Client, false, protocolSessionID, decisionClientBody(c.ClientBody, t))
	if sends := f.Upstream.Sends(); len(sends) != 1 {
		t.Fatalf("upstream sends=%d want 1 status=%d body=%s stderr=%s", len(sends), status, raw, f.stderr.String())
	}
	if status != c.Expect.Status {
		t.Fatalf("client status=%d want %d body=%s", status, c.Expect.Status, raw)
	}
	if got := header.Get("Content-Type"); got != c.Expect.ContentType {
		t.Fatalf("client Content-Type=%q want %q", got, c.Expect.ContentType)
	}
	requireExactConformanceJSON(t, "client body", raw, c.Expect.Body)
}

func runDecisionError(t *testing.T, c *conformanceErrorCase) {
	t.Helper()
	f := newProtocolCoreWithModel(t, c.Client, c.Upstream, c.UpstreamModel)
	registerDecisionGrant(t, f, c.ID, c.Upstream, c.UpstreamModel)
	if c.Format == 2 {
		// Preflight: no upstream reply is installed, and a send would be visible.
		status, _, raw := f.SendClient(t, c.Client, false, protocolSessionID, decisionClientBody(c.ClientBody, t))
		if sends := f.Upstream.Sends(); len(sends) != 0 {
			t.Fatalf("preflight upstream sends=%d want 0", len(sends))
		}
		if status != c.Expect.Status {
			t.Fatalf("client status=%d want %d body=%s", status, c.Expect.Status, raw)
		}
		validateExactConformanceObject(t, c.ID, "client response", raw)
		envelope := conformanceErrorEnvelopeOf(t, c.Client, raw)
		if envelope.code != c.Expect.ErrorCode {
			t.Fatalf("client error code=%q want %q body=%s", envelope.code, c.Expect.ErrorCode, raw)
		}
		if c.Expect.ErrorMessage != nil && envelope.message != *c.Expect.ErrorMessage {
			t.Fatalf("client error message=%q want %q body=%s", envelope.message, *c.Expect.ErrorMessage, raw)
		}
		return
	}
	decisionUpstreamReply(t, f, c.UpstreamStatus, c.UpstreamBody)
	status, _, raw := f.SendClient(t, c.Client, false, protocolSessionID, decisionClientBody(c.ClientBody, t))
	if sends := f.Upstream.Sends(); len(sends) != 1 {
		t.Fatalf("upstream sends=%d want 1 status=%d body=%s stderr=%s", len(sends), status, raw, f.stderr.String())
	}
	if status != c.Expect.Status {
		t.Fatalf("client status=%d want %d body=%s", status, c.Expect.Status, raw)
	}
	envelope := conformanceErrorEnvelopeOf(t, c.Client, raw)
	if c.Expect.ErrorCode != "" && envelope.code != c.Expect.ErrorCode {
		t.Fatalf("client error code=%q want %q body=%s", envelope.code, c.Expect.ErrorCode, raw)
	}
	if c.Expect.ErrorMessage != nil && envelope.message != *c.Expect.ErrorMessage {
		t.Fatalf("client error message=%q want %q body=%s", envelope.message, *c.Expect.ErrorMessage, raw)
	}
	for _, forbidden := range c.Expect.ForbiddenSubstrings {
		if bytes.Contains(raw, []byte(forbidden)) {
			t.Fatalf("client body leaked %q: %s", forbidden, raw)
		}
	}
}

func TestDecisionCapabilityGrantIsRequiredAndTargetScoped(t *testing.T) {
	var imageCase *conformanceRequestCase
	for _, c := range loadConformanceReplayCases(t) {
		if c.request != nil && c.id == "request-decision-gemini-decisions-to-openai-decisions-inline-png" {
			imageCase = c.request
			break
		}
	}
	if imageCase == nil {
		t.Fatal("image grant fixture is missing")
	}
	for _, tc := range []struct {
		name  string
		grant func(t *testing.T, f *protocolCoreFixture)
	}{
		{"no_grant", func(*testing.T, *protocolCoreFixture) {}},
		{"grant_on_other_target", func(t *testing.T, f *protocolCoreFixture) {
			restore := decisions.RegisterTestGrant(decisions.Route{
				EndpointID: protocolRouteID, ProviderID: "backup", UpstreamModel: imageCase.UpstreamModel, Protocol: imageCase.Target,
			}, decisions.Capabilities{Images: true})
			t.Cleanup(restore)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newProtocolCoreWithModel(t, imageCase.Inbound, imageCase.Target, imageCase.UpstreamModel)
			tc.grant(t, f)
			decisionUpstreamReply(t, f, http.StatusOK, `{"answers":{}}`)
			status, _, raw := f.SendClient(t, imageCase.Inbound, false, protocolSessionID, decisionClientBody(imageCase.ClientBody, t))
			if sends := f.Upstream.Sends(); len(sends) != 0 {
				t.Fatalf("ungranted image request sends=%d want 0", len(sends))
			}
			if status != http.StatusBadRequest {
				t.Fatalf("client status=%d want 400 body=%s", status, raw)
			}
			envelope := conformanceErrorEnvelopeOf(t, imageCase.Inbound, raw)
			if envelope.code != "unsupported_feature" {
				t.Fatalf("client error code=%q want unsupported_feature body=%s", envelope.code, raw)
			}
		})
	}
}

// TestDecisionDirectedPairCoverage makes the promised matrix explicit: every
// ordered cross-wire request pair is present, and each of the three new wires
// has a same-wire response case.
func TestDecisionDirectedPairCoverage(t *testing.T) {
	entries := loadConformanceInventory(t)
	requestPairs := map[[2]string]bool{}
	preflightPairs := map[[2]string]bool{}
	responsePairs := map[[2]string]bool{}
	for _, entry := range entries {
		if !strings.Contains(entry.id, "-decision-") {
			continue
		}
		var value struct {
			Inbound  string `json:"inbound"`
			Target   string `json:"target"`
			Upstream string `json:"upstream"`
			Client   string `json:"client"`
			Expect   struct {
				UpstreamSends *int `json:"upstream_sends"`
			} `json:"expect"`
		}
		if json.Unmarshal(entry.raw, &value) != nil {
			continue
		}
		if value.Inbound != "" {
			requestPairs[[2]string{value.Inbound, value.Target}] = true
		}
		if value.Upstream != "" {
			responsePairs[[2]string{value.Upstream, value.Client}] = true
		}
		if value.Client != "" && value.Expect.UpstreamSends != nil && *value.Expect.UpstreamSends == 0 {
			preflightPairs[[2]string{value.Client, value.Upstream}] = true
		}
	}
	wires := []string{"system-one", "openai-decisions", "gemini-decisions", "openrouter-decisions"}
	// OpenAI Decisions requires six usage counters in every successful reply.
	// These upstream schemas cannot express at least one of them, so admission
	// rejects the pair before any send instead of failing after a 2xx reply.
	usageBlocked := map[[2]string]bool{
		{"openai-decisions", "system-one"}:           true,
		{"openai-decisions", "gemini-decisions"}:     true,
		{"openai-decisions", "openrouter-decisions"}: true,
	}
	for _, from := range wires {
		for _, to := range wires {
			if from == to {
				continue
			}
			pair := [2]string{from, to}
			if usageBlocked[pair] {
				if !preflightPairs[pair] {
					t.Fatalf("missing preflight refusal for blocked pair %s -> %s", from, to)
				}
				continue
			}
			if !requestPairs[pair] {
				t.Fatalf("missing directed request pair %s -> %s", from, to)
			}
		}
	}
	for _, wire := range []string{"openai-decisions", "gemini-decisions", "openrouter-decisions"} {
		if !responsePairs[[2]string{wire, wire}] {
			t.Fatalf("missing new same-wire response case %s", wire)
		}
	}
}
