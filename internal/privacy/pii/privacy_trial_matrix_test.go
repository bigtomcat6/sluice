package pii

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/privacy"
)

func TestPrivacyTrialSamplesDuringLoadAndUnknown(t *testing.T) {
	f := newBackendFixture(t, "matrixloading")
	ctx, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	var reads atomic.Int32
	observed := make(chan bool, 1)
	rss := &trialRSS{}
	rss.read = func(context.Context, int) (trialRSSValue, error) {
		n := reads.Add(1)
		if n == 2 {
			rss.mu.Lock()
			p := rss.processes[0]
			rss.mu.Unlock()
			p.mu.Lock()
			ready := p.ready
			p.mu.Unlock()
			observed <- ready
		}
		if n > 2 {
			return trialRSSValue{}, errors.New("synthetic_sampling_failure")
		}
		return trialRSSValue{identity: [32]byte{1}, kib: 256}, nil
	}
	f.factory.inner = func(c context.Context, a *VerifiedArtifacts, cpu bool, d ProcessDeps) (*Helper, error) {
		d.Start = func(cmd *exec.Cmd) error { return rss.start(ctx, cmd) }
		return rss.factory(c, a, cpu, d)
	}
	b := f.open(t, false)
	defer rss.finish(&trialMeasurement{})
	defer f.close(t)
	done := make(chan error, 1)
	go func() {
		_, e := b.Find(ctx, []string{"Alice"}, privacy.RequestPriority, b.ArtifactIdentity())
		done <- e
	}()
	select {
	case ready := <-observed:
		if ready {
			t.Fatal("case=sampling-started-after-ready")
		}
	case <-ctx.Done():
		t.Fatal("case=load-sampling-missing")
	}
	f.releaseGate(t)
	if <-done != nil {
		t.Fatal("case=load-sampling-find")
	}
	f.close(t)
	report := trialMeasurement{}
	rss.finish(&report)
	if report.RSSCode != "sampling_unknown" || report.PeakRSSKiB != nil || report.LoadPeakRSSKiB != nil {
		t.Fatal("case=sampling-failure-hidden")
	}
}

