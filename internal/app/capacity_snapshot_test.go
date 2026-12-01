package app

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"sluice/internal/capacity"
	"sluice/internal/config"
	"sluice/internal/configured"
	"sluice/internal/control"
	"sluice/internal/credentials"
)

func TestProjectCapacitySnapshotWireShape(t *testing.T) {
	retry := time.Date(2026, 11, 12, 3, 4, 5, 6, time.UTC)
	snapshot := capacity.Snapshot{
		Scopes: []capacity.ScopeSnapshot{
			{
				Key:         capacity.ScopeKey{Provider: "a"},
				Concurrency: 3,
				InFlight:    1,
				StrongHolds: 1,
				WeakHolds:   1,
				Rates: []capacity.RateSnapshot{
					{Unit: capacity.UnitRequests, Per: capacity.PerSecond, Limit: 5, Used: 2},
					{Unit: capacity.UnitTokens, Per: capacity.PerMinute, Limit: 100, Used: 9007199254740992},
					{Unit: capacity.UnitTokens, Per: capacity.PerSecond, Limit: 7, Used: 4, UsedUnknown: true},
					{Unit: capacity.UnitTokens, Per: capacity.PerMinute, Limit: 8, Used: 9007199254740992, UsedUnknown: true},
				},
				Waiting: 2,
				RetryAt: &retry,
			},
			{
				Key:   capacity.ScopeKey{Provider: "a", Model: "deepseek"},
				Rates: []capacity.RateSnapshot{{Unit: capacity.UnitTokens, Per: capacity.PerSecond, Limit: 10}},
			},
		},
		Holds: []capacity.HoldSnapshot{
			{Holder: capacity.Holder{Session: strings.Repeat("a", 64), Route: "deepseek"}, Provider: "a", Model: "deepseek", Strong: true, ExpiresAt: retry},
			{Holder: capacity.Holder{Session: strings.Repeat("b", 64), Route: "deepseek"}, Provider: "a", Model: "deepseek", ExpiresAt: retry},
		},
		HoldsTotal: 2,
	}
	block := projectCapacitySnapshot(snapshot)
	if len(block.Scopes) != 2 || len(block.Holds) != 2 || block.HoldsTotal != 2 {
		t.Fatalf("wire block = %+v", block)
	}
	if block.Scopes[0].Model != nil || block.Scopes[0].Concurrency == nil || block.Scopes[0].RetryAt == nil || *block.Scopes[0].RetryAt != "2026-11-12T03:04:05.000000006Z" {
		t.Fatalf("provider scope = %+v", block.Scopes[0])
	}
	if block.Scopes[0].Rates[0].Used == nil || *block.Scopes[0].Rates[0].Used != 2 {
		t.Fatalf("safe usage lost: %+v", block.Scopes[0].Rates[0])
	}
	if block.Scopes[0].Rates[1].Used != nil {
		t.Fatalf("unsafe JS usage not nulled: %+v", block.Scopes[0].Rates[1])
	}
	if block.Scopes[0].Rates[2].Used != nil {
		t.Fatalf("token estimate usage not nulled: %+v", block.Scopes[0].Rates[2])
	}
	if estimated := block.Scopes[0].Rates[2].EstimatedUsed; estimated == nil || *estimated != 4 {
		t.Fatalf("pending token estimate = %v, want 4", estimated)
	}
	if block.Scopes[0].Rates[0].EstimatedUsed != nil || block.Scopes[0].Rates[1].EstimatedUsed != nil {
		t.Fatalf("exact or unsafe usage carried an estimate: %+v", block.Scopes[0].Rates)
	}
	if block.Scopes[0].Rates[3].Used != nil || block.Scopes[0].Rates[3].EstimatedUsed != nil {
		t.Fatalf("unsafe estimate escaped JS-safe clamping: %+v", block.Scopes[0].Rates[3])
	}
	wire, err := json.Marshal(block)
	if err != nil {
		t.Fatal(err)
	}
	var encoded struct {
		Scopes []struct {
			Rates []map[string]json.RawMessage `json:"rates"`
		} `json:"scopes"`
	}
	if err := json.Unmarshal(wire, &encoded); err != nil {
		t.Fatal(err)
	}
	if got := string(encoded.Scopes[0].Rates[2]["used"]); got != "null" {
		t.Fatalf("pending used wire = %s, want null", got)
	}
	if got := string(encoded.Scopes[0].Rates[2]["estimated_used"]); got != "4" {
		t.Fatalf("pending estimated_used wire = %s, want 4", got)
	}
	if _, present := encoded.Scopes[0].Rates[0]["estimated_used"]; present {
		t.Fatal("exact usage carried estimated_used on the wire")
	}
	if _, present := encoded.Scopes[0].Rates[1]["estimated_used"]; present {
		t.Fatal("unsafe exact usage carried estimated_used on the wire")
	}
	if _, present := encoded.Scopes[0].Rates[3]["estimated_used"]; present {
		t.Fatal("unsafe estimate carried estimated_used on the wire")
	}
	if block.Scopes[1].Model == nil || *block.Scopes[1].Model != "deepseek" || block.Scopes[1].Concurrency != nil || block.Scopes[1].RetryAt != nil {
		t.Fatalf("model scope = %+v", block.Scopes[1])
	}
	if block.Scopes[1].Rates[0].Used == nil || *block.Scopes[1].Rates[0].Used != 0 {
		t.Fatalf("known zero usage = %+v", block.Scopes[1].Rates[0])
	}
	if block.Holds[0].Strength != "strong" || block.Holds[1].Strength != "weak" || block.Holds[0].ExpiresAt != "2026-11-12T03:04:05.000000006Z" {
		t.Fatalf("holds = %+v", block.Holds)
	}
}

