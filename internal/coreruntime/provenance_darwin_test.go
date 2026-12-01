//go:build darwin

package coreruntime

import (
	"context"
	"os"
	"strings"
	"testing"
)

func TestDarwinRequirementBindsAppleTrust(t *testing.T) {
	requirement, err := darwinDesignatedRequirement(OfficialBundleID, OfficialTeamID)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`identifier "local.sluice.gui"`,
		`anchor apple generic`,
		`certificate 1[field.1.2.840.113635.100.6.2.6] exists`,
		`certificate leaf[field.1.2.840.113635.100.6.1.13] exists`,
		`certificate leaf[subject.OU] = "XD63JV858G"`,
	} {
		if !strings.Contains(requirement, want) {
			t.Fatalf("designated requirement missing %q: %s", want, requirement)
		}
	}
}

func TestDarwinVerifierPassesFixedRequirementToCodesign(t *testing.T) {
	oldRunner := runTrustCommand
	defer func() { runTrustCommand = oldRunner }()
	var sawVerify, sawStrict, sawDeep, sawRequirement bool
	var requirement string
	runTrustCommand = func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name != "/usr/bin/codesign" {
			t.Fatalf("unexpected tool %q", name)
		}
		for i, arg := range args {
			switch arg {
			case "--verify":
				sawVerify = true
			case "--strict":
				sawStrict = true
			case "--deep":
				sawDeep = true
			case "-R":
				if i+1 >= len(args) {
					t.Fatal("missing requirement argument")
				}
				raw, err := os.ReadFile(args[i+1])
				if err != nil {
					t.Fatal(err)
				}
				requirement = string(raw)
				sawRequirement = true
			}
		}
		return nil, nil
	}
	identity, err := defaultAppVerifier(context.Background(), t.TempDir(), OfficialBundleID, OfficialTeamID)
	if err != nil {
		t.Fatal(err)
	}
	if !sawVerify || !sawStrict || !sawDeep || !sawRequirement {
		t.Fatalf("codesign verification did not use fixed requirement: verify=%v strict=%v deep=%v req=%v",
			sawVerify, sawStrict, sawDeep, sawRequirement)
	}
	want, err := darwinDesignatedRequirement(OfficialBundleID, OfficialTeamID)
	if err != nil {
		t.Fatal(err)
	}
	if requirement != want {
		t.Fatalf("requirement file %q, want %q", requirement, want)
	}
	if identity.Identifier != OfficialBundleID || identity.TeamID != OfficialTeamID {
		t.Fatalf("identity %+v", identity)
	}
}

func TestDarwinRequirementRejectsUnsafeIdentityText(t *testing.T) {
	for _, tc := range []struct{ bundleID, teamID string }{
		{`local.sluice.gui" or anchor apple`, OfficialTeamID},
		{OfficialBundleID, `XD63JV858G" or anchor apple`},
		{OfficialBundleID, "short"},
	} {
		if _, err := darwinDesignatedRequirement(tc.bundleID, tc.teamID); err == nil {
			t.Fatalf("accepted unsafe requirement identity %+v", tc)
		}
	}
}
