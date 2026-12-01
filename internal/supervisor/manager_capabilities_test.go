//go:build darwin

package supervisor

import (
	"context"
	"reflect"
	"testing"

	"sluice/internal/lifecycle"
)

func managerHelloCapabilities(t *testing.T, server *Server) []string {
	t.Helper()
	reply := server.Handle(context.Background(), lifecycle.Request{
		V: 1, ID: testQueryID, Method: lifecycle.MethodHello, Payload: &lifecycle.HelloPayload{},
	})
	if reply.Error != nil {
		t.Fatalf("hello error = %+v", reply.Error)
	}
	result, ok := reply.Result.(*lifecycle.HelloResult)
	if !ok {
		t.Fatalf("hello result = %#v", reply.Result)
	}
	return result.Capabilities
}

// TestManagerCapabilitiesBeforeMigration proves hello advertises only what this
// manager implements, what the verified manifest declares, and what the current
// journal mode supports. v1 stays without the B₀ tokens even when the running
// build supports them, and a valid quiescent migration exposes them afterwards.
func TestManagerCapabilitiesBeforeMigration(t *testing.T) {
	opts := testOptions(t, nil)
	opts.Capabilities = lifecycle.RuntimeCapabilities()
	store, err := NewJournalStore(opts.Paths.ManagerStatePath)
	if err != nil {
		t.Fatal(err)
	}
	server := seededServerAuthority(t, opts, store, "", true)
	before := managerHelloCapabilities(t, server)
	if !reflect.DeepEqual(before, []string{lifecycle.CapabilityForceStop}) {
		t.Fatalf("v1 hello capabilities = %v, want the implemented legacy token only", before)
	}
	for _, capability := range lifecycle.ManagerBuildCapabilities() {
		if capability == lifecycle.CapabilityForceStop {
			continue
		}
		if hasCapability(before, capability) {
			t.Fatalf("v1 hello advertised %q before migration", capability)
		}
	}
	if server.supportsHandoffClaim() || server.supportsCustomRegistration() || server.supportsOperationResult() {
		t.Fatal("v1 manager enabled a coordination capability gate")
	}

	if decision, err := server.prepareStartup(nil); err != nil || decision.Mode != startupModeOrdinary {
		t.Fatalf("startup decision = %+v err = %v", decision, err)
	}
	journal, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if journal.Version != JournalVersionV2 {
		t.Fatalf("quiescent v1 did not migrate: version %d", journal.Version)
	}
	after := managerHelloCapabilities(t, server)
	wantAfter := []string{
		lifecycle.CapabilityForceStop,
		lifecycle.CapabilityManagerOwnedCustomV1,
		lifecycle.CapabilityManagerHandoffClaimV1,
		lifecycle.CapabilityManagerOperationResultV1,
	}
	if !reflect.DeepEqual(after, wantAfter) {
		t.Fatalf("v2 hello capabilities = %v, want %v", after, wantAfter)
	}
	if !server.supportsHandoffClaim() || !server.supportsCustomRegistration() || !server.supportsOperationResult() {
		t.Fatal("v2 manager did not enable the implemented coordination gates")
	}
}

// TestManagerCapabilitiesDoNotInferFromBuild pins the missing-declaration and
// unknown-declaration cases. Major 1, a build that implements the token, or an
// arbitrary token in Options never becomes a hello capability.
func TestManagerCapabilitiesDoNotInferFromBuild(t *testing.T) {
	t.Run("absent manifest declaration stays v1", func(t *testing.T) {
		opts := testOptions(t, nil)
		opts.Capabilities = append(lifecycle.CoreMaintenanceCapabilities(), lifecycle.CapabilityForceStop)
		store, err := NewJournalStore(opts.Paths.ManagerStatePath)
		if err != nil {
			t.Fatal(err)
		}
		server := seededServerAuthority(t, opts, store, "", true)
		if decision, err := server.prepareStartup(nil); err != nil || decision.Mode != startupModeOrdinary {
			t.Fatalf("startup decision = %+v err = %v", decision, err)
		}
		journal, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		if journal.Version != JournalVersion {
			t.Fatalf("manager migrated without declaring the B₀ tokens: version %d", journal.Version)
		}
		if got := managerHelloCapabilities(t, server); !reflect.DeepEqual(got, []string{lifecycle.CapabilityForceStop}) {
			t.Fatalf("hello capabilities = %v", got)
		}
	})

	t.Run("unknown declaration is never implemented", func(t *testing.T) {
		opts := testOptions(t, nil)
		opts.Capabilities = append(lifecycle.RuntimeCapabilities(), "manager_future_v9")
		store, err := NewJournalStore(opts.Paths.ManagerStatePath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.MigrateV2(0); err != nil {
			t.Fatal(err)
		}
		server := seededServerAuthority(t, opts, store, "", false)
		got := managerHelloCapabilities(t, server)
		if hasCapability(got, "manager_future_v9") {
			t.Fatalf("hello advertised an unimplemented declaration: %v", got)
		}
		if !hasCapability(got, lifecycle.CapabilityManagerHandoffClaimV1) {
			t.Fatalf("hello lost an implemented and declared token: %v", got)
		}
	})

	t.Run("declared claim without result keeps the gate closed", func(t *testing.T) {
		opts := testOptions(t, nil)
		opts.Capabilities = append(lifecycle.CoreMaintenanceCapabilities(),
			lifecycle.CapabilityForceStop,
			lifecycle.CapabilityManagerOwnedCustomV1,
			lifecycle.CapabilityManagerHandoffClaimV1,
		)
		store, err := NewJournalStore(opts.Paths.ManagerStatePath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.MigrateV2(0); err != nil {
			t.Fatal(err)
		}
		server := seededServerAuthority(t, opts, store, "", false)
		if server.supportsHandoffClaim() {
			t.Fatal("claim without result query opened the handoff gate")
		}
		if server.supportsOperationResult() {
			t.Fatal("unimplemented result query was enabled")
		}
	})

	t.Run("undeclared implemented token is not advertised", func(t *testing.T) {
		opts := testOptions(t, nil)
		opts.Capabilities = []string{
			lifecycle.CapabilityForceStop,
			lifecycle.CapabilityManagerOwnedCustomV1,
			lifecycle.CapabilityManagerOperationResultV1,
		}
		store, err := NewJournalStore(opts.Paths.ManagerStatePath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.MigrateV2(0); err != nil {
			t.Fatal(err)
		}
		server := seededServerAuthority(t, opts, store, "", false)
		got := managerHelloCapabilities(t, server)
		if hasCapability(got, lifecycle.CapabilityManagerHandoffClaimV1) {
			t.Fatalf("hello advertised an undeclared token: %v", got)
		}
		if !hasCapability(got, lifecycle.CapabilityManagerOwnedCustomV1) || !hasCapability(got, lifecycle.CapabilityManagerOperationResultV1) {
			t.Fatalf("hello lost declared tokens: %v", got)
		}
	})
}