func TestCloneCapacitySnapshotIsIndependent(t *testing.T) {
	block := projectCapacitySnapshot(capacity.Snapshot{
		Scopes: []capacity.ScopeSnapshot{{
			Key:         capacity.ScopeKey{Provider: "a", Model: "deepseek"},
			Concurrency: 2,
			Rates: []capacity.RateSnapshot{
				{Unit: capacity.UnitRequests, Per: capacity.PerSecond, Limit: 4, Used: 1},
				{Unit: capacity.UnitTokens, Per: capacity.PerMinute, Limit: 10, Used: 7, UsedUnknown: true},
			},
			RetryAt: ptrTime(time.Date(2026, 11, 12, 3, 4, 5, 0, time.UTC)),
		}},
		Holds:      []capacity.HoldSnapshot{{Holder: capacity.Holder{Session: strings.Repeat("a", 64), Route: "deepseek"}, Provider: "a", Model: "deepseek", Strong: true, ExpiresAt: time.Date(2026, 11, 12, 3, 5, 0, 0, time.UTC)}},
		HoldsTotal: 1,
	})
	s := control.Snapshot{Capacity: block}
	clone := cloneSnapshot(s)
	if !reflect.DeepEqual(clone.Capacity, block) {
		t.Fatal("clone differs before mutation")
	}
	*block.Scopes[0].Model = "changed"
	*block.Scopes[0].Rates[0].Used = 99
	*block.Scopes[0].Rates[1].EstimatedUsed = 99
	*block.Scopes[0].RetryAt = "changed"
	*block.Scopes[0].Concurrency = control.CapacityConcurrency{Limit: 1}
	block.Holds[0].Model = "changed"
	if !reflect.DeepEqual(clone.Capacity, projectCapacitySnapshot(capacity.Snapshot{
		Scopes: []capacity.ScopeSnapshot{{
			Key:         capacity.ScopeKey{Provider: "a", Model: "deepseek"},
			Concurrency: 2,
			Rates: []capacity.RateSnapshot{
				{Unit: capacity.UnitRequests, Per: capacity.PerSecond, Limit: 4, Used: 1},
				{Unit: capacity.UnitTokens, Per: capacity.PerMinute, Limit: 10, Used: 7, UsedUnknown: true},
			},
			RetryAt: ptrTime(time.Date(2026, 11, 12, 3, 4, 5, 0, time.UTC)),
		}},
		Holds:      []capacity.HoldSnapshot{{Holder: capacity.Holder{Session: strings.Repeat("a", 64), Route: "deepseek"}, Provider: "a", Model: "deepseek", Strong: true, ExpiresAt: time.Date(2026, 11, 12, 3, 5, 0, 0, time.UTC)}},
		HoldsTotal: 1,
	})) {
		t.Fatal("source mutation reached clone")
	}
}

