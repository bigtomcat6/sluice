package control

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"sluice/internal/concurrency"
)

func concurrencyTestHandler(now time.Time, api ConcurrencyAPI) http.Handler {
	handler := NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost).(*Handler)
	handler.now = func() time.Time { return now }
	return WithConcurrency(handler, api)
}

func concurrencyStamp(ms int64) string {
	return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z")
}

func TestConcurrencyChoicesAndDetailEnvelope(t *testing.T) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	dayStart := now.Add(-10 * time.Hour).UnixMilli()
	var choicesCalls, detailCalls int
	var gotQuery ConcurrencyQuery
	api := ConcurrencyAPI{
		Choices: func(context.Context) ([]concurrency.Choice, error) {
			choicesCalls++
			return []concurrency.Choice{{Provider: "acme", Vendor: "opencode-go"}}, nil
		},
		Detail: func(_ context.Context, query ConcurrencyQuery) (concurrency.Detail, error) {
			detailCalls++
			gotQuery = query
			return concurrency.Detail{
				Provider: query.Provider,
				AsOfMS:   now.UnixMilli(),
				Window:   concurrency.Window{FromMS: now.Add(-72 * time.Hour).UnixMilli(), ToMS: now.UnixMilli()},
				Day:      concurrency.Window{FromMS: query.DayStartMS, ToMS: now.UnixMilli()},
				Avg72:    concurrency.Levels{Levels: []concurrency.Level{}, Summary: concurrency.Summary{}},
				Today:    concurrency.Today{Levels: []concurrency.Level{}, Summary: concurrency.Summary{}, Series: []concurrency.Bucket{}},
				Verdict:  concurrency.Verdict{Kind: concurrency.VerdictSingle},
				Excluded: concurrency.Excluded{},
			}, nil
		},
	}
	handler := concurrencyTestHandler(now, api)

	response := quotaValueRequest(t, handler, http.MethodGet, ConcurrencyPath, testToken, "", "")
	if response.Code != http.StatusOK {
		t.Fatalf("choices status=%d body=%s", response.Code, response.Body.String())
	}
	var choices ConcurrencyResponse
	if err := json.Unmarshal(response.Body.Bytes(), &choices); err != nil {
		t.Fatal(err)
	}
	if len(choices.Choices) != 1 || choices.Choices[0].Provider != "acme" || choices.Detail != nil {
		t.Fatalf("choices envelope=%+v", choices)
	}
	if choicesCalls != 1 || detailCalls != 0 {
		t.Fatalf("calls choices=%d detail=%d", choicesCalls, detailCalls)
	}

	response = quotaValueRequest(t, handler, http.MethodGet, ConcurrencyPath+"?provider=acme&day_start="+concurrencyStamp(dayStart), testToken, "", "")
	if response.Code != http.StatusOK {
		t.Fatalf("detail status=%d body=%s", response.Code, response.Body.String())
	}
	var detail ConcurrencyResponse
	if err := json.Unmarshal(response.Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	if detail.Choices == nil || len(detail.Choices) != 0 || detail.Detail == nil || detail.Detail.Provider != "acme" {
		t.Fatalf("detail envelope=%+v", detail)
	}
	if gotQuery.Provider != "acme" || gotQuery.DayStartMS != dayStart {
		t.Fatalf("query=%+v", gotQuery)
	}
	if choicesCalls != 1 || detailCalls != 1 {
		t.Fatalf("calls choices=%d detail=%d", choicesCalls, detailCalls)
	}
}

