package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/privacy"
	"sluice/internal/routepolicy"
	"sluice/internal/store"
)

// instanceImageDispatchFixture marks both fixture models image-capable before
// the caller mutates one of them back to text-only or changes the route order.
func instanceImageDispatchFixture(t *testing.T, attempts int, rt http.RoundTripper, mutate func(*credentials.RouterDocument), options ...func(*seams)) (*Dispatcher, *store.Store) {
	t.Helper()
	return instanceDispatchFixtureDocument(t, attempts, func(doc *credentials.RouterDocument) {
		for i := range doc.Providers {
			for j := range doc.Providers[i].Models {
				if doc.Providers[i].Models[j].Spec != nil {
					doc.Providers[i].Models[j].Spec.Images = ptrBool(true)
				}
			}
		}
		if mutate != nil {
			mutate(doc)
		}
	}, rt, options...)
}

func imageDispatchRequest(t *testing.T, d *Dispatcher, session string) (*httptest.ResponseRecorder, error) {
	t.Helper()
	w := httptest.NewRecorder()
	raw := json.RawMessage(`{"model":"build","messages":[{"role":"user","content":[{"type":"text","text":"look"},{"type":"image_url","image_url":{"url":"https://media.example.test/red.png"}}]}]}`)
	return w, d.DispatchRequest(context.Background(), w, configured.RequestContext{Resource: "chat"}, http.Header{"X-Session-Id": {session}}, raw)
}

func imageEnvelope(t *testing.T, w *httptest.ResponseRecorder) (code, message string) {
	t.Helper()
	var envelope struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode error envelope: %v body=%s", err, w.Body.String())
	}
	return envelope.Error.Code, envelope.Error.Message
}

const deepseekImageRefusal = `{"error":{"message":"Failed to deserialize the JSON body into the target type: messages[1].content[1]: unknown variant ` + "`image_url`" + `"}}`

