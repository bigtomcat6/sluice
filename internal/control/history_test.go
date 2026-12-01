package control

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"sluice/internal/routepolicy"
	"sluice/internal/store"
)

func TestHistoryControlBounds(t *testing.T) {
	calls := 0
	h := WithHistory(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), HistoryAPI{Query: func(context.Context, HistoryQuery) (HistoryPage, error) {
		calls++
		return HistoryPage{Items: []RoutingRequest{}}, nil
	}})
	for _, tc := range []struct {
		body, token string
		want        int
	}{{`{}`, testToken, 200}, {`{"unknown":"PRIVATE_SENTINEL"}`, testToken, 400}, {`{"limit":1,"limit":2}`, testToken, 400}, {`{"Limit":2}`, testToken, 400}, {`{"limit":null}`, testToken, 400}, {`{}`, "bad", 401}, {strings.Repeat(" ", 8193), testToken, 413}} {
		req := httptest.NewRequest("POST", testBaseURL+"/api/v3/history/requests/query", strings.NewReader(tc.body))
		req.RequestURI = req.URL.RequestURI()
		req.Header.Set("Authorization", "Bearer "+tc.token)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.want || strings.Contains(rec.Body.String(), "PRIVATE_SENTINEL") {
			t.Fatalf("status=%d body=%s want%d", rec.Code, rec.Body.String(), tc.want)
		}
	}
	if calls != 1 {
		t.Fatalf("query calls=%d", calls)
	}
}

func TestHistoryDetailRejectsOverLimitCollections(t *testing.T) {
	for _, detail := range []HistoryDetail{{Attempts: make([]HistoryAttempt, routepolicy.MaxRecordedAttempts+1)}, {Skips: make([]store.FailoverSkip, store.MaxFailoverSkips+1)}} {
		h := WithHistory(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), HistoryAPI{Detail: func(context.Context, string) (HistoryDetail, error) { return detail, nil }})
		r := httptest.NewRequest("GET", testBaseURL+"/api/v3/history/requests/"+strings.Repeat("a", 32), nil)
		r.RequestURI = r.URL.RequestURI()
		r.Header.Set("Authorization", "Bearer "+testToken)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 503 || w.Body.Len() > 1024 {
			t.Fatalf("over-limit history status=%d bytes=%d", w.Code, w.Body.Len())
		}
	}
}
func TestRoutingRequestAttemptCountOpenAPIBound(t *testing.T) {
	schemas, err := parseOpenAPISchemas(readOpenAPI(t))
	if err != nil {
		t.Fatal(err)
	}
	properties, ok := schemas["RoutingRequest"]["properties"].(map[string]any)
	if !ok {
		t.Fatal("RoutingRequest has no properties")
	}
	property, ok := properties["attempt_count"].(map[string]any)
	if !ok {
		t.Fatal("RoutingRequest is missing attempt_count")
	}
	if property["minimum"] != float64(0) || property["maximum"] != float64(routepolicy.MaxRecordedAttempts) {
		t.Fatalf("attempt_count bounds = %v/%v, want 0/%d", property["minimum"], property["maximum"], routepolicy.MaxRecordedAttempts)
	}
}

func TestHistorySnapshotBudgetUnchanged(t *testing.T) {
	h := WithHistory(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), HistoryAPI{Query: func(context.Context, HistoryQuery) (HistoryPage, error) {
		return HistoryPage{Items: []RoutingRequest{{UpstreamModel: strings.Repeat("x", MaxHistoryPageBytes)}}}, nil
	}})
	req := httptest.NewRequest("POST", testBaseURL+HistoryQueryPath, strings.NewReader(`{}`))
	req.RequestURI = req.URL.RequestURI()
	req.Header.Set("Authorization", "Bearer "+testToken)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 503 || rec.Body.Len() > 1024 {
		t.Fatal("history page budget", rec.Code, rec.Body.Len())
	}
}

func historyControlHandler(api HistoryAPI) http.Handler {
	return WithHistory(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), api)
}

func historyControlRequest(method, path, body string) *http.Request {
	req := httptest.NewRequest(method, testBaseURL+path, strings.NewReader(body))
	req.RequestURI = req.URL.RequestURI()
	req.Header.Set("Authorization", "Bearer "+testToken)
	return req
}

