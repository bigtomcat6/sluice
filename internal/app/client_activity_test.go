package app

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestClientActivityLateFinishDoesNotOverwrite(t *testing.T) {
	c := NewClientActivityCollector("epoch", time.Unix(100, 0), time.Now)
	old := c.ObserveStart("opencode")
	old.Accept(strings.Repeat("a", 32), "build")
	next := c.ObserveStart("opencode")
	next.Accept(strings.Repeat("b", 32), "build")
	old.Finish("completed")
	r := c.Snapshot()
	if len(r.Clients) != 1 || r.Clients[0].LastOutcome != "inflight" || *r.Clients[0].LastRequestID != strings.Repeat("b", 32) {
		t.Fatal("late completion replaced newer request", r)
	}
	next.Finish("failed")
	if c.Snapshot().Clients[0].LastOutcome != "failed" {
		t.Fatal("failed request not observed")
	}
}
func TestClientActivityAuthRejectedNotObserved(t *testing.T) {
	c := NewClientActivityCollector("epoch", time.Unix(100, 0), time.Now)
	h := &dataHandler{hostPort: "127.0.0.1:8787", token: "synthetic", activity: c}
	req := httptest.NewRequest("POST", "http://127.0.0.1:8787/v1/chat/completions", strings.NewReader(`{"private":"SECRET"}`))
	req.RequestURI = req.URL.RequestURI()
	req.Header.Set("X-ModelRouter-Client", "opencode")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 401 || len(c.Snapshot().Clients) != 0 {
		t.Fatal("unauthorized observation", rec.Code)
	}
	req.Header.Set("Authorization", "Bearer synthetic")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 503 || len(c.Snapshot().Clients) != 1 || c.Snapshot().Clients[0].LastAdmission != "rejected" {
		t.Fatal("admission failure not observed", rec.Code)
	}
	raw, _ := json.Marshal(c.Snapshot())
	if strings.Contains(string(raw), "SECRET") {
		t.Fatal("body leaked")
	}
}
func TestClientActivityHeaderMissingUnattributedAndRestart(t *testing.T) {
	c := NewClientActivityCollector("epoch", time.Unix(100, 0), time.Now)
	c.ObserveStart("").Finish("failed")
	r := c.Snapshot()
	if len(r.Clients) != 1 || r.Clients[0].Client != "unattributed" {
		t.Fatal(r)
	}
	if len(NewClientActivityCollector("next", time.Now(), time.Now).Snapshot().Clients) != 0 {
		t.Fatal("restart preserved activity")
	}
	_ = context.Background()
}
