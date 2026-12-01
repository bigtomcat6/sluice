package app

import (
	"errors"
	"net/http"
)

const clientObservationHeader = "X-ModelRouter-Client"

func parseClientHeader(h http.Header) (string, error) {
	values := h.Values(clientObservationHeader)
	if len(values) == 0 {
		return "", nil
	}
	if len(values) != 1 || len(values[0]) > 32 || values[0] != "opencode" {
		return "", errors.New("client_header_invalid")
	}
	return "opencode", nil
}
