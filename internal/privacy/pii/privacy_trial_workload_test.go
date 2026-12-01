package pii

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"sluice/internal/privacy"
)

// All texts and expectations are fixed synthetic fixtures. Neither these nor
// bodies/replies/captures are ever encoded in the evidence or error messages.
var trialAccuracy = []struct {
	text   string
	labels []string
}{
	{"My name is Alice.", []string{"private_person"}},
	{"联系人：Alice，邮箱：bob@example.com。", []string{"private_person", "private_email"}},
	{"Alice", []string{"private_person"}},
	{"The quiet sky is blue.", nil},
}

type trialPhase struct {
	MaskingNS   []int64 `json:"masking_ns"`
	ModelWaitNS []int64 `json:"model_wait_ns"`
	LocalNS     []int64 `json:"local_excluding_model_wait_ns"`
	MaskP50     int64   `json:"mask_p50_ns"`
	MaskP95     int64   `json:"mask_p95_ns"`
	WaitP50     int64   `json:"model_wait_p50_ns"`
	WaitP95     int64   `json:"model_wait_p95_ns"`
	LocalP50    int64   `json:"local_p50_ns"`
	LocalP95    int64   `json:"local_p95_ns"`
}

type trialHistoryDiagnostics struct {
	Accepted         int `json:"accepted_units"`
	Filtered         int `json:"filtered_units"`
	AcceptedUnmasked int `json:"accepted_unmasked_units"`
	Units            int `json:"units"`
	Detected         int `json:"detected_units"`
	Unmasked         int `json:"unmasked_units"`
	DetectedUnmasked int `json:"detected_unmasked_units"`
	Exact            int `json:"exact_person_units"`
	RuleOverlap      int `json:"marker_overlap_units"`
}
type trialMaskStats struct {
	privacy.ProcessingStats
	ModelPerson    bool
	AcceptedPerson bool
}
type trialModelFinder func(context.Context, []string, privacy.Priority, privacy.ModelIdentity) (privacy.FindResult, error)

func (f trialModelFinder) Find(c context.Context, texts []string, priority privacy.Priority, expected privacy.ModelIdentity) (privacy.FindResult, error) {
	return f(c, texts, priority, expected)
}
func trialPersonDetected(text string, found []privacy.Found) bool {
	start := strings.Index(text, "Alice")
	if start < 0 {
		return false
	}
	for _, span := range found {
		if span.Label == "private_person" && span.Start <= start && span.End >= start+len("Alice") {
			return true
		}
	}
	return false
}

type trialRecognition struct {
	Accepted int `json:"accepted"`
	Filtered int `json:"filtered"`
	Detected int `json:"detected"`
	Missed   int `json:"missed"`
}

func (p *trialPhase) add(s trialMaskStats) error {
	if s.Masking < s.ModelWait || s.ModelWait < 0 {
		return errors.New("trial_stats_invalid")
	}
	p.MaskingNS = append(p.MaskingNS, int64(s.Masking))
	p.ModelWaitNS = append(p.ModelWaitNS, int64(s.ModelWait))
	p.LocalNS = append(p.LocalNS, int64(s.Masking-s.ModelWait))
	p.MaskP50, p.MaskP95 = trialQuantiles(p.MaskingNS)
	p.WaitP50, p.WaitP95 = trialQuantiles(p.ModelWaitNS)
	p.LocalP50, p.LocalP95 = trialQuantiles(p.LocalNS)
	return nil
}

