package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"sluice/internal/credentials"
	"sluice/internal/privacy"
	"sluice/internal/strictselection"
)

func strictMediaBody(model string, media bool) json.RawMessage {
	content := `"synthetic strict prompt"`
	if media {
		content = `[{"type":"text","text":"inspect this"},{"type":"image_url","image_url":{"url":"https://media.example.test/pixel.png"}}]`
	}
	return json.RawMessage(`{"model":"` + model + `","messages":[{"role":"user","content":` + content + `}]}`)
}

func strictMediaClaim(t *testing.T, a *strictselection.Authority, pair strictselection.ScopeRevision, root, endpoint string, d *Dispatcher) strictselection.ClaimResult {
	t.Helper()
	claimed, err := a.Claim(context.Background(), pair.Capability, strictselection.ClaimInput{
		Session: "strict-session", HumanRoot: root, Endpoint: endpoint, Model: endpoint,
	}, d)
	if err != nil {
		t.Fatal(err)
	}
	return claimed
}

// TestStrictDispatchAppliesTheFrozenMediaPermission proves strict dispatch
// applies the same opaque-media permission as the ordinary masking pipeline to
// the final outgoing body. A denied media turn is terminal before any send;
// ordinary text and an explicitly permitted media body stay dispatchable.
func TestStrictDispatchAppliesTheFrozenMediaPermission(t *testing.T) {
	for _, tc := range []struct {
		name       string
		media      bool
		allow      bool
		wantStatus int
		wantSend   bool
		wantCode   string
	}{
		{name: "text stays dispatchable", media: false, allow: false, wantStatus: http.StatusOK, wantSend: true},
		{name: "media is denied by default", media: true, allow: false, wantStatus: http.StatusBadRequest, wantCode: privacy.CodeBlocked},
		{name: "explicit media permission allows", media: true, allow: true, wantStatus: http.StatusOK, wantSend: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls, lookups int
			var sentBody string
			d, _, _, _, runtime := hotMediaHarnessRT(t, seams{
				resolveCredential: func(_ context.Context, _ credentials.Ref) (string, error) {
					lookups++
					return "synthetic-key", nil
				},
				roundTrip: hotRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					calls++
					raw, _ := io.ReadAll(r.Body)
					sentBody = string(raw)
					return hotResponse(200, hotOK), nil
				}),
			})
			mediaAppPrivacy(t, d, false, tc.allow, nil)
			a := strictselection.NewAuthority()
			pair, err := a.Register("opencode-1", "/workspace")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := a.SetSelection(pair.Scope.ID, 0, "deepseek", "a", "deepseek", runtime.Load()); err != nil {
				t.Fatal(err)
			}
			claimed := strictMediaClaim(t, a, pair, "prompt-media", "deepseek", d)
			lookups = 0
			recorder := httptest.NewRecorder()
			err = d.DispatchStrict(context.Background(), recorder, strictRC(), sessionHeader("strict-session"), strictMediaBody("deepseek", tc.media), a, claimed.Handle)
			if tc.wantSend {
				if err != nil || recorder.Code != tc.wantStatus || calls != 1 {
					t.Fatalf("strict media dispatch = %v, status=%d calls=%d body=%s", err, recorder.Code, calls, recorder.Body.String())
				}
				if tc.media && !strings.Contains(sentBody, "https://media.example.test/pixel.png") {
					t.Fatalf("permitted media did not reach the frozen target: %s", sentBody)
				}
				return
			}
			var appErr *Error
			if err == nil || !errors.As(err, &appErr) || appErr.Code != tc.wantCode || recorder.Code != tc.wantStatus {
				t.Fatalf("denied media = %v, status=%d body=%s", err, recorder.Code, recorder.Body.String())
			}
			if calls != 0 || lookups != 0 {
				t.Fatalf("denied media: sends=%d credential lookups=%d", calls, lookups)
			}
			if _, err := a.ResolveHandle(claimed.Handle); err == nil {
				t.Fatal("denied media left the binding active")
			}
			// A selection edit cannot revive the same human root through another
			// frozen target: the failed binding stays terminal.
			if _, err := a.SetSelection(pair.Scope.ID, 1, "deepseek", "b", "deepseek", runtime.Load()); err != nil {
				t.Fatal(err)
			}
			if _, err := a.Claim(context.Background(), pair.Capability, strictselection.ClaimInput{
				Session: "strict-session", HumanRoot: "prompt-media", Endpoint: "deepseek", Model: "deepseek",
			}, d); strictErrorCode(err) != strictselection.CodeBindingTerminal {
				t.Fatalf("media-denied root re-claim err = %v", err)
			}
		})
	}
}

// strictOverlayFreezer is a narrow boundary double: it freezes through the real
// dispatcher and then injects a route overlay exactly as the gateway overlay
// tests do, because the saved-document boundary itself refuses to manage
// messages.
type strictOverlayFreezer struct {
	base strictselection.Freezer
	body map[string]json.RawMessage
}

func (f strictOverlayFreezer) Freeze(ctx context.Context, endpoint, provider string) (strictselection.Frozen, error) {
	frozen, err := f.base.Freeze(ctx, endpoint, provider)
	if err != nil {
		return frozen, err
	}
	frozen.Route.EndpointBody = f.body
	return frozen, nil
}

// TestStrictDispatchRejectsMediaIntroducedByTheFrozenOverlay proves the check
// runs on the final assembled body after preset/overlay/protocol preparation,
// not only on the client text body.
func TestStrictDispatchRejectsMediaIntroducedByTheFrozenOverlay(t *testing.T) {
	var calls int
	d, _, _, _, runtime := hotMediaHarnessRT(t, seams{
		roundTrip: hotRoundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++
			return hotResponse(200, hotOK), nil
		}),
	})
	mediaAppPrivacy(t, d, false, false, nil)
	a := strictselection.NewAuthority()
	pair, err := a.Register("opencode-1", "/workspace")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.SetSelection(pair.Scope.ID, 0, "deepseek", "a", "deepseek", runtime.Load()); err != nil {
		t.Fatal(err)
	}
	overlay := strictOverlayFreezer{
		base: d,
		body: map[string]json.RawMessage{"messages": json.RawMessage(
			`[{"role":"user","content":[{"type":"text","text":"overlay"},{"type":"image_url","image_url":{"url":"https://media.example.test/overlay.png"}}]}]`)},
	}
	claimed, err := a.Claim(context.Background(), pair.Capability, strictselection.ClaimInput{
		Session: "strict-session", HumanRoot: "prompt-overlay", Endpoint: "deepseek", Model: "deepseek",
	}, overlay)
	if err != nil {
		t.Fatal(err)
	}
	body := json.RawMessage(`{"model":"deepseek","messages":[{"role":"user","content":"plain client text"}]}`)
	recorder := httptest.NewRecorder()
	err = d.DispatchStrict(context.Background(), recorder, strictRC(), sessionHeader("strict-session"), body, a, claimed.Handle)
	var appErr *Error
	if err == nil || !errors.As(err, &appErr) || appErr.Code != privacy.CodeBlocked || recorder.Code != http.StatusBadRequest {
		t.Fatalf("overlay media = %v, status=%d body=%s", err, recorder.Code, recorder.Body.String())
	}
	if calls != 0 {
		t.Fatalf("overlay media reached the upstream %d times", calls)
	}
	if _, err := a.ResolveHandle(claimed.Handle); err == nil {
		t.Fatal("overlay media left the binding active")
	}
}
