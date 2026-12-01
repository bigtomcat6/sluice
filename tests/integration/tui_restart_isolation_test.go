// Offline full-Core proxy for the T18 `tui_restart_during_stream` case.
//
// This is NOT a real TUI or OpenCode client, and it is NOT live T18 evidence.
// It is a deterministic, synthetic, in-process proxy: while a genuine model SSE
// stream from the fake upstream is in flight (the upstream body is gated after
// its first content frame), a read-only control subscriber is opened and closed
// twice. Core's stream must keep streaming exactly once, make exactly one
// upstream attempt on the chosen target and none on the other, persist one
// completed request, and keep the control plane usable afterwards. It reuses the
// existing full-Core harness, committed wire fixtures and relay fakes.
package integration

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"sluice/internal/app"
	"sluice/internal/control"
)

// tuiRepoRoot resolves the repository root from this test file so the committed
// wire fixtures are read without relying on the process working directory.
func tuiRepoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot resolve the test file path")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "../.."))
}

// tuiStreamFixture reads the committed stream-response SSE fixture for one
// target directory (go | openrouter).
func tuiStreamFixture(t *testing.T, dir string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(tuiRepoRoot(t), "tests", "fixtures", "wire", dir, "stream-response.sse"))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// splitFixtureFrames splits raw SSE bytes after the first n complete events so a
// test can release the remainder later. It never drops bytes.
func splitFixtureFrames(raw []byte, n int) (first, rest []byte) {
	sep := []byte("\n\n")
	idx := 0
	for i := 0; i < n; i++ {
		j := bytes.Index(raw[idx:], sep)
		if j < 0 {
			return raw, nil
		}
		idx += j + len(sep)
	}
	return raw[:idx], raw[idx:]
}

// stagedSSEReader emits its first bytes immediately, then blocks every further
// read until gate is closed, then returns the rest and EOF. It is the
// deterministic in-process stand-in for an upstream stream that is still open
// while the client's TUI is restarted.
type stagedSSEReader struct {
	first []byte
	rest  []byte
	gate  <-chan struct{}
	phase int
}

func (r *stagedSSEReader) Read(p []byte) (int, error) {
	switch r.phase {
	case 0:
		n := copy(p, r.first)
		r.first = r.first[n:]
		if len(r.first) == 0 {
			r.phase = 1
		}
		return n, nil
	case 1:
		<-r.gate
		r.phase = 2
		fallthrough
	default:
		if len(r.rest) == 0 {
			return 0, io.EOF
		}
		n := copy(p, r.rest)
		r.rest = r.rest[n:]
		return n, nil
	}
}

// readDataStreamPrefix reads up to maxFrames SSE frames from br until the
// accumulated bytes contain want, or the frame budget is exhausted. It fails if
// no complete frame arrives within d, so a missing first-frame flush cannot hang
// the suite.
func readDataStreamPrefix(t *testing.T, br *bufio.Reader, body io.ReadCloser, want []byte, maxFrames int, d time.Duration) []byte {
	t.Helper()
	type outcome struct {
		buf []byte
		err error
	}
	ch := make(chan outcome, 1)
	go func() {
		var buf []byte
		for i := 0; i < maxFrames; i++ {
			line, err := br.ReadBytes('\n')
			buf = append(buf, line...)
			if err != nil {
				ch <- outcome{buf, err}
				return
			}
			if len(bytes.TrimRight(line, "\r\n")) != 0 {
				continue
			}
			if bytes.Contains(buf, want) {
				ch <- outcome{buf, nil}
				return
			}
		}
		ch <- outcome{buf, nil}
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			t.Fatalf("read data stream prefix: %v", r.err)
		}
		if !bytes.Contains(r.buf, want) {
			t.Fatalf("the first model frame was not flushed while upstream was gated: %q", r.buf)
		}
		return r.buf
	case <-time.After(d):
		_ = body.Close()
		select {
		case <-ch:
		case <-time.After(waitBudget(time.Second)):
			t.Error("prefix reader did not join after close")
		}
		t.Fatalf("the first model frame was not flushed within %s while the upstream stream was still open", d)
		return nil
	}
}

