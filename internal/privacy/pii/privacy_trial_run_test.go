package pii

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"sync"
	"testing"
	"time"

	"sluice/internal/privacy"
)

const trialParent = "/private/var/folders/lx/sc42h4m17l905svhlfzj8p380000gn/T/opencode"

// Independently refuse ambient roots before constructing an installer. Python
// owns the exclusive claim; Go pins the identity for the entire invocation.
func trialRoot(path string) (os.FileInfo, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || filepath.Dir(path) != trialParent {
		return nil, errors.New("trial_root_invalid")
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil || real != path {
		return nil, errors.New("trial_root_invalid")
	}
	return verifyDirectoryIdentity(path)
}

type trialMeasurement struct {
	RSSFailures          []trialRSSFailure           `json:"rss_failures"`
	HelperSamplingScope  string                      `json:"helper_sampling_scope"`
	CacheResets          int                         `json:"cache_resets"`
	HistoryDiagnostics   trialHistoryDiagnostics     `json:"history_diagnostics"`
	RSSFailureCodes      []string                    `json:"rss_failure_codes"`
	ModelOnlyEngineMask  bool                        `json:"model_only_engine_mask"`
	PersonRecognition    map[string]trialRecognition `json:"model_person_recognition"`
	ConcurrentFinished   int                         `json:"concurrent_finished"`
	HostRSS              trialHostRSSMeasurement     `json:"trial_host_rss"`
	Disabled             trialPhase                  `json:"disabled_local"`
	DisabledNoSubmission bool                        `json:"disabled_no_submission"`
	ProcessCold          trialPhase                  `json:"rules_model_process_cold_local"`
	ProcessColdMS        []int64                     `json:"process_cold_ms"`
	ProcessColdP50       int64                       `json:"process_cold_p50_ms"`
	ProcessColdP95       int64                       `json:"process_cold_p95_ms"`
	ProcessColdLoads     int                         `json:"process_cold_loads"`
	FailureDetail        string                      `json:"failure_detail_code"`
	FailureSample        int                         `json:"failure_sample"`

	Rules8MiB                bool                  `json:"rules_8mib_passed"`
	Rules8MiBNS              int64                 `json:"rules_8mib_ns"`
	HistoryMessages          int                   `json:"history_messages"`
	HistoryTextsSubmitted    uint64                `json:"history_texts_SUBMITTED"`
	HistoryCacheNoSubmission bool                  `json:"history_cache_no_submission"`
	Mode                     string                `json:"mode"`
	Status                   string                `json:"status"`
	Code                     string                `json:"code"`
	Identity                 privacy.ModelIdentity `json:"artifact"`
	HelperBatchesSubmitted   uint64                `json:"helper_batches_SUBMITTED"`
	HelperTextsSubmitted     uint64                `json:"helper_texts_SUBMITTED"`
	CompletedRequests        int                   `json:"completed_requests"`
	ColdMS                   []int64               `json:"cold_ms"`
	WarmMS                   []int64               `json:"warm_ms"`
	ColdP50                  int64                 `json:"cold_p50_ms"`
	ColdP95                  int64                 `json:"cold_p95_ms"`
	WarmP50                  int64                 `json:"warm_p50_ms"`
	WarmP95                  int64                 `json:"warm_p95_ms"`
	Concurrency              int                   `json:"concurrency"`
	ConcurrentCompleted      int                   `json:"concurrent_completed"`
	CacheNoSubmission        bool                  `json:"cache_no_submission"`
	CancelAcknowledged       bool                  `json:"cancel_acknowledged"`
	CancelReturnMS           *int64                `json:"cancel_return_ms"`
	ReclaimMS                int64                 `json:"reclaim_ms"`
	Joined                   bool                  `json:"joined"`
	PeakRSSKiB               *uint64               `json:"peak_rss_kib"`
	RSSSamples               int                   `json:"rss_samples"`
	RSSCode                  string                `json:"rss_code"`
	LoadPeakRSSKiB           *uint64               `json:"load_peak_rss_kib"`
	LoadRSSSamples           int                   `json:"load_rss_samples"`
	RuntimeRSSSamples        int                   `json:"runtime_rss_samples"`
	LoadMS                   []int64               `json:"helper_load_ms"`
	LoadP50                  int64                 `json:"helper_load_p50_ms"`
	LoadP95                  int64                 `json:"helper_load_p95_ms"`
	AccuracyPassed           int                   `json:"accuracy_passed"`
	Rules                    trialPhase            `json:"rules_local"`
	CombinedCold             trialPhase            `json:"rules_model_process_warm_cache_miss_local"`
	CombinedWarm             trialPhase            `json:"rules_model_cache_hit_local"`
	Unloaded                 bool                  `json:"model_unloaded_joined"`
}

// Invoked ONLY by the explicit guarded Python model/performance entry. Normal
// go test skips it: no network, artifact read or process start occurs on skip.
func TestPrivacyActualHelperTrial(t *testing.T) {
	mode := os.Getenv("MODELROUTER_PRIVACY_TRIAL_MODE")
	if mode == "" {
		t.Skip("explicit_trial_only")
	}
	if mode != "model" && mode != "performance" && mode != "history" {
		t.Fatal("case=trial-mode-invalid")
	}
	root := os.Getenv("MODELROUTER_PRIVACY_TRIAL_ROOT")
	identity, err := trialRoot(root)
	if err != nil {
		t.Fatal("case=trial-root-invalid")
	}
	rootPin, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal("case=trial-root-pin")
	}
	defer rootPin.Close()
	check := func() bool { now, e := trialRoot(root); return e == nil && os.SameFile(identity, now) }
	// Acquisition has its own bound; a slow pinned download must not consume
	// the model workload's inference/cancellation deadline.
	lifetime, cancelLifetime := context.WithCancel(context.Background())
	defer cancelLifetime()
	report := trialMeasurement{Mode: mode, Status: "FAIL", Code: "trial_not_completed", RSSCode: "not_sampled"}
	defer func() {
		if !check() {
			t.Error("case=trial-root-substituted")
			return
		}
		file, e := rootPin.OpenFile("helper-measurements.json", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if e != nil {
			t.Error("case=trial-report-create")
			return
		}
		e = json.NewEncoder(file).Encode(report)
		if e == nil {
			e = file.Sync()
		}
		closeErr := file.Close()
		if e != nil || closeErr != nil {
			t.Error("case=trial-report-write")
		}
	}()
	state := filepath.Join(root, "state")
	installer, err := NewInstaller(lifetime, state, PinnedManifest(), InstallDeps{})
	if err != nil {
		report.Code = "installer_invalid"
		t.Fatal("case=trial-installer")
	}
	defer func() {
		join, stop := context.WithTimeout(context.Background(), 30*time.Second)
		defer stop()
		if installer.CancelAndWait(join) != nil {
			t.Error("case=trial-installer-join")
		}
	}()
	acquire, cancelAcquire := context.WithTimeout(lifetime, 25*time.Minute)
	defer cancelAcquire()
	if mode == "model" && os.Getenv("MODELROUTER_PRIVACY_TRIAL_IMPORTED") != "1" {
		if _, err := installer.Start(); err != nil {
			report.Code = "acquisition_failed"
			t.Fatal("case=trial-acquisition")
		}
		op := installer.currentOp()
		if op != nil {
			select {
			case <-op.done:
			case <-acquire.Done():
				report.Code = "acquisition_timeout"
				t.Fatal("case=trial-acquisition-timeout")
			}
		}
	}
	// Performance never calls Start. Both modes perform the complete production
	// digest verification; Backend obtains ANOTHER fresh single-use launch credential.
	if _, err := installer.Verify(acquire); err != nil {
		report.Code = "artifacts_unverified"
		t.Fatal("case=trial-verify")
	}
	cancelAcquire()
	ctx, cancel := context.WithTimeout(lifetime, 10*time.Minute)
	defer cancel()
	var mu sync.Mutex
	var helpers []*Helper
	var counters []*trialFrames
	rss := &trialRSS{}
	deps := BackendDeps{Installer: installer}
	deps.Start = func(cmd *exec.Cmd) error {
		if !check() {
			return errors.New("trial_root_substituted")
		}
		return rss.start(ctx, cmd)
	}
	deps.Factory = func(c context.Context, a *VerifiedArtifacts, cpu bool, d ProcessDeps) (*Helper, error) {
		h, e := rss.factory(c, a, cpu, d)
		if e == nil {
			w := newTrialFrames(h.stdin)
			h.stdin = w
			mu.Lock()
			helpers = append(helpers, h)
			counters = append(counters, w)
			mu.Unlock()
		}
		return h, e
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal("case=trial-key")
	}
	deps.CacheKey = func() ([]byte, error) { return key, nil }
	b, err := NewBackend(ctx, state, deps)
	if err != nil {
		report.Code = "backend_invalid"
		t.Fatal("case=trial-backend")
	}
	report.Identity = b.ArtifactIdentity()
	counts := func() (uint64, uint64, bool) {
		mu.Lock()
		ws := append([]*trialFrames(nil), counters...)
		mu.Unlock()
		var batches, texts uint64
		valid := true
		for _, w := range ws {
			a, n, ok := w.counts()
			batches += a
			texts += n
			valid = valid && ok
		}
		return batches, texts, valid
	}
	closed := false
	reclaim := func() {
		if closed {
			return
		}
		closed = true
		start := time.Now()
		e := b.Close(context.Background())
		rss.finish(&report)
		report.ReclaimMS += time.Since(start).Milliseconds()
		report.HelperBatchesSubmitted, report.HelperTextsSubmitted, _ = counts()
		joined := e == nil
		mu.Lock()
		hs := append([]*Helper(nil), helpers...)
		mu.Unlock()
		for _, h := range hs {
			select {
			case <-h.waitDone:
			default:
				joined = false
			}
			select {
			case <-h.stderrDone:
			default:
				joined = false
			}
		}
		select {
		case <-b.workerDone:
		default:
			joined = false
		}
		select {
		case <-b.cache.done:
		default:
			joined = false
		}
		if op := installer.currentOp(); op != nil {
			select {
			case <-op.done:
			default:
				joined = false
			}
		}
		report.Joined = joined
	}
	defer reclaim()
	if err := trialMatrix(ctx, root, b, &report, counts, trialReadRSS, rss.stopHelper); err != nil {
		report.Code = err.Error() // closed codes from the synthetic orchestration only
		t.Fatal("case=trial-matrix")
	}
	reclaim()
	if mode == "history" {
		if !report.Joined || report.RSSCode != "sampled_load_and_runtime" {
			report.Code = "release_or_sampling_unknown"
			t.Fatal("case=history-incomplete")
		}
		report.Status, report.Code = "PASS", "history_diagnostic_only"
		return
	}
	report.ProcessColdP50, report.ProcessColdP95 = trialQuantiles(report.ProcessColdMS)
	report.ColdP50, report.ColdP95 = trialQuantiles(report.ColdMS)
	report.WarmP50, report.WarmP95 = trialQuantiles(report.WarmMS)
	if !report.Joined || !report.CancelAcknowledged || report.PeakRSSKiB == nil {
		report.Code = "release_or_sampling_unknown"
		t.Fatal("case=trial-incomplete-evidence")
	}
	report.Status, report.Code = "PASS", "synthetic_workload_only"
}

func trialQuantiles(values []int64) (int64, int64) {
	values = append([]int64(nil), values...)
	sort.Slice(values, func(i, j int) bool { return values[i] < values[j] })
	return values[(len(values)*50+99)/100-1], values[(len(values)*95+99)/100-1]
}
