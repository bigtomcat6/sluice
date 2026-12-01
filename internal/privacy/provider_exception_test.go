package privacy

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
)

// TestPrivacyActualProviderException covers the local-provider exception: only
// the actual frozen provider at a literal local/private address is exempt, and
// a DNS record pointing a public name at a private address grants nothing.
func TestPrivacyActualProviderException(t *testing.T) {
	const secret = "alpha-secret"
	newFixture := func(t *testing.T, providers ...string) *serviceFixture {
		t.Helper()
		return newServiceFixture(t, func(s *Settings) {
			s.Words = []string{secret}
			s.UnmaskedProviders = providers
		}, false)
	}
	body := mustPrivacyBody(t, "value "+secret+" here")
	masked := func(t *testing.T, fx *serviceFixture, meta RequestMeta) bool {
		t.Helper()
		prep, err := fx.svc.Prepare(context.Background(), fx.svc.Freeze(), meta, body)
		if err != nil {
			t.Fatalf("case=prepare-failed code=%s", privacyErrorCode(t, err))
		}
		defer prep.Close()
		maskedBody := !bytes.Contains(prep.Body(), []byte(secret))
		if maskedBody != (prep.Restorer() != nil) {
			t.Fatal("case=mask-state-and-restorer-disagree")
		}
		return maskedBody
	}

	t.Run("literal private addresses are exempt for the listed provider", func(t *testing.T) {
		bases := []string{
			"http://localhost:11434",
			"http://localhost:11434/v1",
			"http://127.0.0.1:8080",
			"http://127.1.2.3/v1",
			"http://10.1.2.3:9000",
			"http://172.16.4.5",
			"http://192.168.1.20:1234/v1",
			"http://[::1]:8080",
			"http://[fd00::1]:8080",
			"http://workstation.local:8080",
			"https://LAN-BOX.local/v1",
		}
		for _, base := range bases {
			fx := newFixture(t, "synthetic-local")
			if masked := masked(t, fx, RequestMeta{
				ProviderID:  "synthetic-local",
				PublicModel: "synthetic-model",
				BaseURL:     base,
			}); masked {
				t.Fatalf("case=private-exception-not-applied url_len=%d", len(base))
			}
		}
	})

	t.Run("a local address needs the exact listed provider", func(t *testing.T) {
		fx := newFixture(t, "synthetic-other")
		if masked := masked(t, fx, RequestMeta{ProviderID: "synthetic-local", BaseURL: "http://127.0.0.1:8080"}); !masked {
			t.Fatal("case=unlisted-provider-exempted")
		}
		fx = newFixture(t, "synthetic-local")
		if masked := masked(t, fx, RequestMeta{ProviderID: "", BaseURL: "http://127.0.0.1:8080"}); !masked {
			t.Fatal("case=missing-provider-exempted")
		}
		// The public model name never grants the exception on its own.
		if masked := masked(t, fx, RequestMeta{
			ProviderID:  "synthetic-other",
			PublicModel: "synthetic-local",
			BaseURL:     "http://127.0.0.1:8080",
		}); !masked {
			t.Fatal("case=public-model-granted-the-exemption")
		}
	})

	t.Run("a public hostname is not exempt through DNS or userinfo", func(t *testing.T) {
		bases := []string{
			"http://api.synthetic.example.com/v1",
			"https://localhost.evil.example.com/v1",
			"https://127.0.0.1.evil.example.com/",
			"https://localhost.synthetic.example.com/",
			"https://notlocalhost/",
			"https://local/",
			"https://my.local.synthetic.example.com/",
			"http://user:pass@127.0.0.1:8080",
			"http://user@localhost:8080",
			"http://127.0.0.1@evil.example.com/",
			"http://8.8.8.8/v1",
			"",
			"not-a-url",
			"ftp://127.0.0.1/",
			"localhost:8080",
		}
		for _, base := range bases {
			fx := newFixture(t, "synthetic-local")
			if masked := !masked(t, fx, RequestMeta{ProviderID: "synthetic-local", BaseURL: base}); masked {
				t.Fatalf("case=undecidable-base-exempted url_len=%d", len(base))
			}
		}
		// The same rule holds with no DNS available at all: a resolvable-looking
		// public name never becomes an exemption without a literal address.
		if literalPrivateBaseURL("http://internal-only.synthetic.example.com/v1") {
			t.Fatal("case=public-hostname-exempted")
		}
	})

	t.Run("a frozen public address is masked even if a later check would differ", func(t *testing.T) {
		fx := newFixture(t, "synthetic-public")
		// Frozen public endpoint: no exception.
		if masked := masked(t, fx, RequestMeta{ProviderID: "synthetic-public", BaseURL: "https://api.synthetic.example.com/v1"}); !masked {
			t.Fatal("case=public-endpoint-exempted")
		}
		// Frozen local endpoint: exempt. The decision uses the frozen metadata,
		// so nothing about the current status or UI address can change it.
		if masked := masked(t, fx, RequestMeta{ProviderID: "synthetic-public", BaseURL: "http://127.0.0.1:8080/v1"}); masked {
			t.Fatal("case=frozen-local-endpoint-masked")
		}
	})

	t.Run("the exemption never suppresses a disabled policy", func(t *testing.T) {
		fx := newServiceFixture(t, nil, false)
		doc := fx.svc.Inspect()
		if doc.Settings.Enabled {
			t.Fatal("case=fixture-not-disabled")
		}
		prep, err := fx.svc.Prepare(context.Background(), fx.svc.Freeze(), RequestMeta{
			ProviderID: "synthetic-local",
			BaseURL:    "http://127.0.0.1:8080",
		}, body)
		if err != nil {
			t.Fatalf("case=disabled-prepare-failed code=%s", privacyErrorCode(t, err))
		}
		defer prep.Close()
		if !bytes.Equal(prep.Body(), body) {
			t.Fatal("case=disabled-prepare-changed-body")
		}
	})

	t.Run("meta base URL and provider are not persisted", func(t *testing.T) {
		fx := newFixture(t, "synthetic-local")
		meta := RequestMeta{
			RequestID:   "synthetic-request",
			SessionHMAC: "synthetic-session",
			LinkID:      "synthetic-link",
			ProviderID:  "synthetic-local",
			PublicModel: "synthetic-model",
			BaseURL:     "http://127.0.0.1:8080/v1",
			Agent:       "unknown",
		}
		prep, err := fx.svc.Prepare(context.Background(), fx.svc.Freeze(), meta, body)
		if err != nil {
			t.Fatalf("case=exempt-prepare-failed code=%s", privacyErrorCode(t, err))
		}
		prep.Close()
		doc := fx.svc.Inspect()
		encoded, err := json.Marshal(doc)
		if err != nil {
			t.Fatalf("case=document-marshal-failed")
		}
		for _, banned := range []string{"127.0.0.1", "synthetic-session", "synthetic-link", "synthetic-request"} {
			if bytes.Contains(encoded, []byte(banned)) {
				t.Fatalf("case=request-meta-projected bytes=%d len=%d", len(encoded), len(banned))
			}
		}
	})
}