func trialMatrix(ctx context.Context, root string, b *Backend, report *trialMeasurement, counts func() (uint64, uint64, bool), hostRead func(context.Context, int) (trialRSSValue, error), beforeUnload func(*Helper) error) (matrixErr error) {
	host := startTrialHostRSS(ctx, hostRead)
	defer func() { report.HostRSS = host.finish(ctx) }()
	anchor, err := os.OpenRoot(root)
	if err != nil {
		return errors.New("trial_policy_root")
	}
	defer anchor.Close()
	repo, err := privacy.OpenRepository(filepath.Join(root, "matrix-policy"), privacy.RepositoryOptions{DurableAncestor: anchor})
	if err != nil {
		return errors.New("trial_policy_repository")
	}
	defer repo.Close()
	service, err := privacy.NewService(ctx, repo, privacy.ServiceDeps{Model: b})
	if err != nil {
		return errors.New("trial_policy_service")
	}
	// Service owns only a temporary policy/store here; its normal Close joins the
	// same Backend before this orchestration returns, including failure paths.
	defer func() {
		start := time.Now()
		if beforeUnload(b.currentHelper()) != nil {
			matrixErr = errors.New("trial_sampler_stop")
		}
		err := service.Close(context.Background())
		report.ReclaimMS += time.Since(start).Milliseconds()
		if err != nil {
			matrixErr = errors.New("trial_service_join")
		}
	}()
	disabled := service.Freeze()
	doc := service.Inspect()
	settings := doc.Settings
	// This opt-in fixture constructs only the Q8 Privacy Filter backend. The
	// first-run policy selects AstrLink Guard, so bind the Q8 detector
	// explicitly before the save makes model detection reachable.
	settings.ModelID = privacy.ModelPrivacyFilter
	settings.Enabled = true
	settings.Personal = true
	settings.Words = []string{"TRIAL_SYNTHETIC_MARKER"}
	doc, err = service.Update(ctx, privacy.UpdateRequest{BaseRevision: doc.Revision, Settings: settings})
	if err != nil {
		return errors.New("trial_rules_policy")
	}
	rules := service.Freeze()
	settings.ModelEnabled = true
	modelSettings := settings
	modelSettings.Personal, modelSettings.Secrets = true, false
	modelSettings.Words, modelSettings.Rules = nil, nil
	doc, err = service.Update(ctx, privacy.UpdateRequest{BaseRevision: doc.Revision, Settings: modelSettings})
	if err != nil {
		return errors.New("trial_model_only_policy")
	}
	modelOnly := service.Freeze()
	_, err = service.Update(ctx, privacy.UpdateRequest{BaseRevision: doc.Revision, Settings: settings})
	if err != nil {
		return errors.New("trial_model_policy")
	}
	combined := service.Freeze()
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	store, err := privacy.NewTokenStore(key, privacy.DefaultMemoryLimits())
	if err != nil {
		return errors.New("trial_token_store")
	}
	ruleStore, err := privacy.NewTokenStore(key, privacy.DefaultMemoryLimits())
	if err != nil {
		return errors.New("trial_rules_store")
	}
	ruleEngine := privacy.NewEngine(ruleStore, nil)
	var failureMu sync.Mutex
	setFailure := func(code string) {
		failureMu.Lock()
		defer failureMu.Unlock()
		if report.FailureDetail == "" {
			report.FailureDetail = code
		}
	}
	maskN := func(c context.Context, p privacy.Policy, text string, n int) (trialMaskStats, error) {
		messages := make([]map[string]string, n)
		for i := range messages {
			messages[i] = map[string]string{"role": "user", "content": text}
		}
		body, e := json.Marshal(map[string]any{"messages": messages})
		if e != nil {
			return trialMaskStats{}, errors.New("trial_json")
		}
		modelPerson := false
		var modelUnits []bool
		var observed privacy.FindResult
		selected := ruleEngine
		if p.ModelArtifact() != (privacy.ModelIdentity{}) {
			observer := trialModelFinder(func(c context.Context, texts []string, priority privacy.Priority, expected privacy.ModelIdentity) (privacy.FindResult, error) {
				result, e := b.Find(c, texts, priority, expected)
				if e == nil && len(texts) > 0 && len(result.Matches) == len(texts) {
					observed = result
					modelUnits = make([]bool, len(texts))
					for i, text := range texts {
						modelUnits[i] = trialPersonDetected(text, result.Matches[i])
					}
					modelPerson = modelUnits[0]
				}
				return result, e
			})
			selected = privacy.NewEngine(store, observer)
		}
		prep, e := selected.MaskJSON(c, p, privacy.Scope{SessionHMAC: "synthetic-trial", LinkID: "matrix"}, body, privacy.RequestPriority)
		if prep == nil {
			return trialMaskStats{}, errors.New("trial_prepared_nil")
		}
		defer prep.Close()
		stats := trialMaskStats{ProcessingStats: prep.Stats(), ModelPerson: modelPerson}
		if e != nil {
			setFailure(trialSafeError(e))
			return stats, e
		}
		if p.Revision() == disabled.Revision() {
			if !bytes.Equal(prep.Body(), body) || len(prep.Hits()) != 0 || stats.ModelWait != 0 {
				return stats, errors.New("trial_disabled_effect")
			}
			return stats, nil
		}
		if bytes.Contains(prep.Body(), []byte("TRIAL_SYNTHETIC_MARKER")) || len(prep.Hits()) == 0 {
			setFailure("trial_mask_effect")
			return stats, errors.New("trial_mask_effect")
		}
		acceptedUnits := make([]bool, len(modelUnits))
		for i, matches := range observed.Matches {
			local, e := privacy.FindCandidates(text, p)
			if e != nil {
				return stats, errors.New("trial_candidate_local")
			}
			for _, span := range matches {
				if span.Label == "private_person" {
					local = append(local, privacy.Candidate{Start: span.Start, End: span.End, Kind: "PERSON", By: privacy.ByModel})
				}
			}
			resolved, e := privacy.ResolveCandidates(text, p, local)
			if e != nil {
				return stats, errors.New("trial_candidate_resolve")
			}
			start := strings.Index(text, "Alice")
			for _, candidate := range resolved {
				if candidate.By == privacy.ByModel && candidate.Kind == "PERSON" && candidate.Action == "mask" && candidate.Start <= start && candidate.End >= start+len("Alice") {
					acceptedUnits[i] = true
				}
			}
		}
		if len(acceptedUnits) > 0 {
			stats.AcceptedPerson = acceptedUnits[0]
		}
		if n > 1 {
			var masked struct {
				Messages []struct {
					Content string `json:"content"`
				} `json:"messages"`
			}
			if json.Unmarshal(prep.Body(), &masked) != nil || len(masked.Messages) != n || len(modelUnits) != n {
				return stats, errors.New("trial_history_diagnostic_shape")
			}
			diag := trialHistoryDiagnostics{Units: n}
			start, marker := strings.Index(text, "Alice"), strings.Index(text, "TRIAL_SYNTHETIC_MARKER")
			for i, unit := range masked.Messages {
				if modelUnits[i] {
					diag.Detected++
				}
				if acceptedUnits[i] {
					diag.Accepted++
				} else if modelUnits[i] {
					diag.Filtered++
				}
				remains := strings.Contains(unit.Content, "Alice")
				if remains {
					diag.Unmasked++
				}
				if modelUnits[i] && remains {
					diag.DetectedUnmasked++
				}
				if acceptedUnits[i] && remains {
					diag.AcceptedUnmasked++
				}
				exact, overlap := false, false
				for _, span := range observed.Matches[i] {
					if span.Label != "private_person" {
						continue
					}
					exact = exact || span.Start == start && span.End == start+len("Alice")
					overlap = overlap || span.Start < marker+len("TRIAL_SYNTHETIC_MARKER") && span.End > marker
				}
				if exact {
					diag.Exact++
				}
				if overlap {
					diag.RuleOverlap++
				}
			}
			report.HistoryDiagnostics = diag
		}
		// Raw model output is normalized by production policy before use.
		// Only accepted PERSON masking spans imply an output obligation; retain
		// raw detection/unmasked counts separately for model-quality review.
		if n > 1 && report.HistoryDiagnostics.AcceptedUnmasked > 0 || n == 1 && stats.AcceptedPerson && bytes.Contains(prep.Body(), []byte("Alice")) {
			setFailure("trial_model_accepted_not_masked")
			return stats, errors.New("trial_model_mask_effect")
		}
		return stats, nil
	}
	mask := func(c context.Context, p privacy.Policy, text string) (trialMaskStats, error) {
		return maskN(c, p, text, 1)
	}
	large := strings.Repeat("synthetic plain prose ", (8<<20)/22+1)
	large = large[:(8<<20)-len(" TRIAL_SYNTHETIC_MARKER")] + " TRIAL_SYNTHETIC_MARKER"
	largeStart := time.Now()
	largeFound, err := privacy.FindCandidates(large, rules)
	report.Rules8MiBNS = int64(time.Since(largeStart))
	large = ""
	if err != nil || len(largeFound) == 0 {
		return errors.New("trial_rules_8mib")
	}
	report.Rules8MiB = true
	for _, tc := range trialAccuracy {
		result, e := b.Find(ctx, []string{tc.text}, privacy.RequestPriority, b.ArtifactIdentity())
		if e != nil || len(result.Matches) != 1 {
			return errors.New("trial_accuracy_shape")
		}
		supported := make([]privacy.Found, 0)
		for _, f := range result.Matches[0] {
			if f.Label != "private_url" && f.Label != "private_date" {
				supported = append(supported, f)
			}
		}
		if len(supported) != len(tc.labels) {
			return errors.New("trial_accuracy_count")
		}
		for i, found := range supported {
			value := "Alice"
			if tc.labels[i] == "private_email" {
				value = "bob@example.com"
			}
			if found.Label != tc.labels[i] || found.Start != strings.Index(tc.text, value) || found.End != strings.Index(tc.text, value)+len(value) {
				return errors.New("trial_accuracy_span_label")
			}
		}
		report.AccuracyPassed++
	}
	// Positive Engine proof uses a fresh TokenStore and a fixture with no local
	// candidates: no known/rule result can be mistaken for model recognition.
	proofStore, e := privacy.NewTokenStore(key, privacy.DefaultMemoryLimits())
	if e != nil {
		return errors.New("trial_model_only_store")
	}
	localFound, localErr := privacy.FindCandidates(trialAccuracy[0].text, modelOnly)
	if localErr != nil || len(localFound) != 0 {
		return errors.New("trial_model_only_has_local_candidate")
	}
	proofBody := json.RawMessage(`{"messages":[{"role":"user","content":"My name is Alice."}]}`)
	proof, e := privacy.NewEngine(proofStore, b).MaskJSON(ctx, modelOnly, privacy.Scope{SessionHMAC: "synthetic-trial", LinkID: "model-only"}, proofBody, privacy.RequestPriority)
	if proof == nil {
		return errors.New("trial_model_only_nil")
	}
	proofOK := e == nil && !bytes.Contains(proof.Body(), []byte("Alice")) && len(proof.Hits()) == 1 && proof.Hits()[0].By == privacy.ByModel && proof.Hits()[0].Kind == "PERSON"
	proof.Close()
	if !proofOK {
		return errors.New("trial_model_only_engine_mask")
	}
	report.ModelOnlyEngineMask = true
	report.PersonRecognition = map[string]trialRecognition{"process_cold": {}, "process_warm_cache_miss": {}, "cache_hit": {}}
	recordRecognition := func(phase string, stats trialMaskStats) {
		value := report.PersonRecognition[phase]
		if stats.ModelPerson {
			value.Detected++
			if stats.AcceptedPerson {
				value.Accepted++
			} else {
				value.Filtered++
			}
		} else {
			value.Missed++
		}
		report.PersonRecognition[phase] = value
	}
	// All phases use identical payloads. Production resets stay outside timed
	// masking and fence cache entries without unloading the warm helper.
	samples := 20
	if report.Mode == "history" {
		samples = 0
	}
	for i := 0; i < samples; i++ {
		report.FailureSample = i
		text := "My name is Alice. TRIAL_SYNTHETIC_MARKER synthetic sample " + strconv.Itoa(i)
		before, _, valid := counts()
		stats, e := mask(ctx, disabled, text)
		after, _, validAfter := counts()
		if e != nil || !valid || !validAfter || before != after {
			return errors.New("trial_disabled_mask")
		}
		if e = report.Disabled.add(stats); e != nil {
			return e
		}
		stats, e = mask(ctx, rules, text)
		if e != nil || stats.ModelWait != 0 {
			return errors.New("trial_rules_mask")
		}
		if e = report.Rules.add(stats); e != nil {
			return e
		}

		old := b.currentHelper()
		if old == nil || beforeUnload(old) != nil || b.dropHelper(ctx) != nil {
			return errors.New("trial_unload")
		}
		select {
		case <-old.waitDone:
		default:
			return errors.New("trial_unload_wait")
		}
		select {
		case <-old.stderrDone:
		default:
			return errors.New("trial_unload_stderr")
		}
		report.Unloaded = true
		if b.ResetCache(ctx) != nil {
			return errors.New("trial_cold_cache_reset")
		}
		report.CacheResets++
		before, _, valid = counts()
		start := time.Now()
		stats, e = mask(ctx, combined, text)
		if e != nil {
			return errors.New("trial_process_cold")
		}
		loaded := b.currentHelper()
		after, _, validAfter = counts()
		if loaded == nil || loaded == old || !valid || !validAfter || after-before != 2 {
			return errors.New("trial_process_cold_not_loaded")
		}
		report.ProcessColdLoads++
		recordRecognition("process_cold", stats)
		report.ProcessColdMS = append(report.ProcessColdMS, time.Since(start).Milliseconds())
		if e = report.ProcessCold.add(stats); e != nil {
			return e
		}
		report.CompletedRequests++
		if b.ResetCache(ctx) != nil || b.currentHelper() != loaded {
			return errors.New("trial_warm_cache_reset")
		}
		report.CacheResets++
		before, _, valid = counts()
		start = time.Now()
		stats, e = mask(ctx, combined, text)
		if e != nil {
			return errors.New("trial_combined_cold")
		}
		after, _, validAfter = counts()
		if b.currentHelper() != loaded || !valid || !validAfter || after-before != 2 {
			return errors.New("trial_warm_miss_submission")
		}
		recordRecognition("process_warm_cache_miss", stats)
		report.ColdMS = append(report.ColdMS, time.Since(start).Milliseconds())
		if e = report.CombinedCold.add(stats); e != nil {
			return e
		}
		report.CompletedRequests++
		before, _, valid = counts()
		start = time.Now()
		stats, e = mask(ctx, combined, text)
		if e != nil {
			return errors.New("trial_combined_warm")
		}
		recordRecognition("cache_hit", stats)
		report.WarmMS = append(report.WarmMS, time.Since(start).Milliseconds())
		if e = report.CombinedWarm.add(stats); e != nil {
			return e
		}
		report.CompletedRequests++
		after, _, validAfter = counts()
		if !valid || !validAfter || before != after {
			return errors.New("trial_cache_submission")
		}
	}
	report.DisabledNoSubmission = samples == 20
	report.CacheNoSubmission = samples == 20
	beforeHistory, textsBefore, validHistory := counts()
	if _, err := maskN(ctx, combined, "Alice TRIAL_SYNTHETIC_MARKER repeated history", 8); err != nil {
		return errors.New("trial_history_cold")
	}
	afterHistory, textsAfter, validAfterHistory := counts()
	if !validHistory || !validAfterHistory || afterHistory-beforeHistory != 2 || textsAfter-textsBefore != 3 {
		return errors.New("trial_history_submission_count")
	}
	if _, err := maskN(ctx, combined, "Alice TRIAL_SYNTHETIC_MARKER repeated history", 8); err != nil {
		return errors.New("trial_history_warm")
	}
	finalHistory, _, validFinalHistory := counts()
	if !validFinalHistory || finalHistory != afterHistory {
		return errors.New("trial_history_cache_submission")
	}
	report.HistoryMessages = 8
	report.HistoryTextsSubmitted = textsAfter - textsBefore
	report.HistoryCacheNoSubmission = true
	report.Concurrency = 8
	results := make(chan error, 8)
	for i := 0; i < 8; i++ {
		go func(i int) {
			_, e := mask(ctx, combined, "Alice TRIAL_SYNTHETIC_MARKER concurrency "+strconv.Itoa(i))
			results <- e
		}(i)
	}
	failed := false
	for i := 0; i < 8; i++ {
		report.ConcurrentFinished++
		if <-results != nil {
			failed = true
		} else {
			report.ConcurrentCompleted++
		}
	}
	if failed {
		return errors.New("trial_concurrent")
	}
	before, _, _ := counts()
	c, stop := context.WithCancel(ctx)
	defer stop()
	result := make(chan error, 1)
	go func() {
		_, e := mask(c, combined, "Synthetic cancel sample. "+strings.Repeat("Alice TRIAL_SYNTHETIC_MARKER ", 8192))
		result <- e
	}()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		after, _, _ := counts()
		if after > before {
			break
		}
		select {
		case <-result:
			return errors.New("trial_cancel_not_observed")
		case <-ctx.Done():
			return errors.New("trial_cancel_timeout")
		case <-ticker.C:
		}
	}
	start := time.Now()
	stop()
	select {
	case e := <-result:
		var wire *privacy.Error
		report.CancelAcknowledged = errors.As(e, &wire) && wire != nil && wire.Code == privacy.CodeCanceled
		elapsed := time.Since(start).Milliseconds()
		report.CancelReturnMS = &elapsed
	case <-ctx.Done():
		return errors.New("trial_cancel_return")
	}
	if !report.CancelAcknowledged {
		return errors.New("trial_cancel_not_acknowledged")
	}
	return nil
}

func trialFrameTotals(ws []*trialFrames) (uint64, uint64, bool) {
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

// Never persist arbitrary helper/OS errors or caller-supplied Code strings.
func trialSafeError(err error) string {
	var wire *privacy.Error
	if errors.As(err, &wire) && wire != nil {
		switch wire.Code {
		case privacy.CodeInvalid, privacy.CodeConfigurationUnavailable, privacy.CodeCanceled, privacy.CodeBlocked, privacy.CodePayloadTooLarge, privacy.CodeTimeout:
			return wire.Code
		}
	}
	return "trial_error_unclassified"
}
