package privacy

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"testing"

	"sluice/internal/protocol"
	"sluice/internal/requestbudget"
)

// System One has no approved masking or restoration profile. When masking is
// enabled, only the existing local-provider exception may dispatch the raw
// decision body; every other target fails closed before a mapping lease or the
// generic conversation walker can run.
const systemOnePrivacySecret = "SYSTEM_ONE_PRIVACY_SECRET"

func systemOnePrivacyBody(secret string) []byte {
	return []byte(`{"model":"synthetic-wire-model","state":{"trace":"` + secret + `","note":"synthetic state"},"questions":{"first":{"type":"choice","instructions":"` + secret + `","criteria":{"a":"alpha","b":"beta"}},"second":{"type":"score","criteria":["one","two"]},"third":{"type":"noul"}}}`)
}

// assertNoDispatch proves a failed or blocked preparation exposes no body, hit,
// capture, restorer or mapping lease.
func assertNoDispatch(t *testing.T, prep *Prepared) {
	t.Helper()
	if prep == nil {
		t.Fatal("prepared is nil")
	}
	if body := prep.Body(); body != nil {
		t.Fatalf("blocked prepared exposed body bytes=%d", len(body))
	}
	if restorer := prep.Restorer(); restorer != nil {
		t.Fatal("blocked prepared exposed a restorer")
	}
	if hits := prep.Hits(); len(hits) != 0 {
		t.Fatalf("blocked prepared exposed hits=%d", len(hits))
	}
	if capture := prep.Capture(); capture.Len() != 0 || capture.SizeBytes() != 0 {
		t.Fatalf("blocked prepared exposed capture hits=%d bytes=%d", capture.Len(), capture.SizeBytes())
	}
	prep.mu.Lock()
	lease := prep.lease
	prep.mu.Unlock()
	if lease != nil {
		t.Fatal("blocked prepared holds a mapping lease")
	}
}

// assertRawDispatch proves a disabled or exempt preparation is the untouched
// input with no replacement, capture or restoration state.
func assertRawDispatch(t *testing.T, prep *Prepared, want []byte) {
	t.Helper()
	if prep == nil {
		t.Fatal("prepared is nil")
	}
	if body := prep.Body(); !bytes.Equal(body, want) {
		t.Fatalf("raw prepared changed body want=%d got=%d", len(want), len(body))
	}
	if restorer := prep.Restorer(); restorer != nil {
		t.Fatal("raw prepared exposed a restorer")
	}
	if hits := prep.Hits(); len(hits) != 0 {
		t.Fatalf("raw prepared exposed hits=%d", len(hits))
	}
	if capture := prep.Capture(); capture.Len() != 0 || capture.SizeBytes() != 0 {
		t.Fatalf("raw prepared exposed capture hits=%d bytes=%d", capture.Len(), capture.SizeBytes())
	}
	prep.mu.Lock()
	lease := prep.lease
	prep.mu.Unlock()
	if lease != nil {
		t.Fatal("raw prepared holds a mapping lease")
	}
}

// closePreparedTwice proves the existing Prepared lifecycle still closes every
// path, including a blocked decision, and drops all request state.
func closePreparedTwice(t *testing.T, prep *Prepared) {
	t.Helper()
	prep.Close()
	prep.Close()
	if body := prep.Body(); body != nil {
		t.Fatalf("closed prepared exposed body bytes=%d", len(body))
	}
	if restorer := prep.Restorer(); restorer != nil {
		t.Fatal("closed prepared exposed a restorer")
	}
	if hits := prep.Hits(); len(hits) != 0 {
		t.Fatalf("closed prepared exposed hits=%d", len(hits))
	}
	if capture := prep.Capture(); capture.Len() != 0 || capture.SizeBytes() != 0 {
		t.Fatalf("closed prepared exposed capture hits=%d bytes=%d", capture.Len(), capture.SizeBytes())
	}
}

func prepareSystemOne(t *testing.T, fx *serviceFixture, p Policy, meta RequestMeta, body []byte) (*Prepared, error) {
	t.Helper()
	prep, err := fx.svc.PrepareProtocol(context.Background(), p, meta, protocol.SystemOne, body)
	if prep == nil {
		t.Fatal("PrepareProtocol returned a nil Prepared")
	}
	return prep, err
}

