package store

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHistoryKeysetEqualTimestamp(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	for i := 1; i <= 7; i++ {
		in := hotInput(i)
		if err := s.StartTurn(ctx, in); err != nil {
			t.Fatal(err)
		}
	}
	f := HistoryQuery{FromMS: 0, ToMS: 2000, Limit: 3}
	var ids []string
	for {
		p, err := s.QueryHistory(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range p.Items {
			ids = append(ids, r.RequestID)
		}
		if !p.More {
			break
		}
		last := p.Items[len(p.Items)-1]
		f.AfterTimeMS = &last.StartedAtMS
		f.AfterID = last.RequestID
	}
	if len(ids) != 7 {
		t.Fatalf("ids=%v", ids)
	}
	for i, id := range ids {
		if id != fmt.Sprintf("%032x", i+1) {
			t.Fatal(ids)
		}
	}
}
func TestHistoryOldRowsAndDeletedProvider(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	in := hotInput(9)
	if err := s.StartTurn(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	d, err := s.ReadHistoryDetail(context.Background(), in.RequestID)
	if err != nil || d.Decision.State != "unavailable" || d.Request.ProviderID != "a" {
		t.Fatalf("%+v %v", d, err)
	}
}
func TestHistoryQuerySQLInjection(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	_, err := s.QueryHistory(context.Background(), HistoryQuery{FromMS: 0, ToMS: 2000, Limit: 3, Provider: "' OR 1=1 --"})
	if err == nil {
		t.Fatal("invalid filter accepted")
	}
}
func TestHistoryInsertFinishRetentionBetweenPages(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	for i := 1; i <= 5; i++ {
		in := hotInput(i)
		if err := s.StartTurn(ctx, in); err != nil {
			t.Fatal(err)
		}
	}
	q := HistoryQuery{FromMS: 0, ToMS: 2000, Limit: 2}
	p, err := s.QueryHistory(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	in := hotInput(99)
	in.StartedAtMS = 1500
	if err := s.StartTurn(ctx, in); err != nil {
		t.Fatal(err)
	}
	// Completion and retention happen between the two live pages. Only one
	// terminal row is eligible; in-progress requests remain visible.
	if _, err := s.db.Exec("UPDATE request_records SET status='completed',finished_at_ms=1000 WHERE request_id=?", hotInput(3).RequestID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RunRetention(ctx, retentionWindowMS+usageFactBucketMS+2000); err != nil {
		t.Fatal(err)
	}
	last := p.Items[1]
	q.AfterTimeMS = &last.StartedAtMS
	q.AfterID = last.RequestID
	p, err = s.QueryHistory(ctx, q)
	if err != nil || len(p.Items) != 2 || p.Items[0].RequestID != hotInput(4).RequestID {
		t.Fatalf("%+v %v", p, err)
	}
}
func TestHistoryIndexesAndTimeout(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	for _, tc := range []struct{ where, index string }{{"", "idx_request_history_order"}, {"endpoint_id='build' AND ", "idx_request_history_endpoint"}, {"provider_id='a' AND ", "idx_request_history_provider"}, {"model_id='m' AND ", "idx_request_history_model"}} {
		rows, e := s.readDB.Query("EXPLAIN QUERY PLAN SELECT request_id FROM request_records WHERE " + tc.where + "started_at_ms>=0 AND started_at_ms<2000 ORDER BY started_at_ms DESC,request_id ASC LIMIT 50")
		if e != nil {
			t.Fatal(e)
		}
		plan := ""
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if e := rows.Scan(&id, &parent, &unused, &detail); e != nil {
				t.Fatal(e)
			}
			plan += detail
		}
		rows.Close()
		if !strings.Contains(plan, tc.index) || strings.Contains(plan, "TEMP B-TREE") {
			t.Fatalf("unexpected query plan: %s", plan)
		}
	}
	for i := 0; i < maxReadConns; i++ {
		conn, e := s.readDB.Conn(context.Background())
		if e != nil {
			t.Fatal(e)
		}
		defer conn.Close()
	}
	start := time.Now()
	_, e := s.QueryHistory(context.Background(), HistoryQuery{FromMS: 0, ToMS: 2000, Limit: 1})
	if e == nil || time.Since(start) > 2*time.Second {
		t.Fatal("unbounded reader wait", e)
	}
}
