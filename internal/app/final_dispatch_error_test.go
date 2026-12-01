package app

// Narrow dispatcher-boundary coverage for the terminal error envelope. The
// integration suite exercises the real Core; these cases use the existing
// app seams only where an upstream cannot produce the condition (prepare and
// transport failures, a metadata barrier failure and an already-committed
// response). No production encoder is replaced.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"sluice/internal/configured"
	"sluice/internal/gateway"
	"sluice/internal/protocol"
	"sluice/internal/upstream"
)

const finalDispatchPrivate = "FINAL_DISPATCH_PRIVATE"

func finalDispatchGemini(d *Dispatcher, ctx context.Context) (*httptest.ResponseRecorder, error) {
	w := httptest.NewRecorder()
	body := json.RawMessage(`{"contents":[{"role":"user","parts":[{"text":"` + finalDispatchPrivate + `"}]}]}`)
	err := d.DispatchRequest(ctx, w, configured.RequestContext{EndpointID: "build", Resource: string(protocol.Gemini), Protocol: protocol.Gemini}, http.Header{"X-Session-Id": {"final-dispatch-gemini"}}, body)
	return w, err
}

func requireFinalDispatchGeminiError(t *testing.T, w *httptest.ResponseRecorder, err error, wantStatus int, wantErrorCode string, wantWireStatus string) {
	t.Helper()
	var appErr *Error
	if !errors.As(err, &appErr) || appErr.Code != wantErrorCode || appErr.Status != wantStatus {
		t.Fatalf("terminal error=%v status=%d body=%s", err, w.Code, w.Body.String())
	}
	if w.Code != wantStatus {
		t.Fatalf("terminal status=%d want=%d body=%s", w.Code, wantStatus, w.Body.String())
	}
	if strings.Contains(w.Body.String(), finalDispatchPrivate) {
		t.Fatalf("terminal error leaked the request body: %s", w.Body.String())
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil {
		t.Fatalf("terminal error is not JSON: %v body=%s", err, w.Body.String())
	}
	if requestID, ok := doc["request_id"]; ok {
		t.Fatalf("native terminal error kept the Chat request_id: %s", requestID)
	}
	var nested map[string]json.RawMessage
	if err := json.Unmarshal(doc["error"], &nested); err != nil {
		t.Fatalf("terminal error has no error object: %v body=%s", err, w.Body.String())
	}
	if requestID, ok := nested["request_id"]; ok {
		t.Fatalf("native terminal error kept the nested Chat request_id: %s", requestID)
	}
	if got := string(nested["code"]); got != strconv.Itoa(wantStatus) {
		t.Fatalf("terminal numeric code=%s want=%d body=%s", got, wantStatus, w.Body.String())
	}
	var status string
	if err := json.Unmarshal(nested["status"], &status); err != nil || status != wantWireStatus {
		t.Fatalf("terminal protocol status=%q want=%q body=%s", status, wantWireStatus, w.Body.String())
	}
}

func TestFinalDispatchNativeErrorEnvelope(t *testing.T) {
	t.Run("prepare_failure", func(t *testing.T) {
		d, _ := attemptDispatcher(t, 1, roundTripFunc(func(*http.Request) (*http.Response, error) {
			t.Error("prepare failure reached the transport")
			return nil, errors.New("unexpected transport")
		}), func(s *seams) {
			s.prepare = func(configured.Route, json.RawMessage, bool, string, string) (upstream.PreparedRequest, error) {
				return upstream.PreparedRequest{}, errors.New("synthetic prepare failure")
			}
		})
		w, err := finalDispatchGemini(d, context.Background())
		requireFinalDispatchGeminiError(t, w, err, http.StatusInternalServerError, "internal_error", "INTERNAL")
	})

	t.Run("transport_failure", func(t *testing.T) {
		d, _ := attemptDispatcher(t, 1, roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("synthetic transport failure")
		}))
		w, err := finalDispatchGemini(d, context.Background())
		requireFinalDispatchGeminiError(t, w, err, http.StatusBadGateway, "upstream_connect_failed", "INTERNAL")
	})

	t.Run("telemetry_failure", func(t *testing.T) {
		d, _ := attemptDispatcher(t, 1, roundTripFunc(func(*http.Request) (*http.Response, error) {
			return hotResponse(http.StatusServiceUnavailable, `{"error":"`+finalDispatchPrivate+`"}`), nil
		}))
		db, err := sql.Open("sqlite", filepath.Join(os.Getenv("HOME"), "test.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			// The barrier failure enqueues one bounded retry. Stop the worker
			// before dropping the trigger so this fixture cannot hold cleanup
			// open while a retry transaction is waiting on SQLite.
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			_ = d.queue.Shutdown(ctx)
			_, _ = db.Exec(`DROP TRIGGER IF EXISTS fail_final_dispatch_terminal`)
			_ = db.Close()
		})
		if _, err := db.Exec(`CREATE TRIGGER fail_final_dispatch_terminal BEFORE UPDATE OF finalization_hash ON request_records BEGIN SELECT RAISE(ABORT,'test'); END`); err != nil {
			t.Fatal(err)
		}
		w, dispatchErr := finalDispatchGemini(d, context.Background())
		requireFinalDispatchGeminiError(t, w, dispatchErr, http.StatusServiceUnavailable, "telemetry_unavailable", "UNAVAILABLE")
	})

	t.Run("cancellation_keeps_499_without_writing", func(t *testing.T) {
		var cancel context.CancelFunc
		d, _ := attemptDispatcher(t, 1, roundTripFunc(func(*http.Request) (*http.Response, error) {
			cancel()
			return nil, context.Canceled
		}))
		ctx, stop := context.WithCancel(context.Background())
		cancel = stop
		defer stop()
		w, err := finalDispatchGemini(d, ctx)
		var appErr *Error
		if !errors.As(err, &appErr) || appErr.Code != gateway.CodeCancelled || appErr.Status != 499 {
			t.Fatalf("cancelled terminal error=%v body=%s", err, w.Body.String())
		}
		if w.Body.Len() != 0 {
			t.Fatalf("cancelled request wrote a terminal body: %s", w.Body.String())
		}
	})

	t.Run("committed_response_is_not_replaced", func(t *testing.T) {
		const committed = `{"candidates":[{"content":{"parts":[{"text":"committed"}]}}]}`
		d, _ := attemptDispatcher(t, 1, roundTripFunc(func(*http.Request) (*http.Response, error) {
			return hotResponse(http.StatusOK, `{}`), nil
		}), func(s *seams) {
			s.relay = func(_ context.Context, w http.ResponseWriter, _ *http.Response, _ gateway.RelayOptions) (gateway.RelayResult, error) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, committed)
				return gateway.RelayResult{TerminalState: gateway.TerminalFailed, CommitState: gateway.CommitYes, DownstreamStatus: http.StatusOK, UpstreamStatus: http.StatusOK, ErrorCode: gateway.CodeStreamTruncated, StartedAt: time.Now().Add(-time.Millisecond), FinishedAt: time.Now()}, errors.New("synthetic committed failure")
			}
		})
		w, err := finalDispatchGemini(d, context.Background())
		var appErr *Error
		if !errors.As(err, &appErr) || appErr.Status != http.StatusOK || appErr.Code != gateway.CodeStreamTruncated {
			t.Fatalf("committed terminal error=%v status=%d body=%s", err, w.Code, w.Body.String())
		}
		if w.Code != http.StatusOK || w.Body.String() != committed {
			t.Fatalf("committed response was replaced: status=%d body=%s", w.Code, w.Body.String())
		}
		if bytes.Contains(w.Body.Bytes(), []byte(`"request_id"`)) || bytes.Contains(w.Body.Bytes(), []byte(`"error"`)) {
			t.Fatalf("committed response was given an error envelope: %s", w.Body.String())
		}
	})
}