// This invokes the SAME orchestration as the dormant artifact entry, using a
// real installer-issued synthetic credential, never a production bypass.
func TestPrivacyTrialFullFakeMatrix(t *testing.T) {
	for _, mode := range []string{"matrix", "matrixpersonmiss", "matrixbroadperson", "matrixconcurrentmiss"} {
		t.Run(mode, func(t *testing.T) {
			f := newBackendFixture(t, mode)
			f.keys.set([]byte("synthetic-matrix-cache-key"))
			var counters []*trialFrames
			var mu sync.Mutex
			rss := &trialRSS{read: func(_ context.Context, pid int) (trialRSSValue, error) {
				if pid <= 0 {
					return trialRSSValue{}, errors.New("fake_pid_invalid")
				}
				return trialRSSValue{identity: [32]byte{1}, kib: 128}, nil
			}}
			f.factory.inner = func(ctx context.Context, a *VerifiedArtifacts, cpu bool, d ProcessDeps) (*Helper, error) {
				d.Start = func(cmd *exec.Cmd) error { return rss.start(context.Background(), cmd) }
				h, e := rss.factory(ctx, a, cpu, d)
				if e == nil {
					w := newTrialFrames(h.stdin)
					h.stdin = w
					mu.Lock()
					counters = append(counters, w)
					mu.Unlock()
				}
				return h, e
			}
			b := f.open(t, true)
			defer f.close(t)
			defer rss.finish(&trialMeasurement{})
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			report := trialMeasurement{}
			counts := func() (uint64, uint64, bool) { mu.Lock(); defer mu.Unlock(); return trialFrameTotals(counters) }
			err := trialMatrix(ctx, t.TempDir(), b, &report, counts, rss.read, rss.stopHelper)
			if mode == "matrixconcurrentmiss" {
				if err == nil || err.Error() != "trial_concurrent" || report.ConcurrentCompleted >= 8 || report.ConcurrentFinished != 8 {
					t.Fatal("case=concurrent-failure-not-drained")
				}
				return
			}
			if err != nil {
				t.Fatal("case=fake-matrix-failed code=" + err.Error())
			}
			raw, _ := json.Marshal(report)
			var measured map[string]any
			_ = json.Unmarshal(raw, &measured)
			history, ok := measured["history_diagnostics"].(map[string]any)
			if !ok || history["units"] != float64(8) || history["detected_units"] != float64(8) || history["accepted_unmasked_units"] != float64(0) {
				t.Fatal("case=history-per-unit-evidence-missing")
			}
			if history["unmasked_units"] != float64(0) || history["accepted_units"] != float64(8) || history["exact_person_units"] != float64(8) {
				t.Fatal("case=accepted-history-person-not-masked")
			}

			if measured["model_only_engine_mask"] != true {
				t.Fatal("case=model-only-engine-proof-missing")
			}
			recognitions, ok := measured["model_person_recognition"].(map[string]any)
			if !ok {
				t.Fatal("case=model-recognition-evidence-missing")
			}
			warm, ok := recognitions["process_warm_cache_miss"].(map[string]any)
			if !ok {
				t.Fatal("case=model-recognition-phase-missing")
			}
			if mode == "matrixpersonmiss" {
				cold, ok := recognitions["process_cold"].(map[string]any)
				if !ok || cold["detected"] != float64(9) || cold["missed"] != float64(11) || warm["detected"] != float64(9) || warm["missed"] != float64(11) {
					t.Fatal("case=model-performance-misses-hidden")
				}
			} else if warm["detected"] != float64(20) || warm["missed"] != float64(0) {
				t.Fatal("case=model-recognition-counts-wrong")
			}
			for _, name := range []string{"disabled_local", "rules_model_process_cold_local"} {
				phase, ok := measured[name].(map[string]any)
				if !ok || len(phase["masking_ns"].([]any)) != 20 {
					t.Fatal("case=missing-disabled-or-process-cold-distribution")
				}
			}
			if measured["process_cold_loads"] != float64(20) || measured["disabled_no_submission"] != true {
				t.Fatal("case=unproven-cold-load-or-disabled-submissions")
			}
			host, ok := measured["trial_host_rss"].(map[string]any)
			if !ok || host["code"] != "sampled_workload_and_joins" || host["baseline_kib"].(float64) <= 0 || host["final_kib"].(float64) <= 0 || host["samples"].(float64) < 2 {
				t.Fatal("case=host-rss-not-separately-measured")
			}
			if report.AccuracyPassed != 4 || len(report.Rules.MaskingNS) != 20 || len(report.CombinedCold.MaskingNS) != 20 || len(report.CombinedWarm.MaskingNS) != 20 || report.ConcurrentCompleted != 8 || !report.CacheNoSubmission || !report.CancelAcknowledged || !report.Unloaded {
				t.Fatal("case=fake-matrix-incomplete")
			}
			rss.finish(&report)
			sampled, _ := json.Marshal(report)
			var sampling map[string]any
			_ = json.Unmarshal(sampled, &sampling)
			if sampling["helper_sampling_scope"] != "load_runtime_until_planned_unload" {
				t.Fatal("case=helper-sampling-not-joined-before-planned-unload")
			}
			if !report.Rules8MiB || report.HistoryMessages != 8 || report.HistoryTextsSubmitted != 3 || !report.HistoryCacheNoSubmission {
				t.Fatal("case=fake-large-or-history-incomplete")
			}
			if report.LoadPeakRSSKiB == nil || report.LoadRSSSamples == 0 || report.PeakRSSKiB == nil {
				t.Fatal("case=fake-matrix-load-rss-missing")
			}
			for _, call := range f.factory.snapshot() {
				if call.helper != nil {
					select {
					case <-call.helper.waitDone:
					default:
						t.Fatal("case=fake-matrix-wait-not-joined")
					}
					select {
					case <-call.helper.stderrDone:
					default:
						t.Fatal("case=fake-matrix-stderr-not-joined")
					}
				}
			}
			select {
			case <-b.workerDone:
			default:
				t.Fatal("case=fake-matrix-worker-not-joined")
			}
			select {
			case <-b.cache.done:
			default:
				t.Fatal("case=fake-matrix-cache-not-joined")
			}
		})
	}
}

