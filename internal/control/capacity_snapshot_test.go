package control

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func capacitySnapshotFixture() Snapshot {
	s := staticSnapshot()
	used := int64(3)
	s.Capacity = &Capacity{
		Scopes: []CapacityScope{{
			Provider:    "a",
			Model:       nil,
			Concurrency: &CapacityConcurrency{Limit: 3, InFlight: 2, StrongHolds: 1, WeakHolds: 0},
			Rates: []CapacityRate{
				{Unit: "requests", Per: "second", Limit: 5, Used: &used},
				{Unit: "tokens", Per: "minute", Limit: 100, Used: nil, EstimatedUsed: ptr(int64(8))},
			},
			Waiting: 0,
			RetryAt: ptr("2026-10-07T08:00:10Z"),
		}},
		Holds: []CapacityHold{{
			SessionHash: strings.Repeat("a", 64),
			Endpoint:    "deepseek",
			Provider:    "a",
			Model:       "deepseek",
			Strength:    "strong",
			ExpiresAt:   "2026-10-07T08:05:00Z",
		}},
		HoldsTotal: 1,
	}
	return s
}

func TestCapacitySnapshotRoundTripAndAbsence(t *testing.T) {
	s := capacitySnapshotFixture()
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeSnapshot(raw, CoreBuild{"dev", "none"})
	if err != nil {
		t.Fatalf("valid capacity snapshot rejected: %v", err)
	}
	if !reflect.DeepEqual(decoded.Capacity, s.Capacity) {
		t.Fatalf("capacity round trip differs: %+v", decoded.Capacity)
	}

	legacy, err := DecodeSnapshot([]byte(hotSnapshotJSON), CoreBuild{"dev", "none"})
	if err != nil || legacy.Capacity != nil {
		t.Fatalf("legacy snapshot without capacity = %+v, %v", legacy.Capacity, err)
	}
}

