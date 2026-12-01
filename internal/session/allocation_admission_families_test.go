package session

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/gateway"
	"sluice/internal/routepolicy"
)

func allocationFamilyInput(providers []configured.ProviderSpec, group routepolicy.Group) configured.GraphInput {
	endpoint := systemOneTestEndpoint("build", []string{"chat-a", "chat-b", "dec-b"}, []routepolicy.Card{{Group: group.ID}}, 2)
	in := systemOneTestGraphInput(providers, []configured.EndpointSpec{endpoint}, routepolicy.Policy{Groups: []routepolicy.Group{group}})
	return in
}

// TestAllocationAdmissionFamiliesRejectFrozenTree proves the allocation
// admission compares every model-qualified frozen tree candidate, including a
// nested allocation backup, before capacity selection, health reservation or
// any durable request/attempt row.
func TestAllocationAdmissionFamiliesRejectFrozenTree(t *testing.T) {
	providers := []configured.ProviderSpec{
		systemOneProviderSpec("chat-a", "openai-compatible", "m1"),
		systemOneProviderSpec("chat-b", "openai-compatible", "m1"),
		systemOneProviderSpec("dec-b", "system-one", "m1"),
	}
	in := allocationFamilyInput(providers, routepolicy.Group{
		ID: "outer", Name: "Outer", Kind: routepolicy.KindAllocation, Mode: "sequential",
		Members: []routepolicy.Card{{Provider: "chat-a"}, {Group: "backup"}},
	})
	in.Policy.Groups = append(in.Policy.Groups, routepolicy.Group{
		ID: "backup", Name: "Backup", Kind: routepolicy.KindAllocation, Mode: "sequential",
		Members: []routepolicy.Card{{Provider: "chat-b"}, {Provider: "dec-b"}},
	})
	h := allocationHarnessFromInput(t, in)

	hash := strings.Repeat("5", 64)
	a, err := h.r.PrepareAllocationRequest(context.Background(), "build", hash, hotRequest(t, "user"), h.now)
	var ge *gateway.Error
	if !errors.As(err, &ge) || ge.Code != gateway.CodeUnsupportedFeature {
		t.Fatalf("mixed frozen tree admission = %+v, %v", a, err)
	}
	if a != nil {
		t.Fatal("mixed frozen tree returned an allocation admission")
	}
	if n := countAdmissionRows(t, h, `SELECT COUNT(*) FROM request_records`); n != 0 {
		t.Fatalf("mixed family wrote %d request rows", n)
	}
	if n := countAdmissionRows(t, h, `SELECT COUNT(*) FROM request_attempts`); n != 0 {
		t.Fatalf("mixed family wrote %d attempt rows", n)
	}
	if observations := h.r.Observations(); len(observations) != 0 {
		t.Fatalf("mixed family published live admission facts: %+v", observations)
	}
}

// TestAllocationAdmissionFamiliesIgnoreModelFilteredCandidate keeps a provider
// that cannot serve the frozen public model out of the family rejection.
func TestAllocationAdmissionFamiliesIgnoreModelFilteredCandidate(t *testing.T) {
	providers := []configured.ProviderSpec{
		systemOneProviderSpec("chat-a", "openai-compatible", "m1"),
		systemOneProviderSpec("dec-m2", "system-one", "m2"),
	}
	in := allocationFamilyInput(providers, routepolicy.Group{
		ID: "outer", Name: "Outer", Kind: routepolicy.KindAllocation, Mode: "sequential",
		Members: []routepolicy.Card{{Provider: "chat-a"}, {Provider: "dec-m2"}},
	})
	in.Endpoints[0].Upstreams = []configured.Upstream{{Provider: "chat-a", Model: "m1"}, {Provider: "dec-m2", Model: "m2"}}
	in.Endpoints[0].Providers = []string{"chat-a", "dec-m2"}
	h := allocationHarnessFromInput(t, in)

	a, err := h.r.PrepareAllocationRequest(context.Background(), "build", strings.Repeat("6", 64), hotRequest(t, "user"), h.now)
	if err != nil {
		t.Fatalf("model-filtered candidate rejected the tree: %v", err)
	}
	defer h.r.AbandonAllocationAdmission(a)
	pick, ticket := admissionPick(t, h.r, a)
	defer finishTicket(t, ticket)
	if pick.Want.Provider != "chat-a" {
		t.Fatalf("model-filtered tree picked %+v", pick)
	}
}

