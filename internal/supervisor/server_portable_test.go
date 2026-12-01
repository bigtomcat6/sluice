//go:build unix

package supervisor

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"sluice/internal/control"
	"sluice/internal/lifecycle"
)

const (
	task9R3SnapshotVersion = "1.0.0"
	task9R3SnapshotCommit  = "0123456789abcdef0123456789abcdef01234567"
)

func TestCandidateFactsMatchOfficialAndCustomIdentity(t *testing.T) {
	official := testBuild(1)
	if !candidateFactsMatch(official, official) || candidateFactsMatch(official, testBuild(2)) {
		t.Fatal("official identity comparison failed")
	}
	raw := strings.Repeat("a", 64)
	captured := lifecycle.Build{Version: "custom", CodeSHA256: raw, BinarySHA256: raw, BuildID: "custom-" + raw}
	actual := captured
	actual.Version = "dev"
	if !candidateFactsMatch(captured, actual) {
		t.Fatal("custom raw identity comparison failed")
	}
	actual.BinarySHA256 = strings.Repeat("b", 64)
	actual.BuildID = "custom-" + actual.BinarySHA256
	if candidateFactsMatch(captured, actual) {
		t.Fatal("custom raw mismatch accepted")
	}
}

// task9R3SnapshotJSON builds one valid, identity-bearing Core snapshot of
// exactly exactBytes. Padding uses otherwise-unused provider models, so the
// whole response still passes control.DecodeSnapshot.
func task9R3SnapshotJSON(t *testing.T, configPath, controlAddr, dataAddr string, identity lifecycle.Identity, exactBytes int) []byte {
	t.Helper()
	build := func(models []control.ModelConfig) []byte {
		raw, err := json.Marshal(control.Snapshot{
			Core: &control.CoreIdentity{
				PID: int(identity.PID), StartedAt: identity.StartedAt,
				Version: task9R3SnapshotVersion, Commit: task9R3SnapshotCommit, State: "running",
			},
			CoreBuild:      control.CoreBuild{Version: task9R3SnapshotVersion, Commit: task9R3SnapshotCommit},
			APIVersion:     control.APIVersion,
			ServerEpoch:    "11111111-1111-4111-8111-111111111111",
			Sequence:       "1",
			GeneratedAt:    "2026-10-07T08:00:00Z",
			ConfigRevision: strings.Repeat("a", 64),
			DataState:      "ready",
			Status:         control.Status{Ready: true},
			Settings:       control.Settings{ConfigPath: configPath, DataAddr: dataAddr, ControlAddr: controlAddr},
			Providers: []control.ProviderConfig{{
				ID: "a", Name: "A", API: "openai-compatible", CredentialSource: "env",
				BaseURL: "https://example.invalid/v1", CacheTTLSeconds: 300, Models: models,
			}},
			Endpoints: []control.EndpointConfig{{
				ID: "deepseek", Default: "a", Models: []string{"deepseek"}, Model: "deepseek",
				Upstreams:    []control.UpstreamConfig{{Provider: "a", Model: "deepseek"}},
				ContextLimit: 8192, OutputLimit: 4096,
			}},
			Selections: []control.SelectionSummary{{
				Endpoint: "deepseek", Current: "a", Generation: "1",
				SelectedAt: "2026-10-07T08:00:00Z", Default: "a",
				FinishingSessions: map[string]int64{},
			}},
			Sessions:                []control.RoutingSession{},
			RecentRequests:          []control.RoutingRequest{},
			RouteStats:              []control.RouteStats{},
			RouteStatsWindowSeconds: 900,
		})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	models := []control.ModelConfig{{ID: "deepseek", Upstream: "deepseek", ContextLimit: 8192, OutputLimit: 4096}}
	remaining := exactBytes - len(build(models))
	for remaining > 0 {
		model := control.ModelConfig{
			ID: "pad-" + strconv.Itoa(len(models)), Upstream: "u",
			ContextLimit: 1, OutputLimit: 1,
		}
		encoded, err := json.Marshal(model)
		if err != nil {
			t.Fatal(err)
		}
		minimum := 1 + len(encoded) // The array comma plus a one-byte upstream.
		if remaining < minimum {
			// A full last model cannot grow to fill a sub-object residue.
			// Shrink it to make room for one minimum-sized additional model.
			last := &models[len(models)-1]
			shrink := minimum - remaining
			if len(models) == 1 || len(last.Upstream) <= shrink {
				t.Fatalf("snapshot fixture cannot fill %d remaining bytes for target %d", remaining, exactBytes)
			}
			last.Upstream = last.Upstream[:len(last.Upstream)-shrink]
			remaining += shrink
		}
		padding := min(255, remaining-minimum)
		model.Upstream = strings.Repeat("u", 1+padding)
		models = append(models, model)
		remaining -= minimum + padding
	}
	raw := build(models)
	if len(raw) != exactBytes {
		t.Fatalf("snapshot fixture size=%d want=%d", len(raw), exactBytes)
	}
	if exactBytes <= control.MaxSnapshotBytes {
		if _, err := control.DecodeSnapshot(raw, control.CoreBuild{Version: task9R3SnapshotVersion, Commit: task9R3SnapshotCommit}); err != nil {
			t.Fatalf("snapshot fixture of %d bytes is not a valid snapshot: %v", exactBytes, err)
		}
	}
	return raw
}

func TestTask9R3SnapshotJSONResidues(t *testing.T) {
	identity := lifecycle.Identity{PID: 7373, StartedAt: 1_700_000_009_999}
	cases := []struct {
		name, configPath, controlAddr, dataAddr string
	}{
		{"short_four_digit", "/c.toml", "127.0.0.1:4321", "127.0.0.1:8765"},
		{"long_five_digit", "/private/" + strings.Repeat("config/", 30) + "config.toml", "127.0.0.1:54321", "127.0.0.1:58765"},
		{"escaped_mixed_digits", "/private/config with \"quotes\"/config.toml", "127.0.0.1:4321", "127.0.0.1:58765"},
		{"short_mixed_digits", "/private/c.toml", "127.0.0.1:54321", "127.0.0.1:8765"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Sweep more than a full serialized padding-model increment (including
			// comma and ID digits), independently of host paths and allocated ports.
			for size := coreLifecycleBytes; size <= coreLifecycleBytes+330; size++ {
				t.Run(strconv.Itoa(size), func(t *testing.T) {
					raw := task9R3SnapshotJSON(t, tc.configPath, tc.controlAddr, tc.dataAddr, identity, size)
					if len(raw) != size {
						t.Fatalf("snapshot fixture size=%d want=%d", len(raw), size)
					}
					snapshot, err := control.DecodeSnapshot(raw, control.CoreBuild{Version: task9R3SnapshotVersion, Commit: task9R3SnapshotCommit})
					if err != nil {
						t.Fatalf("strict decode of size=%d want=%d: %v", len(raw), size, err)
					}
					if snapshot.Settings.ConfigPath != tc.configPath || snapshot.Settings.ControlAddr != tc.controlAddr || snapshot.Settings.DataAddr != tc.dataAddr {
						t.Fatalf("fixture settings changed: %+v", snapshot.Settings)
					}
				})
			}
		})
	}
}
