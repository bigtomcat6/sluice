package gateway

import (
	"errors"
	"net/http"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/protocol"
	"sluice/internal/upstream"
)

func imageErrorMessage(body string) string {
	message, _ := upstream.ExtractUpstreamErrorMessage([]byte(body))
	return message
}

func TestImageRefusalRecognition(t *testing.T) {
	yes := []string{
		`{"error":{"message":"Failed to deserialize the JSON body into the target type: messages[0]: unknown variant ` + "`image_url`" + `, expected ` + "`text`" + `"}}`,
		`{"error":{"message":"Failed to deserialize the JSON body into the target type: input[0].content[1]: unknown variant ` + "`input_image`" + `"}}`,
		`{"error":{"message":"Invalid content type. image_url is only supported by certain models.","type":"invalid_request_error"}}`,
		`{"error":{"message":"Qwen3-32B is not a multimodal model","type":"BadRequestError"}}`,
		`{"error":{"message":"This model does not support image input"}}`,
		`{"error":{"message":"Image input is not supported for this model"}}`,
		`{"error":{"message":"当前模型不支持图片输入"}}`,
	}
	for _, body := range yes {
		if !ImageRefusal(http.StatusBadRequest, imageErrorMessage(body)) {
			t.Errorf("not read as an image refusal: %s", body)
		}
	}
	for _, status := range []int{http.StatusUnsupportedMediaType, http.StatusUnprocessableEntity} {
		if !ImageRefusal(status, "image input is not supported") {
			t.Errorf("status %d not read as an image refusal", status)
		}
	}
	no := []string{
		`{"error":{"message":"Failed to deserialize the JSON body into the target type: tools[0]: unknown variant ` + "`custom`" + `"}}`,
		`{"error":{"message":"You exceeded your current quota"}}`,
		`{"error":{"message":"prompt is too long"}}`,
		`{"error":{"message":"Insufficient balance"}}`,
	}
	for _, body := range no {
		if ImageRefusal(http.StatusBadRequest, imageErrorMessage(body)) {
			t.Errorf("read as an image refusal: %s", body)
		}
	}
	if ImageRefusal(http.StatusTooManyRequests, "not a multimodal model") {
		t.Error("a 429 read as an image refusal")
	}
	if ImageRefusal(http.StatusInternalServerError, "image input is not supported") {
		t.Error("a 500 read as an image refusal")
	}
}

// The public detail is a finite category with fixed text. Upstream bytes never
// select or enter it, even when the same message carries model-level words.
func TestImageRefusalClassificationIsFinite(t *testing.T) {
	for _, tc := range []struct {
		body   string
		class  ImageRefusalClass
		detail string
	}{
		{`{"error":{"message":"Failed to deserialize: unknown variant ` + "`image_url`" + `"}}`, ImageRefusalUnknownImageVariant, "the upstream rejected the image_url field as an unknown variant"},
		{`{"error":{"message":"Qwen3 is not a multimodal model"}}`, ImageRefusalNotMultimodal, "the upstream model is not multimodal"},
		{`{"error":{"message":"This model does not support image input"}}`, ImageRefusalNoImageInput, "the upstream model does not support image input"},
		{`{"error":{"message":"messages[1].content[0]: unknown variant ` + "`image_url`, expected `text`" + ` at line 1 column 129"}}`, ImageRefusalUnknownImageVariant, "the upstream rejected the image_url field as an unknown variant"},
	} {
		if class := ClassifyImageRefusal(http.StatusBadRequest, imageErrorMessage(tc.body)); class != tc.class {
			t.Errorf("class(%s)=%d, want %d", tc.body, class, tc.class)
		}
		if detail := tc.class.Detail(); detail != tc.detail {
			t.Errorf("detail=%q, want %q", detail, tc.detail)
		}
	}
	if detail := ImageRefusalNone.Detail(); detail != "" {
		t.Fatalf("none detail=%q", detail)
	}
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"content policy", http.StatusBadRequest, `{"error":{"message":"This model does not support image input: content policy violation"}}`},
		{"format", http.StatusBadRequest, `{"error":{"message":"This model does not support image input: image format is not supported"}}`},
		{"size", http.StatusUnprocessableEntity, `{"error":{"message":"image input is not supported: request payload too large"}}`},
		{"invalid image bytes", http.StatusUnsupportedMediaType, `{"error":{"message":"image input is not supported: invalid image data"}}`},
		{"policy-only image words", http.StatusBadRequest, `{"error":{"message":"image content is not allowed by the safety system"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if class := ClassifyImageRefusal(tc.status, imageErrorMessage(tc.body)); class != ImageRefusalNone {
				t.Fatalf("format/content/size refusal classified as a model capability: %d %s", class, tc.body)
			}
		})
	}
}

func TestAuditInstanceBodyAllowsImagesOnly(t *testing.T) {
	image := []byte(`{"model":"router","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://media.example.test/a.png"}}]}]}`)
	if err := AuditInstanceBody(protocol.OpenAIChat, image); err != nil {
		t.Fatalf("image refused: %v", err)
	}
	audio := []byte(`{"model":"router","messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"AA==","format":"wav"}}]}]}`)
	var ge *Error
	if err := AuditInstanceBody(protocol.OpenAIChat, audio); err == nil || !errors.As(err, &ge) || ge.Code != CodeUnsupportedContent {
		t.Fatalf("audio was admitted: %v", err)
	}
}

func TestImageInputEstimateChargesFixedTokens(t *testing.T) {
	plain := []byte(`{"model":"router","messages":[{"role":"user","content":"one"}]}`)
	withImage := []byte(`{"model":"router","messages":[{"role":"user","content":[{"type":"text","text":"one"},{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAFgwJ/lZ8R3wAAAABJRU5ErkJggg=="}}]}]}`)
	reqPlain, err := ValidateRequest(plain)
	if err != nil {
		t.Fatal(err)
	}
	reqImage, err := ValidateRequest(withImage)
	if err != nil {
		t.Fatal(err)
	}
	route := configured.Route{API: "openai-compatible", ModelID: "route", UpstreamModel: "wire", Limit: configured.Limit{Context: 1 << 20, Output: 100}, Capabilities: &configured.InstanceSpec{Images: true}}
	ePlain, err := EvaluateCandidate(reqPlain, route, RequestBudget{Output: 100})
	if err != nil {
		t.Fatal(err)
	}
	eImage, err := EvaluateCandidate(reqImage, route, RequestBudget{Output: 100})
	if err != nil {
		t.Fatal(err)
	}
	if eImage.Fit.Input != ePlain.Fit.Input+ImageInputTokenAllowance {
		t.Fatalf("image estimate %d is not text estimate %d + %d", eImage.Fit.Input, ePlain.Fit.Input, ImageInputTokenAllowance)
	}
}

func TestRequestHasImages(t *testing.T) {
	plain, err := ValidateRequest([]byte(`{"model":"router","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if images, err := RequestHasImages(plain); err != nil || images {
		t.Fatalf("text request images=%v err=%v", images, err)
	}
	image, err := ValidateRequest([]byte(`{"model":"router","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://media.example.test/a.png"}}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if images, err := RequestHasImages(image); err != nil || !images {
		t.Fatalf("image request images=%v err=%v", images, err)
	}
}
