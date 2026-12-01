package store

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func fixtureCompletion(label string, _ int64) Completion {
	dispatch, finished, first := fixtureCreatedAtMS, fixtureCreatedAtMS+500, fixtureCreatedAtMS+100
	duration, ttft, upstream, prompt, cached, output := int64(500), int64(100), int64(200), int64(1000), int64(200), int64(300)
	state, code := "complete", "upstream_ok"
	return Completion{RequestID: testID(label), DispatchAtMS: &dispatch, FinishedAtMS: &finished, FirstByteAtMS: &first, DurationMS: &duration, TTFTMS: &ttft, CommitState: "yes", Status: "completed", UpstreamStatus: &upstream, ErrorCode: &code, Usage: CompletionUsage{PromptTokens: &prompt, CachedTokens: &cached, OutputTokens: &output, State: &state}}
}

func waitDegraded(t *testing.T, q *CompletionQueue) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if q.TelemetryDegraded() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal("degradation never latched")
}
func requireWorkerStopped(t *testing.T, q *CompletionQueue) {
	t.Helper()
	select {
	case <-q.done:
	case <-time.After(time.Duration(busyTimeout)*time.Millisecond + 5*time.Second):
		t.Fatal("worker did not terminate")
	}
}
func acquireWriteLock(t *testing.T, path string) func() {
	t.Helper()
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := raw.Conn(context.Background())
	if err != nil {
		raw.Close()
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		conn.Close()
		raw.Close()
		t.Fatal(err)
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
			_ = conn.Close()
			_ = raw.Close()
		})
	}
}
func shutdownQueue(t *testing.T, q *CompletionQueue, want string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := q.Shutdown(ctx)
	if want == "" {
		if err != nil {
			t.Fatal(err)
		}
	} else {
		requireCode(t, err, want)
	}
	requireWorkerStopped(t, q)
}

func cleanupQueue(t *testing.T, q *CompletionQueue) {
	t.Helper()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = q.Shutdown(ctx)
		_ = q.Shutdown(context.Background())
	})
}

