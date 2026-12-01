package app

import (
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"sluice/internal/catalog"
	"sluice/internal/configured"
	"sluice/internal/control"
)

func TestSnapshotConstructorStaticBudgetGate(t *testing.T) {
	p0, d, st, q := hotProducer(t)
	runtime := p0.runtime
	checks := 0
	negative := func(s control.Snapshot) error {
		checks++
		s.Providers[0].Name = strings.Repeat("<", 512*1024)
		return validateRoutingStaticSnapshotBudget(hotConfig(t), runtime.Load(), producerConfigPath, s)
	}
	p, err := newRoutingSnapshotProducerWithBudget(hotConfig(t), producerConfigPath, st, d, q, runtime, negative)
	if p != nil || !errors.Is(err, control.ErrSnapshotStaticBudget) || checks != 1 {
		t.Fatal("constructor ignored budget", err)
	}
	p, err = newRoutingSnapshotProducerWithBudget(hotConfig(t), producerConfigPath, st, d, q, runtime, nil)
	if err != nil || p == nil {
		t.Fatal("default guard", err)
	}
	p.Stop()
}
func TestSnapshotConstructorRejectsControlConfigPath(t *testing.T) {
	d, st, q, _, runtime := hotHarnessRT(t, seams{})
	if p, err := newRoutingSnapshotProducer(hotConfig(t), "synthetic\nPRIVATE", st, d, q, runtime); p != nil || err == nil {
		t.Fatal("unsafe path accepted")
	}
}

// The graph's positive int64 contract is wider than the serving DTO contract:
// limits above the JS safe integer are accepted by the graph but rejected by the
// static snapshot budget before listen.
func TestHotStaticDTOModelLimitRepresentability(t *testing.T) {
	for _, limit := range []int64{jsMaxSafeInteger, jsMaxSafeInteger + 1, math.MaxInt64} {
		for _, field := range []string{"context", "output"} {
			t.Run(fmt.Sprintf("%s/%d", field, limit), func(t *testing.T) {
				cfg := hotConfig(t)
				templates := hotCatalog()
				templates[0].Limit = configured.Limit{Context: limit, Output: limit}
				// The dispatcher's Router and the snapshot producer must share the
				// one modified-limit Runtime. Build the dispatcher with that
				// Runtime before the store is closed for the history-free budget
				// gate; no second runtime authority is constructed here.
				d, st, q, _, runtime := hotHarnessCatalogRT(t, seams{}, templates)
				if reflect.ValueOf(d.router).Elem().FieldByName("runtime").Pointer() != reflect.ValueOf(runtime).Pointer() {
					t.Fatal("dispatcher built a second runtime authority")
				}
				// No history read is needed, even when durable reads are unavailable.
				st.Close()
				p, err := newRoutingSnapshotProducer(cfg, producerConfigPath, st, d, q, runtime)
				if p != nil && (p.runtime != runtime || p.dispatcher != d) {
					t.Fatal("snapshot producer did not reuse the single dispatcher runtime authority")
				}
				if limit > jsMaxSafeInteger {
					if p != nil || !errors.Is(err, control.ErrSnapshotStaticBudget) {
						t.Fatal("unrepresentable static DTO admitted", err)
					}
					return
				}
				if err != nil {
					t.Fatal("JS safe boundary rejected", err)
				}
				s := p.routingStaticSnapshot(time.Now())
				if field == "context" && s.Providers[0].Models[0].ContextLimit != limit || field == "output" && s.Providers[0].Models[0].OutputLimit != limit {
					t.Fatal("limit rounded")
				}
			})
		}
	}
}

func TestHotStaticDTOContractBeforeWorstWidthReserve(t *testing.T) {
	p, _, _, _ := hotProducer(t)
	for name, mutate := range map[string]func(*control.Snapshot){
		"UTC":           func(s *control.Snapshot) { s.GeneratedAt = "2026-10-07T08:00:00+01:00" },
		"selection UTC": func(s *control.Snapshot) { s.Selections[0].SelectedAt = "not-a-time" },
		"invalid model": func(s *control.Snapshot) { s.Providers[0].Models[0].OutputLimit = 0 },
		"invalid API":   func(s *control.Snapshot) { s.Providers[0].API = "wrong" },
		"nil array":     func(s *control.Snapshot) { s.Endpoints[0].Upstreams = nil },
	} {
		t.Run(name, func(t *testing.T) {
			s := p.routingStaticSnapshot(time.Now())
			mutate(&s)
			if !errors.Is(validateRoutingStaticSnapshotBudget(*p.loaded, p.runtime.Load(), p.configPath, s), control.ErrSnapshotStaticBudget) {
				t.Fatal("invalid actual DTO silently fits")
			}
		})
	}
}
func TestStaticSnapshotBudgetClasses(t *testing.T) {
	p, _, _, _ := hotProducer(t)
	for _, mutate := range []func(*control.Snapshot){func(s *control.Snapshot) { s.Providers[0].Name = strings.Repeat("<", 512*1024) }, func(s *control.Snapshot) { s.Endpoints[0].ID = strings.Repeat("<", 512*1024) }, func(s *control.Snapshot) { s.Settings.ConfigPath = strings.Repeat("<", 512*1024) }, func(s *control.Snapshot) { s.CoreBuild.Version = strings.Repeat("<", 512*1024) }} {
		s := p.routingStaticSnapshot(time.Now())
		mutate(&s)
		if !errors.Is(validateRoutingStaticSnapshotBudget(*p.loaded, p.runtime.Load(), p.configPath, s), control.ErrSnapshotStaticBudget) {
			t.Fatal("static overflow accepted")
		}
	}
}
func TestHotStaticBudgetReservesAllUpstreamsAndFutureFinishing(t *testing.T) {
	p, _, _, _ := hotProducer(t)
	s := p.routingStaticSnapshot(time.Now())
	for i := 0; i < 3000; i++ {
		s.Endpoints[0].Upstreams = append(s.Endpoints[0].Upstreams, control.UpstreamConfig{Provider: strings.Repeat("p", 60) + fmt.Sprintf("%04d", i), Model: catalog.PublicModel})
	}
	if !errors.Is(validateRoutingStaticSnapshotBudget(*p.loaded, p.runtime.Load(), p.configPath, s), control.ErrSnapshotStaticBudget) {
		t.Fatal("all-upstream finishing reserve missing")
	}
	if len(p.runtime.Load().Graph().Endpoints()[0].Upstreams) != 2 {
		t.Fatal("budget mutated graph")
	}
}
