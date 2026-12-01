package gateway

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRelayResponseModel(t *testing.T) {
	for _, tc := range []struct {
		name, model, want string
		invalid           bool
	}{
		{"reported", `,"model":"vendor/model-v2"`, "vendor/model-v2", false},
		{"missing", "", "", false},
		{"null", `,"model":null`, "", false},
		{"empty", `,"model":""`, "", false},
		{"whitespace", `,"model":"  "`, "", true},
		{"newline only", `,"model":"\n"`, "", true},
		{"wrong type", `,"model":123`, "", true},
		{"control character", `,"model":"bad\nname"`, "", true},
		{"oversize", `,"model":"` + strings.Repeat("x", 257) + `"`, "", true},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%v", tc.name, stream), func(t *testing.T) {
				body := `{"choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}]` + tc.model + `}`
				resp := jsonResponse([]byte(body))
				if stream {
					body = "data: " + `{"choices":[{"index":0,"delta":{"content":"hello"}}]` + tc.model + `}` + "\n\ndata: [DONE]\n\n"
					resp = sseResponse([]byte(body))
				}
				w := httptest.NewRecorder()
				r, err := Relay(context.Background(), w, resp, hotRelayOptions(stream, ""))
				if err != nil {
					t.Fatal(err)
				}
				if r.ResponseModel == nil || r.ResponseModel.ReturnedModel != tc.want || r.ResponseModel.Invalid != tc.invalid || r.ResponseModel.ConflictingModel != "" {
					t.Fatalf("observation=%+v", r.ResponseModel)
				}
				if w.Body.String() != body {
					t.Fatal("model observation changed the relayed body")
				}
			})
		}
	}
}

func TestRelayResponseModelStreamConflictSurvivesLaterFramesAndTruncation(t *testing.T) {
	frame := func(model string) string {
		return `data: {"model":"` + model + `","choices":[{"index":0,"delta":{"content":"x"}}]}` + "\n\n"
	}
	for _, done := range []bool{false, true} {
		body := frame("model-a") + frame("model-b") + frame("model-a") + "data: {\"choices\":[],\"usage\":{}}\n\n"
		if done {
			body += "data: [DONE]\n\n"
		}
		r, err := Relay(context.Background(), httptest.NewRecorder(), sseResponse([]byte(body)), hotRelayOptions(true, ""))
		if (err == nil) != done || r.ResponseModel == nil || r.ResponseModel.ReturnedModel != "model-a" || r.ResponseModel.ConflictingModel != "model-b" {
			t.Fatalf("done=%v observation=%+v err=%v", done, r.ResponseModel, err)
		}
	}
}

func TestRelayDoesNotObserveModelFromErrorEnvelope(t *testing.T) {
	resp := jsonResponse([]byte(`{"model":"untrusted-error-name","error":{"message":"failed"}}`))
	resp.StatusCode = 503
	r, _ := Relay(context.Background(), httptest.NewRecorder(), resp, hotRelayOptions(false, ""))
	if r.ResponseModel != nil {
		t.Fatal("error body treated as a model declaration")
	}
}

func TestRelayDoesNotObserveModelFromStreamErrorEnvelope(t *testing.T) {
	t.Run("error only", func(t *testing.T) {
		body := []byte("data: {\"model\":\"untrusted-error-model\",\"error\":{\"code\":429,\"message\":\"failed\"}}\n\n")
		r, err := Relay(context.Background(), httptest.NewRecorder(), sseResponse(body), hotRelayOptions(true, ""))
		if err == nil || r.ResponseModel != nil {
			t.Fatalf("err=%v model=%+v, want a stream failure with no model observation", err, r.ResponseModel)
		}
	})
	t.Run("normal model survives a later error", func(t *testing.T) {
		body := []byte("data: {\"model\":\"vendor/normal\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"x\"}}]}\n\n" +
			"data: {\"model\":\"untrusted-error-model\",\"error\":{\"code\":429,\"message\":\"failed\"}}\n\n")
		r, err := Relay(context.Background(), httptest.NewRecorder(), sseResponse(body), hotRelayOptions(true, ""))
		if err == nil || r.ResponseModel == nil || r.ResponseModel.ReturnedModel != "vendor/normal" || r.ResponseModel.ConflictingModel != "" {
			t.Fatalf("err=%v model=%+v, want only the normal frame's model", err, r.ResponseModel)
		}
	})
}