func validHistoryRejection() HistoryRejection {
	return HistoryRejection{
		DiagnosticID:   strings.Repeat("a", 32),
		Stage:          "prehistory",
		Reason:         "http",
		Source:         "router",
		ObservedAtMS:   1793145599000,
		DownstreamHTTP: ptr(400),
	}
}

// Standalone rejections are served only from the dedicated authenticated GET.
// The response is one bounded no-store list; any body, wrong method, missing
// provider or unsafe list fails closed without echoing input.
func TestHistoryRejectionsHandler(t *testing.T) {
	valid := HistoryRejections{AsOf: "2026-11-22T00:00:00Z", Items: []HistoryRejection{validHistoryRejection()}}
	calls := 0
	h := historyControlHandler(HistoryAPI{Rejections: func(context.Context) (HistoryRejections, error) {
		calls++
		return valid, nil
	}})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, historyControlRequest(http.MethodGet, HistoryRejectionsPath, ""))
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/json" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("valid rejections status=%d headers=%v body=%s", w.Code, w.Header(), w.Body.String())
	}
	var decoded HistoryRejections
	if err := json.Unmarshal(w.Body.Bytes(), &decoded); err != nil || len(decoded.Items) != 1 ||
		decoded.Items[0].DiagnosticID != valid.Items[0].DiagnosticID || decoded.Items[0].Stage != "prehistory" ||
		decoded.Items[0].Source != "router" || decoded.Items[0].DownstreamHTTP == nil || *decoded.Items[0].DownstreamHTTP != 400 {
		t.Fatalf("rejections round trip = %+v err=%v", decoded, err)
	}
	if calls != 1 {
		t.Fatalf("rejection calls=%d", calls)
	}

	body := httptest.NewRecorder()
	h.ServeHTTP(body, historyControlRequest(http.MethodGet, HistoryRejectionsPath, "{}"))
	if body.Code != http.StatusBadRequest || calls != 1 {
		t.Fatalf("nonempty body status=%d calls=%d", body.Code, calls)
	}
	method := httptest.NewRecorder()
	h.ServeHTTP(method, historyControlRequest(http.MethodPost, HistoryRejectionsPath, ""))
	if method.Code != http.StatusMethodNotAllowed || method.Header().Get("Allow") != http.MethodGet {
		t.Fatalf("method status=%d allow=%q", method.Code, method.Header().Get("Allow"))
	}
	missing := httptest.NewRecorder()
	historyControlHandler(HistoryAPI{}).ServeHTTP(missing, historyControlRequest(http.MethodGet, HistoryRejectionsPath, ""))
	if missing.Code != http.StatusNotFound {
		t.Fatalf("missing provider status=%d", missing.Code)
	}
	failed := httptest.NewRecorder()
	historyControlHandler(HistoryAPI{Rejections: func(context.Context) (HistoryRejections, error) {
		return HistoryRejections{}, errors.New("synthetic read failure")
	}}).ServeHTTP(failed, historyControlRequest(http.MethodGet, HistoryRejectionsPath, ""))
	if failed.Code != http.StatusServiceUnavailable {
		t.Fatalf("read failure status=%d", failed.Code)
	}
}