func TestFinalDispatchChatErrorEnvelopeStaysLegacy(t *testing.T) {
	d, _ := failoverDispatcher(t, false, roundTripFunc(func(*http.Request) (*http.Response, error) {
		return hotResponse(http.StatusBadRequest, `{"error":{"message":"`+finalDispatchPrivate+`"}}`), nil
	}))
	w, err := failoverDispatch(d, context.Background(), false)
	var appErr *Error
	if !errors.As(err, &appErr) || appErr.Code != gateway.CodeUpstreamRejected || appErr.Status != http.StatusBadRequest {
		t.Fatalf("chat terminal error=%v status=%d body=%s", err, w.Code, w.Body.String())
	}
	if w.Code != http.StatusBadRequest || w.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("chat terminal status=%d content-type=%q", w.Code, w.Header().Get("Content-Type"))
	}
	if strings.Contains(w.Body.String(), finalDispatchPrivate) {
		t.Fatalf("chat terminal leaked the upstream body: %s", w.Body.String())
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil {
		t.Fatalf("chat terminal is not JSON: %v body=%s", err, w.Body.String())
	}
	var errorObject map[string]json.RawMessage
	if err := json.Unmarshal(doc["error"], &errorObject); err != nil {
		t.Fatalf("chat terminal has no error object: %v body=%s", err, w.Body.String())
	}
	if got := string(errorObject["code"]); got != `"upstream_rejected"` {
		t.Fatalf("chat terminal code=%s body=%s", got, w.Body.String())
	}
	var requestID string
	if err := json.Unmarshal(errorObject["request_id"], &requestID); err != nil || len(requestID) != 32 {
		t.Fatalf("chat terminal request_id=%q body=%s", requestID, w.Body.String())
	}
	if _, ok := doc["request_id"]; ok {
		t.Fatalf("chat terminal moved request_id out of the legacy error object: %s", w.Body.String())
	}
	for _, c := range requestID {
		if !strings.ContainsRune("0123456789abcdef", c) {
			t.Fatalf("chat terminal request_id=%q is not hexadecimal", requestID)
		}
	}
}
