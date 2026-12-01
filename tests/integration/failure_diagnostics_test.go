package integration

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"sluice/internal/failurediag"
	"sluice/internal/platform"
)

// Failure-diagnostics end-to-end acceptance: one retry-eligible HTTP rejection
// followed by a successful fallback must leave the first attempt's content-free
// evidence on the authorized history detail, and that evidence must still be
// there after a clean Core restart. Everything is the existing synthetic
// loopback fixture; no real provider, credential, user state or port is used.
const (
	fdPromptSentinel   = "FD_PRIVATE_PROMPT"
	fdSessionSentinel  = "FD_PRIVATE_SESSION"
	fdUpstreamSentinel = "FD_RAW_UPSTREAM_503_BODY"
)

type fdDiagnosticRecord struct {
	AttemptNo           int    `json:"attempt_no"`
	Stage               string `json:"stage"`
	Reason              string `json:"reason"`
	Source              string `json:"source"`
	ObservedAtMS        int64  `json:"observed_at_ms"`
	UpstreamHTTP        *int   `json:"upstream_http"`
	DownstreamHTTP      *int   `json:"downstream_http"`
	DispatchStarted     *bool  `json:"dispatch_started"`
	DownstreamCommitted *bool  `json:"downstream_committed"`
}

type fdHistoryDiagnostics struct {
	State   string               `json:"state"`
	Records []fdDiagnosticRecord `json:"records"`
}

type fdHistoryDetail struct {
	Request struct {
		RequestID    string  `json:"request_id"`
		Status       string  `json:"status"`
		AttemptCount int64   `json:"attempt_count"`
		ErrorCode    *string `json:"error_code"`
	} `json:"request"`
	Attempts []struct {
		Number         int64  `json:"number"`
		Provider       string `json:"provider"`
		Status         string `json:"status"`
		UpstreamStatus *int64 `json:"upstream_status"`
	} `json:"attempts"`
	Diagnostics *fdHistoryDiagnostics `json:"diagnostics"`
}

