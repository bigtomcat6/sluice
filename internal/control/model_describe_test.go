package control

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func serveDescribe(h http.Handler, method, path, token, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, testBaseURL+path, strings.NewReader(body))
	req.RequestURI = req.URL.RequestURI()
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestModelDescribeRouteContract(t *testing.T) {
	calls := 0
	var got ModelDescribeRequest
	contextLimit, outputLimit := int64(128000), int64(32000)
	match := "same_model"
	h := WithModelCatalog(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), ModelCatalogAPI{
		Describe: func(_ context.Context, in ModelDescribeRequest) (ModelDescribeResponse, error) {
			calls++
			got = in
			return ModelDescribeResponse{Items: []ModelDescribeItem{{
				ID: in.IDs[0], ContextLimit: &contextLimit, OutputLimit: &outputLimit, Match: &match,
			}}}, nil
		},
	})
	rec := serveDescribe(h, "POST", ModelDescribePath, testToken, `{"base_url":"https://proxy.invalid/v1","ids":["openai/gpt-5"]}`)
	if rec.Code != 200 {
		t.Fatalf("status %d %s", rec.Code, rec.Body.String())
	}
	if calls != 1 || got.BaseURL != "https://proxy.invalid/v1" || len(got.IDs) != 1 || got.IDs[0] != "openai/gpt-5" {
		t.Fatalf("callback: calls=%d %+v", calls, got)
	}
	var wire struct {
		Items []struct {
			ID           string  `json:"id"`
			ContextLimit *int64  `json:"context_limit"`
			OutputLimit  *int64  `json:"output_limit"`
			Match        *string `json:"match"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &wire); err != nil {
		t.Fatal(err)
	}
	if len(wire.Items) != 1 || wire.Items[0].ID != "openai/gpt-5" ||
		wire.Items[0].ContextLimit == nil || *wire.Items[0].ContextLimit != 128000 ||
		wire.Items[0].OutputLimit == nil || *wire.Items[0].OutputLimit != 32000 ||
		wire.Items[0].Match == nil || *wire.Items[0].Match != "same_model" {
		t.Fatalf("wire: %s", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "output_defaulted") {
		t.Fatalf("output_defaulted must be omitted when false: %s", rec.Body.String())
	}
	// A miss is an explicit null triple, never a fabricated value.
	miss := WithModelCatalog(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), ModelCatalogAPI{
		Describe: func(context.Context, ModelDescribeRequest) (ModelDescribeResponse, error) {
			return ModelDescribeResponse{Items: []ModelDescribeItem{{ID: "unknown"}}}, nil
		},
	})
	rec = serveDescribe(miss, "POST", ModelDescribePath, testToken, `{"ids":["unknown"]}`)
	if rec.Code != 200 || rec.Body.String() != `{"items":[{"id":"unknown","context_limit":null,"output_limit":null,"match":null}]}` {
		t.Fatalf("miss wire: %d %s", rec.Code, rec.Body.String())
	}
	// No Describe callback = unsupported, like other optional catalog routes.
	unsupported := WithModelCatalog(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), ModelCatalogAPI{})
	rec = serveDescribe(unsupported, "POST", ModelDescribePath, testToken, `{"ids":["m"]}`)
	if rec.Code != 404 || !strings.Contains(rec.Body.String(), "catalog_unsupported") {
		t.Fatalf("unsupported: %d %s", rec.Code, rec.Body.String())
	}
}

func TestModelDescribeStrictBounds(t *testing.T) {
	calls := 0
	h := WithModelCatalog(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), ModelCatalogAPI{
		Describe: func(_ context.Context, in ModelDescribeRequest) (ModelDescribeResponse, error) {
			calls++
			items := make([]ModelDescribeItem, len(in.IDs))
			for i, id := range in.IDs {
				items[i] = ModelDescribeItem{ID: id}
			}
			return ModelDescribeResponse{Items: items}, nil
		},
	})
	valid := `{"ids":["m"]}`
	for _, tc := range []struct {
		name, method, path, token, body string
		want                            int
		code                            string
	}{
		{"get", "GET", ModelDescribePath, testToken, "", 405, "method_not_allowed"},
		{"query", "POST", ModelDescribePath + "?x=1", testToken, valid, 404, "not_found"},
		{"auth", "POST", ModelDescribePath, "", valid, 401, "unauthorized"},
		{"empty", "POST", ModelDescribePath, testToken, ``, 400, "invalid_request"},
		{"no ids", "POST", ModelDescribePath, testToken, `{}`, 400, "invalid_request"},
		{"null ids", "POST", ModelDescribePath, testToken, `{"ids":null}`, 400, "invalid_request"},
		{"empty ids", "POST", ModelDescribePath, testToken, `{"ids":[]}`, 400, "invalid_request"},
		{"too many", "POST", ModelDescribePath, testToken, `{"ids":[` + strings.Repeat(`"m",`, 200) + `"m"]}`, 400, "invalid_request"},
		{"empty id", "POST", ModelDescribePath, testToken, `{"ids":[""]}`, 400, "invalid_request"},
		{"id too long", "POST", ModelDescribePath, testToken, `{"ids":["` + strings.Repeat("a", 4097) + `"]}`, 400, "invalid_request"},
		{"control char", "POST", ModelDescribePath, testToken, `{"ids":["a\nb"]}`, 400, "invalid_request"},
		{"non ascii", "POST", ModelDescribePath, testToken, `{"ids":["模型"]}`, 400, "invalid_request"},
		{"unknown field", "POST", ModelDescribePath, testToken, `{"ids":["m"],"secret":1}`, 400, "invalid_request"},
		{"duplicate", "POST", ModelDescribePath, testToken, `{"ids":["m"],"ids":["n"]}`, 400, "invalid_request"},
		{"null base", "POST", ModelDescribePath, testToken, `{"base_url":null,"ids":["m"]}`, 400, "invalid_request"},
		{"base too long", "POST", ModelDescribePath, testToken, `{"base_url":"` + strings.Repeat("b", 2049) + `","ids":["m"]}`, 400, "invalid_request"},
		{"trailing", "POST", ModelDescribePath, testToken, `{"ids":["m"]}x`, 400, "invalid_request"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := serveDescribe(h, tc.method, tc.path, tc.token, tc.body)
			if rec.Code != tc.want || !strings.Contains(rec.Body.String(), tc.code) {
				t.Fatalf("%d %s want %d %s", rec.Code, rec.Body.String(), tc.want, tc.code)
			}
		})
	}
	if calls != 0 {
		t.Fatalf("rejected requests reached the callback: %d", calls)
	}

	// The exact body ceiling is inclusive; one byte more is 413.
	prefix := `{"ids":["m"]}`
	body := prefix + strings.Repeat(" ", MaxModelDescribeBodyBytes-len(prefix))
	if rec := serveDescribe(h, "POST", ModelDescribePath, testToken, body); rec.Code != 200 || calls != 1 {
		t.Fatalf("exact body bound: %d %s", rec.Code, rec.Body.String())
	}
	if rec := serveDescribe(h, "POST", ModelDescribePath, testToken, body+" "); rec.Code != 413 || calls != 1 {
		t.Fatalf("over body bound: %d %s", rec.Code, rec.Body.String())
	}
}

// TestModelDescribeAcceptsMaxIDsEvenWhenEscaped proves the body ceiling fits
// 200 ids of 4096 printable ASCII bytes whose JSON escaping doubles each quote
// or backslash.
func TestModelDescribeAcceptsMaxIDsEvenWhenEscaped(t *testing.T) {
	var got ModelDescribeRequest
	h := WithModelCatalog(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), ModelCatalogAPI{
		Describe: func(_ context.Context, in ModelDescribeRequest) (ModelDescribeResponse, error) {
			got = in
			items := make([]ModelDescribeItem, len(in.IDs))
			for i, id := range in.IDs {
				items[i] = ModelDescribeItem{ID: id}
			}
			return ModelDescribeResponse{Items: items}, nil
		},
	})
	for _, escaped := range []string{`"`, `\`, `<`} {
		id := strings.Repeat(escaped, MaxModelDescribeIDBytes)
		ids := make([]string, MaxModelDescribeIDs)
		for i := range ids {
			ids[i] = id
		}
		body, err := json.Marshal(ModelDescribeRequest{IDs: ids})
		if err != nil {
			t.Fatal(err)
		}
		if len(body) >= MaxModelDescribeBodyBytes {
			t.Fatalf("fixture body %d must fit the %d ceiling", len(body), MaxModelDescribeBodyBytes)
		}
		rec := serveDescribe(h, "POST", ModelDescribePath, testToken, string(body))
		if rec.Code != 200 {
			t.Fatalf("escaped %q: %d %s", escaped, rec.Code, rec.Body.String())
		}
		if len(got.IDs) != MaxModelDescribeIDs || got.IDs[0] != id {
			t.Fatalf("decoded ids: %d first=%d bytes", len(got.IDs), len(got.IDs[0]))
		}
	}
}