func TestSystemOnePrivacyFailClosed(t *testing.T) {
	const secret = systemOnePrivacySecret
	body := systemOnePrivacyBody(secret)
	if err := protocol.ValidateSystemOneRequest(body); err != nil {
		t.Fatalf("synthetic System One request is invalid: %v", err)
	}
	ctx := context.Background()

	t.Run("unavailable policy keeps its original error", func(t *testing.T) {
		fx := newServiceFixture(t, func(s *Settings) {
			s.Words = []string{secret}
		}, false)
		prep, err := fx.svc.PrepareProtocol(ctx, Policy{}, RequestMeta{
			ProviderID: "synthetic-local",
			BaseURL:    "http://127.0.0.1:11434",
		}, protocol.SystemOne, body)
		if prep == nil {
			t.Fatal("unavailable preparation returned a nil Prepared")
		}
		defer closePreparedTwice(t, prep)
		if got := privacyErrorCode(t, err); got != CodeConfigurationUnavailable {
			t.Fatalf("unavailable policy code=%s", got)
		}
		assertNoDispatch(t, prep)
	})

	t.Run("enabled non-exempt target is blocked before any mapping", func(t *testing.T) {
		fx := newServiceFixture(t, func(s *Settings) {
			s.Words = []string{secret}
		}, false)
		prep, err := prepareSystemOne(t, fx, fx.svc.Freeze(), RequestMeta{
			ProviderID:  "synthetic-remote",
			PublicModel: "synthetic-route-model",
			BaseURL:     "https://api.synthetic.example/v1",
		}, body)
		defer closePreparedTwice(t, prep)
		if err == nil {
			t.Fatal("enabled non-exempt target was not blocked")
		}
		if got := privacyErrorCode(t, err); got != CodeBlocked {
			t.Fatalf("enabled non-exempt code=%s", got)
		}
		if status := StatusCode(err); status != http.StatusBadRequest {
			t.Fatalf("enabled non-exempt status=%d", status)
		}
		assertNoDispatch(t, prep)
		if fx.manager.findCalls != 0 {
			t.Fatalf("blocked decision called model finder=%d", fx.manager.findCalls)
		}
	})

	t.Run("canceled context keeps its existing category", func(t *testing.T) {
		fx := newServiceFixture(t, func(s *Settings) {
			s.Words = []string{secret}
		}, false)
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		prep, err := fx.svc.PrepareProtocol(canceled, fx.svc.Freeze(), RequestMeta{
			ProviderID: "synthetic-remote",
			BaseURL:    "https://api.synthetic.example/v1",
		}, protocol.SystemOne, body)
		if prep == nil {
			t.Fatal("canceled preparation returned a nil Prepared")
		}
		defer closePreparedTwice(t, prep)
		if got := privacyErrorCode(t, err); got != CodeCanceled {
			t.Fatalf("canceled code=%s", got)
		}
		assertNoDispatch(t, prep)
	})

	t.Run("disabled policy keeps the strict bounded raw body", func(t *testing.T) {
		fx := newServiceFixture(t, nil, false)
		// A small injected bound exercises the same refusal without an 8 MiB
		// fixture.
		limits := requestbudget.Limits{HardCap: 64 << 10}
		ctx := requestbudget.WithLimits(ctx, limits)
		p := fx.svc.Freeze()
		if p.data == nil || p.data.settings.Enabled {
			t.Fatal("fixture policy is not disabled")
		}
		// Deliberately not a valid System One request: privacy does not validate
		// decision semantics on the disabled raw path. The gateway and upstream
		// boundaries own that profile.
		semantic := []byte(`{"model":"synthetic-wire-model","state":{"trace":"` + secret + `"},"questions":{},"stream":false,"extra":true}`)
		prep, err := fx.svc.PrepareProtocol(ctx, p, RequestMeta{
			ProviderID: "synthetic-remote",
			BaseURL:    "https://api.synthetic.example/v1",
		}, protocol.SystemOne, semantic)
		if prep == nil {
			t.Fatal("disabled preparation returned a nil Prepared")
		}
		if err != nil {
			closePreparedTwice(t, prep)
			t.Fatalf("disabled preparation failed code=%s", privacyErrorCode(t, err))
		}
		assertRawDispatch(t, prep, semantic)
		closePreparedTwice(t, prep)

		cases := []struct {
			name string
			body []byte
			code string
		}{
			{
				name: "duplicate keys",
				body: []byte(`{"model":"one","model":"two","state":{},"questions":{}}`),
				code: CodeInvalid,
			},
			{
				name: "invalid utf8",
				body: []byte("{\"model\":\"m\",\"state\":\"\xff\",\"questions\":{}}"),
				code: CodeInvalid,
			},
			{
				name: "over the request bound",
				body: []byte(`{"state":"` + strings.Repeat("x", 64<<10) + `"}`),
				code: CodePayloadTooLarge,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				prep, err := fx.svc.PrepareProtocol(ctx, p, RequestMeta{
					ProviderID: "synthetic-remote",
					BaseURL:    "https://api.synthetic.example/v1",
				}, protocol.SystemOne, tc.body)
				if prep == nil {
					t.Fatal("strict-json preparation returned a nil Prepared")
				}
				defer closePreparedTwice(t, prep)
				if got := privacyErrorCode(t, err); got != tc.code {
					t.Fatalf("disabled strict-json code=%s want=%s", got, tc.code)
				}
				assertNoDispatch(t, prep)
			})
		}
	})
}

