package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"
)

func TestSnapshotRowActualDataReadProjectionRejectsDirtyLegacyLocalModel(t *testing.T) {
	for _, field := range []string{"session_hash", "provider_id", "upstream_model", "error_code"} {
		t.Run(field, func(t *testing.T) {
			d, st, q, path, runtime := hotHarnessRT(t, seams{})
			p, err := newRoutingSnapshotProducer(hotConfig(t), producerConfigPath, st, d, q, runtime)
			if err != nil {
				t.Fatal(err)
			}
			in := snapshotTurn(t, st, 1, "a", time.Now().UnixMilli())
			db, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			db.SetMaxOpenConns(1)
			if _, err := db.Exec(`PRAGMA ignore_check_constraints=ON`); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(`UPDATE request_records SET `+field+`=? WHERE request_id=?`, strings.Repeat("PRIVATE_SENTINEL", 1000), in.RequestID); err != nil {
				t.Fatal(err)
			}
			p.generate(context.Background())
			s, _ := p.Latest(context.Background())
			if s.DataState != "unavailable" || len(s.RecentRequests) != 0 || s.Counts.RequestsRetainedTotal != nil || !s.Status.Ready || s.Status.TelemetryDegraded {
				t.Fatal("dirty projection escaped/affected readiness")
			}
			server := startControl(t, p)
			resp := controlGET(t, server, "/api/v3/snapshot")
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if strings.Contains(string(b), "PRIVATE_SENTINEL") {
				t.Fatal("dirty database text escaped")
			}
		})
	}
}
func TestSnapshotRowMixedRetainedV1V2Provenance(t *testing.T) {
	p, _, st, _ := hotProducer(t)
	snapshotTurn(t, st, 1, "historic", time.Now().UnixMilli())
	p.generate(context.Background())
	server := startControl(t, p)
	response := controlGET(t, server, "/api/v3/snapshot")
	b, _ := io.ReadAll(response.Body)
	response.Body.Close()
	var wire map[string]any
	if json.Unmarshal(b, &wire) != nil {
		t.Fatal("wire")
	}
	if strings.Contains(string(b), "route_identity") || wire["sessions"].([]any)[0].(map[string]any)["provider"] != "historic" {
		t.Fatal("history inferred from config/old wire")
	}
}