// TestAPI2TUIRestartIsolation drives the offline TUI-restart proxy
// for both targets. It is an offline_contract check only; the live
// `tui_restart_during_stream` case remains NOT_RUN.
func TestAPI2TUIRestartIsolation(t *testing.T) {
	cases := []struct {
		name       string
		fixtureDir string
		target     string
	}{
		{name: "opencode-go", fixtureDir: "go", target: "opencode-go"},
		{name: "openrouter", fixtureDir: "openrouter", target: "openrouter"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fixture := tuiStreamFixture(t, tc.fixtureDir)
			// Keep the first content event and the role event available before
			// the gate, so the client observes genuine model output while the
			// stream is still in flight.
			first, rest := splitFixtureFrames(fixture, 2)
			if len(first) == 0 || len(rest) == 0 {
				t.Fatalf("fixture split failed: first=%d rest=%d", len(first), len(rest))
			}
			gate := make(chan struct{})
			var releaseOnce sync.Once
			releaseGate := func() { releaseOnce.Do(func() { close(gate) }) }
			reader := &stagedSSEReader{first: first, rest: rest, gate: gate}

			sc := Scenario{Target: tc.target, Body: t16StreamBody}
			if tc.target == "openrouter" {
				sc.ORReplies = []reply{{sse: true, reader: reader}}
			} else {
				sc.GoReplies = []reply{{sse: true, reader: reader}}
			}
			c := startCore(t, sc)
			// The gate must be released before the Core join on every exit
			// path, including a first-frame assertion failure, or the gated
			// upstream Read would block the join forever. Cleanups run LIFO, so
			// registering after startCore runs this before c.release.
			t.Cleanup(releaseGate)

			ctx, cancel := context.WithTimeout(context.Background(), waitBudget(15*time.Second))
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+c.dataAddr+"/v1/chat/completions", bytes.NewReader([]byte(t16StreamBody)))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+c.dataToken)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Opencode-Session", sc.sessionID())

			resp, err := c.client.Do(req)
			if err != nil {
				t.Fatalf("stream request: %v", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("stream status = %d, want 200", resp.StatusCode)
			}

			br := bufio.NewReader(resp.Body)
			prefix := readDataStreamPrefix(t, br, resp.Body, []byte("hello"), 4, waitBudget(5*time.Second))

			// The upstream is still gated here: exactly one attempt has been
			// made and the stream cannot have completed.
			goCount, orCount, _ := c.fake.counts()
			if tc.target == "openrouter" {
				if goCount != 0 || orCount != 1 {
					t.Fatalf("attempts go=%d or=%d, want 0/1 while the stream is in flight", goCount, orCount)
				}
			} else {
				if goCount != 1 || orCount != 0 {
					t.Fatalf("attempts go=%d or=%d, want 1/0 while the stream is in flight", goCount, orCount)
				}
			}

			// The TUI restart proxy: open and close a read-only control SSE
			// subscriber twice while the data stream is still in flight.
			var epoch string
			for i := 0; i < 2; i++ {
				frame := readControlSSEFrame(t, c)
				if !bytes.Contains(frame, []byte("event: snapshot")) {
					t.Fatalf("control SSE open %d did not deliver a snapshot frame: %q", i+1, frame)
				}
				var payload []byte
				for _, line := range bytes.Split(frame, []byte("\n")) {
					if bytes.HasPrefix(line, []byte("data: ")) {
						payload = bytes.TrimPrefix(line, []byte("data: "))
						break
					}
				}
				snapshot, err := control.DecodeSnapshot(payload, control.CoreBuild{Version: app.Version, Commit: app.Commit})
				if err != nil {
					t.Fatalf("restarted read-only subscriber received invalid API2: %v", err)
				}
				if snapshot.APIVersion != 3 || len(snapshot.Endpoints) != 1 || len(snapshot.Providers) != 2 {
					t.Fatal("read-only restart lost API2 legacy/current-source separation")
				}
				if epoch != "" && epoch != snapshot.ServerEpoch {
					t.Fatal("closing the TUI subscriber restarted Core")
				}
				epoch = snapshot.ServerEpoch
			}

			// Release the upstream and let the one stream finish.
			releaseGate()
			tail, err := io.ReadAll(br)
			if err != nil {
				t.Fatalf("read stream tail: %v", err)
			}
			body := append(append([]byte{}, prefix...), tail...)

			if got := bytes.Count(body, []byte("[DONE]")); got != 1 {
				t.Fatalf("the data stream must complete exactly once: [DONE] written %d times", got)
			}
			if got := bytes.Count(body, []byte("hello")); got != 1 {
				t.Fatalf("the data stream must deliver model content exactly once: content written %d times", got)
			}

			// The control plane must still answer after the restart proxy.
			after := readControlSSEFrame(t, c)
			if !bytes.Contains(after, []byte("event: snapshot")) {
				t.Fatalf("control plane did not stay usable after the stream: %q", after)
			}

			goCount, orCount, _ = c.fake.counts()
			if tc.target == "openrouter" {
				if goCount != 0 || orCount != 1 {
					t.Fatalf("attempts go=%d or=%d, want exactly 0/1", goCount, orCount)
				}
			} else {
				if goCount != 1 || orCount != 0 {
					t.Fatalf("attempts go=%d or=%d, want exactly 1/0", goCount, orCount)
				}
			}

			if exit := c.join(); exit != app.ExitSuccess {
				t.Fatalf("core exit = %d, want clean shutdown", exit)
			}

			snap, err := c.reopen()
			if err != nil {
				t.Fatalf("reopen durable store: %v", err)
			}
			// Every record is actual inbound traffic; no synthetic seed to filter.
			records := snap.RecentRequests
			if len(records) != 1 {
				t.Fatalf("durable non-seed records = %d, want exactly 1", len(records))
			}
			rec := &records[0]
			if rec.Status != "completed" || rec.CommitState != "yes" {
				t.Fatalf("durable record = status %q commit %q, want completed/yes", rec.Status, rec.CommitState)
			}
			if rec.ProviderID != tc.target {
				t.Fatalf("durable record provider = %q, want %q", rec.ProviderID, tc.target)
			}
		})
	}
}