func TestCompleteRoundTrip(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	mustStart(t, s, "r", "s", fixtureTargetGo)
	c := fixtureCompletion("r", 1)
	if err := s.Complete(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	r, err := loadTestRequest(s, "r")
	if err != nil {
		t.Fatal(err)
	}
	if r.Status != "completed" || r.CommitState != "yes" || r.RecoveredAtMS != nil || r.ProviderID != fixtureTargetGo || r.SessionHash != testHash("s") {
		t.Fatal("terminal identity lost")
	}
	if r.DispatchStarted != nil {
		t.Fatal("completion invented a dispatch observation")
	}
	for _, pair := range [][2]*int64{{r.DispatchAtMS, c.DispatchAtMS}, {r.FirstByteAtMS, c.FirstByteAtMS}, {r.FinishedAtMS, c.FinishedAtMS}, {r.DurationMS, c.DurationMS}, {r.TTFTMS, c.TTFTMS}, {r.UpstreamStatus, c.UpstreamStatus}, {r.PromptTokens, c.Usage.PromptTokens}, {r.CachedTokens, c.Usage.CachedTokens}, {r.OutputTokens, c.Usage.OutputTokens}} {
		if pair[0] == nil || *pair[0] != *pair[1] {
			t.Fatal("numeric metadata lost")
		}
	}
	if r.ErrorCode == nil || *r.ErrorCode != "upstream_ok" || r.UsageState == nil || *r.UsageState != "complete" {
		t.Fatal("string metadata lost")
	}
}

func TestCompletePreservesNullsAndKnownZero(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	mustStart(t, s, "null", "s", fixtureTargetGo)
	finished := fixtureCreatedAtMS + 1
	c := Completion{RequestID: testID("null"), FinishedAtMS: &finished, Status: "failed", CommitState: "no"}
	if err := s.Complete(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	r, err := loadTestRequest(s, "null")
	if err != nil {
		t.Fatal(err)
	}
	if r.DispatchAtMS != nil || r.FirstByteAtMS != nil || r.RecoveredAtMS != nil || r.DurationMS != nil || r.TTFTMS != nil || r.UpstreamStatus != nil || r.ErrorCode != nil || r.PromptTokens != nil || r.CachedTokens != nil || r.OutputTokens != nil || r.UsageState != nil {
		t.Fatal("NULL turned into zero")
	}
	mustStart(t, s, "zero", "s", fixtureTargetGo)
	zero := int64(0)
	c.RequestID = testID("zero")
	c.DurationMS = &zero
	c.TTFTMS = &zero
	c.Usage = CompletionUsage{PromptTokens: &zero, CachedTokens: &zero, OutputTokens: &zero}
	if err := s.Complete(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	r, err = loadTestRequest(s, "zero")
	if err != nil || r.PromptTokens == nil || *r.PromptTokens != 0 || r.DurationMS == nil || *r.DurationMS != 0 {
		t.Fatal("known zero lost", err)
	}
}

func TestCompleteUsesStartTimeAndNeverLowers(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	in := fixtureStart("r", "s", fixtureTargetGo)
	in.StartedAtMS += 100
	if err := s.StartTurn(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	c := fixtureCompletion("r", 1)
	if err := s.Complete(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	b, err := loadTestBinding(s, "s")
	if err != nil || b.LastActivityAtMS != fixtureCreatedAtMS+100 {
		t.Fatal("activity not advanced to request start", err)
	}
	r, err := loadTestRequest(s, "r")
	if err != nil || r.FinishedAtMS == nil || *r.FinishedAtMS != *c.FinishedAtMS {
		t.Fatal("completion time changed", err)
	}
	mustStart(t, s, "old", "s", fixtureTargetGo)
	c = fixtureCompletion("old", 1)
	old := fixtureCreatedAtMS - 1000
	c.FinishedAtMS = &old
	if err := s.Complete(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	b, err = loadTestBinding(s, "s")
	if err != nil || b.LastActivityAtMS != fixtureCreatedAtMS+100 {
		t.Fatal("activity lowered", err)
	}
	r, err = loadTestRequest(s, "old")
	if err != nil || r.FinishedAtMS == nil || *r.FinishedAtMS != old {
		t.Fatal("older completion time changed", err)
	}
}

func TestCompleteDuplicateIsIdempotent(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	mustStart(t, s, "r", "s", fixtureTargetGo)
	c := fixtureCompletion("r", 1)
	if err := s.Complete(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	first, _ := loadTestRequest(s, "r")
	before, _ := loadTestBinding(s, "s")
	c = fixtureCompletion("r", 1)
	*c.FinishedAtMS += 5000
	c.Status = "cancelled"
	if err := s.Complete(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	after, err := loadTestRequest(s, "r")
	b, e := loadTestBinding(s, "s")
	if err != nil || e != nil || !reflect.DeepEqual(first, after) || before != b {
		t.Fatal("duplicate changed metadata")
	}
}
func TestCompleteUnknownRequestFails(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	requireCode(t, s.Complete(context.Background(), fixtureCompletion("missing", 1)), CodeRequestNotFound)
}

func TestCompleteRejectsInvalidTerminalMetadata(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*Completion)
	}{
		{"request", func(c *Completion) { c.RequestID = "SENTINEL" }},
		{"status", func(c *Completion) { c.Status = "SENTINEL" }},
		{"inflight", func(c *Completion) { c.Status = "inflight" }},
		{"recovery status", func(c *Completion) { c.Status = "interrupted" }},
		{"commit", func(c *Completion) { c.CommitState = "SENTINEL" }},
		{"finished", func(c *Completion) { c.FinishedAtMS = nil }},
		{"recovered", func(c *Completion) { c.RecoveredAtMS = new(int64) }},
		{"dispatch", func(c *Completion) { *c.DispatchAtMS = -1 }},
		{"first", func(c *Completion) { *c.FirstByteAtMS = -1 }},
		{"duration", func(c *Completion) { *c.DurationMS = -1 }},
		{"ttft", func(c *Completion) { *c.TTFTMS = -1 }},
		{"upstream", func(c *Completion) { *c.UpstreamStatus = -1 }},
		{"prompt", func(c *Completion) { *c.Usage.PromptTokens = -1 }},
		{"cached", func(c *Completion) { *c.Usage.CachedTokens = -1 }},
		{"output", func(c *Completion) { *c.Usage.OutputTokens = -1 }},
		{"cached exceeds prompt", func(c *Completion) { *c.Usage.CachedTokens = 1001 }},
		{"usage", func(c *Completion) { *c.Usage.State = "SENTINEL" }},
		{"empty code", func(c *Completion) { *c.ErrorCode = "" }},
		{"code uppercase", func(c *Completion) { *c.ErrorCode = "SENTINEL" }},
		{"code hyphen", func(c *Completion) { *c.ErrorCode = "unsafe-code" }},
		{"code size", func(c *Completion) { *c.ErrorCode = strings.Repeat("a", 65) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
			mustStart(t, s, "r", "s", fixtureTargetGo)
			c := fixtureCompletion("r", 1)
			tc.mutate(&c)
			err := s.Complete(context.Background(), c)
			requireCode(t, err, CodeCompletionInvalid)
			if strings.Contains(err.Error(), "SENTINEL") {
				t.Fatal("input reflected")
			}
			r, e := loadTestRequest(s, "r")
			if e != nil || r.Status != "inflight" {
				t.Fatal("invalid metadata changed row", e)
			}
		})
	}
}

func TestCompleteAcceptsBoundedStringMetadata(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	for i, code := range []string{"a", strings.Repeat("a", 64)} {
		label := fmt.Sprint(i)
		mustStart(t, s, label, "s", fixtureTargetGo)
		c := fixtureCompletion(label, 1)
		c.ErrorCode = &code
		if err := s.Complete(context.Background(), c); err != nil {
			t.Fatal(err)
		}
		r, err := loadTestRequest(s, label)
		if err != nil || r.ErrorCode == nil || *r.ErrorCode != code {
			t.Fatal("bounded code lost", err)
		}
	}
}

// Degradation is display-only; bounded shutdown still joins the single writer.
func TestQueueDrainsOnShutdown(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	q := NewCompletionQueue(s)
	for i := range 5 {
		label := fmt.Sprint(i)
		mustStart(t, s, label, label, fixtureTargetGo)
		if err := q.Enqueue(fixtureCompletion(label, 1)); err != nil {
			t.Fatal(err)
		}
	}
	shutdownQueue(t, q, "")
	for i := range 5 {
		r, err := loadTestRequest(s, fmt.Sprint(i))
		if err != nil || r.Status != "completed" {
			t.Fatal("completion not drained", err)
		}
	}
}

func TestQueueFullLatchesDegraded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.db")
	s := openTestStore(t, path)
	for i := range completionQueueSize + 2 {
		mustStart(t, s, fmt.Sprint(i), "s", fixtureTargetGo)
	}
	release := acquireWriteLock(t, path)
	defer release()
	q := NewCompletionQueue(s)
	cleanupQueue(t, q)
	var err error
	accepted := 0
	for i := 0; i < completionQueueSize+2; i++ {
		err = q.Enqueue(fixtureCompletion(fmt.Sprint(i), 1))
		if err != nil {
			break
		}
		accepted++
	}
	requireCode(t, err, CodeTelemetryUnavailable)
	if accepted < completionQueueSize || accepted > completionQueueSize+1 {
		t.Fatal("actual queue did not fill", accepted)
	}
	if !q.TelemetryDegraded() {
		t.Fatal("queue full not latched")
	}
	select {
	case <-q.done:
		t.Fatal("full queue stopped worker")
	default:
	}
	release()
	// Observe progress, not the entire backlog, before future admission. A
	// narrow read on the WAL read pool does not compete with the writer's
	// metadata queries. Shutdown below owns the full-drain/last-item oracle.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var status string
		if err := s.readDB.QueryRowContext(ctx, `SELECT status FROM request_records WHERE request_id=?`, testID("0")).Scan(&status); err != nil {
			t.Fatal("progress read failed", err)
		}
		if status == "completed" && len(q.ch) < completionQueueSize {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("worker did not continue")
		case <-ticker.C:
		}
	}
	if err := q.Enqueue(fixtureCompletion(fmt.Sprint(accepted), 1)); err != nil {
		t.Fatal("degraded enqueue refused", err)
	}
	for range 3 {
		shutdownQueue(t, q, CodeTelemetryDegraded)
	}
	var completed int
	if err := s.readDB.QueryRow(`SELECT COUNT(*) FROM request_records WHERE status='completed'`).Scan(&completed); err != nil || completed != accepted+1 {
		t.Fatal("accepted backlog not wholly terminal", completed, accepted, err)
	}
	last, err := loadTestRequest(s, fmt.Sprint(accepted-1))
	if err != nil || last.Status != "completed" {
		t.Fatal("last accepted item not persisted", err)
	}
	t.Logf("joined drain: %d accepted + future item all terminal", accepted)
	r, e := loadTestRequest(s, fmt.Sprint(accepted))
	if e != nil || r.Status != "completed" {
		t.Fatal("future item not persisted", e)
	}
}

func TestQueueRepeatedShutdownBounded(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	mustStart(t, s, "r", "s", fixtureTargetGo)
	q := NewCompletionQueue(s)
	if err := q.Enqueue(fixtureCompletion("r", 1)); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		shutdownQueue(t, q, "")
	}
	r, err := loadTestRequest(s, "r")
	if err != nil || r.Status != "completed" {
		t.Fatal("not drained", err)
	}
}

func TestQueueWriteFailureLatchesDegraded(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	mustStart(t, s, "r", "s", fixtureTargetGo)
	mustStart(t, s, "later", "s", fixtureTargetGo)
	var callbacks atomic.Int32
	q := NewCompletionQueue(s, func() { callbacks.Add(1) })
	cleanupQueue(t, q)
	bad := fixtureCompletion("r", 1)
	bad.Status = "invalid"
	if err := q.Enqueue(bad); err != nil {
		t.Fatal(err)
	}
	waitDegraded(t, q)
	select {
	case <-q.done:
		t.Fatal("write failure stopped worker")
	default:
	}
	if err := q.Enqueue(fixtureCompletion("later", 1)); err != nil {
		t.Fatal(err)
	}
	if err := q.Enqueue(bad); err != nil {
		t.Fatal(err)
	}
	shutdownQueue(t, q, CodeTelemetryDegraded)
	if callbacks.Load() != 1 {
		t.Fatal("degradation callback not once")
	}
	r, e := loadTestRequest(s, "later")
	if e != nil || r.Status != "completed" {
		t.Fatal("future completion not written", e)
	}
	r, e = loadTestRequest(s, "r")
	if e != nil || r.Status != "inflight" {
		t.Fatal("bad item replayed", e)
	}
}

func TestQueueSQLWriteFailureContinues(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.db")
	s := openTestStore(t, path)
	mustStart(t, s, "blocked", "s", fixtureTargetGo)
	mustStart(t, s, "future", "s", fixtureTargetGo)
	release := acquireWriteLock(t, path)
	defer release()
	degraded := make(chan struct{})
	q := NewCompletionQueue(s, func() { close(degraded) })
	cleanupQueue(t, q)
	if err := q.Enqueue(fixtureCompletion("blocked", 1)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-degraded:
	case <-time.After(10 * time.Second):
		release()
		shutdownQueue(t, q, "")
		t.Fatal("SQL busy failure not observed")
	}
	release()
	if err := q.Enqueue(fixtureCompletion("future", 1)); err != nil {
		t.Fatal(err)
	}
	shutdownQueue(t, q, CodeTelemetryDegraded)
	r, e := loadTestRequest(s, "blocked")
	if e != nil || r.Status != "inflight" {
		t.Fatal("SQL failure was replayed", e)
	}
	r, e = loadTestRequest(s, "future")
	if e != nil || r.Status != "completed" {
		t.Fatal("SQL failure stopped future writes", e)
	}
}

func TestQueueShutdownDeadlineLatches(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.db")
	s := openTestStore(t, path)
	release := acquireWriteLock(t, path)
	defer release()
	q := NewCompletionQueue(s)
	if err := q.Enqueue(fixtureCompletion("missing", 1)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	started := time.Now()
	err := q.Shutdown(ctx)
	requireCode(t, err, CodeShutdownTimeout)
	if time.Since(started) > 5*time.Second || !q.TelemetryDegraded() {
		t.Fatal("shutdown unbounded/not latched")
	}
	requireWorkerStopped(t, q)
}

func TestQueueConcurrentEnqueueShutdown(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	mustStart(t, s, "r", "s", fixtureTargetGo)
	q := NewCompletionQueue(s)
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 1000 {
				q.Enqueue(fixtureCompletion("r", 1))
			}
		}()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	err := q.Shutdown(ctx)
	wg.Wait()
	if err != nil {
		requireCode(t, err, CodeTelemetryDegraded)
	}
	requireWorkerStopped(t, q)
}

func TestQueueShutdownResultWithExpiredContext(t *testing.T) {
	for _, failed := range []bool{false, true} {
		t.Run(fmt.Sprint(failed), func(t *testing.T) {
			s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
			mustStart(t, s, "r", "s", fixtureTargetGo)
			q := NewCompletionQueue(s)
			want := ""
			if failed {
				s.db.Close()
				want = CodeTelemetryDegraded
			}
			if err := q.Enqueue(fixtureCompletion("r", 1)); err != nil {
				t.Fatal(err)
			}
			shutdownQueue(t, q, want)
			for range 50 {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				start := time.Now()
				err := q.Shutdown(ctx)
				if want == "" {
					if err != nil {
						t.Fatal(err)
					}
				} else {
					requireCode(t, err, want)
				}
				if time.Since(start) > time.Second {
					t.Fatal("repeated shutdown hung")
				}
			}
			if q.TelemetryDegraded() != failed {
				t.Fatal("expired context changed degradation")
			}
		})
	}
}

func TestCompleteBusyFailurePreservesInflight(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.db")
	s := openTestStore(t, path)
	mustStart(t, s, "r", "s", fixtureTargetGo)
	release := acquireWriteLock(t, path)
	defer release()
	err := s.Complete(context.Background(), fixtureCompletion("r", 1))
	requireCode(t, err, CodeTelemetryUnavailable)
	r, e := loadTestRequest(s, "r")
	if e != nil || r.Status != "inflight" || r.FinishedAtMS != nil {
		t.Fatal("busy failure changed row", e)
	}
}

func TestDiskFullFailurePreservesInflight(t *testing.T) {
	s := openRawTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	mustStart(t, s, "r", "s", fixtureTargetGo)
	s.db.SetMaxOpenConns(1)
	s.db.SetMaxIdleConns(1)
	// Force a real allocation during completion: spare bytes on an existing
	// page can otherwise accommodate the smaller new terminal metadata. The
	// test-only trigger repeats the same legal padding INSERT that hits FULL.
	mustExec(t, s, `CREATE TRIGGER full_on_complete AFTER UPDATE ON request_records WHEN NEW.status='completed' BEGIN INSERT INTO request_records(request_id,session_hash,endpoint_id,provider_id,upstream_model,config_revision,turn_kind,decision,selection_generation,started_at_ms,status,downstream_commit_state,model_id) VALUES('ffffffffffffffffffffffffffffffff','eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee','deepseek','a',printf('%256s','x'),'bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb','new_turn','new_session',1,1,'inflight','no','deepseek-v4.1-flash'); END`)
	var pages int
	if err := s.db.QueryRow(`PRAGMA page_count`).Scan(&pages); err != nil {
		t.Fatal(err)
	}
	mustExec(t, s, fmt.Sprintf("PRAGMA max_page_count=%d", pages))
	for i := 0; ; i++ {
		_, err := s.db.Exec(`INSERT INTO request_records(request_id,session_hash,endpoint_id,provider_id,upstream_model,config_revision,turn_kind,decision,selection_generation,started_at_ms,status,downstream_commit_state,model_id) VALUES(?,?,'deepseek','a',?,?,'new_turn','new_session',1,1,'inflight','no','deepseek-v4.1-flash')`, fmt.Sprintf("%032x", i), strings.Repeat("e", 64), strings.Repeat("x", 256), strings.Repeat("b", 64))
		if err != nil {
			if !strings.Contains(strings.ToLower(err.Error()), "full") {
				t.Fatal("fixture did not hit disk full", err)
			}
			break
		}
		if i > 100000 {
			t.Fatal("page cap not enforced")
		}
	}
	err := s.Complete(context.Background(), fixtureCompletion("r", 1))
	requireCode(t, err, CodeTelemetryUnavailable)
	r, e := loadTestRequest(s, "r")
	if e != nil || r.Status != "inflight" || r.FinishedAtMS != nil {
		t.Fatal("disk full changed row", e)
	}
}