func TestPrivacyTrialNegativeIPC(t *testing.T) {
	for _, mode := range []string{"matrixbadframe", "matrixwrongspan", "matrixunknownlabel"} {
		t.Run(mode, func(t *testing.T) {
			f := newBackendFixture(t, mode)
			b := f.open(t, false)
			defer f.close(t)
			ctx, stop := context.WithTimeout(context.Background(), 10*time.Second)
			defer stop()
			result, err := b.Find(ctx, []string{"联系人：Alice"}, privacy.RequestPriority, b.ArtifactIdentity())
			var wire *privacy.Error
			if !errors.As(err, &wire) || wire == nil || wire.Code != privacy.CodeConfigurationUnavailable || len(result.Matches) != 0 {
				t.Fatal("case=invalid-ipc-accepted")
			}
			f.close(t)
			for _, call := range f.factory.snapshot() {
				if call.helper != nil {
					select {
					case <-call.helper.waitDone:
					default:
						t.Fatal("case=negative-wait-not-joined")
					}
					select {
					case <-call.helper.stderrDone:
					default:
						t.Fatal("case=negative-stderr-not-joined")
					}
				}
			}
			select {
			case <-b.workerDone:
			default:
				t.Fatal("case=negative-worker-not-joined")
			}
			select {
			case <-b.cache.done:
			default:
				t.Fatal("case=negative-cache-not-joined")
			}
		})
	}
}

func TestPrivacyTrialHostRSSRejectsChangedBirthIdentity(t *testing.T) {
	var n atomic.Int32
	host := startTrialHostRSS(context.Background(), func(context.Context, int) (trialRSSValue, error) {
		v := byte(n.Add(1))
		return trialRSSValue{identity: [32]byte{v}, kib: 128}, nil
	})
	report := host.finish(context.Background())
	if report.Code != "sampling_unknown" || report.Peak != 0 || report.Final != 0 {
		t.Fatal("case=host-identity-change-promoted")
	}
}
func TestPrivacyTrialSafeFailureCode(t *testing.T) {
	for _, e := range []error{errors.New("SYNTHETIC_PRIVATE_SENTINEL"), &privacy.Error{Code: "SYNTHETIC_PRIVATE_SENTINEL"}} {
		if trialSafeError(e) != "trial_error_unclassified" {
			t.Fatal("case=unsafe-trial-error-code")
		}
	}
	if trialSafeError(&privacy.Error{Code: privacy.CodeTimeout}) != privacy.CodeTimeout {
		t.Fatal("case=trial-fixed-code-missing")
	}
}

func TestPrivacyTrialRSSZeroFailurePersists(t *testing.T) {
	for _, ready := range []bool{false, true} {
		p := &trialRSSProcess{stop: make(chan struct{}), done: make(chan struct{})}
		if ready {
			p.record(trialRSSValue{kib: 128}, nil, false)
		}
		p.record(trialRSSValue{}, nil, ready)
		p.record(trialRSSValue{kib: 256}, nil, true)
		p.plannedStop = true
		close(p.done)
		report := trialMeasurement{}
		(&trialRSS{processes: []*trialRSSProcess{p}}).finish(&report)
		raw, _ := json.Marshal(report)
		var value map[string]any
		_ = json.Unmarshal(raw, &value)
		failures, ok := value["rss_failures"].([]any)
		if report.RSSCode != "sampling_unknown" || !ok || len(failures) != 1 {
			t.Fatal("case=zero-sample-failure-hidden")
		}
		failure := failures[0].(map[string]any)
		want := "initial"
		if ready {
			want = "runtime"
		}
		if failure["phase"] != want || failure["code"] != "rss_zero" {
			t.Fatal("case=zero-sample-phase-missing")
		}
	}
}

