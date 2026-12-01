package pii

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type trialRSSFailure struct {
	Process int    `json:"process_index"`
	Phase   string `json:"phase"`
	Code    string `json:"code"`
	Samples int    `json:"samples_before_failure"`
}
type trialRSSValue struct {
	identity [32]byte
	kib      uint64
}

// Separate process measurements: this is the Go trial host across policy/store
// setup, synthetic workloads, cancellation and service/backend joins. It is not
// production router/GUI RSS, nor a sum with helper maxima.
type trialHostRSSMeasurement struct {
	Baseline uint64 `json:"baseline_kib"`
	Final    uint64 `json:"final_kib"`
	Peak     uint64 `json:"peak_kib"`
	Samples  int    `json:"samples"`
	Code     string `json:"code"`
}
type trialHostRSS struct {
	p        *trialRSSProcess
	baseline uint64
	read     func(context.Context, int) (trialRSSValue, error)
}

func startTrialHostRSS(ctx context.Context, read func(context.Context, int) (trialRSSValue, error)) *trialHostRSS {
	p := &trialRSSProcess{stop: make(chan struct{}), done: make(chan struct{})}
	first, err := read(ctx, os.Getpid())
	p.identity = first.identity
	p.record(first, err, true)
	h := &trialHostRSS{p: p, baseline: first.kib, read: read}
	go func() {
		defer close(p.done)
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-p.stop:
				return
			case <-tick.C:
			}
			value, e := read(ctx, os.Getpid())
			if value.identity != p.identity {
				e = errors.New("rss_identity_changed")
			}
			p.record(value, e, true)
		}
	}()
	return h
}
func (h *trialHostRSS) finish(ctx context.Context) trialHostRSSMeasurement {
	h.p.once.Do(func() { close(h.p.stop) })
	<-h.p.done
	last, err := h.read(ctx, os.Getpid())
	if last.identity != h.p.identity {
		err = errors.New("rss_identity_changed")
	}
	h.p.record(last, err, true)
	h.p.mu.Lock()
	defer h.p.mu.Unlock()
	report := trialHostRSSMeasurement{Code: "sampling_unknown", Samples: h.p.samples}
	if !h.p.failed && h.p.samples >= 2 {
		report.Baseline, report.Final, report.Peak = h.baseline, last.kib, h.p.peak
		report.Code = "sampled_workload_and_joins"
	}
	return report
}

type trialRSS struct {
	mu        sync.Mutex
	processes []*trialRSSProcess
	read      func(context.Context, int) (trialRSSValue, error)
}
type trialRSSProcess struct {
	mu               sync.Mutex
	stop             chan struct{}
	done             chan struct{}
	once             sync.Once
	ready            bool
	wait             <-chan struct{}
	samples, loading int
	runtime          int
	identity         [32]byte
	start            time.Time
	loadMS           int64
	peak, loadPeak   uint64
	failed           bool
	failureCode      string
	failurePhase     string
	failureSamples   int
	helper           *Helper
	plannedStop      bool
}

