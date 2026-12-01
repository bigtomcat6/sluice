package lifecycle_test

import (
	"testing"
	"time"

	"sluice/internal/lifecycle"
)

func TestDataIdleTracksOnlyDataLeases(t *testing.T) {
	clock := newTestClock()
	g := newRunningGate(clock)

	// Mutations do not start or end a data-idle streak.
	mutation, err := g.Enter(lifecycle.Mutation)
	if err != nil {
		t.Fatal(err)
	}
	if since, _, active := g.DataIdle(); active != 0 || !since.Equal(clock.Now()) {
		t.Fatalf("mutation changed data idle: since=%v active=%d", since, active)
	}
	clock.Advance(31 * time.Second)
	mutation.End()
	clock.Advance(31 * time.Second)

	data, err := g.Enter(lifecycle.Data)
	if err != nil {
		t.Fatal(err)
	}
	if since, _, active := g.DataIdle(); active != 1 || !since.IsZero() {
		t.Fatalf("data admission did not begin a streak: since=%v active=%d", since, active)
	}
	clock.Advance(5 * time.Second)
	second, err := g.Enter(lifecycle.Data)
	if err != nil {
		t.Fatal(err)
	}
	data.End()
	if since, _, active := g.DataIdle(); active != 1 || !since.IsZero() {
		t.Fatalf("partial exit claimed data idle: since=%v active=%d", since, active)
	}
	exited := clock.Now()
	second.End()
	second.End() // idempotent End must not replace the anchor
	if since, _, active := g.DataIdle(); active != 0 || !since.Equal(exited) {
		t.Fatalf("last data exit not recorded: since=%v want=%v active=%d", since, exited, active)
	}
	clock.Advance(2 * time.Minute)
	if since, _, active := g.DataIdle(); active != 0 || !since.Equal(exited) {
		t.Fatalf("idle anchor advanced without data work: since=%v active=%d", since, active)
	}

	// A brief data request ends the streak and requires a fresh zero crossing.
	_, epochBefore, _ := g.DataIdle()
	third, err := g.Enter(lifecycle.Data)
	if err != nil {
		t.Fatal(err)
	}
	if _, epoch, _ := g.DataIdle(); epoch <= epochBefore {
		t.Fatalf("data admission did not begin a new epoch: before=%d after=%d", epochBefore, epoch)
	}
	if since, _, _ := g.DataIdle(); !since.IsZero() {
		t.Fatal("a new data epoch kept the old idle anchor")
	}
	clock.Advance(time.Second)
	third.End()
	restarted := clock.Now()
	if since, _, active := g.DataIdle(); active != 0 || !since.Equal(restarted) {
		t.Fatalf("new streak anchor = %v, want %v", since, restarted)
	}
}

func TestDataIdleDoesNotChangeAdmissionOrStopDecision(t *testing.T) {
	clock := newTestClock()
	g := newRunningGate(clock)
	lease, err := g.Enter(lifecycle.Data)
	if err != nil {
		t.Fatal(err)
	}
	clock.Advance(31 * time.Second)
	if _, err := g.TryStopIfIdle(stopRequest('a')); err == nil {
		t.Fatal("an active data request was treated as idle")
	}
	_, _, _ = g.DataIdle()
	lease.End()
	clock.Advance(30 * time.Second)
	if g.Ready() != true {
		t.Fatal("data idle observation changed readiness")
	}
	if _, err := g.TryStopIfIdle(stopRequest('a')); err != nil {
		t.Fatalf("data idle observation changed the stop decision: %v", err)
	}
	if g.Phase() != lifecycle.PhaseDraining {
		t.Fatalf("stop was not committed: %q", g.Phase())
	}
}