func TestPrivacyTrialSamplerJoinedBeforePlannedTermination(t *testing.T) {
	executable := filepath.Join(t.TempDir(), "sampler-helper.exe")
	if os.WriteFile(executable, fakeHelperBinary(t, "loadhang"), 0o700) != nil {
		t.Fatal("case=planned-stop-helper-fixture")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cmd := exec.Command(executable)
	var calls atomic.Int32
	var terminated atomic.Bool
	reading, release := make(chan struct{}), make(chan struct{})
	rss := &trialRSS{read: func(c context.Context, _ int) (trialRSSValue, error) {
		n := calls.Add(1)
		if n == 2 {
			close(reading)
			select {
			case <-release:
			case <-c.Done():
				return trialRSSValue{}, errors.New("rss_unavailable")
			}
		}
		if terminated.Load() {
			return trialRSSValue{identity: [32]byte{1}}, nil
		}
		return trialRSSValue{identity: [32]byte{1}, kib: 128}, nil
	}}
	if rss.start(ctx, cmd) != nil {
		t.Fatal("case=planned-stop-start")
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	p := rss.processes[0]
	h := &Helper{cmd: cmd, waitDone: make(chan struct{})}
	p.mu.Lock()
	p.helper = h
	p.wait = h.waitDone
	p.ready = true
	p.mu.Unlock()
	select {
	case <-reading:
	case <-ctx.Done():
		t.Fatal("case=planned-stop-read-not-started")
	}
	stopped := make(chan error, 1)
	go func() { stopped <- rss.stopHelper(h) }()
	select {
	case <-p.stop:
	case <-ctx.Done():
		t.Fatal("case=planned-stop-not-signaled")
	}
	select {
	case <-stopped:
		t.Fatal("case=planned-stop-did-not-join-read")
	default:
	}
	close(release)
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatal("case=planned-stop-failed")
		}
	case <-ctx.Done():
		t.Fatal("case=planned-stop-not-joined")
	}
	terminated.Store(true)
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	close(h.waitDone)
	report := trialMeasurement{}
	rss.finish(&report)
	if calls.Load() != 2 || report.RSSCode != "sampled_load_and_runtime" || len(report.RSSFailureCodes) != 0 || report.HelperSamplingScope != "load_runtime_until_planned_unload" {
		t.Fatal("case=read-after-planned-termination")
	}
}

func TestPrivacyTrialFreshCoreInstalledAfterEnableVerification(t *testing.T) {
	f := newBackendFixture(t, "matrix")
	f.reinstall(t) // Fresh Core installer has no inherited verification fact.
	b := f.open(t, false)
	defer f.close(t)
	root, e := filepath.EvalSymlinks(t.TempDir())
	if e != nil || os.Chmod(root, 0o700) != nil {
		t.Fatal("fixture_policy_root")
	}
	anchor, e := os.OpenRoot(root)
	if e != nil {
		t.Fatal("fixture_policy_pin")
	}
	defer anchor.Close()
	repo, e := privacy.OpenRepository(filepath.Join(root, "policy"), privacy.RepositoryOptions{DurableAncestor: anchor})
	if e != nil {
		t.Fatal("fixture_policy")
	}
	defer repo.Close()
	ctx, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	service, e := privacy.NewService(ctx, repo, privacy.ServiceDeps{Model: b})
	if e != nil {
		t.Fatal("fixture_service")
	}
	defer service.Close(context.Background())
	before := service.Inspect()
	// This opt-in fixture constructs only the Q8 Privacy Filter backend. The
	// first-run policy selects AstrLink Guard, so inspect and enable Q8
	// explicitly rather than relying on the default selector.
	status := before.Models[privacy.ModelPrivacyFilter]
	if !before.Available || !status.Supported || status.Installed {
		t.Fatal("fresh_core_inherited_foreign_verification")
	}
	settings := before.Settings
	settings.ModelID = privacy.ModelPrivacyFilter
	settings.Enabled = true
	settings.Personal = true
	settings.ModelEnabled = true
	after, e := service.Update(ctx, privacy.UpdateRequest{BaseRevision: before.Revision, Settings: settings})
	if e != nil || !after.Model.Installed || !after.Settings.ModelEnabled {
		t.Fatal("enable_did_not_verify_core_artifacts")
	}
	if b.currentHelper() != nil || f.installer.currentOp() != nil {
		t.Fatal("enable_started_helper_or_download")
	}
}