func TestCapacitySnapshotWireRejectsInvalidBlocks(t *testing.T) {
	for name, mutate := range map[string]func(*Snapshot){
		"null scopes":      func(s *Snapshot) { s.Capacity.Scopes = nil },
		"null holds":       func(s *Snapshot) { s.Capacity.Holds = nil },
		"negative total":   func(s *Snapshot) { s.Capacity.HoldsTotal = -1 },
		"total below rows": func(s *Snapshot) { s.Capacity.HoldsTotal = 0 },
		"truncated short":  func(s *Snapshot) { s.Capacity.HoldsTotal = 2 },
		"duplicate hold": func(s *Snapshot) {
			s.Capacity.Holds = append(s.Capacity.Holds, s.Capacity.Holds[0])
			s.Capacity.HoldsTotal = 2
		},
		"bad hold hash":     func(s *Snapshot) { s.Capacity.Holds[0].SessionHash = strings.Repeat("g", 64) },
		"bad hold strength": func(s *Snapshot) { s.Capacity.Holds[0].Strength = "STRONG" },
		"bad hold expiry":   func(s *Snapshot) { s.Capacity.Holds[0].ExpiresAt = "not-a-time" },
		"missing hold provider": func(s *Snapshot) {
			s.Capacity.Holds[0].Provider = "missing"
		},
		"bad hold endpoint":   func(s *Snapshot) { s.Capacity.Holds[0].Endpoint = "Deepseek" },
		"missing scope model": func(s *Snapshot) { s.Capacity.Scopes[0].Model = ptr("missing") },
		"duplicate scope":     func(s *Snapshot) { s.Capacity.Scopes = append(s.Capacity.Scopes, s.Capacity.Scopes[0]) },
		"concurrency zero": func(s *Snapshot) {
			s.Capacity.Scopes[0].Concurrency.Limit = 0
		},
		"concurrency too high": func(s *Snapshot) {
			s.Capacity.Scopes[0].Concurrency.Limit = 1025
		},
		"negative inflight": func(s *Snapshot) {
			s.Capacity.Scopes[0].Concurrency.InFlight = -1
		},
		"null rates": func(s *Snapshot) { s.Capacity.Scopes[0].Rates = nil },
		"duplicate rate": func(s *Snapshot) {
			s.Capacity.Scopes[0].Rates = append(s.Capacity.Scopes[0].Rates, s.Capacity.Scopes[0].Rates[0])
		},
		"bad rate unit":      func(s *Snapshot) { s.Capacity.Scopes[0].Rates[0].Unit = "bytes" },
		"bad rate window":    func(s *Snapshot) { s.Capacity.Scopes[0].Rates[0].Per = "hour" },
		"zero rate limit":    func(s *Snapshot) { s.Capacity.Scopes[0].Rates[0].Limit = 0 },
		"negative rate used": func(s *Snapshot) { s.Capacity.Scopes[0].Rates[0].Used = ptr(int64(-1)) },
		"negative estimate":  func(s *Snapshot) { s.Capacity.Scopes[0].Rates[1].EstimatedUsed = ptr(int64(-1)) },
		"unsafe estimate":    func(s *Snapshot) { s.Capacity.Scopes[0].Rates[1].EstimatedUsed = ptr(int64(9007199254740992)) },
		"estimate with exact usage": func(s *Snapshot) {
			s.Capacity.Scopes[0].Rates[0].EstimatedUsed = ptr(int64(1))
		},
		"estimate on request usage": func(s *Snapshot) {
			s.Capacity.Scopes[0].Rates[0].Used = nil
			s.Capacity.Scopes[0].Rates[0].EstimatedUsed = ptr(int64(1))
		},
		"negative waiting":    func(s *Snapshot) { s.Capacity.Scopes[0].Waiting = -1 },
		"bad retry timestamp": func(s *Snapshot) { s.Capacity.Scopes[0].RetryAt = ptr("not-a-time") },
	} {
		t.Run(name, func(t *testing.T) {
			s := capacitySnapshotFixture()
			mutate(&s)
			raw, err := json.Marshal(s)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := DecodeSnapshot(raw, CoreBuild{"dev", "none"}); err == nil {
				t.Fatal("invalid capacity block accepted")
			}
		})
	}

	var root map[string]json.RawMessage
	if err := json.Unmarshal([]byte(hotSnapshotJSON), &root); err != nil {
		t.Fatal(err)
	}
	root["capacity"] = json.RawMessage(`null`)
	raw, _ := json.Marshal(root)
	if _, err := DecodeSnapshot(raw, CoreBuild{"dev", "none"}); err == nil {
		t.Fatal("explicit null capacity accepted")
	}

	raw, _ = json.Marshal(capacitySnapshotFixture())
	var generic map[string]any
	if err := json.Unmarshal(raw, &generic); err != nil {
		t.Fatal(err)
	}
	scope := generic["capacity"].(map[string]any)["scopes"].([]any)[0].(map[string]any)
	scope["rates"].([]any)[1].(map[string]any)["estimated_used"] = nil
	raw, _ = json.Marshal(generic)
	if _, err := DecodeSnapshot(raw, CoreBuild{"dev", "none"}); err == nil {
		t.Fatal("explicit null estimate accepted")
	}
}

func TestCapacitySnapshotHoldsBoundAtWire(t *testing.T) {
	s := capacitySnapshotFixture()
	s.Capacity.Holds = make([]CapacityHold, 0, 257)
	for i := 0; i < 257; i++ {
		s.Capacity.Holds = append(s.Capacity.Holds, CapacityHold{
			SessionHash: fmt.Sprintf("%064x", i),
			Endpoint:    "deepseek",
			Provider:    "a",
			Model:       "deepseek",
			Strength:    "weak",
			ExpiresAt:   "2026-10-07T08:05:00Z",
		})
	}
	s.Capacity.HoldsTotal = 257
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeSnapshot(raw, CoreBuild{"dev", "none"}); err == nil {
		t.Fatal("257 hold rows accepted")
	}

	s.Capacity.Holds = s.Capacity.Holds[:256]
	s.Capacity.HoldsTotal = 257
	raw, _ = json.Marshal(s)
	if _, err := DecodeSnapshot(raw, CoreBuild{"dev", "none"}); err != nil {
		t.Fatalf("256 displayed rows with full total rejected: %v", err)
	}
}
