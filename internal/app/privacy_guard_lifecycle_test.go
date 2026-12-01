package app

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/lifecycle"
	"sluice/internal/privacy"
)

// A Guard installation is a lifecycle mutation: it must hold one lease from
// admission until its asynchronous terminal state, so an idle stop cannot
// overtake a download that has not finished. The download is held in a custom
// transport, so the operation is real and offline; cancellation joins it.
func TestPrivacyGuardInstallHoldsLifecycleMutation(t *testing.T) {
	containerPath := t.TempDir()
	if err := os.Chmod(containerPath, 0700); err != nil {
		t.Fatal("private fixture")
	}
	container, err := os.OpenRoot(containerPath)
	if err != nil {
		t.Fatal("container fixture")
	}
	defer container.Close()
	state := filepath.Join(containerPath, "state")
	if err := os.Mkdir(state, 0700); err != nil {
		t.Fatal("state fixture")
	}

	clock := newAdmissionClock()
	var gateRef atomic.Pointer[lifecycle.Gate]
	gate := newAdmissionGate(clock, nil)
	gateRef.Store(gate)
	acquireMutation := mutationAcquirer(&gateRef)

	requestStarted := make(chan struct{}, 1)
	blocking := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		select {
		case requestStarted <- struct{}{}:
		default:
		}
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	deps := defaultPrivacyAssemblyDeps(acquireMutation)
	deps.guard.Install.Client = &http.Client{Transport: blocking}

	runtime, err := assemblePrivacyRuntimeWithDeps(context.Background(), state, container, deps)
	if err != nil {
		t.Fatalf("assemble: %v", err)
	}
	t.Cleanup(func() { _ = runtime.Close(context.Background()) })

	if !runtime.guard.Status().Supported {
		t.Skip("AstrLink Guard is not supported on this host")
	}
	if _, err := runtime.service.StartDownload(privacy.ModelCommand{ModelID: privacy.ModelAstrLinkGuard}); err != nil {
		t.Fatalf("start Guard download: %v", err)
	}
	select {
	case <-requestStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("Guard download did not reach its transport")
	}
	if view := gate.Snapshot(); view.ActiveMutations != 1 {
		t.Fatalf("active Guard installation holds %d mutation leases; want 1", view.ActiveMutations)
	}
	clock.Advance(31 * time.Second)
	if _, err := gate.TryStopIfIdle(admissionStopRequest()); !errors.Is(err, lifecycle.ErrNotIdle) {
		t.Fatalf("idle stop overtook an active Guard installation: %v", err)
	}

	if _, err := runtime.service.CancelDownload(privacy.ModelCommand{ModelID: privacy.ModelAstrLinkGuard}); err != nil {
		t.Fatalf("cancel Guard download: %v", err)
	}
	waitAdmission(t, "Guard installation terminal state", func() bool {
		return gate.Snapshot().ActiveMutations == 0 && !runtime.guard.Status().Downloading
	})
	// The terminal release restarts the idle clock, exactly like any mutation.
	clock.Advance(31 * time.Second)
	if _, err := gate.TryStopIfIdle(admissionStopRequest()); err != nil {
		t.Fatalf("stopped Guard installation still blocks idle stop: %v", err)
	}
}