// fdAwaitHistoryDetail polls the authorized detail because failure evidence is
// written through a best-effort asynchronous queue; the bounded wait is what
// makes the live read deterministic without weakening the restart assertion.
func fdAwaitHistoryDetail(t *testing.T, f *configuredCoreFixture, id string) ([]byte, fdHistoryDetail) {
	t.Helper()
	deadline := time.Now().Add(waitBudget(5 * time.Second))
	for {
		code, raw, err := c2HTTP(f, http.MethodGet, "/api/v3/history/requests/"+id, nil)
		if err != nil || code != http.StatusOK {
			t.Fatalf("history detail %s: status=%d err=%v body=%s", id, code, err, raw)
		}
		var detail fdHistoryDetail
		if err := json.Unmarshal(raw, &detail); err != nil {
			t.Fatalf("history detail decode: %v %s", err, raw)
		}
		if detail.Diagnostics != nil && detail.Diagnostics.State == "available" && len(detail.Diagnostics.Records) > 0 {
			return raw, detail
		}
		if time.Now().After(deadline) {
			t.Fatalf("history diagnostics never became available: %s", raw)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func fdAssertHistoryDetail(t *testing.T, where string, detail fdHistoryDetail) {
	t.Helper()
	if detail.Request.Status != "completed" || detail.Request.AttemptCount != 2 || len(detail.Attempts) != 2 {
		t.Fatalf("%s request=%+v attempts=%+v", where, detail.Request, detail.Attempts)
	}
	first, second := detail.Attempts[0], detail.Attempts[1]
	if first.Number != 1 || first.Provider != "a" || first.Status != "failed" ||
		first.UpstreamStatus == nil || *first.UpstreamStatus != http.StatusServiceUnavailable {
		t.Fatalf("%s first attempt=%+v", where, first)
	}
	if second.Number != 2 || second.Provider != "b" || second.Status != "completed" {
		t.Fatalf("%s second attempt=%+v", where, second)
	}
	if detail.Diagnostics == nil || detail.Diagnostics.State != "available" {
		t.Fatalf("%s diagnostics=%+v", where, detail.Diagnostics)
	}
	if len(detail.Diagnostics.Records) != 1 {
		t.Fatalf("%s diagnostics records=%+v, want only the failed first attempt", where, detail.Diagnostics.Records)
	}
	record := detail.Diagnostics.Records[0]
	if record.AttemptNo != 1 || record.Stage != "response" || record.Reason != "http" ||
		record.Source != "upstream" || record.ObservedAtMS <= 0 {
		t.Fatalf("%s diagnostic record=%+v", where, record)
	}
	if record.UpstreamHTTP == nil || *record.UpstreamHTTP != http.StatusServiceUnavailable {
		t.Fatalf("%s diagnostic upstream_http=%v, want the real 503", where, record.UpstreamHTTP)
	}
	if record.DownstreamHTTP != nil {
		t.Fatalf("%s diagnostic downstream_http=%v, want none: this attempt never wrote a response", where, record.DownstreamHTTP)
	}
	if record.DispatchStarted == nil || !*record.DispatchStarted ||
		record.DownstreamCommitted == nil || *record.DownstreamCommitted {
		t.Fatalf("%s diagnostic dispatch/commit=%+v", where, record)
	}
}

func assertNoFailureDiagnosticPrivateSentinels(t *testing.T, where string, raw []byte, upstream bool) {
	t.Helper()
	sentinels := []string{fdPromptSentinel, fdSessionSentinel, "synthetic-chat-key", "synthetic-code-key"}
	if upstream {
		sentinels = append(sentinels, fdUpstreamSentinel)
	}
	for _, sentinel := range sentinels {
		if bytes.Contains(raw, []byte(sentinel)) {
			t.Fatalf("%s leaked private sentinel %q", where, sentinel)
		}
	}
}

func TestHistoryFailureDiagnosticsRetryThenSuccessAcrossRestart(t *testing.T) {
	f := newConfiguredCoreFixture(t, hotConfigTemplate)
	base, stop := startConfiguredCore(t, f)
	defer func() { stop() }()

	// The frozen route is a then b; the first provider answers the complete,
	// uncommitted retry-eligible 503 and the second answers the real success.
	fpSetFailover(t, f, true, "a", "b")
	fpSetResponse(t, f, "synthetic-chat-key", reply{
		status:      http.StatusServiceUnavailable,
		contentType: "application/json",
		body:        `{"error":"` + fdUpstreamSentinel + `"}`,
	})
	status, body := rpPost(t, base, fdSessionSentinel, "deepseek", map[string]string{"role": "user", "content": fdPromptSentinel})
	if status != http.StatusOK {
		t.Fatalf("retry then success status=%d body=%s", status, body)
	}
	waitForTerminalRecord(t, filepath.Join(f.StateDir, platform.DatabaseName), 1)
	id := usageRequestIDFor(t, f)

	beforeRaw, before := fdAwaitHistoryDetail(t, f, id)
	fdAssertHistoryDetail(t, "before restart", before)
	// The failed attempt's raw message may still be the existing memory-only
	// upstream_error before restart; credentials and request text never are.
	assertNoFailureDiagnosticPrivateSentinels(t, "pre-restart detail", beforeRaw, false)

	// A clean restart must reload the separate diagnostics database and serve
	// the same first failure without replaying any network attempt.
	sendsBefore := len(f.spy.records())
	stop()
	base, stop = startConfiguredCore(t, f)
	afterRaw, after := fdAwaitHistoryDetail(t, f, id)
	fdAssertHistoryDetail(t, "after restart", after)
	if sendsBefore != 2 || len(f.spy.records()) != sendsBefore {
		t.Fatalf("restart replayed the upstream: %d -> %d", sendsBefore, len(f.spy.records()))
	}
	// The 503 body was memory-only; after restart only the content-free
	// diagnostic facts may remain.
	assertNoFailureDiagnosticPrivateSentinels(t, "post-restart detail", afterRaw, true)

	stop()
	path := filepath.Join(f.StateDir, failurediag.FileName)
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("failure diagnostics database missing: %v", err)
	}
	if runtime.GOOS != "windows" && (info.Mode().Perm() != 0o600 || !info.Mode().IsRegular()) {
		t.Fatalf("failure diagnostics database mode=%v, want private regular 0600", info.Mode())
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		raw, err := os.ReadFile(path + suffix)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			t.Fatalf("read failure diagnostics database%s: %v", suffix, err)
		}
		assertNoFailureDiagnosticPrivateSentinels(t, "failure diagnostics database"+suffix, raw, true)
	}
}
