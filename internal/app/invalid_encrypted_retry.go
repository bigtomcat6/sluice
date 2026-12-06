package app

import (
	"bytes"
	"io"
	"net/http"

	"sluice/internal/gateway"
	"sluice/internal/upstream"
)

const maxInvalidEncryptedBody = 64 << 10

// invalidEncryptedRetry hides one complete 400 invalid_encrypted_content
// response from its caller and retries the same target once with every sealed
// reasoning input item removed. Only that one request-history mismatch is
// retried; a second failure is returned unchanged and follows the ordinary
// failure/health path.
type invalidEncryptedRetry struct {
	base      http.RoundTripper
	body      []byte
	authorize func() bool
	onRetry   func(clean []byte, textDropped bool)
	retried   bool
}

func (r *invalidEncryptedRetry) Retried() bool { return r != nil && r.retried }

type readError struct{ err error }

func (r readError) Read([]byte) (int, error) { return 0, r.err }

func (r *invalidEncryptedRetry) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := r.base.RoundTrip(req)
	if err != nil || resp == nil || resp.StatusCode != http.StatusBadRequest || r.retried {
		return resp, err
	}
	if resp.Body == nil {
		return resp, nil
	}
	data, readErr := io.ReadAll(io.LimitReader(resp.Body, maxInvalidEncryptedBody+1))
	_ = resp.Body.Close()
	if readErr != nil {
		// Preserve the read failure for the ordinary neutral classification.
		resp.Body = io.NopCloser(io.MultiReader(bytes.NewReader(data), readError{err: readErr}))
		return resp, nil
	}
	if len(data) > maxInvalidEncryptedBody || !upstream.InvalidEncryptedContent(resp.StatusCode, data) {
		resp.Body = io.NopCloser(bytes.NewReader(data))
		return resp, nil
	}
	clean, dropped, textDropped, stripErr := gateway.StripResponsesReasoningHistory(r.body)
	if stripErr != nil || !dropped {
		resp.Body = io.NopCloser(bytes.NewReader(data))
		return resp, nil
	}
	retry := req.Clone(req.Context())
	retry.Body = io.NopCloser(bytes.NewReader(clean))
	retry.ContentLength = int64(len(clean))
	retry.GetBody = nil
	// Reauthorize only after all retry preparation, at the send boundary.
	// A suppressed resend leaves the original rejection visible to the caller.
	if req.Context().Err() != nil || !r.authorize() {
		resp.Body = io.NopCloser(bytes.NewReader(data))
		return resp, nil
	}
	r.retried = true
	if r.onRetry != nil {
		r.onRetry(clean, textDropped)
	}
	return r.base.RoundTrip(retry)
}
