package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/modelcatalog"
)

// catalogResponseBound mirrors the fixed control catalog response budget.
const catalogResponseBound = 256 << 10

func pathologicalMetadata(providers, modelsPer int) string {
	var b strings.Builder
	b.WriteByte('{')
	for i := 0; i < providers; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		var name string
		switch i % 6 {
		case 0:
			name = strings.Repeat("<", 128)
		case 1:
			name = strings.Repeat(">", 128)
		case 2:
			name = strings.Repeat("&", 128)
		case 3:
			name = strings.Repeat("界", 42) + "aa"
		case 4:
			name = strings.Repeat("\"", 128)
		default:
			name = strings.Repeat(`\`, 128)
		}
		encodedName, err := json.Marshal(name)
		if err != nil {
			panic(err)
		}
		fmt.Fprintf(&b, `%q:{"name":%s,"models":{`, fmt.Sprintf("p%03d", i), encodedName)
		for j := 0; j < modelsPer; j++ {
			if j > 0 {
				b.WriteByte(',')
			}
			fmt.Fprintf(&b, `"m%d":{"id":"m%d"}`, j, j)
		}
		b.WriteString("}}")
	}
	b.WriteByte('}')
	return b.String()
}

func catalogChoicesPayload(t *testing.T, page control.ModelCatalogPage) int {
	t.Helper()
	raw, err := json.Marshal(page.ReferenceProviders)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > modelcatalog.MetadataMaxChoiceBytes {
		t.Fatalf("choices bytes=%d", len(raw))
	}
	return len(raw)
}

func hasChoiceForTest(choices []modelcatalog.ProviderChoice, id string) bool {
	for _, choice := range choices {
		if choice.ID == id {
			return true
		}
	}
	return false
}

// TestCatalogReferenceChoicesKeepHTTPResponseBounded covers the resource bound
// of the provider-choice field shared by every catalog page. Valid metadata
// names may encode six times larger than their raw bytes, so a count bound
// alone can exceed the fixed control response budget and turn a normal read
// into catalog_unavailable.
func TestCatalogReferenceChoicesKeepHTTPResponseBounded(t *testing.T) {
	f := newTask6ControlFixture(t)
	var network atomic.Int32
	s := modelcatalog.NewService(modelcatalog.Dependencies{Transport: catalogRoundTrip(func(r *http.Request) (*http.Response, error) {
		network.Add(1)
		switch r.URL.String() {
		case modelcatalog.MetadataURL:
			return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(pathologicalMetadata(modelcatalog.MetadataMaxProviders, 10)))}, nil
		case "http://127.0.0.1:19001/v1/models":
			return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"m0"},{"id":"m1"},{"id":"m2"},{"id":"m3"},{"id":"m4"},{"id":"m5"},{"id":"m6"},{"id":"m7"},{"id":"m8"},{"id":"m9"}]}`))}, nil
		}
		t.Fatalf("unexpected request %s", r.URL)
		return nil, nil
	})})
	if _, err := s.RefreshMetadata(context.Background()); err != nil {
		t.Fatal(err)
	}
	api := catalogForControl(f.runtime, s, func(context.Context, credentials.Ref) (string, error) {
		t.Fatal("GET resolved a credential")
		return "", nil
	}, nil, "")
	h := control.WithModelCatalog(f.handler, api)
	get := func(path string) (control.ModelCatalogPage, []byte) {
		t.Helper()
		w := task6ControlRequest(h, http.MethodGet, path, "")
		if w.Code != 200 {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
		}
		body := w.Body.Bytes()
		var page control.ModelCatalogPage
		if err := json.Unmarshal(body, &page); err != nil {
			t.Fatal(path, err)
		}
		return page, body
	}

	// An empty provider page carries only the choices; it must stay under the
	// control bound instead of failing the whole read.
	empty, emptyBody := get("/api/v3/providers/p2/models/catalog")
	if len(empty.Items) != 0 || empty.Total != 0 || empty.ListSource != nil {
		t.Fatalf("empty page: %+v", empty)
	}
	if len(empty.ReferenceProviders) == 0 || len(empty.ReferenceProviders) >= modelcatalog.MetadataMaxProviders {
		t.Fatalf("empty page choices=%d", len(empty.ReferenceProviders))
	}
	emptyChoices := catalogChoicesPayload(t, empty)
	if len(emptyBody) > catalogResponseBound {
		t.Fatalf("empty page bytes=%d choices=%d", len(emptyBody), emptyChoices)
	}
	for _, choice := range empty.ReferenceProviders {
		if choice.ID == "" || choice.Name == "" {
			t.Fatalf("empty choice: %+v", choice)
		}
	}
	t.Logf("empty page bytes=%d choices=%d choiceEntries=%d", len(emptyBody), emptyChoices, len(empty.ReferenceProviders))

	// A models.dev reference page keeps bounded choices and stays paginable,
	// including for a provider trimmed from the presentation.
	if hasChoiceForTest(empty.ReferenceProviders, "p511") {
		t.Fatal("oversized tail choice unexpectedly offered")
	}
	if !hasChoiceForTest(empty.ReferenceProviders, "p000") {
		t.Fatal("first provider choice missing")
	}
	ref, refBody := get("/api/v3/providers/p2/models/catalog?limit=1&catalog_provider=p511")
	if ref.ListSource == nil || *ref.ListSource != modelcatalog.ListSourceModelsDev || ref.ReferenceProvider == nil || *ref.ReferenceProvider != "p511" {
		t.Fatalf("reference page: %+v", ref)
	}
	if len(ref.Items) != 1 || ref.Items[0].UpstreamID != "m0" || ref.NextCursor == nil || ref.Total != 10 {
		t.Fatalf("reference first page: %+v", ref)
	}
	refChoices := catalogChoicesPayload(t, ref)
	if len(refBody) > catalogResponseBound {
		t.Fatalf("reference page bytes=%d choices=%d", len(refBody), refChoices)
	}
	refNext, refNextBody := get("/api/v3/providers/p2/models/catalog?limit=1&catalog_provider=p511&cursor=" + *ref.NextCursor)
	if len(refNext.Items) != 1 || refNext.Items[0].UpstreamID != "m1" {
		t.Fatalf("reference next page: %+v", refNext)
	}
	refNextChoices := catalogChoicesPayload(t, refNext)
	if len(refNextBody) > catalogResponseBound {
		t.Fatalf("reference next page bytes=%d choices=%d", len(refNextBody), refNextChoices)
	}
	t.Logf("reference page bytes=%d choices=%d choiceEntries=%d", len(refBody), refChoices, len(ref.ReferenceProviders))

	// A populated provider list stays usable with model pagination. Refresh
	// directly on the service so this read-path test never asks for a key.
	if _, err := s.RefreshProvider(context.Background(), modelcatalog.ProviderInput{Identity: f.runtime.Load().Revision() + ":p1", BaseURL: "http://127.0.0.1:19001/v1", Credential: "synthetic"}); err != nil {
		t.Fatal(err)
	}
	live, liveBody := get("/api/v3/providers/p1/models/catalog?limit=1")
	if live.ListSource == nil || *live.ListSource != modelcatalog.ListSourceProvider || live.Total != 10 || live.Status != "loaded" {
		t.Fatalf("provider page: %+v", live)
	}
	if len(live.Items) != 1 || live.Items[0].UpstreamID != "m0" || live.NextCursor == nil {
		t.Fatalf("provider first page: %+v", live)
	}
	liveChoices := catalogChoicesPayload(t, live)
	if len(liveBody) > catalogResponseBound {
		t.Fatalf("provider page bytes=%d choices=%d", len(liveBody), liveChoices)
	}
	liveNext, liveNextBody := get("/api/v3/providers/p1/models/catalog?limit=1&cursor=" + *live.NextCursor)
	if len(liveNext.Items) != 1 || liveNext.Items[0].UpstreamID != "m1" {
		t.Fatalf("provider next page: %+v", liveNext)
	}
	liveNextChoices := catalogChoicesPayload(t, liveNext)
	if len(liveNextBody) > catalogResponseBound {
		t.Fatalf("provider next page bytes=%d choices=%d", len(liveNextBody), liveNextChoices)
	}
	// One public refresh and one direct provider refresh; list reads add no
	// network or credential work.
	if network.Load() != 2 {
		t.Fatalf("network calls=%d", network.Load())
	}
	t.Logf("provider page bytes=%d choices=%d", len(liveBody), liveChoices)
}
