package app

import (
	"encoding/json"
	"fmt"

	"sluice/internal/catalog"
)

type routingCLILimit struct {
	Context int64 `json:"context"`
	Output  int64 `json:"output"`
}
type routingCLIModel struct {
	ID    string          `json:"id"`
	Limit routingCLILimit `json:"limit"`
}
type routingCLIProvider struct {
	ID               string            `json:"id"`
	Name             string            `json:"name"`
	API              string            `json:"api"`
	CredentialSource string            `json:"credential_source"`
	Models           []routingCLIModel `json:"models"`
	Verified         bool              `json:"verified"`
}

// Preset inspection needs no config, Core, store or credential observations.
func (e cliEnv) runRoutingList(noun string, args []string) int {
	if noun != "provider" {
		return e.fail(ExitInput, "usage: sluice provider list [--json]")
	}
	if len(args) > 0 && args[0] == "capabilities" {
		return e.runProviderCapabilities(args[1:])
	}
	asJSON := false
	if len(args) == 2 && args[1] == "--json" {
		asJSON = true
	} else if len(args) != 1 {
		return e.fail(ExitInput, "usage: sluice "+noun+" list [--json]")
	}
	if args[0] != "list" {
		return e.fail(ExitInput, "usage: sluice "+noun+" list [--json]")
	}
	if noun == "provider" {
		rows := []routingCLIProvider{}
		for _, p := range catalog.Builtins() {
			r := routingCLIProvider{ID: p.ID, Name: p.Name, API: "openai-compatible", Verified: p.Verified, Models: []routingCLIModel{{ID: catalog.PublicModel, Limit: routingCLILimit{Context: p.Limit.Context, Output: p.Limit.Output}}}}
			rows = append(rows, r)
		}
		if asJSON {
			return e.printRoutingList(map[string]any{"providers": rows})
		}
		for _, p := range rows {
			verification := "verified"
			if !p.Verified {
				verification = "unverified"
			}
			fmt.Fprintf(e.stdout, "provider: %s name=%s api=%s %s\n", p.ID, sanitizeDisplay(p.Name), p.API, verification)
			for _, m := range p.Models {
				fmt.Fprintf(e.stdout, "  model: %s context=%d output=%d\n", m.ID, m.Limit.Context, m.Limit.Output)
			}
		}
	} else {
		return ExitInput
	}
	return ExitSuccess
}

func (e cliEnv) printRoutingList(v any) int {
	blob, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return e.fail(ExitUnavailable, "configuration list could not be encoded")
	}
	fmt.Fprintln(e.stdout, string(blob))
	return ExitSuccess
}