// A real image refusal on the first frozen target becomes a persisted failed
// attempt and the next image-capable target answers. The refused target is
// memory-marked for later requests, but its text path is not cooled.
func TestInstanceImageRefusalSwitchesToNextModel(t *testing.T) {
	var calls atomic.Int64
	var sent []string
	var logs strings.Builder
	d, st := instanceImageDispatchFixture(t, 2, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		var body struct {
			Model string `json:"model"`
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatal(err)
		}
		model := body.Model
		sent = append(sent, model)
		hasImage := bytes.Contains(raw, []byte(`"image_url"`))
		if model == "vendor/large" && hasImage {
			return hotResponse(http.StatusBadRequest, deepseekImageRefusal), nil
		}
		return instanceOK(model), nil
	}), func(doc *credentials.RouterDocument) {
		for i := range doc.Providers[0].Models {
			doc.Providers[0].Models[i].Spec.ContextLimit = 20000
		}
	})
	d.logger = newRequestLogger(&logs)
	w, err := imageDispatchRequest(t, d, "instance-image-switch")
	if err != nil || w.Code != http.StatusOK || calls.Load() != 2 || len(sent) != 2 || sent[0] != "vendor/large" || sent[1] != "vendor/small" {
		t.Fatalf("dispatch: status=%d calls=%d sent=%v err=%v body=%s", w.Code, calls.Load(), sent, err, w.Body.String())
	}
	waitCompletionIdle(t, d.queue)
	r, err := st.LoadTurnRequest(context.Background(), "00000000000000000000000000000001")
	if err != nil {
		t.Fatal(err)
	}
	if r.Status != "completed" || r.AttemptCount != 2 || r.EffectiveUpstream == nil || *r.EffectiveUpstream != "vendor/small" {
		t.Fatalf("terminal = %+v", r)
	}
	// The refused send persists its attempt but no skip row: evidence is
	// memory-only and the switch itself is already visible in the attempts.
	if r.FailoverSkips != "" {
		t.Fatalf("image refusal wrote a skip row: %s", r.FailoverSkips)
	}
	attempts, err := st.ReadAttempts(context.Background(), r.RequestID)
	if err != nil || len(attempts) != 2 {
		t.Fatalf("attempts = %+v err=%v", attempts, err)
	}
	if attempts[0].Status != "failed" || attempts[0].ErrorCode == nil || *attempts[0].ErrorCode != "image_refused" || attempts[0].UpstreamStatus == nil || *attempts[0].UpstreamStatus != http.StatusBadRequest || attempts[0].DispatchStarted == nil || !*attempts[0].DispatchStarted {
		t.Fatalf("refused attempt row = %+v", attempts[0])
	}
	if attempts[1].Status != "completed" || attempts[1].Model != "small" {
		t.Fatalf("recovered attempt row = %+v", attempts[1])
	}
	api, err := historyForControl(st, "image-test", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	detail, err := api.Detail(context.Background(), r.RequestID)
	if err != nil {
		t.Fatal(err)
	}
	var cli bytes.Buffer
	printRequestDetail(&cli, buildRequestDetailView(detail))
	if !strings.Contains(cli.String(), "upstream_http=400 status=failed error=image_refused") || detail.Attempts[0].UpstreamError != nil || len(detail.Skips) != 0 {
		t.Fatalf("CLI history lost the refusal or fabricated a skip: %s", cli.String())
	}
	refusals := d.RuntimeImageRefusals()
	if len(refusals) != 1 || refusals[0].Provider != "fake" || refusals[0].Model != "large" || refusals[0].UpstreamModel != "vendor/large" || refusals[0].FirstRefusedAt.IsZero() {
		t.Fatalf("runtime refusals = %+v", refusals)
	}
	if !strings.Contains(logs.String(), "instance cannot read images") {
		t.Fatalf("missing first-refusal WARN: %s", logs.String())
	}

	// A later image request proves the memory-only marker became a zero-send
	// target skip with both provider and model identity.
	second := httptest.NewRecorder()
	secondErr := d.DispatchRequest(context.Background(), second, configured.RequestContext{Resource: "chat"}, http.Header{"X-Session-Id": {"instance-image-second"}}, json.RawMessage(`{"model":"build","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://media.example.test/red.png"}}]}]}`))
	if secondErr != nil || second.Code != http.StatusOK {
		t.Fatalf("second image request: status=%d err=%v body=%s", second.Code, secondErr, second.Body.String())
	}
	secondRow, loadErr := st.LoadTurnRequest(context.Background(), "00000000000000000000000000000002")
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	var skips []store.FailoverSkip
	if err := json.Unmarshal([]byte(secondRow.FailoverSkips), &skips); err != nil || len(skips) != 1 {
		t.Fatalf("second request skips=%q err=%v", secondRow.FailoverSkips, err)
	}
	if skips[0].Provider != "fake" || skips[0].Model != "large" || skips[0].Reason != store.SkipReasonImageRefused {
		t.Fatalf("second request skip=%+v", skips[0])
	}

	// Text-only requests still reach the image-refused target: this is memory
	// evidence, not provider cooling.
	text := httptest.NewRecorder()
	textErr := d.DispatchRequest(context.Background(), text, configured.RequestContext{Resource: "chat"}, http.Header{"X-Session-Id": {"instance-image-text"}}, json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"text only"}]}`))
	if textErr != nil || text.Code != http.StatusOK || !strings.Contains(text.Body.String(), "OK") {
		t.Fatalf("text after image refusal: status=%d err=%v body=%s", text.Code, textErr, text.Body.String())
	}
}

func TestInstanceImageAllRefusedIsUnsupportedContent(t *testing.T) {
	// Attempts=2 but only one image-capable model is reachable: the second
	// target is text-only and is filtered before any send.
	var calls atomic.Int64
	d, st := instanceImageDispatchFixture(t, 2, roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return hotResponse(http.StatusBadRequest, deepseekImageRefusal), nil
	}), func(doc *credentials.RouterDocument) {
		doc.Providers[0].Models[1].Spec.Images = ptrBool(false)
	})
	w, err := imageDispatchRequest(t, d, "instance-image-all-refused")
	if err == nil && w.Code != http.StatusBadRequest {
		t.Fatalf("status=%d err=%v", w.Code, err)
	}
	code, message := imageEnvelope(t, w)
	if code != gateway.CodeUnsupportedContent || !strings.Contains(message, "no instance that supports images") || !strings.Contains(message, "upstream") {
		t.Fatalf("terminal code=%q message=%q", code, message)
	}
	if calls.Load() != 1 {
		t.Fatalf("sends=%d, want only the declared image-capable target", calls.Load())
	}
	waitCompletionIdle(t, d.queue)
	r, loadErr := st.LoadTurnRequest(context.Background(), "00000000000000000000000000000001")
	if loadErr != nil || r.Status != "failed" || r.AttemptCount != 1 {
		t.Fatalf("request = %+v err=%v", r, loadErr)
	}
	var skips []store.FailoverSkip
	if err := json.Unmarshal([]byte(r.FailoverSkips), &skips); err != nil || len(skips) != 1 ||
		skips[0].Provider != "fake" || skips[0].Model != "small" || skips[0].Reason != store.SkipReasonImageUnsupported {
		t.Fatalf("admission image skip=%q err=%v", r.FailoverSkips, err)
	}
	attempts, _ := st.ReadAttempts(context.Background(), r.RequestID)
	if len(attempts) != 1 || attempts[0].Status != "failed" || attempts[0].Model != "large" {
		t.Fatalf("attempts=%+v", attempts)
	}
}

func TestInstanceImageMixedFailuresKeepOrdinaryError(t *testing.T) {
	// The image refusal happens first, then an ordinary 503 on the only other
	// image-capable target. Exhaustion must report the 503, not the earlier
	// image refusal.
	d, _ := instanceImageDispatchFixture(t, 2, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if dispatchedModel(t, r) == "vendor/large" {
			return hotResponse(http.StatusBadRequest, deepseekImageRefusal), nil
		}
		return hotResponse(http.StatusServiceUnavailable, `{}`), nil
	}), nil)
	w, err := imageDispatchRequest(t, d, "instance-image-mixed")
	if err == nil && w.Code != http.StatusBadGateway {
		t.Fatalf("status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
	code, _ := imageEnvelope(t, w)
	if code != gateway.CodeUpstreamUnavailable {
		t.Fatalf("mixed terminal code=%q body=%s", code, w.Body.String())
	}
}

func TestInstanceImageRefusalAttemptsOneKeepsOriginalTargetAndReports(t *testing.T) {
	var calls atomic.Int64
	d, _ := instanceImageDispatchFixture(t, 1, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		return hotResponse(http.StatusBadRequest, deepseekImageRefusal), nil
	}), nil)
	w, err := imageDispatchRequest(t, d, "instance-image-attempts-one")
	if err == nil && w.Code != http.StatusBadRequest {
		t.Fatalf("status=%d err=%v", w.Code, err)
	}
	code, message := imageEnvelope(t, w)
	if code != gateway.CodeUnsupportedContent || !strings.Contains(message, "upstream") {
		t.Fatalf("terminal code=%q message=%q", code, message)
	}
	if calls.Load() != 1 {
		t.Fatalf("attempts=1 sent %d", calls.Load())
	}
}

func TestInstanceImageNoDeclaredCandidateIsUnsupportedBeforeSend(t *testing.T) {
	var calls atomic.Int64
	d, _ := instanceImageDispatchFixture(t, 2, roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return instanceOK("vendor/large"), nil
	}), func(doc *credentials.RouterDocument) {
		doc.Providers[0].Models[0].Spec.Images = ptrBool(false)
		doc.Providers[0].Models[1].Spec.Images = ptrBool(false)
	})
	w, err := imageDispatchRequest(t, d, "instance-image-none")
	if err == nil && w.Code != http.StatusBadRequest {
		t.Fatalf("status=%d err=%v", w.Code, err)
	}
	code, message := imageEnvelope(t, w)
	if code != gateway.CodeUnsupportedContent || !strings.Contains(message, "no instance that supports images") {
		t.Fatalf("terminal code=%q message=%q", code, message)
	}
	if calls.Load() != 0 {
		t.Fatalf("no-image link sent %d", calls.Load())
	}
}

func TestInstanceImageRefusalStatusesAndUnrelated400(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		message  string
		mark     bool
		switches bool
	}{
		{"422_not_multimodal", http.StatusUnprocessableEntity, `{"error":{"message":"Qwen3-32B is not a multimodal model"}}`, true, false},
		{"415_image_unsupported", http.StatusUnsupportedMediaType, `{"error":{"message":"image input is not supported"}}`, true, false},
		// A plain request-shaped 400 now takes task C's one ordinary switch to
		// the next image-capable model; it still must not mark image blindness.
		{"400_unrelated", http.StatusBadRequest, `{"error":{"message":"You exceeded your current quota"}}`, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int64
			d, _ := instanceImageDispatchFixture(t, 2, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if calls.Add(1) == 1 {
					return hotResponse(tc.status, tc.message), nil
				}
				return instanceOK(dispatchedModel(t, r)), nil
			}), func(doc *credentials.RouterDocument) {
				// Keep both candidates eligible: the fixed 4096-token image
				// charge must fit the fixture's small declared windows.
				for i := range doc.Providers[0].Models {
					doc.Providers[0].Models[i].Spec.ContextLimit = 20000
				}
			})
			w, err := imageDispatchRequest(t, d, "instance-image-"+tc.name)
			if tc.mark {
				if err != nil || w.Code != http.StatusOK || calls.Load() != 2 {
					t.Fatalf("status=%d calls=%d err=%v body=%s", w.Code, calls.Load(), err, w.Body.String())
				}
				if got := d.RuntimeImageRefusals(); len(got) != 1 || got[0].Model != "large" {
					t.Fatalf("refusals=%+v", got)
				}
				return
			}
			if tc.switches {
				if err != nil || w.Code != http.StatusOK || calls.Load() != 2 {
					t.Fatalf("ordinary 400 switch: status=%d calls=%d err=%v body=%s", w.Code, calls.Load(), err, w.Body.String())
				}
				if got := d.RuntimeImageRefusals(); len(got) != 0 {
					t.Fatalf("ordinary 400 marked image blindness: %+v", got)
				}
				return
			}
			if err == nil && w.Code != http.StatusBadRequest {
				t.Fatalf("status=%d err=%v body=%s", w.Code, err, w.Body.String())
			}
			if code, _ := imageEnvelope(t, w); code != gateway.CodeUpstreamRejected {
				t.Fatalf("unrelated 400 changed category: %q body=%s", code, w.Body.String())
			}
			if calls.Load() != 1 {
				t.Fatalf("unrelated 400 sent %d", calls.Load())
			}
			if got := d.RuntimeImageRefusals(); len(got) != 0 {
				t.Fatalf("unrelated 400 marked image blindness: %+v", got)
			}
		})
	}
}

func TestInstanceImagePrivacyConsentStillGoverns(t *testing.T) {
	const url = "https://media.example.test/consent.png?cap=synthetic"
	var calls atomic.Int64
	d, _ := instanceImageDispatchFixture(t, 2, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		return instanceOK(dispatchedModel(t, r)), nil
	}), nil)
	policy, _ := privacyFixture(t, d, false, "")
	raw := json.RawMessage(`{"model":"build","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"` + url + `"}}]}]}`)
	denied := httptest.NewRecorder()
	deniedErr := d.DispatchRequest(context.Background(), denied, configured.RequestContext{Resource: "chat"}, http.Header{"X-Session-Id": {"instance-image-denied"}}, raw)
	if deniedErr == nil || denied.Code != http.StatusBadRequest || !strings.Contains(denied.Body.String(), "privacy_blocked") || calls.Load() != 0 {
		t.Fatalf("denied image: status=%d sends=%d err=%v body=%s", denied.Code, calls.Load(), deniedErr, denied.Body.String())
	}
	snap := policy.Inspect()
	snap.Settings.AllowOpaqueMedia = true
	if _, err := policy.Update(context.Background(), privacy.UpdateRequest{BaseRevision: snap.Revision, Settings: snap.Settings}); err != nil {
		t.Fatal(err)
	}
	allowed := httptest.NewRecorder()
	allowedErr := d.DispatchRequest(context.Background(), allowed, configured.RequestContext{Resource: "chat"}, http.Header{"X-Session-Id": {"instance-image-allowed"}}, raw)
	if allowedErr != nil || allowed.Code != http.StatusOK || calls.Load() != 1 {
		t.Fatalf("allowed image: status=%d sends=%d err=%v body=%s", allowed.Code, calls.Load(), allowedErr, allowed.Body.String())
	}
}