func TestSystemOnePrivacyExistingExemption(t *testing.T) {
	const secret = systemOnePrivacySecret
	body := systemOnePrivacyBody(secret)
	if err := protocol.ValidateSystemOneRequest(body); err != nil {
		t.Fatalf("synthetic System One request is invalid: %v", err)
	}
	fx := newServiceFixture(t, func(s *Settings) {
		s.Words = []string{secret}
		s.UnmaskedProviders = []string{"synthetic-local"}
	}, false)
	p := fx.svc.Freeze()
	ctx := context.Background()

	t.Run("listed provider at a literal private address stays raw", func(t *testing.T) {
		for _, base := range []string{
			"http://127.0.0.1:11434",
			"http://localhost:11434/v1",
			"http://[::1]:8080",
			"http://workstation.local:8080",
		} {
			prep, err := fx.svc.PrepareProtocol(ctx, p, RequestMeta{
				ProviderID:  "synthetic-local",
				PublicModel: "synthetic-route-model",
				BaseURL:     base,
			}, protocol.SystemOne, body)
			if prep == nil {
				t.Fatal("exempt preparation returned a nil Prepared")
			}
			if err != nil {
				closePreparedTwice(t, prep)
				t.Fatalf("exempt target blocked url_len=%d code=%s", len(base), privacyErrorCode(t, err))
			}
			assertRawDispatch(t, prep, body)
			closePreparedTwice(t, prep)
		}
	})

	t.Run("wrong provider or address is blocked", func(t *testing.T) {
		for _, meta := range []RequestMeta{
			// A local literal address cannot grant an unlisted provider.
			{ProviderID: "synthetic-remote", BaseURL: "http://127.0.0.1:11434"},
			// The listed provider loses the exception at a non-literal address.
			{ProviderID: "synthetic-local", BaseURL: "https://api.synthetic.example/v1"},
			{ProviderID: "synthetic-local", BaseURL: ""},
		} {
			prep, err := fx.svc.PrepareProtocol(ctx, p, meta, protocol.SystemOne, body)
			if prep == nil {
				t.Fatal("blocked preparation returned a nil Prepared")
			}
			defer closePreparedTwice(t, prep)
			if err == nil {
				t.Fatalf("wrong target was not blocked provider=%t address=%t", meta.ProviderID != "", meta.BaseURL != "")
			}
			if got := privacyErrorCode(t, err); got != CodeBlocked {
				t.Fatalf("wrong target code=%s provider=%t address=%t", got, meta.ProviderID != "", meta.BaseURL != "")
			}
			assertNoDispatch(t, prep)
		}
	})

	t.Run("disabled and unavailable policies keep their existing behavior", func(t *testing.T) {
		disabled := newServiceFixture(t, nil, false)
		dp := disabled.svc.Freeze()
		prep, err := disabled.svc.PrepareProtocol(ctx, dp, RequestMeta{
			ProviderID: "synthetic-local",
			BaseURL:    "http://127.0.0.1:11434",
		}, protocol.SystemOne, body)
		if prep == nil {
			t.Fatal("disabled preparation returned a nil Prepared")
		}
		if err != nil {
			closePreparedTwice(t, prep)
			t.Fatalf("disabled preparation failed code=%s", privacyErrorCode(t, err))
		}
		assertRawDispatch(t, prep, body)
		closePreparedTwice(t, prep)

		unavailable, err := disabled.svc.PrepareProtocol(ctx, Policy{}, RequestMeta{
			ProviderID: "synthetic-local",
			BaseURL:    "http://127.0.0.1:11434",
		}, protocol.SystemOne, body)
		if unavailable == nil {
			t.Fatal("unavailable preparation returned a nil Prepared")
		}
		defer closePreparedTwice(t, unavailable)
		if got := privacyErrorCode(t, err); got != CodeConfigurationUnavailable {
			t.Fatalf("unavailable code=%s", got)
		}
		assertNoDispatch(t, unavailable)
	})

	t.Run("a later blocked target leaves the earlier raw target intact", func(t *testing.T) {
		first, err := fx.svc.PrepareProtocol(ctx, p, RequestMeta{
			ProviderID: "synthetic-local",
			BaseURL:    "http://127.0.0.1:11434",
		}, protocol.SystemOne, body)
		if first == nil {
			t.Fatal("first preparation returned a nil Prepared")
		}
		if err != nil {
			closePreparedTwice(t, first)
			t.Fatalf("first target failed code=%s", privacyErrorCode(t, err))
		}
		// The actual send fact is owned by the gateway's attempt record; here the
		// first prepared target must stay dispatchable until its own Close.
		assertRawDispatch(t, first, body)

		second, err := fx.svc.PrepareProtocol(ctx, p, RequestMeta{
			ProviderID: "synthetic-local",
			BaseURL:    "https://api.synthetic.example/v1",
		}, protocol.SystemOne, body)
		if second == nil {
			closePreparedTwice(t, first)
			t.Fatal("second preparation returned a nil Prepared")
		}
		if err == nil {
			closePreparedTwice(t, first)
			closePreparedTwice(t, second)
			t.Fatal("second target was not blocked")
		}
		if got := privacyErrorCode(t, err); got != CodeBlocked {
			closePreparedTwice(t, first)
			closePreparedTwice(t, second)
			t.Fatalf("second target code=%s", got)
		}
		assertNoDispatch(t, second)
		// A block is terminal for its target: no exempt provider is substituted,
		// and the earlier target's prepared raw body is not rewritten or revoked.
		assertRawDispatch(t, first, body)
		closePreparedTwice(t, second)
		closePreparedTwice(t, first)
	})
}
