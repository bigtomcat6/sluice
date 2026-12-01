package gateway

import (
	"net/http"
	"regexp"
	"strings"
)

// ImageRefusalClass is the finite category of an explicit image refusal. It is
// the only image-specific text that may reach a public client response; the
// upstream message itself is never echoed.
type ImageRefusalClass uint8

// CodeImageRefused is recorded on the actual upstream attempt, not on the
// logical client response (which remains unsupported_content on exhaustion).
const CodeImageRefused = "image_refused"

const (
	ImageRefusalNone ImageRefusalClass = iota
	ImageRefusalUnknownImageVariant
	ImageRefusalNotMultimodal
	ImageRefusalNoImageInput
)

// Detail returns the fixed, readable client text for this category. It carries
// no upstream bytes, request text or credential material.
func (c ImageRefusalClass) Detail() string {
	switch c {
	case ImageRefusalUnknownImageVariant:
		return "the upstream rejected the image_url field as an unknown variant"
	case ImageRefusalNotMultimodal:
		return "the upstream model is not multimodal"
	case ImageRefusalNoImageInput:
		return "the upstream model does not support image input"
	default:
		return ""
	}
}

// Match whole statements, not substrings. An arbitrary qualifier after
// "cannot process images" could name a format, dimension, or policy limit.
var (
	imageVariantWords    = regexp.MustCompile("(?i)^(?:failed to deserialize(?: the JSON body into the target type)?: )?(?:(?:messages|input)\\[[0-9]+\\](?:\\.content\\[[0-9]+\\])?: )?unknown variant (?:`(?:image_url|input_image)`|'(?:image_url|input_image)'|\"(?:image_url|input_image)\")(?:, expected (?:`text`|'text'|\"text\"))?(?: at line [0-9]+ column [0-9]+)?\\.?$")
	imageMultimodalWords = regexp.MustCompile(`(?i)^(?:[a-z0-9_./:-]{1,128} is |(?:this|the|selected) model is )?not a multi-?modal model\.?$`)
	imageInputWords      = regexp.MustCompile(`(?i)^(?:(?:invalid content type\. )?image_url is only supported by certain models|no endpoints found that support image input|(?:(?:this|the|selected) model|model [a-z0-9_./:-]{1,128}) (?:does not|doesn't) (?:support|accept) (?:image input|images)|image input is not supported(?: for this model)?|(?:(?:当前|该)?模型)?不支持(?:图片|图像|多模态|视觉|识图)(?:输入)?)[.。]?$`)
)

// ClassifyImageRefusal returns the finite category for one complete upstream
// error message, or ImageRefusalNone. The caller must separately prove the sent
// request actually carried an image: a text-only request that happens to
// contain these words in a 400 is not image evidence and keeps its ordinary
// classification.
func ClassifyImageRefusal(status int, message string) ImageRefusalClass {
	switch status {
	case http.StatusBadRequest, http.StatusUnsupportedMediaType, http.StatusUnprocessableEntity:
	default:
		return ImageRefusalNone
	}
	message = strings.TrimSpace(message)
	switch {
	case imageVariantWords.MatchString(message):
		return ImageRefusalUnknownImageVariant
	case imageMultimodalWords.MatchString(message):
		return ImageRefusalNotMultimodal
	case imageInputWords.MatchString(message):
		return ImageRefusalNoImageInput
	default:
		return ImageRefusalNone
	}
}

// ImageRefusal reports whether one complete upstream error message is an
// explicit model-level refusal of the image input itself.
func ImageRefusal(status int, message string) bool {
	return ClassifyImageRefusal(status, message) != ImageRefusalNone
}