// The public message is a fixed finite category. Upstream bytes can carry
// prompt, thinking or credential material and never reach the client, the
// server-side failure cache or a log line.
func TestInstanceImageRefusalPublicTextStaysFinite(t *testing.T) {
	const (
		promptEcho     = "SYNTH_PROMPT_ECHO_51"
		thinkingEcho   = "SYNTH_THINKING_ECHO_51"
		credentialEcho = "SYNTH_CREDENTIAL_ECHO_51"
	)
	refusal := `{"error":{"message":"` + credentialEcho + ` is not a multimodal model","echo":"` + promptEcho + ` ` + thinkingEcho + `"}}`
	var calls atomic.Int64
	var logs strings.Builder
	d, st := instanceImageDispatchFixture(t, 1, roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return hotResponse(http.StatusBadRequest, refusal), nil
	}), nil)
	d.logger = newRequestLogger(&logs)
	w, _ := imageDispatchRequest(t, d, "instance-image-finite")
	if calls.Load() != 1 || w.Code != http.StatusBadRequest {
		t.Fatalf("status=%d calls=%d body=%s", w.Code, calls.Load(), w.Body.String())
	}
	code, message := imageEnvelope(t, w)
	const want = "[fake] this link has no instance that supports images: the upstream model is not multimodal"
	if code != gateway.CodeUnsupportedContent || message != want {
		t.Fatalf("terminal code=%q message=%q, want %q", code, message, want)
	}
	for _, sentinel := range []string{promptEcho, thinkingEcho, credentialEcho} {
		if strings.Contains(w.Body.String(), sentinel) {
			t.Fatalf("response echoed %q: %s", sentinel, w.Body.String())
		}
		if strings.Contains(logs.String(), sentinel) {
			t.Fatalf("log echoed %q: %s", sentinel, logs.String())
		}
	}
	waitCompletionIdle(t, d.queue)
	row, err := st.LoadTurnRequest(context.Background(), "00000000000000000000000000000001")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := st.UpstreamFailure(row.RequestID, 1); ok {
		t.Fatal("image refusal entered the server-side upstream failure cache")
	}
}