func ptrTime(value time.Time) *time.Time { return &value }

func capacityTestGraph(t *testing.T) *configured.Graph {
	t.Helper()
	graph, err := configured.CompileGraph(configured.GraphInput{
		DataAddr:     "127.0.0.1:18787",
		ControlAddr:  "127.0.0.1:18788",
		Schema4:      true,
		DefaultLimit: config.DeclarationLimit,
		Providers: []configured.ProviderSpec{{
			ID:             "a",
			Name:           "Alpha",
			API:            "openai-compatible",
			BaseURL:        "https://a.example.invalid/v1",
			ReasoningField: "reasoning_content",
			Credential:     credentials.Ref{Kind: credentials.KindEnv, Env: "TEST_KEY"},
			Models: map[string]configured.ModelSpec{
				"deepseek": {
					WireModel: "deepseek",
					Limit:     config.DeclarationLimit,
					Capacity: capacity.Limits{
						Concurrency: 2,
						Rates:       []capacity.Rate{{Unit: capacity.UnitTokens, Per: capacity.PerMinute, Limit: 100}},
					},
				},
			},
			Capacity: capacity.Limits{
				Concurrency: 3,
				Rates:       []capacity.Rate{{Unit: capacity.UnitRequests, Per: capacity.PerSecond, Limit: 5}},
			},
		}},
		Endpoints: []configured.EndpointSpec{{ID: "deepseek", Model: "deepseek", Limit: config.DeclarationLimit}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return graph
}

func TestCapacityBudgetSnapshotReservesGraphScopesAndHolds(t *testing.T) {
	graph := capacityTestGraph(t)
	block := capacityBudgetSnapshot(graph)
	if len(block.Scopes) != 2 || block.HoldsTotal != capacity.MaxSnapshotHolds || len(block.Holds) != capacity.MaxSnapshotHolds {
		t.Fatalf("budget block = %d scopes, %d/%d holds", len(block.Scopes), len(block.Holds), block.HoldsTotal)
	}
	estimated := 0
	for _, scope := range block.Scopes {
		for _, rate := range scope.Rates {
			if rate.Unit == "tokens" {
				estimated++
				if rate.Used != nil || rate.EstimatedUsed == nil {
					t.Fatalf("token budget row = %+v, want estimated_used", rate)
				}
			} else if rate.Used == nil || rate.EstimatedUsed != nil {
				t.Fatalf("request budget row = %+v, want exact used", rate)
			}
		}
	}
	if estimated == 0 {
		t.Fatal("budget did not reserve an estimated token rate")
	}
	s := control.Snapshot{
		Providers: []control.ProviderConfig{{ID: "a", Models: []control.ModelConfig{{ID: "deepseek"}}}},
		Capacity:  block,
	}
	if !control.ValidSnapshotCapacity(s) {
		t.Fatalf("budget capacity block is not wire-valid: %+v", block.Scopes)
	}
	raw, err := json.Marshal(s)
	if err != nil || len(raw) > control.MaxSnapshotBytes {
		t.Fatalf("capacity budget does not fit: %d bytes, %v", len(raw), err)
	}
}

func TestSnapshotProducerAttachesCapacityObservation(t *testing.T) {
	p, _, _, _ := hotProducer(t)
	empty := p.routingStaticSnapshot(time.Now())
	if empty.Capacity == nil || len(empty.Capacity.Scopes) != 0 || len(empty.Capacity.Holds) != 0 {
		t.Fatalf("empty producer capacity = %+v", empty.Capacity)
	}
	if candidate := p.routingStaticProjection(time.Now(), p.runtime.Load(), true); candidate.Capacity != nil {
		t.Fatalf("candidate projection carried live capacity: %+v", candidate.Capacity)
	}

	engine := p.runtime.Capacity()
	engine.Publish(capacity.Config{{Provider: "a"}: {Concurrency: 2, Rates: []capacity.Rate{{Unit: capacity.UnitRequests, Per: capacity.PerSecond, Limit: 10}}}})
	ticket, err := engine.TryAcquire(capacity.Holder{Session: strings.Repeat("a", 64), Route: "deepseek"}, capacity.Want{Provider: "a", Model: "deepseek"})
	if err != nil || ticket == nil {
		t.Fatal("acquire", err)
	}
	// An admitted but unsent request occupies exactly one request unit, so the
	// display projection keeps its usage known instead of sending null.
	snapshot := p.routingStaticSnapshot(time.Now())
	if snapshot.Capacity == nil || len(snapshot.Capacity.Scopes) != 1 {
		t.Fatalf("pending producer capacity = %+v", snapshot.Capacity)
	}
	if scope := snapshot.Capacity.Scopes[0]; scope.Concurrency == nil || scope.Concurrency.InFlight != 1 ||
		len(scope.Rates) != 1 || scope.Rates[0].Used == nil || *scope.Rates[0].Used != 1 {
		t.Fatalf("pending producer scope = %+v", snapshot.Capacity.Scopes[0])
	}
	ticket.Dispatched()
	snapshot = p.routingStaticSnapshot(time.Now())
	if snapshot.Capacity == nil || len(snapshot.Capacity.Scopes) != 1 {
		t.Fatalf("producer capacity = %+v", snapshot.Capacity)
	}
	scope := snapshot.Capacity.Scopes[0]
	if scope.Provider != "a" || scope.Model != nil || scope.Concurrency == nil || scope.Concurrency.InFlight != 1 || scope.Rates == nil {
		t.Fatalf("producer scope = %+v", scope)
	}
	if len(scope.Rates) != 1 || scope.Rates[0].Used == nil || *scope.Rates[0].Used != 1 {
		t.Fatalf("producer rates = %+v", scope.Rates)
	}
	ticket.Finish(capacity.Finish{})
}

func TestRoutingSnapshotValidationRejectsInvalidCapacity(t *testing.T) {
	p, _, _, _ := hotProducer(t)
	s := p.routingStaticSnapshot(time.Now())
	s.Capacity = &control.Capacity{
		Scopes: []control.CapacityScope{{
			Provider:    "a",
			Concurrency: &control.CapacityConcurrency{Limit: 0},
			Rates:       []control.CapacityRate{},
		}},
		Holds:      []control.CapacityHold{},
		HoldsTotal: 0,
	}
	if !errors.Is(validateRoutingStaticSnapshotBudget(*p.loaded, p.runtime.Load(), p.configPath, s), control.ErrSnapshotStaticBudget) {
		t.Fatal("invalid capacity block passed static validation")
	}

	s = p.routingStaticSnapshot(time.Now())
	s.Capacity = &control.Capacity{
		Scopes: []control.CapacityScope{{
			Provider:    "a",
			Concurrency: &control.CapacityConcurrency{Limit: 1},
			Rates:       []control.CapacityRate{},
		}},
		Holds:      []control.CapacityHold{},
		HoldsTotal: 0,
	}
	if !errors.Is(validateRoutingStaticSnapshotBudget(*p.loaded, p.runtime.Load(), p.configPath, s), control.ErrSnapshotStaticBudget) {
		t.Fatal("capacity scope outside the published graph passed validation")
	}
}
