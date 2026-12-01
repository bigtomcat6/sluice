package lifecycle

// CoreMaintenanceCapabilities is the maintenance domain the Core control HTTP
// lifecycle projection actually implements. Manager coordination tokens belong
// to a separate owner and must never leak into this projection.
func CoreMaintenanceCapabilities() []string {
	return []string{CapabilityIdleStop, CapabilityActivate}
}

// ManagerBuildCapabilities is the manager domain this build implements. Every
// token here describes build support only; the current process still has to
// verify a manifest declaration and the journal mode before advertising it.
func ManagerBuildCapabilities() []string {
	return []string{
		CapabilityForceStop,
		CapabilityManagerOwnedCustomV1,
		CapabilityManagerHandoffClaimV1,
		CapabilityManagerOperationResultV1,
	}
}

// RuntimeCapabilities is the stable, deduplicated union of both domains in
// declaration order. It is the build-support declaration published by
// describe; it never proves that the running manager has enabled coordination.
func RuntimeCapabilities() []string {
	core := CoreMaintenanceCapabilities()
	manager := ManagerBuildCapabilities()
	out := make([]string, 0, len(core)+len(manager))
	seen := make(map[string]struct{}, len(core)+len(manager))
	for _, capability := range append(core, manager...) {
		if _, ok := seen[capability]; ok {
			continue
		}
		seen[capability] = struct{}{}
		out = append(out, capability)
	}
	return out
}
