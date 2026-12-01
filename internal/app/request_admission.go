package app

import (
	"errors"
	"io"
	"os"
	"strconv"

	"sluice/internal/gateway"
	"sluice/internal/requestbudget"
	"sluice/internal/upstream"
)

// defaultRequestLimits are the request chain bounds a production edge uses:
// the fixed hard cap and the process-wide shared budget. The isolated test
// instance may pin a smaller hard cap so boundary behavior is exercised
// without allocating a production-sized body.
func defaultRequestLimits() requestbudget.Limits {
	if os.Getenv("ROUTER_TEST_INSTANCE") == "1" {
		if raw := os.Getenv("ROUTER_TEST_REQUEST_HARD_CAP"); raw != "" {
			if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n > 0 {
				return requestbudget.Limits{HardCap: n}
			}
		}
	}
	return requestbudget.ProductionLimits()
}

// requestBounds is the handler's request chain bounds. The per-handler field is
// a narrow test hook; production leaves it zero and uses defaultRequestLimits.
func (h *dataHandler) requestBounds() requestbudget.Limits {
	if h.requestLimits.HardCap > 0 || h.requestLimits.Budget != nil {
		return h.requestLimits.Normalized()
	}
	return defaultRequestLimits()
}

// requestAdmission is the HTTP edge's one reservation for a request body. The
// hold is created before the first read and released exactly once after the
// whole dispatch, so every later representation the request builds charges the
// same shared budget.
func requestAdmission(limits requestbudget.Limits) (requestbudget.Limits, *requestbudget.Hold) {
	hold := limits.NewHold()
	limits.Hold = hold
	return limits, hold
}

// readAdmittedRequest reads one request body under the shared request budget.
// A declared Content-Length is reserved before any read, but it is only the
// basis: a reader that produces more is admitted in the same bounded growth
// steps as an unknown-length body. Every growth step is reserved before the
// read and the append that could allocate it, so a full budget refuses without
// reading. Nothing waits for room. A measured body above the hard cap is
// ErrOverHardCap (413); a body the shared budget cannot hold is ErrNoSpace
// (503).
func readAdmittedRequest(r io.Reader, declared int64, limits requestbudget.Limits, hold *requestbudget.Hold) ([]byte, error) {
	if hold == nil {
		hold = limits.Hold
	}
	if hold != nil {
		limits.Hold = hold
	}
	hardCap := limits.HardCapLimit()
	if declared > 0 {
		if declared > hardCap {
			return nil, requestbudget.ErrOverHardCap
		}
		if err := limits.ReserveMeasured(declared); err != nil {
			return nil, err
		}
	}

	// The first scratch buffer is the first body increment. Reserve it before
	// the allocation; a declared length already covers a smaller first buffer.
	scratchSize := int64(requestbudget.ReserveUnit)
	if declared > 0 && declared < scratchSize {
		scratchSize = declared
	}
	if scratchSize > hardCap {
		scratchSize = hardCap
	}
	if scratchSize < 1 {
		scratchSize = 1
	}
	if err := reserveAdmittedGrowth(hold, scratchSize); err != nil {
		return nil, err
	}
	scratch := make([]byte, scratchSize)

	var body []byte
	for {
		// This read can append a whole scratch buffer. Reserve the resulting
		// representation before the read, not after it, so an exhausted budget
		// never performs an uncharged read or allocation.
		want := int64(len(body)) + int64(len(scratch))
		if want > hardCap {
			want = hardCap
		}
		if err := reserveAdmittedGrowth(hold, want); err != nil {
			return nil, err
		}
		n, err := r.Read(scratch)
		if n > 0 {
			total := int64(len(body)) + int64(n)
			if total > hardCap {
				return nil, requestbudget.ErrOverHardCap
			}
			body = append(body, scratch[:n]...)
		}
		if err == io.EOF {
			return body, nil
		}
		if err != nil {
			return nil, err
		}
	}
}

// reserveAdmittedGrowth grows the request's one reservation, mapping the hold's
// single refusal onto the read path's fixed budget category. A nil hold only
// applies the hard cap already checked by the caller.
func reserveAdmittedGrowth(hold *requestbudget.Hold, n int64) error {
	if hold == nil {
		return nil
	}
	if err := hold.ReserveRepresentation(n); err != nil {
		return requestbudget.ErrNoSpace
	}
	return nil
}

// requestReadRefusal maps a read failure onto the edge's fixed categories.
// Errors.Is distinguishes the two budget refusals from a transport failure.
func requestReadRefusal(err error) (int, string, string) {
	switch {
	case errors.Is(err, requestbudget.ErrOverHardCap):
		return 413, gateway.CodeBodyTooLarge, "the request body is too large"
	case errors.Is(err, requestbudget.ErrNoSpace):
		return 503, gateway.CodeBudgetUnavailable, "the request body does not fit the shared live-request budget"
	}
	return 400, "invalid_request", "the request body could not be read"
}

// budgetRefusal maps a request-chain budget sentinel onto the same fixed edge
// categories after the body was read. It reports ok=false for any other error.
func budgetRefusal(err error) (status int, code, message string, ok bool) {
	var upstreamError *upstream.Error
	switch {
	case errors.Is(err, requestbudget.ErrOverHardCap), errors.As(err, &upstreamError) && upstreamError.Code == upstream.CodeTooLarge:
		return 413, gateway.CodeBodyTooLarge, safeMessage(gateway.CodeBodyTooLarge), true
	case errors.Is(err, requestbudget.ErrNoSpace):
		return 503, gateway.CodeBudgetUnavailable, safeMessage(gateway.CodeBudgetUnavailable), true
	}
	return 0, "", "", false
}
