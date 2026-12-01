//go:build !lifecyclefixture || !darwin

package fixturecoord

import (
	"context"
	"testing"
)

func TestOrdinaryFixtureFunctionsIgnoreEnvironmentAndDoNoAdmission(t *testing.T) {
	t.Setenv("ROUTER_FIXTURE_LAUNCH_ID", "malformed")
	t.Setenv("HOME", "/never-open-fixture-home")
	if Admit(Admission{Root: "/never-open-fixture-root"}) != nil || Fence() != nil {
		t.Fatal("normal fixture work")
	}
	attempt, err := Prearm(context.Background(), Plan{})
	if attempt != nil || err != nil {
		t.Fatal("normal prearm")
	}
	if Checkpoint(context.Background(), CheckpointFact{Name: "invalid"}) != nil {
		t.Fatal("normal checkpoint")
	}
}
