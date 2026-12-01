package control

import (
	"encoding/json"
	"strings"
	"testing"
)

const hotSnapshotJSON = `{"api_version":3,"core_build":{"version":"dev","commit":"none"},"server_epoch":"11111111-1111-4111-8111-111111111111","sequence":"1","generated_at":"2026-10-07T08:00:00Z","config_revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","data_state":"ready","status":{"ready":true,"telemetry_degraded":false,"inflight_requests":0},"settings":{"config_path":"/example/config.toml","data_addr":"127.0.0.1:8787","control_addr":"127.0.0.1:8788"},"providers":[{"id":"a","name":"A","api":"openai-compatible","credential_source":"env","preset":null,"base_url":"https://example.invalid/v1","cache_ttl_seconds":300,"models":[{"id":"deepseek","upstream":"deepseek","context_limit":8192,"output_limit":4096}]}],"endpoints":[{"id":"deepseek","default":"a","models":["deepseek"],"model":"deepseek","upstreams":[{"provider":"a","model":"deepseek"}],"context_limit":8192,"output_limit":4096}],"selections":[{"endpoint":"deepseek","current":"a","generation":"9223372036854775807","selected_at":"2026-10-07T08:00:00Z","default":"a","reset_from":null,"finishing_sessions":{"constructor":0}}],"sessions":[],"recent_requests":[],"route_stats":[],"route_stats_window_seconds":900,"counts":{"sessions_total":0,"requests_retained_total":0},"usage_today_utc":{"day":"2026-10-07","coverage":"retained_records","providers":[]},"truncated":{"route_stats":false,"sessions":false,"requests":false}}`

func TestHotFinalSnapshotKnownFieldsAndAdditive(t *testing.T) {
	raw := []byte(strings.Replace(hotSnapshotJSON, `"version":"dev"`, `"version":"dev","Version":{"private":"sentinel"}`, 1))
	s, err := DecodeSnapshot(raw, CoreBuild{"dev", "none"})
	if err != nil {
		t.Fatal("final contract rejected", err)
	}
	if s.CoreBuild.Version != "dev" || s.Selections[0].Generation != "9223372036854775807" || s.Selections[0].FinishingSessions["constructor"] != 0 {
		t.Fatal("known data overwritten")
	}
	b, _ := json.Marshal(s)
	if strings.Contains(string(b), "sentinel") {
		t.Fatal("unknown additive retained")
	}
	for _, pair := range [][2]string{{`"constructor":0`, `"__proto__":0`}, {`"constructor":0`, `"constructor":-1`}, {`"constructor":0`, `"constructor":9007199254740992`}, {`"cache_hit_rate":null`, `"cache_hit_rate":"0"`}, {`"inflight_requests":0`, `"inflight_requests":null`}} {
		if !strings.Contains(hotSnapshotJSON, pair[0]) {
			continue
		}
		if _, err := DecodeSnapshot([]byte(strings.Replace(hotSnapshotJSON, pair[0], pair[1], 1)), CoreBuild{"dev", "none"}); err == nil {
			t.Fatalf("bad field accepted: %s", pair[1])
		}
	}
}