// Only a PID supplied by the actual Start seam is admitted. First sampling is
// synchronous before Start returns (and before production can reap the child).
// Later samples require the same start-time + executable identity and an
// unfinished production waiter. Identity bytes never enter the evidence.
func (r *trialRSS) start(ctx context.Context, cmd *exec.Cmd) error {
	if err := cmd.Start(); err != nil {
		return err
	}
	p := &trialRSSProcess{stop: make(chan struct{}), done: make(chan struct{}), start: time.Now()}
	r.mu.Lock()
	r.processes = append(r.processes, p)
	r.mu.Unlock()
	read := r.read
	if read == nil {
		read = trialReadRSS
	}
	initial, e := read(ctx, cmd.Process.Pid)
	p.identity = initial.identity
	p.record(initial, e, false)
	go func() {
		defer close(p.done)
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for n := 0; n < 6000; n++ {
			select {
			case <-ctx.Done():
				return
			case <-p.stop:
				return
			case <-ticker.C:
			}
			p.mu.Lock()
			wait, ready := p.wait, p.ready
			p.mu.Unlock()
			if wait != nil {
				select {
				case <-wait:
					return
				default:
				}
			}
			value, err := read(ctx, cmd.Process.Pid)
			if wait != nil {
				select {
				case <-wait:
					return
				default:
				}
			}
			if err == nil && value.identity != initial.identity {
				err = errors.New("rss_identity_changed")
			}
			p.record(value, err, ready)
		}
		p.mu.Lock()
		p.failed = true
		p.failureCode = "rss_sample_limit"
		p.mu.Unlock()
	}()
	return nil
}
func (p *trialRSSProcess) record(value trialRSSValue, err error, ready bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err != nil || value.kib == 0 {
		p.failed = true
		if p.failureCode == "" {
			p.failureCode = trialRSSFailureCode(err, value.kib)
			p.failureSamples = p.samples
			p.failurePhase = "loading"
			if p.samples == 0 {
				p.failurePhase = "initial"
			} else if ready {
				p.failurePhase = "runtime"
			}
		}
		return
	}
	p.samples++
	p.peak = max(p.peak, value.kib)
	if !ready {
		p.loading++
		p.loadPeak = max(p.loadPeak, value.kib)
	} else {
		p.runtime++
	}
}
func (r *trialRSS) factory(c context.Context, a *VerifiedArtifacts, cpu bool, d ProcessDeps) (*Helper, error) {
	var observed *trialRSSProcess
	original := d.Start
	d.Start = func(cmd *exec.Cmd) error {
		// Preserve root checking/start ownership supplied by the caller. The caller
		// uses r.start, so lookup uses the exact command's PID, not a global guess.
		err := original(cmd)
		if err != nil {
			return err
		}
		r.mu.Lock()
		observed = r.processes[len(r.processes)-1]
		r.mu.Unlock()
		return nil
	}
	h, err := StartHelper(c, a, cpu, d)
	if observed != nil {
		observed.mu.Lock()
		observed.ready = err == nil
		observed.loadMS = time.Since(observed.start).Milliseconds()
		if h != nil {
			observed.wait = h.waitDone
			observed.helper = h
		}
		observed.mu.Unlock()
		if err != nil {
			observed.once.Do(func() { close(observed.stop) })
			<-observed.done
		} else {
			read := r.read
			if read == nil {
				read = trialReadRSS
			}
			value, e := read(c, h.cmd.Process.Pid)
			if e == nil && value.identity != observed.identity {
				e = errors.New("rss_identity_changed")
			}
			select {
			case <-h.waitDone:
				observed.record(trialRSSValue{}, errors.New("rss_process_exited"), true)
			default:
				observed.record(value, e, true)
			}
		}
	}
	return h, err
}
func (r *trialRSS) finish(report *trialMeasurement) {
	r.mu.Lock()
	ps := append([]*trialRSSProcess(nil), r.processes...)
	r.mu.Unlock()
	var peak, load uint64
	failed := false
	loading := 0
	codes := map[string]bool{}
	allPlanned := len(ps) > 0
	for index, p := range ps {
		p.once.Do(func() { close(p.stop) })
		<-p.done
		p.mu.Lock()
		report.RSSSamples += p.samples
		report.RuntimeRSSSamples += p.runtime
		loading += p.loading
		peak = max(peak, p.peak)
		load = max(load, p.loadPeak)
		failed = failed || p.failed
		allPlanned = allPlanned && p.plannedStop
		if p.failureCode != "" {
			report.RSSFailures = append(report.RSSFailures, trialRSSFailure{Process: index, Phase: p.failurePhase, Code: p.failureCode, Samples: p.failureSamples})
		}
		if p.failureCode != "" {
			codes[p.failureCode] = true
		}
		if p.ready {
			report.LoadMS = append(report.LoadMS, p.loadMS)
		}
		p.mu.Unlock()
	}
	if allPlanned {
		report.HelperSamplingScope = "load_runtime_until_planned_unload"
	} else {
		report.HelperSamplingScope = "load_runtime"
	}
	for code := range codes {
		report.RSSFailureCodes = append(report.RSSFailureCodes, code)
	}
	sort.Strings(report.RSSFailureCodes)
	report.LoadRSSSamples = loading
	if report.RSSSamples > 0 && report.RuntimeRSSSamples > 0 && loading > 0 && !failed {
		report.PeakRSSKiB = &peak
		report.LoadPeakRSSKiB = &load
		report.RSSCode = "sampled_load_and_runtime"
	} else {
		report.RSSCode = "sampling_unknown"
	}
	if len(report.LoadMS) > 0 {
		report.LoadP50, report.LoadP95 = trialQuantiles(report.LoadMS)
	}
}
func trialReadRSS(ctx context.Context, pid int) (trialRSSValue, error) {
	identity, err := trialProcessIdentity(pid)
	if err != nil {
		return trialRSSValue{}, err
	}
	c, stop := context.WithTimeout(ctx, time.Second)
	defer stop()
	cmd := exec.CommandContext(c, "/bin/ps", "-o", "pid=,lstart=,rss=,comm=", "-p", strconv.Itoa(pid))
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return trialRSSValue{}, err
	}
	if err = cmd.Start(); err != nil {
		return trialRSSValue{}, err
	}
	raw, readErr := io.ReadAll(io.LimitReader(pipe, 4097))
	waitErr := cmd.Wait()
	if readErr != nil || waitErr != nil || len(raw) > 4096 {
		return trialRSSValue{}, errors.New("rss_unavailable")
	}
	fields := strings.Fields(string(raw))
	if len(fields) < 8 || fields[0] != strconv.Itoa(pid) {
		return trialRSSValue{}, errors.New("rss_shape")
	}
	kib, err := strconv.ParseUint(fields[6], 10, 64)
	if err != nil {
		return trialRSSValue{}, errors.New("rss_value")
	}
	after, err := trialProcessIdentity(pid)
	if err != nil || after != identity {
		return trialRSSValue{}, errors.New("rss_process_changed")
	}
	return trialRSSValue{identity: identity, kib: kib}, nil
}

func trialRSSFailureCode(err error, kib uint64) string {
	if err == nil && kib == 0 {
		return "rss_zero"
	}
	if err != nil {
		switch err.Error() {
		case "rss_identity_changed", "rss_unavailable", "rss_shape", "rss_value", "rss_process_changed", "rss_process_exited", "rss_platform_unknown", "rss_process_unknown":
			return err.Error()
		}
	}
	return "rss_read_failed"
}

// End this exact helper's measurement window while it is still owned/live,
// before the harness asks production to terminate it. Join the sampler first;
// initial/live failures remain sticky and are never converted into success.
func (r *trialRSS) stopHelper(h *Helper) error {
	if h == nil {
		return nil
	}
	r.mu.Lock()
	var owned *trialRSSProcess
	for _, p := range r.processes {
		p.mu.Lock()
		same := p.helper == h
		p.mu.Unlock()
		if same {
			owned = p
			break
		}
	}
	r.mu.Unlock()
	if owned == nil {
		return errors.New("rss_helper_not_observed")
	}
	select {
	case <-h.waitDone:
		return errors.New("rss_stop_after_exit")
	default:
	}
	owned.mu.Lock()
	owned.plannedStop = true
	owned.mu.Unlock()
	owned.once.Do(func() { close(owned.stop) })
	<-owned.done
	select {
	case <-h.waitDone:
		return errors.New("rss_stop_after_exit")
	default:
	}
	return nil
}