func TestHistoryRejectionsRejectUnsafeLists(t *testing.T) {
	valid := validHistoryRejection()
	tooMany := make([]HistoryRejection, MaxHistoryRejectionItems+1)
	for i := range tooMany {
		tooMany[i] = valid
	}
	cases := map[string]HistoryRejections{
		"missing as_of":      {Items: []HistoryRejection{valid}},
		"nil items":          {AsOf: "2026-11-22T00:00:00Z"},
		"too many items":     {AsOf: "2026-11-22T00:00:00Z", Items: tooMany},
		"oversized as_of":    {AsOf: strings.Repeat("x", 36), Items: []HistoryRejection{valid}},
		"bad diagnostic id":  {AsOf: "2026-11-22T00:00:00Z", Items: []HistoryRejection{{DiagnosticID: "raw/../id", Stage: "prehistory", Reason: "http", Source: "router", ObservedAtMS: 1}}},
		"wrong stage":        {AsOf: "2026-11-22T00:00:00Z", Items: []HistoryRejection{{DiagnosticID: strings.Repeat("a", 32), Stage: "dispatch", Reason: "http", Source: "router", ObservedAtMS: 1}}},
		"wrong source":       {AsOf: "2026-11-22T00:00:00Z", Items: []HistoryRejection{{DiagnosticID: strings.Repeat("a", 32), Stage: "prehistory", Reason: "http", Source: "upstream", ObservedAtMS: 1}}},
		"unknown reason":     {AsOf: "2026-11-22T00:00:00Z", Items: []HistoryRejection{{DiagnosticID: strings.Repeat("a", 32), Stage: "prehistory", Reason: "insufficient_quota", Source: "router", ObservedAtMS: 1}}},
		"negative observed":  {AsOf: "2026-11-22T00:00:00Z", Items: []HistoryRejection{{DiagnosticID: strings.Repeat("a", 32), Stage: "prehistory", Reason: "http", Source: "router", ObservedAtMS: -1}}},
		"upstream http 99":   {AsOf: "2026-11-22T00:00:00Z", Items: []HistoryRejection{{DiagnosticID: strings.Repeat("a", 32), Stage: "prehistory", Reason: "http", Source: "router", ObservedAtMS: 1, UpstreamHTTP: ptr(99)}}},
		"downstream http600": {AsOf: "2026-11-22T00:00:00Z", Items: []HistoryRejection{{DiagnosticID: strings.Repeat("a", 32), Stage: "prehistory", Reason: "http", Source: "router", ObservedAtMS: 1, DownstreamHTTP: ptr(600)}}},
	}
	for name, value := range cases {
		t.Run(name, func(t *testing.T) {
			h := historyControlHandler(HistoryAPI{Rejections: func(context.Context) (HistoryRejections, error) { return value, nil }})
			w := httptest.NewRecorder()
			h.ServeHTTP(w, historyControlRequest(http.MethodGet, HistoryRejectionsPath, ""))
			if w.Code != http.StatusServiceUnavailable || w.Body.Len() > 1024 {
				t.Fatalf("unsafe rejection list status=%d body=%s", w.Code, w.Body.String())
			}
		})
	}
}

func historyDetailWithDiagnostics(diagnostics *HistoryDiagnostics) HistoryDetail {
	return HistoryDetail{Diagnostics: diagnostics}
}

func validHistoryDiagnostic(attempt int) HistoryDiagnostic {
	return HistoryDiagnostic{AttemptNo: attempt, Stage: "dispatch", Reason: "connect", Source: "router", ObservedAtMS: 1793145599000}
}

