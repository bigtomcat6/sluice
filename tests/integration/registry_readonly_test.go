package integration

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sluice/internal/app"
	"sluice/internal/control"
)

// Runtime read corruption degrades durable visibility, not request admission.
func TestRegistryRuntimeFailureKeepsCoreLifecycle(t *testing.T) {
	t.Run("ownership", func(t *testing.T) { registryRuntimeFailure(t, false) })
	t.Run("enabled", func(t *testing.T) { registryRuntimeFailure(t, true) })
}

func registryRuntimeFailure(t *testing.T, enabled bool) {
	c := startCore(t, Scenario{Target: "opencode-go"})
	status, _, err := c.postChat(c.session, []byte(t16ChatBody), nil)
	if err != nil || status != 200 {
		t.Fatal("initial request failed", err)
	}
	deadline := time.Now().Add(waitBudget(5 * time.Second))
	for {
		st, err := sql.Open("sqlite", c.dbPath)
		if err != nil {
			t.Fatal(err)
		}
		var count int
		err = st.QueryRow(`SELECT COUNT(*) FROM request_records WHERE status='completed'`).Scan(&count)
		st.Close()
		if err != nil {
			t.Fatal(err)
		}
		if count == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("initial completion not persisted")
		}
		time.Sleep(time.Millisecond)
	}
	raw, err := sql.Open("sqlite", c.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	raw.SetMaxOpenConns(1)
	stmt := `PRAGMA ignore_check_constraints=ON; UPDATE request_records SET status='bad_status'; PRAGMA ignore_check_constraints=OFF`
	if enabled {
		stmt = `PRAGMA ignore_check_constraints=ON; UPDATE request_records SET prompt_tokens='true'; PRAGMA ignore_check_constraints=OFF`
	}
	_, err = raw.Exec(stmt)
	if err == nil && enabled {
		var kind string
		var valid int
		err = raw.QueryRow(`SELECT typeof(prompt_tokens), typeof(prompt_tokens)='integer' FROM request_records`).Scan(&kind, &valid)
		if err == nil && (kind != "text" || valid != 0) {
			t.Fatal("invalid corruption fixture")
		}
	}
	if closeErr := raw.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		t.Fatal(err)
	}
	seen := false
	deadline = time.Now().Add(waitBudget(5 * time.Second))
	for time.Now().Before(deadline) {
		status, body, err := c.snapshotREST()
		if err == nil && status == 200 {
			var s control.Snapshot
			if json.Unmarshal(body, &s) == nil && s.DataState == control.DataStateUnavailable {
				if !s.Status.Ready || s.Status.TelemetryDegraded || s.Counts.SessionsTotal != nil || s.Counts.RequestsRetainedTotal != nil || s.UsageTodayUTC != nil || len(s.Sessions)+len(s.RecentRequests) != 0 || len(s.Providers) != 2 || len(s.Selections) != 1 {
					t.Fatal("unavailable envelope retained ready values")
				}
				seen = true
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !seen {
		t.Fatal("integrity failure still published ready")
	}
	select {
	case <-c.coreDone:
		t.Fatal("registry read stopped Core")
	default:
	}
	status, _, err = c.postChat(c.session, []byte(t16ChatBody), nil)
	if err != nil || status != 200 {
		t.Fatal("V1 traffic changed")
	}
	g, o, _ := c.fake.counts()
	if g != 2 || o != 0 {
		t.Fatal("single dispatch/pinning changed")
	}
	if c.join() != app.ExitSuccess {
		t.Fatal("owned shutdown changed")
	}
	for _, sentinel := range []string{t16GoKey, t16ORKey, t16DataToken, t16ControlToken, t16Session} {
		if strings.Contains(c.stderr.String(), sentinel) {
			t.Fatal("unsafe stderr")
		}
		if bytes.Contains(readDBBytes(t, c.dbPath), []byte(sentinel)) {
			t.Fatal("secret/raw session in DB/WAL")
		}
	}
	// Same invalid state must not become a degradable startup on next run.
	ctx, cancel := context.WithTimeout(context.Background(), waitBudget(3*time.Second))
	defer cancel()
	var out, stderr bytes.Buffer
	exit := runInPrivacyContainer(ctx, []string{"--config", filepath.Join(c.root, "config.toml"), "--state-dir", c.stateDir, "serve"}, &out, &stderr, c.root)
	want := "sluice: store_schema_malformed: the database schema or checksum is incompatible or corrupted (possibly from an older version); no supported in-place migration exists; preserve the existing state, or use a separate fresh state directory\n"
	if exit != app.ExitUnavailable || out.Len() != 0 || stderr.String() != want {
		t.Fatal("next startup accepted invalid graph")
	}
}