// A format, size or content-policy rejection is not a statement about the
// model's image capability: it must keep the ordinary upstream error path and
// never mark the whole instance as blind.
func TestInstanceImageFormatContentAndSizeRefusalsDoNotMark(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		message string
	}{
		{"content_policy", http.StatusBadRequest, `{"error":{"message":"This model does not support image input: content policy violation"}}`},
		{"image_format", http.StatusUnsupportedMediaType, `{"error":{"message":"image input is not supported: image format is invalid"}}`},
		{"image_size", http.StatusUnprocessableEntity, `{"error":{"message":"image input is not supported: image size exceeds the maximum"}}`},
		{"pixel_width", http.StatusBadRequest, `{"error":{"message":"cannot process images above 8192 pixels wide"}}`},
		{"file_format", http.StatusBadRequest, `{"error":{"message":"does not accept images in TIFF"}}`},
		{"variant_elsewhere", http.StatusBadRequest, `{"error":{"message":"unknown variant image for mode, expected cover or fill"}}`},
		{"invalid_bytes", http.StatusBadRequest, `{"error":{"message":"unknown variant ` + "`image_url`" + `: invalid image data"}}`},
		{"safety_system", http.StatusBadRequest, `{"error":{"message":"image content is not allowed by the safety system"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int64
			d, _ := instanceImageDispatchFixture(t, 2, roundTripFunc(func(*http.Request) (*http.Response, error) {
				calls.Add(1)
				return hotResponse(tc.status, tc.message), nil
			}), nil)
			w, err := imageDispatchRequest(t, d, "instance-image-nonmodel-"+tc.name)
			if err == nil && w.Code != tc.status {
				t.Fatalf("status=%d err=%v body=%s", w.Code, err, w.Body.String())
			}
			if code, _ := imageEnvelope(t, w); code != gateway.CodeUpstreamRejected {
				t.Fatalf("format/content/size refusal changed category: %q body=%s", code, w.Body.String())
			}
			if calls.Load() != 1 {
				t.Fatalf("format/content/size refusal sent %d targets", calls.Load())
			}
			if got := d.RuntimeImageRefusals(); len(got) != 0 {
				t.Fatalf("format/content/size refusal marked image blindness: %+v", got)
			}
		})
	}
}

func TestInstanceImageContextAndUnknownFieldTakePrecedence(t *testing.T) {
	for _, tc := range []struct{ name, body, code string }{
		{"context", `{"error":{"code":"context_length_exceeded","message":"This model does not support image input"}}`, gateway.CodeContextLengthExceeded},
		{"content", `{"error":{"code":"content_policy_violation","message":"This model does not support image input"}}`, gateway.CodeUpstreamRejected},
		{"quota", `{"error":{"code":"insufficient_quota","message":"This model does not support image input"}}`, gateway.CodeUpstreamRejected},
		{"unknown_field", `{"error":{"message":"This model does not support image input","code":"unsupported_parameter","param":"prompt_cache_key"}}`, gateway.CodeUpstreamRejected},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int64
			d, _ := instanceImageDispatchFixture(t, 2, roundTripFunc(func(*http.Request) (*http.Response, error) {
				calls.Add(1)
				return hotResponse(http.StatusBadRequest, tc.body), nil
			}), nil)
			w := httptest.NewRecorder()
			raw := json.RawMessage(`{"model":"build","prompt_cache_key":"synthetic","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://media.example.test/synthetic.png"}}]}]}`)
			_ = d.DispatchRequest(context.Background(), w, configured.RequestContext{Resource: "chat"}, http.Header{"X-Session-Id": {"precedence-" + tc.name}}, raw)
			code, _ := imageEnvelope(t, w)
			if w.Code != 400 || code != tc.code || calls.Load() != 1 || len(d.RuntimeImageRefusals()) != 0 {
				t.Fatalf("precedence: status=%d calls=%d refusals=%+v body=%s", w.Code, calls.Load(), d.RuntimeImageRefusals(), w.Body.String())
			}
		})
	}
}

func TestInstanceImageAdmissionTerminalHasDurableID(t *testing.T) {
	for _, learned := range []bool{false, true} {
		t.Run(fmt.Sprint(learned), func(t *testing.T) {
			var calls, lookups atomic.Int64
			d, st := instanceImageDispatchFixture(t, 2, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls.Add(1)
				raw, readErr := io.ReadAll(r.Body)
				if readErr != nil {
					t.Fatal(readErr)
				}
				if bytes.Contains(raw, []byte(`"image_url"`)) {
					return hotResponse(http.StatusBadRequest, deepseekImageRefusal), nil
				}
				return instanceOK("vendor/large"), nil
			}), func(doc *credentials.RouterDocument) {
				for i := range doc.Providers[0].Models {
					doc.Providers[0].Models[i].Spec.Images = ptrBool(learned)
					doc.Providers[0].Models[i].Spec.ContextLimit = 20000
				}
			}, func(s *seams) {
				s.resolveCredential = func(context.Context, credentials.Ref) (string, error) {
					lookups.Add(1)
					return "synthetic-image-key", nil
				}
			})
			if learned {
				_, _ = imageDispatchRequest(t, d, "mark-refusals")
				if len(d.RuntimeImageRefusals()) != 2 {
					t.Fatalf("missing refused target fixture: %+v", d.RuntimeImageRefusals())
				}
			}
			text := httptest.NewRecorder()
			const sessionID = "terminal-image-session"
			if err := d.DispatchRequest(context.Background(), text, configured.RequestContext{Resource: "chat"}, http.Header{"X-Session-Id": {sessionID}}, json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"text"}]}`)); err != nil {
				t.Fatal(err)
			}
			waitCompletionIdle(t, d.queue)
			before := d.router.Observations()
			sends := calls.Load()
			reads := lookups.Load()
			w, err := imageDispatchRequest(t, d, sessionID)
			var reply struct {
				Error struct {
					ID string `json:"request_id"`
				}
			}
			if err == nil || w.Code != 400 || json.Unmarshal(w.Body.Bytes(), &reply) != nil || reply.Error.ID == "" {
				t.Fatalf("missing admission trace ID: status=%d err=%v body=%s", w.Code, err, w.Body.String())
			}
			detail, err := st.ReadHistoryDetail(context.Background(), reply.Error.ID)
			if err != nil || detail.Request.Status != "failed" || detail.Request.FinishedAtMS == nil || detail.Request.AttemptCount != 0 || len(detail.Attempts) != 0 || detail.Request.DispatchStarted == nil || *detail.Request.DispatchStarted || calls.Load() != sends || lookups.Load() != reads {
				t.Fatalf("terminal trace: %+v err=%v sends=%d", detail, err, calls.Load()-sends)
			}
			reason := store.SkipReasonImageUnsupported
			if learned {
				reason = store.SkipReasonImageRefused
			}
			skips := parseSkips(t, detail.Request.FailoverSkips)
			if len(skips) != 2 || skips[0].Provider != "fake" || skips[0].Model != "large" || skips[0].Reason != reason || skips[1].Provider != "fake" || skips[1].Model != "small" || skips[1].Reason != reason {
				t.Fatalf("target trace: %+v", skips)
			}
			if after := d.router.Observations(); !reflect.DeepEqual(before, after) {
				t.Fatalf("image rejection changed live observations: before=%+v after=%+v", before, after)
			}
			api, err := historyForControl(st, "image-test", time.Now)
			if err != nil {
				t.Fatal(err)
			}
			projected, err := api.Detail(context.Background(), reply.Error.ID)
			if err != nil || len(projected.Skips) != 2 || projected.DispatchStarted == nil || *projected.DispatchStarted {
				t.Fatalf("control detail lost terminal trace: %+v err=%v", projected, err)
			}
		})
	}
}

