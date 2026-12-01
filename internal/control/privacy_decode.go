package control

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"unicode/utf8"

	"sluice/internal/jsonstrict"
	"sluice/internal/privacy"
)

type PrivacyRevealRequest struct {
	HitID string `json:"hit_id"`
}
type PrivacyRevealResult struct {
	Value string `json:"value"`
}

// ReadPrivacyBody observes the raw bound, including trailing whitespace.
func ReadPrivacyBody(r *http.Request, max int) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, int64(max)+1))
	if len(raw) > max {
		return nil, &privacy.Error{Code: privacy.CodePayloadTooLarge}
	}
	if err != nil {
		return nil, &privacy.Error{Code: privacy.CodeInvalid}
	}
	return raw, nil
}

func privacyObject(raw []byte, required []string, optional ...string) (map[string]json.RawMessage, error) {
	invalid := func() (map[string]json.RawMessage, error) { return nil, &privacy.Error{Code: privacy.CodeInvalid} }
	if !utf8.Valid(raw) || jsonstrict.CheckNoDuplicateKeys(raw) != nil {
		return invalid()
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil || obj == nil {
		return invalid()
	}
	for _, k := range required {
		if _, ok := obj[k]; !ok {
			return invalid()
		}
	}
	for k, v := range obj {
		found := false
		for _, allowed := range append(append([]string{}, required...), optional...) {
			if k == allowed {
				found = true
			}
		}
		if !found || bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
			return invalid()
		}
	}
	return obj, nil
}

func DecodePrivacyPreview(raw []byte) (privacy.PreviewRequest, error) {
	var out privacy.PreviewRequest
	obj, err := privacyObject(raw, []string{"base_revision", "text"}, "settings")
	if err != nil {
		return out, err
	}
	if json.Unmarshal(obj["base_revision"], &out.BaseRevision) != nil || out.BaseRevision == "" || json.Unmarshal(obj["text"], &out.Text) != nil {
		return out, &privacy.Error{Code: privacy.CodeInvalid}
	}
	if len(out.Text) > 16<<10 {
		return out, &privacy.Error{Code: privacy.CodePayloadTooLarge}
	}
	if settings, ok := obj["settings"]; ok {
		s, err := privacy.DecodeSettings(settings)
		if err != nil {
			return out, err
		}
		out.Settings = &s
	}
	return out, nil
}

func DecodePrivacyReveal(raw []byte) (PrivacyRevealRequest, error) {
	var out PrivacyRevealRequest
	obj, err := privacyObject(raw, []string{"hit_id"})
	if err != nil {
		return out, err
	}
	if json.Unmarshal(obj["hit_id"], &out.HitID) != nil || !PrivacyID(out.HitID, 128) {
		return out, &privacy.Error{Code: privacy.CodeInvalid}
	}
	return out, nil
}

func DecodePrivacyEmpty(raw []byte) error {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	_, err := privacyObject(raw, nil)
	return err
}

func DecodePrivacyModelCommand(raw []byte) (privacy.ModelCommand, error) {
	var out privacy.ModelCommand
	if len(bytes.TrimSpace(raw)) == 0 {
		return out, nil
	}
	obj, err := privacyObject(raw, nil, "model_id", "base_revision")
	if err != nil {
		return out, err
	}
	if value, ok := obj["model_id"]; ok && (json.Unmarshal(value, &out.ModelID) != nil || !privacy.ValidModelID(out.ModelID)) {
		return out, &privacy.Error{Code: privacy.CodeInvalid}
	}
	if value, ok := obj["base_revision"]; ok && (json.Unmarshal(value, &out.BaseRevision) != nil || out.BaseRevision == "") {
		return out, &privacy.Error{Code: privacy.CodeInvalid}
	}
	return out, nil
}
