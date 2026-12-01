package app

import (
	"fmt"

	"sluice/internal/providercapability"
)

// runProviderCapabilities prints the embedded source capability inventory. It
// reads no configuration, state, credential, database, control endpoint or
// network resource; arguments are validated before the catalog is loaded.
func (e cliEnv) runProviderCapabilities(args []string) int {
	asJSON := false
	switch {
	case len(args) == 0:
	case len(args) == 1 && args[0] == "--json":
		asJSON = true
	default:
		fmt.Fprintln(e.stderr, "usage: sluice provider capabilities [--json]")
		return ExitInput
	}

	inventory, err := providercapability.Load()
	if err != nil {
		return e.fail(ExitUnavailable, "capability inventory unavailable")
	}
	if asJSON {
		return e.printRoutingList(inventory)
	}
	fmt.Fprintln(e.stdout, "Source capability inventory; not a list of runnable providers.")
	for _, entry := range inventory.Entries {
		runtimePreset := entry.RuntimePreset
		if runtimePreset == "" {
			runtimePreset = "-"
		}
		fmt.Fprintf(e.stdout, "source: magpie:%s group=%s runtime_preset=%s assessment=unverified\n", entry.ID, entry.Group, runtimePreset)
	}
	return ExitSuccess
}