func TestInstanceImageSixteenSkipsDoNotBlockSeventeenthCandidate(t *testing.T) {
	var calls atomic.Int64
	d, st := instanceImageDispatchFixture(t, 2, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		return instanceOK(dispatchedModel(t, r)), nil
	}), func(doc *credentials.RouterDocument) {
		var members []routepolicy.Card
		for i := range store.MaxFailoverSkips {
			model := fmt.Sprintf("image-off-%02d", i)
			doc.Models = append(doc.Models, credentials.RouterModel{ID: model, ContextLimit: 20000, OutputLimit: 500})
			doc.Providers[0].Models = append(doc.Providers[0].Models, credentials.RouterProviderModel{Model: model, Upstream: model, Spec: &credentials.RouterInstanceSpec{ContextLimit: 20000, OutputLimit: 500}})
			members = append(members, routepolicy.Card{Provider: "fake", Model: model})
		}
		doc.Groups = []routepolicy.Group{{ID: "text-only", Name: "Text only", Kind: routepolicy.KindFailover, SpecMode: routepolicy.SpecModeMin, Members: members}}
		doc.Links[0].Route = []routepolicy.Card{{Group: "text-only"}, {Provider: "fake", Model: "small"}}
	})
	w, err := imageDispatchRequest(t, d, "sixteen-image-skips")
	if err != nil || w.Code != http.StatusOK || calls.Load() != 1 {
		t.Fatalf("image skips blocked candidate 17: status=%d sends=%d err=%v body=%s", w.Code, calls.Load(), err, w.Body.String())
	}
	waitCompletionIdle(t, d.queue)
	detail, err := st.ReadHistoryDetail(context.Background(), fmt.Sprintf("%032x", 1))
	if err != nil || len(detail.Attempts) != 1 || detail.Attempts[0].Model != "small" || len(parseSkips(t, detail.Request.FailoverSkips)) != store.MaxFailoverSkips {
		t.Fatalf("candidate 17 trace: %+v err=%v", detail, err)
	}
}

