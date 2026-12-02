package integration

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"sluice/internal/control"
	"sluice/internal/credentials"
)

const cloudflareAccountPath = "/client/v4/accounts/synthetic-account"

func TestSystemOneCoreCloudflareRoundTrip(t *testing.T) {
	f := systemOneNewCore(t)
	f.Configure(t, func(doc *credentials.RouterDocument) {
		p := &doc.Providers[0]
		p.BaseURL = f.Upstream.URL + cloudflareAccountPath
		p.SystemOneUpstreamFormat = "cloudflare-workers-ai"
		p.Models[0].Upstream = "typesafe/jev"
	})
	f.Restart(t) // The opt-in must survive the saved document and strict startup parsing.
	var config control.ConfigDocument
	if raw := mustControlRaw(t, f, http.MethodGet, "/api/v3/config"); json.Unmarshal(raw, &config) != nil ||
		config.RouterVersion != 6 || len(config.Providers) != 1 || config.Providers[0].SystemOneUpstreamFormat != "cloudflare-workers-ai" {
		t.Fatalf("saved configuration was not returned with the same version and format: %s", raw)
	}

	inner := systemOneAnswers("typesafe/jev", true)
	const privatePlatformMessage = "SYNTHETIC_PRIVATE_PLATFORM_MESSAGE"
	f.Upstream.SetReply(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.RequestURI() != cloudflareAccountPath+"/ai/run" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"result":`+string(inner)+`,"success":true,"errors":[],"messages":[{"message":"`+privatePlatformMessage+`"}]}`)
	})
	request := systemOneQuestions(systemOneNativeSecret)
	status, header, raw := f.systemOneNativeSend(t, request)
	requireClientSuccess(t, status, raw)
	requireJSONMedia(t, header)
	if !bytes.Equal(raw, inner) {
		t.Fatalf("client must receive only the unmodified decision result: %s", raw)
	}
	sends := f.Upstream.Sends()
	if len(sends) != 1 || sends[0].URL != cloudflareAccountPath+"/ai/run" {
		t.Fatalf("want one send to the configured account /ai/run endpoint, got %+v", sends)
	}
	if sends[0].Header.Get("Authorization") != "Bearer "+protocolProviderKey {
		t.Fatal("upstream did not receive the saved provider bearer")
	}
	requireDecisionAcceptJSON(t, sends[0].Header)
	requireNoOutboundIdentity(t, sends[0].Header)
	wire := systemOneMap(t, "Workers AI request", sends[0].Body)
	input := systemOneMap(t, "Workers AI input", wire["input"])
	original := systemOneMap(t, "client request", request)
	if len(wire) != 2 || string(wire["model"]) != `"typesafe/jev"` || len(input) != 2 ||
		!bytes.Equal(input["state"], original["state"]) || !bytes.Equal(input["questions"], original["questions"]) {
		t.Fatalf("incorrect Workers AI wrapping, wire model or raw input: %s", sends[0].Body)
	}
	got := obsWaitDetail(t, f, 1)
	if got.item.Status != "completed" || got.item.AttemptCount != 1 || got.detail.ResponseModel == nil ||
		got.detail.ResponseModel.ReturnedModel != "typesafe/jev" || obsUsageStateValue(got.detail.Request.Usage.State) != "partial" {
		t.Fatalf("inner model or usage did not reach request observation: %+v", got.detail)
	}
	protocolSecurityAssertNoSecrets(t, "Core logs", []byte(f.stdout.String()+f.stderr.String()), privatePlatformMessage)
	protocolSecurityAssertNoSecrets(t, "history", mustHistoryRaw(t, f), privatePlatformMessage)

	// Remove the opt-in on the same account-shaped base. Neither the URL nor
	// the Jev model name alone selects the adapter.
	f.Configure(t, func(doc *credentials.RouterDocument) { doc.Providers[0].SystemOneUpstreamFormat = "" })
	setSystemOneReply(t, f, http.StatusOK, inner)
	status, _, raw = f.systemOneNativeSend(t, request)
	requireClientSuccess(t, status, raw)
	sends = f.Upstream.Sends()
	if len(sends) != 2 || sends[1].URL != cloudflareAccountPath+"/systemone" || !bytes.Equal(raw, inner) {
		t.Fatal("removing the explicit format must restore the ordinary System One wire")
	}
	bare := systemOneMap(t, "ordinary System One request", sends[1].Body)
	if len(bare) != 3 || string(bare["model"]) != `"typesafe/jev"` ||
		!bytes.Equal(bare["state"], original["state"]) || !bytes.Equal(bare["questions"], original["questions"]) {
		t.Fatalf("ordinary System One request was changed: %s", sends[1].Body)
	}
}

func TestSystemOneCoreCloudflareEnvelopeFailures(t *testing.T) {
	f := systemOneNewCore(t)
	systemOneConfigureRoute(t, f, 2, "cloudflare", "fallback")
	f.Configure(t, func(doc *credentials.RouterDocument) {
		doc.Providers[0].SystemOneUpstreamFormat = "cloudflare-workers-ai"
	})
	const secret = "SYNTHETIC_PRIVATE_PLATFORM_ERROR"
	inner := string(systemOneAnswers("typesafe/jev", true))
	for _, tc := range []struct{ name, body, code string }{
		{"success false", `{"success":false,"errors":[],"messages":["` + secret + `"],"result":` + inner + `}`, "upstream_unavailable"},
		{"errors with success true", `{"success":true,"errors":[{"code":42,"message":"` + secret + `"}],"result":` + inner + `}`, "upstream_unavailable"},
		{"missing result", `{"success":true,"errors":[],"messages":["` + secret + `"]}`, "upstream_protocol_mismatch"},
		{"duplicate success", `{"success":false,"success":true,"errors":[],"result":` + inner + `}`, "upstream_protocol_mismatch"},
		{"invalid inner answer", `{"success":true,"errors":[],"result":{"error":"` + secret + `"}}`, "upstream_protocol_mismatch"},
		{"bare answer is not an envelope", inner, "upstream_protocol_mismatch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := len(f.Upstream.Sends())
			setSystemOneReply(t, f, http.StatusOK, []byte(tc.body))
			status, _, raw := f.systemOneNativeSend(t, systemOneQuestions(secret))
			if status != http.StatusBadGateway || systemOneErrorCode(t, raw) != tc.code {
				t.Fatalf("expected sanitized 502 %s, got %d %s", tc.code, status, raw)
			}
			protocolSecurityAssertNoSecrets(t, "client error", raw, secret)
			sends := f.Upstream.Sends()
			if len(sends) != before+1 || sends[before].URL != "/cloudflare/ai/run" {
				t.Fatal("Cloudflare HTTP 200 envelope failure must not fall back")
			}
		})
	}
	protocolSecurityAssertNoSecrets(t, "Core logs", []byte(f.stdout.String()+f.stderr.String()), secret)
	protocolSecurityAssertNoSecrets(t, "history", mustHistoryRaw(t, f), secret)
}