func TestConcurrencyRejectsInvalidQueryBeforeTheStore(t *testing.T) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	dayStart := now.Add(-10 * time.Hour).UnixMilli()
	valid := concurrencyStamp(dayStart)
	var calls int
	api := ConcurrencyAPI{
		Choices: func(context.Context) ([]concurrency.Choice, error) {
			calls++
			return nil, nil
		},
		Detail: func(context.Context, ConcurrencyQuery) (concurrency.Detail, error) {
			calls++
			return concurrency.Detail{}, nil
		},
	}
	handler := concurrencyTestHandler(now, api)
	badTimes := []string{
		"",
		"2026-11-26T02:00:00Z",
		"2026-11-26T02:00:00.00Z",
		"2026-11-26t02:00:00.000Z",
		"2026-11-26T02:00:00.000z",
		"2026-11-26T02:00:00.000+00:00",
		"2026-02-30T02:00:00.000Z",
		"2026-11-26T24:00:00.000Z",
		"2026-11-26T02:60:00.000Z",
		"2026-11-26T02:00:60.000Z",
		concurrencyStamp(now.Add(-26 * time.Hour).UnixMilli()),
		concurrencyStamp(now.Add(-27 * time.Hour).UnixMilli()),
		concurrencyStamp(now.Add(time.Millisecond).UnixMilli()),
	}
	for _, value := range badTimes {
		target := ConcurrencyPath + "?provider=acme&day_start=" + value
		response := quotaValueRequest(t, handler, http.MethodGet, target, testToken, "", "")
		if response.Code != http.StatusBadRequest {
			t.Fatalf("%q status=%d body=%s", value, response.Code, response.Body.String())
		}
	}
	cases := []string{
		ConcurrencyPath + "?provider=acme",
		ConcurrencyPath + "?day_start=" + valid,
		ConcurrencyPath + "?provider=acme&day_start=" + valid + "&day_start=" + valid,
		ConcurrencyPath + "?provider=acme&provider=acme&day_start=" + valid,
		ConcurrencyPath + "?provider=acme&day_start=" + valid + "&extra=1",
		ConcurrencyPath + "?provider=ACME&day_start=" + valid,
		ConcurrencyPath + "?provider=../acme&day_start=" + valid,
		ConcurrencyPath + "?provider=&day_start=" + valid,
	}
	for _, target := range cases {
		response := quotaValueRequest(t, handler, http.MethodGet, target, testToken, "", "")
		if response.Code != http.StatusBadRequest {
			t.Fatalf("%q status=%d body=%s", target, response.Code, response.Body.String())
		}
	}
	if calls != 0 {
		t.Fatalf("invalid queries reached the data boundary %d times", calls)
	}

	// A body on this GET is not this route's request.
	response := quotaValueRequest(t, handler, http.MethodGet, ConcurrencyPath, testToken, "", "{}")
	if response.Code != http.StatusBadRequest {
		t.Fatalf("body status=%d body=%s", response.Code, response.Body.String())
	}
	if calls != 0 {
		t.Fatalf("body reached the data boundary %d times", calls)
	}
}

func TestConcurrencyRequiresExactGetAndHandlesUnavailable(t *testing.T) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	handler := concurrencyTestHandler(now, ConcurrencyAPI{})
	response := quotaValueRequest(t, handler, http.MethodPost, ConcurrencyPath, testToken, "", "")
	if response.Code != http.StatusMethodNotAllowed || response.Header().Get("Allow") != http.MethodGet {
		t.Fatalf("method status=%d allow=%q", response.Code, response.Header().Get("Allow"))
	}
	response = quotaValueRequest(t, handler, http.MethodGet, ConcurrencyPath+"/", testToken, "", "")
	if response.Code != http.StatusNotFound {
		t.Fatalf("suffix status=%d body=%s", response.Code, response.Body.String())
	}

	handler = concurrencyTestHandler(now, ConcurrencyAPI{Choices: func(context.Context) ([]concurrency.Choice, error) {
		return nil, &ConfigError{Status: http.StatusServiceUnavailable, Code: "concurrency_unavailable"}
	}})
	response = quotaValueRequest(t, handler, http.MethodGet, ConcurrencyPath, testToken, "", "")
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("unavailable status=%d body=%s", response.Code, response.Body.String())
	}
	recorder := quotaValueRequest(t, handler, http.MethodGet, ConcurrencyPath, "", "", "")
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status=%d", recorder.Code)
	}
}
