package app

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"sluice/internal/responsemodel"
)

func TestResponseModelDispatchToHistory(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, failover := range []bool{false, true} {
			t.Run(fmt.Sprintf("stream=%v/failover=%v", stream, failover), func(t *testing.T) {
				calls := 0
				d, st := failoverDispatcher(t, failover, roundTripFunc(func(req *http.Request) (*http.Response, error) {
					calls++
					if failover && calls == 1 {
						return hotResponse(429, `{"error":"failed","model":"error-is-not-a-model"}`), nil
					}
					body := `{"model":"returned-v2",` + strings.TrimPrefix(hotOK, "{")
					resp := hotResponse(200, body)
					if stream {
						resp = hotResponse(200, "data: {\"model\":\"returned-v2\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"OK\"}}]}\n\ndata: [DONE]\n\n")
						resp.Header.Set("Content-Type", "text/event-stream")
					}
					return resp, nil
				}))
				w, err := failoverDispatch(d, context.Background(), stream)
				if err != nil || w.Code != 200 {
					t.Fatalf("dispatch: %v", err)
				}
				hotShutdown(t, d.queue, false)
				api, err := historyForControl(st, "model-epoch", time.Now)
				if err != nil {
					t.Fatal(err)
				}
				detail, err := api.Detail(context.Background(), fmt.Sprintf("%032x", 1))
				if err != nil {
					t.Fatal(err)
				}
				if detail.ResponseModel == nil || detail.ResponseModel.ReturnedModel != "returned-v2" || detail.ResponseModel.State != "different" {
					t.Fatalf("model=%+v", detail.ResponseModel)
				}
				if failover && (len(detail.Attempts) != 2 || detail.Attempts[0].ResponseModel != nil || detail.Attempts[1].ResponseModel == nil || detail.Attempts[1].ResponseModel.ReturnedModel != "returned-v2") {
					t.Fatalf("attempts=%+v", detail.Attempts)
				}
				if !strings.Contains(w.Body.String(), "returned-v2") {
					t.Fatal("response changed")
				}
			})
		}
	}
}

func TestHistoryResponseModelComparison(t *testing.T) {
	for _, tc := range []struct {
		name, expected string
		o              *responsemodel.Observation
		state          string
	}{
		{"legacy", "model", nil, ""},
		{"missing", "model", &responsemodel.Observation{}, "missing"},
		{"same", "model", &responsemodel.Observation{ReturnedModel: "model"}, "match"},
		{"different", "model", &responsemodel.Observation{ReturnedModel: "other"}, "different"},
		{"no prefix guessing", "model", &responsemodel.Observation{ReturnedModel: "model-mini"}, "different"},
		{"conflict", "model", &responsemodel.Observation{ReturnedModel: "model", ConflictingModel: "other"}, "conflict"},
		{"invalid", "model", &responsemodel.Observation{ReturnedModel: "model", Invalid: true}, "invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := historyResponseModel(tc.o, tc.expected)
			if tc.o == nil {
				if got != nil {
					t.Fatal("unknown inferred")
				}
				return
			}
			if got == nil || got.State != tc.state || got.ReturnedModel != tc.o.ReturnedModel || got.ConflictingModel != tc.o.ConflictingModel {
				t.Fatalf("view=%+v", got)
			}
		})
	}
}