// TestAllocationAdmissionFamiliesIgnoreStalePrimary proves family validation
// follows the frozen allocation tree rather than the selected primary. The
// pinned decision provider is outside this allocation tree; it is not the
// actual start and must not turn the homogeneous tree into a mixed plan.
func TestAllocationAdmissionFamiliesIgnoreStalePrimary(t *testing.T) {
	providers := []configured.ProviderSpec{
		systemOneProviderSpec("chat-a", "openai-compatible", "m1"),
		systemOneProviderSpec("dec-stale", "system-one", "m1"),
	}
	in := allocationFamilyInput(providers, routepolicy.Group{
		ID: "outer", Name: "Outer", Kind: routepolicy.KindAllocation, Mode: "sequential",
		Members: []routepolicy.Card{{Provider: "chat-a"}},
	})
	in.Endpoints[0].Upstreams = []configured.Upstream{{Provider: "chat-a", Model: "m1"}, {Provider: "dec-stale", Model: "m1"}}
	in.Endpoints[0].Providers = []string{"chat-a", "dec-stale"}
	h := allocationHarnessFromInput(t, in)
	if _, err := h.r.Pin(context.Background(), "build", "dec-stale", ""); err != nil {
		t.Fatal(err)
	}

	a, err := h.r.PrepareAllocation(context.Background(), "build", strings.Repeat("7", 64), hotRequest(t, "user"), h.now)
	if err != nil {
		t.Fatalf("stale outside-allocation primary rejected the tree: %v", err)
	}
	defer h.r.AbandonAllocationAdmission(a)
	if a.startRoute.ProviderID != "dec-stale" {
		t.Fatalf("test did not freeze the stale primary: %+v", a.startRoute)
	}
}

// TestAllocationSelectedMediaValidationTyped proves the chosen target's media
// validation stays a typed 400 invalid/unsupported request and writes no
// parent request or attempt before the allocation transaction.
func TestAllocationSelectedMediaValidationTyped(t *testing.T) {
	providers := []configured.ProviderSpec{
		systemOneProviderSpec("chat-a", "openai-compatible", "m1"),
		systemOneProviderSpec("anthro-b", "anthropic-messages", "m1"),
	}
	in := allocationFamilyInput(providers, routepolicy.Group{
		ID: "outer", Name: "Outer", Kind: routepolicy.KindAllocation, Mode: "sequential",
		Members: []routepolicy.Card{{Provider: "anthro-b"}, {Provider: "chat-a"}},
	})
	in.Endpoints[0].Upstreams = []configured.Upstream{{Provider: "chat-a", Model: "m1"}, {Provider: "anthro-b", Model: "m1"}}
	in.Endpoints[0].Providers = []string{"chat-a", "anthro-b"}
	h := allocationHarnessFromInput(t, in)

	wav := []byte{'R', 'I', 'F', 'F', 0x24, 0x00, 0x00, 0x00, 'W', 'A', 'V', 'E',
		'f', 'm', 't', ' ', 0x10, 0x00, 0x00, 0x00, 's', 'y', 'n', 't', 'h'}
	audio := base64.StdEncoding.EncodeToString(wav)
	request := hotRaw(t, `{"model":"build","messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"`+audio+`","format":"wav"}}]}]}`)
	a, err := h.r.PrepareAllocationRequest(context.Background(), "build", strings.Repeat("8", 64), request, h.now)
	if err != nil {
		t.Fatalf("prepare audio admission: %v", err)
	}
	pick, ticket := admissionPick(t, h.r, a)
	defer finishTicket(t, ticket)
	if pick.Want.Provider != "anthro-b" {
		t.Fatalf("audio admission picked %+v", pick)
	}
	_, _, err = h.r.CommitAllocation(context.Background(), a, pick)
	var ge *gateway.Error
	if !errors.As(err, &ge) || ge.Code != gateway.CodeUnsupportedFeature {
		t.Fatalf("selected media validation = %v, want typed unsupported_feature", err)
	}
	h.r.AbandonAllocationAdmission(a)
	if n := countAdmissionRows(t, h, `SELECT COUNT(*) FROM request_records`); n != 0 {
		t.Fatalf("selected media rejection wrote %d request rows", n)
	}
	if n := countAdmissionRows(t, h, `SELECT COUNT(*) FROM request_attempts`); n != 0 {
		t.Fatalf("selected media rejection wrote %d attempt rows", n)
	}
}
