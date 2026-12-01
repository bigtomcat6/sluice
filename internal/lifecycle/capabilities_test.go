package lifecycle_test

import (
	"reflect"
	"testing"

	"sluice/internal/lifecycle"
)

// TestRuntimeCapabilityRoles pins the two disjoint producer domains and their
// stable combined release declaration. The manager coordination tokens must
// never appear in the Core maintenance projection.
func TestRuntimeCapabilityRoles(t *testing.T) {
	wantCore := []string{lifecycle.CapabilityIdleStop, lifecycle.CapabilityActivate}
	wantManager := []string{
		lifecycle.CapabilityForceStop,
		lifecycle.CapabilityManagerOwnedCustomV1,
		lifecycle.CapabilityManagerHandoffClaimV1,
		lifecycle.CapabilityManagerOperationResultV1,
	}

	if got := lifecycle.CoreMaintenanceCapabilities(); !reflect.DeepEqual(got, wantCore) {
		t.Fatalf("Core maintenance capabilities = %v, want %v", got, wantCore)
	}
	if got := lifecycle.ManagerBuildCapabilities(); !reflect.DeepEqual(got, wantManager) {
		t.Fatalf("manager build capabilities = %v, want %v", got, wantManager)
	}

	wantRuntime := append(append([]string(nil), wantCore...), wantManager...)
	if got := lifecycle.RuntimeCapabilities(); !reflect.DeepEqual(got, wantRuntime) {
		t.Fatalf("runtime capabilities = %v, want %v", got, wantRuntime)
	}

	// The combined release declaration is deduplicated and stable across calls,
	// and callers get their own slice.
	first := lifecycle.RuntimeCapabilities()
	seen := make(map[string]bool, len(first))
	for _, capability := range first {
		if seen[capability] {
			t.Fatalf("runtime capabilities contain %q twice: %v", capability, first)
		}
		seen[capability] = true
	}
	first[0] = "mutated"
	if got := lifecycle.RuntimeCapabilities(); got[0] != lifecycle.CapabilityIdleStop {
		t.Fatalf("runtime capabilities share caller-owned storage: %v", got)
	}

	for _, capability := range wantManager {
		for _, coreCapability := range wantCore {
			if capability == coreCapability {
				t.Fatalf("manager capability %q leaked into the Core domain", capability)
			}
		}
	}
}