// The optional sidecar is validated before it is written: a present object must
// carry a state and records, and every record is a unique attempt 0..4 with
// closed enums and optional real HTTP statuses. Invalid evidence is 503, never
// a truncated success.
func TestHistoryDetailDiagnosticsValidation(t *testing.T) {
	valid := []struct {
		name string
		d    *HistoryDiagnostics
	}{
		{"absent", nil},
		{"available empty", &HistoryDiagnostics{State: "available", Records: []HistoryDiagnostic{}}},
		{"partial empty", &HistoryDiagnostics{State: "partial", Records: []HistoryDiagnostic{}}},
		{"unavailable empty", &HistoryDiagnostics{State: "unavailable", Records: []HistoryDiagnostic{}}},
		{"attempt zero prehistory", &HistoryDiagnostics{State: "available", Records: []HistoryDiagnostic{{AttemptNo: 0, Stage: "prehistory", Reason: "http", Source: "router", ObservedAtMS: 1, DownstreamHTTP: ptr(400)}}}},
		{"all five attempts", &HistoryDiagnostics{State: "available", Records: []HistoryDiagnostic{
			validHistoryDiagnostic(0), validHistoryDiagnostic(1), validHistoryDiagnostic(2), validHistoryDiagnostic(3), validHistoryDiagnostic(4),
		}}},
	}
	for _, tc := range valid {
		t.Run(tc.name, func(t *testing.T) {
			h := historyControlHandler(HistoryAPI{Detail: func(context.Context, string) (HistoryDetail, error) { return historyDetailWithDiagnostics(tc.d), nil }})
			w := httptest.NewRecorder()
			h.ServeHTTP(w, historyControlRequest(http.MethodGet, "/api/v3/history/requests/"+strings.Repeat("a", 32), ""))
			if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("valid diagnostics status=%d body=%s", w.Code, w.Body.String())
			}
			var decoded HistoryDetail
			if err := json.Unmarshal(w.Body.Bytes(), &decoded); err != nil {
				t.Fatalf("detail decode: %v %s", err, w.Body.String())
			}
			if (tc.d == nil) != (decoded.Diagnostics == nil) {
				t.Fatalf("diagnostics presence = %+v", decoded.Diagnostics)
			}
		})
	}

	six := make([]HistoryDiagnostic, MaxHistoryDiagnosticRecords+1)
	for i := range six {
		six[i] = validHistoryDiagnostic(0)
	}
	invalid := map[string]*HistoryDiagnostics{
		"unknown state":        {State: "complete", Records: []HistoryDiagnostic{}},
		"nil records":          {State: "available"},
		"too many records":     {State: "available", Records: six},
		"duplicate attempt":    {State: "available", Records: []HistoryDiagnostic{validHistoryDiagnostic(1), validHistoryDiagnostic(1)}},
		"attempt five":         {State: "available", Records: []HistoryDiagnostic{validHistoryDiagnostic(5)}},
		"negative attempt":     {State: "available", Records: []HistoryDiagnostic{validHistoryDiagnostic(-1)}},
		"unknown stage":        {State: "available", Records: []HistoryDiagnostic{{AttemptNo: 1, Stage: "handshake", Reason: "connect", Source: "router", ObservedAtMS: 1}}},
		"unknown reason":       {State: "available", Records: []HistoryDiagnostic{{AttemptNo: 1, Stage: "dispatch", Reason: "insufficient_quota", Source: "router", ObservedAtMS: 1}}},
		"unknown source":       {State: "available", Records: []HistoryDiagnostic{{AttemptNo: 1, Stage: "dispatch", Reason: "connect", Source: "dispatch", ObservedAtMS: 1}}},
		"negative observed":    {State: "available", Records: []HistoryDiagnostic{{AttemptNo: 1, Stage: "dispatch", Reason: "connect", Source: "router", ObservedAtMS: -1}}},
		"observed beyond date": {State: "available", Records: []HistoryDiagnostic{{AttemptNo: 1, Stage: "dispatch", Reason: "connect", Source: "router", ObservedAtMS: maxHistoryObservedMS + 1}}},
		"upstream http 99":     {State: "available", Records: []HistoryDiagnostic{{AttemptNo: 1, Stage: "dispatch", Reason: "connect", Source: "router", ObservedAtMS: 1, UpstreamHTTP: ptr(99)}}},
		"downstream http 600":  {State: "available", Records: []HistoryDiagnostic{{AttemptNo: 1, Stage: "dispatch", Reason: "connect", Source: "router", ObservedAtMS: 1, DownstreamHTTP: ptr(600)}}},
	}
	for name, diagnostics := range invalid {
		t.Run(name, func(t *testing.T) {
			h := historyControlHandler(HistoryAPI{Detail: func(context.Context, string) (HistoryDetail, error) {
				return historyDetailWithDiagnostics(diagnostics), nil
			}})
			w := httptest.NewRecorder()
			h.ServeHTTP(w, historyControlRequest(http.MethodGet, "/api/v3/history/requests/"+strings.Repeat("a", 32), ""))
			if w.Code != http.StatusServiceUnavailable || w.Body.Len() > 1024 {
				t.Fatalf("unsafe diagnostics status=%d body=%s", w.Code, w.Body.String())
			}
		})
	}

	body := httptest.NewRecorder()
	h := historyControlHandler(HistoryAPI{Detail: func(context.Context, string) (HistoryDetail, error) { return HistoryDetail{}, nil }})
	h.ServeHTTP(body, historyControlRequest(http.MethodGet, "/api/v3/history/requests/"+strings.Repeat("a", 32), "{}"))
	if body.Code != http.StatusBadRequest {
		t.Fatalf("detail with body status=%d", body.Code)
	}
}

func openAPIEnumValues(t *testing.T, schemas map[string]map[string]any, schema, property string) []string {
	t.Helper()
	properties := schemas[schema]["properties"].(map[string]any)
	raw, _ := properties[property].(map[string]any)["enum"].([]any)
	values := make([]string, len(raw))
	for i, value := range raw {
		values[i] = value.(string)
	}
	return values
}