const parallelToolImageBody = `{"model":"build","messages":[` +
	`{"role":"user","content":"look"},` +
	`{"role":"assistant","content":null,"tool_calls":[` +
	`{"id":"one","type":"function","function":{"name":"f","arguments":"{}"}},` +
	`{"id":"two","type":"function","function":{"name":"g","arguments":"{}"}}]},` +
	`{"role":"tool","tool_call_id":"one","content":[{"type":"image_url","image_url":{"url":"https://media.example.test/parallel-one.png"}}]},` +
	`{"role":"tool","tool_call_id":"two","content":[{"type":"image_url","image_url":{"url":"https://media.example.test/parallel-two.png"}}]}]}`

type parallelToolMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	ToolCallID string          `json:"tool_call_id"`
}

func parallelToolMessages(t *testing.T, raw []byte) []parallelToolMessage {
	t.Helper()
	var body struct {
		Messages []parallelToolMessage `json:"messages"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("decode sent body: %v", err)
	}
	return body.Messages
}

// The real fake send carries one synthetic user message after both results of
// the parallel batch, keeps the moved bytes exactly once and preserves the
// original continuation turn kind.
func TestInstanceImageParallelToolImagesSendAfterBatch(t *testing.T) {
	var sent []byte
	d, st := instanceImageDispatchFixture(t, 2, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		sent = raw
		return instanceOK("vendor/large"), nil
	}), nil)
	w := httptest.NewRecorder()
	err := d.DispatchRequest(context.Background(), w, configured.RequestContext{Resource: "chat"},
		http.Header{"X-Session-Id": {"instance-image-parallel-tools"}}, json.RawMessage(parallelToolImageBody))
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("dispatch: status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
	messages := parallelToolMessages(t, sent)
	if len(messages) != 5 {
		t.Fatalf("sent messages=%d: %s", len(messages), sent)
	}
	var roles []string
	for _, message := range messages {
		roles = append(roles, message.Role)
	}
	if strings.Join(roles, ",") != "user,assistant,tool,tool,user" {
		t.Fatalf("sent roles=%v", roles)
	}
	if bytes.Contains(messages[2].Content, []byte("parallel-one.png")) ||
		bytes.Contains(messages[3].Content, []byte("parallel-two.png")) {
		t.Fatalf("tool batch kept its images: %s %s", messages[2].Content, messages[3].Content)
	}
	merged := string(messages[4].Content)
	first, second := strings.Index(merged, "parallel-one.png"), strings.Index(merged, "parallel-two.png")
	if first < 0 || second < 0 || first > second {
		t.Fatalf("parallel images not in one ordered user message: %s", merged)
	}
	if strings.Count(string(sent), "parallel-one.png") != 1 || strings.Count(string(sent), "parallel-two.png") != 1 {
		t.Fatalf("parallel tool images were duplicated or dropped: %s", sent)
	}
	waitCompletionIdle(t, d.queue)
	row, loadErr := st.LoadTurnRequest(context.Background(), "00000000000000000000000000000001")
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	if row.TurnKind != "continuation" || row.AttemptCount != 1 {
		t.Fatalf("admitted turn=%q attempts=%d", row.TurnKind, row.AttemptCount)
	}
}

// The opaque-media gate sees the moved tool image exactly like a user image.
func TestInstanceImageParallelToolImagesOpaqueGate(t *testing.T) {
	var calls atomic.Int64
	d, _ := instanceImageDispatchFixture(t, 2, roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return instanceOK("vendor/large"), nil
	}), nil)
	policy, _ := privacyFixture(t, d, false, "")
	dispatch := func(session string) (*httptest.ResponseRecorder, error) {
		w := httptest.NewRecorder()
		err := d.DispatchRequest(context.Background(), w, configured.RequestContext{Resource: "chat"},
			http.Header{"X-Session-Id": {session}}, json.RawMessage(parallelToolImageBody))
		return w, err
	}
	denied, deniedErr := dispatch("instance-image-parallel-denied")
	if deniedErr == nil || denied.Code != http.StatusBadRequest || !strings.Contains(denied.Body.String(), "privacy_blocked") || calls.Load() != 0 {
		t.Fatalf("denied parallel tool image: status=%d sends=%d err=%v body=%s", denied.Code, calls.Load(), deniedErr, denied.Body.String())
	}
	snap := policy.Inspect()
	snap.Settings.AllowOpaqueMedia = true
	if _, err := policy.Update(context.Background(), privacy.UpdateRequest{BaseRevision: snap.Revision, Settings: snap.Settings}); err != nil {
		t.Fatal(err)
	}
	allowed, allowedErr := dispatch("instance-image-parallel-allowed")
	if allowedErr != nil || allowed.Code != http.StatusOK || calls.Load() != 1 {
		t.Fatalf("allowed parallel tool image: status=%d sends=%d err=%v body=%s", allowed.Code, calls.Load(), allowedErr, allowed.Body.String())
	}
}

// When every frozen instance target is filtered before a send, the request row
// still carries the exact target-scoped image skip and a provider skip, with
// zero attempts and no upstream call.
func TestInstanceImageAllFilteredKeepsTargetSkipQueryable(t *testing.T) {
	var calls atomic.Int64
	d, st := instanceImageDispatchFixture(t, 2, roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return instanceOK("vendor/large"), nil
	}), func(doc *credentials.RouterDocument) {
		doc.Providers[0].Models[1].Spec.Images = ptrBool(false)
	})
	// The only image-capable target is health-cooling. Admission still creates
	// the row; the scan then filters every target without a send.
	coolingProvider(t, d, "fake", "large", providerKey("fake"), "60")
	w, err := imageDispatchRequest(t, d, "instance-image-all-filtered")
	if err == nil && w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
	if calls.Load() != 0 {
		t.Fatalf("all-filtered request sent %d targets", calls.Load())
	}
	waitCompletionIdle(t, d.queue)
	row, loadErr := st.LoadTurnRequest(context.Background(), "00000000000000000000000000000001")
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	attempts, attemptErr := st.ReadAttempts(context.Background(), row.RequestID)
	if attemptErr != nil || len(attempts) != 0 || row.AttemptCount != 0 {
		t.Fatalf("all-filtered attempts=%+v count=%d err=%v", attempts, row.AttemptCount, attemptErr)
	}
	skips := parseSkips(t, row.FailoverSkips)
	var targetSkip, providerSkip bool
	for _, skip := range skips {
		if skip.Provider != "fake" {
			continue
		}
		if skip.Model == "small" && skip.Reason == store.SkipReasonImageUnsupported {
			targetSkip = true
		}
		if skip.Model == "" && skip.Reason == store.SkipReasonCooling {
			providerSkip = true
		}
	}
	if !targetSkip || !providerSkip {
		t.Fatalf("queryable skips=%+v raw=%s", skips, row.FailoverSkips)
	}
}

func TestInstanceImageRefusalWordsOnTextRequestDoNotMark(t *testing.T) {
	var calls atomic.Int64
	d, _ := instanceImageDispatchFixture(t, 2, roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return hotResponse(http.StatusBadRequest, deepseekImageRefusal), nil
	}), nil)
	w := httptest.NewRecorder()
	err := d.DispatchRequest(context.Background(), w, configured.RequestContext{Resource: "chat"}, http.Header{"X-Session-Id": {"instance-image-text-refusal"}}, json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"text only"}]}`))
	if err == nil && w.Code != http.StatusBadRequest {
		t.Fatalf("status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
	code, _ := imageEnvelope(t, w)
	if code != gateway.CodeUpstreamRejected {
		t.Fatalf("text-only 400 changed category: %q body=%s", code, w.Body.String())
	}
	// The request carries no image, so the same text is an ordinary 400 and
	// takes task C's one switch to the second candidate; it still must not
	// become image-capability evidence.
	if calls.Load() != 2 {
		t.Fatalf("text-only 400 sent %d", calls.Load())
	}
	if got := d.RuntimeImageRefusals(); len(got) != 0 {
		t.Fatalf("text-only 400 marked image blindness: %+v", got)
	}
}
