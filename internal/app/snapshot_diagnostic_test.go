package app

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"sluice/internal/store"
)

func TestSnapshotFailureCauseCodes(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"store timeout", &store.Error{Code: store.CodeSnapshotTimeout}, store.CodeSnapshotTimeout},
		{"caller cancellation", context.Canceled, "context_canceled"},
		{"caller deadline", context.DeadlineExceeded, "context_deadline_exceeded"},
		{"unclassified", errors.New("raw detail"), "snapshot_read_failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := snapshotFailureCause(tc.err); got != tc.want {
				t.Fatalf("cause = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSnapshotFailureDiagnosticStateGuardedAndSafe(t *testing.T) {
	var logs bytes.Buffer
	p := &SnapshotProducer{logger: slog.New(slog.NewJSONHandler(&logs, nil))}
	private := &store.Error{Code: store.CodeSnapshotTimeout, Detail: "PRIVATE_TEST_DETAIL /private/path"}
	p.reportSnapshotFailure(private, 1001*time.Millisecond)
	line := logs.String()
	for _, want := range []string{`"msg":"routing_snapshot_unavailable"`, `"cause":"store_snapshot_timeout"`, `"elapsed_ms":1001`} {
		if !strings.Contains(line, want) {
			t.Fatalf("diagnostic %q missing %q", line, want)
		}
	}
	for _, forbidden := range []string{"PRIVATE_TEST_DETAIL", "/private/path", "snapshot read exceeded"} {
		if strings.Contains(line, forbidden) {
			t.Fatalf("diagnostic leaked %q: %s", forbidden, line)
		}
	}

	// The same failing streak is not repeated on every one-second tick.
	logs.Reset()
	p.reportSnapshotFailure(errors.New("PRIVATE_RAW_ERROR"), time.Second)
	if logs.Len() != 0 {
		t.Fatalf("repeated failure diagnostic: %s", logs.String())
	}

	// One success closes the streak; a later failure is reported again.
	p.reportSnapshotFailure(nil, time.Second)
	p.reportSnapshotFailure(errors.New("PRIVATE_RAW_ERROR"), 2*time.Second)
	line = logs.String()
	if !strings.Contains(line, `"cause":"snapshot_read_failed"`) || !strings.Contains(line, `"elapsed_ms":2000`) {
		t.Fatalf("post-recovery diagnostic = %q", line)
	}
	if strings.Contains(line, "PRIVATE_RAW_ERROR") {
		t.Fatalf("raw error leaked: %s", line)
	}
}