// The published diagnostics/rejections contract and the producer validation
// share one closed vocabulary; a schema-only enum must not drift from what Core
// refuses, and vice versa.
func TestHistoryOpenAPIEnumsMatchValidation(t *testing.T) {
	schemas, err := parseOpenAPISchemas(readOpenAPI(t))
	if err != nil {
		t.Fatal(err)
	}
	reasons := []string{"unknown", "privacy_prepare", "privacy_policy_unavailable", "privacy_service_not_ready",
		"privacy_repository_unavailable", "privacy_detector_unavailable", "upstream_stream",
		"tool_identity_id_conflict", "dns", "connect", "tls", "timeout", "http", "stream", "cancel", "recovery"}
	stages := []string{"prehistory", "privacy_prepare", "dispatch", "response", "stream", "recovery"}
	sources := []string{"router", "upstream"}
	states := []string{"available", "partial", "unavailable"}
	for name, want := range map[string][]string{
		"HistoryDiagnostic.reason": reasons,
		"HistoryDiagnostic.stage":  stages,
		"HistoryDiagnostic.source": sources,
		"HistoryRejection.reason":  reasons,
		"HistoryDiagnostics.state": states,
	} {
		parts := strings.Split(name, ".")
		if got := openAPIEnumValues(t, schemas, parts[0], parts[1]); !reflect.DeepEqual(got, want) {
			t.Fatalf("%s enum = %v, want %v", name, got, want)
		}
	}
	diagnostics := schemas["HistoryDiagnostics"]["properties"].(map[string]any)
	if diagnostics["records"].(map[string]any)["maxItems"] != float64(MaxHistoryDiagnosticRecords) {
		t.Fatalf("diagnostics records maxItems = %v", diagnostics["records"].(map[string]any)["maxItems"])
	}
	rejections := schemas["HistoryRejections"]["properties"].(map[string]any)
	if rejections["items"].(map[string]any)["maxItems"] != float64(MaxHistoryRejectionItems) {
		t.Fatalf("rejections items maxItems = %v", rejections["items"].(map[string]any)["maxItems"])
	}
	if _, ok := schemas["HistoryDetail"]["properties"].(map[string]any)["diagnostics"]; !ok {
		t.Fatal("HistoryDetail does not expose the optional diagnostics object")
	}
	if schemaStrings(schemas["HistoryDetail"]["required"])["diagnostics"] {
		t.Fatal("diagnostics must stay optional for older producers")
	}

	// Every enum value is accepted by the validator, and a value outside the
	// published set is not. Stage/source are tested through the record gate.
	for _, reason := range reasons {
		record := HistoryDiagnostic{AttemptNo: 1, Stage: "dispatch", Reason: reason, Source: "router", ObservedAtMS: 1}
		if !validHistoryDiagnosticRecord(record) {
			t.Fatalf("published reason %q was refused by validation", reason)
		}
	}
	for _, stage := range stages {
		record := HistoryDiagnostic{AttemptNo: 1, Stage: stage, Reason: "unknown", Source: "router", ObservedAtMS: 1}
		if !validHistoryDiagnosticRecord(record) {
			t.Fatalf("published stage %q was refused by validation", stage)
		}
	}
	for _, source := range sources {
		record := HistoryDiagnostic{AttemptNo: 1, Stage: "dispatch", Reason: "unknown", Source: source, ObservedAtMS: 1}
		if !validHistoryDiagnosticRecord(record) {
			t.Fatalf("published source %q was refused by validation", source)
		}
	}
	if validHistoryDiagnosticRecord(HistoryDiagnostic{AttemptNo: 1, Stage: "dispatch", Reason: "not_an_enum", Source: "router", ObservedAtMS: 1}) {
		t.Fatal("validation accepted a reason outside the published set")
	}
}

func TestHistoryRejectionsOpenAPIPath(t *testing.T) {
	var document struct {
		Paths map[string]map[string]struct {
			Security  []map[string][]string      `json:"security"`
			Responses map[string]json.RawMessage `json:"responses"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(readOpenAPI(t), &document); err != nil {
		t.Fatal(err)
	}
	get, ok := document.Paths[HistoryRejectionsPath]["get"]
	if !ok || len(get.Security) != 1 || get.Security[0]["controlToken"] == nil {
		t.Fatalf("rejections OpenAPI path = %+v", document.Paths[HistoryRejectionsPath])
	}
	for _, status := range []string{"200", "400", "401", "403", "404", "405", "503"} {
		if _, ok := get.Responses[status]; !ok {
			t.Fatalf("missing rejections response %s", status)
		}
	}
}
