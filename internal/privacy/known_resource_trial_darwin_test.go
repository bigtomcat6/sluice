package privacy

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

type resourceRSSSample struct {
	AtMS      int64  `json:"at_ms"`
	ElapsedMS int64  `json:"elapsed_ms"`
	Stage     string `json:"stage"`
	Bytes     uint64 `json:"bytes"`
}
type resourceHost struct {
	AtMS            int64  `json:"at_ms"`
	AvailableBytes  uint64 `json:"free_inactive_speculative_bytes"`
	WiredBytes      uint64 `json:"wired_bytes"`
	CompressorBytes uint64 `json:"compressor_bytes"`
}
type resourceTrialReport struct {
	Case                           string              `json:"case"`
	Code                           string              `json:"code"`
	Identity                       string              `json:"birth_identity"`
	PID                            int                 `json:"pid"`
	StartedMS                      int64               `json:"started_ms"`
	FinishedMS                     int64               `json:"finished_ms"`
	HostBefore                     resourceHost        `json:"host_before"`
	HostAfter                      resourceHost        `json:"host_after"`
	GoMemLimit                     string              `json:"go_mem_limit"`
	RSSGuardBytes                  uint64              `json:"rss_guard_bytes"`
	BaselineBytes                  uint64              `json:"baseline_bytes"`
	FinalBytes                     uint64              `json:"final_live_bytes"`
	PeakBytes                      uint64              `json:"sampled_peak_bytes"`
	PeakAtMS                       int64               `json:"sampled_peak_at_ms"`
	Samples                        []resourceRSSSample `json:"samples"`
	Events                         []resourceEvent     `json:"events"`
	WorkerJoined                   bool                `json:"worker_joined"`
	ReaderJoined                   bool                `json:"reader_joined"`
	CancelRequested                bool                `json:"cancel_requested"`
	CancelWriteSucceeded           bool                `json:"cancel_write_succeeded"`
	CooperativeCancelJoined        bool                `json:"cooperative_cancel_joined"`
	GuardCancelAcknowledged        bool                `json:"guard_cancel_acknowledged"`
	TermAttempted                  bool                `json:"term_attempted"`
	KillAttempted                  bool                `json:"kill_attempted"`
	TermSent                       bool                `json:"term_sent"`
	KillSent                       bool                `json:"kill_sent"`
	CancelJoinMS                   int64               `json:"cancel_join_ms"`
	GuardCode                      string              `json:"guard_code,omitempty"`
	KernelZombieObserved           bool                `json:"kernel_zombie_observed"`
	LeaderUnreapedUntilSignalsDone bool                `json:"leader_unreaped_until_signals_done"`
	SamplerStoppedBeforeExit       bool                `json:"sampler_stopped_before_exit"`
}

func resourceBirth(pid int) ([32]byte, error) {
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || info == nil || info.Proc.P_pid != int32(pid) {
		return [32]byte{}, errors.New("identity_unknown")
	}
	b := info.Proc.P_starttime
	return sha256.Sum256([]byte(strconv.Itoa(pid) + ":" + strconv.FormatInt(b.Sec, 10) + ":" + strconv.FormatInt(int64(b.Usec), 10))), nil
}

// Darwin sys/proc.h: SZOMB=5, awaiting collection by the parent. The child
// remains unreaped throughout this observation and every possible signal.
func resourceZombie(pid int, identity [32]byte) bool {
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || info == nil || info.Proc.P_pid != int32(pid) || info.Proc.P_stat != 5 {
		return false
	}
	b := info.Proc.P_starttime
	actual := sha256.Sum256([]byte(strconv.Itoa(pid) + ":" + strconv.FormatInt(b.Sec, 10) + ":" + strconv.FormatInt(int64(b.Usec), 10)))
	return actual == identity
}
func resourceWatchExit(read func() bool) (exited <-chan struct{}, stop chan struct{}, done <-chan struct{}) {
	x, s, d := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(d)
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			if read() {
				close(x)
				return
			}
			select {
			case <-s:
				return
			case <-ticker.C:
			}
		}
	}()
	return x, s, d
}

func resourceRSS(pid int, identity [32]byte) (uint64, error) {
	before, err := resourceBirth(pid)
	if err != nil || before != identity {
		return 0, errors.New("identity_changed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/ps", "-o", "rss=", "-p", strconv.Itoa(pid))
	r, err := cmd.StdoutPipe()
	if err != nil {
		return 0, errors.New("rss_pipe")
	}
	if cmd.Start() != nil {
		return 0, errors.New("rss_start")
	}
	raw, readErr := io.ReadAll(io.LimitReader(r, 4097))
	waitErr := cmd.Wait()
	if readErr != nil || waitErr != nil || len(raw) > 4096 {
		return 0, errors.New("rss_read")
	}
	kib, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil || kib == 0 || kib > 1<<50 {
		return 0, errors.New("rss_value")
	}
	after, err := resourceBirth(pid)
	if err != nil || after != identity {
		return 0, errors.New("identity_changed")
	}
	return kib * 1024, nil
}
func resourceReadHost() (resourceHost, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	raw, err := exec.CommandContext(ctx, "/usr/bin/vm_stat").Output()
	if err != nil {
		return resourceHost{}, errors.New("host_unknown")
	}
	lines := strings.Split(string(raw), "\n")
	if len(lines) < 2 {
		return resourceHost{}, errors.New("host_shape")
	}
	words := strings.Fields(lines[0])
	page := uint64(0)
	for i, w := range words {
		if w == "of" && i+1 < len(words) {
			page, _ = strconv.ParseUint(words[i+1], 10, 64)
		}
	}
	if page < 4096 || page > 65536 {
		return resourceHost{}, errors.New("host_page")
	}
	h := resourceHost{AtMS: time.Now().UnixMilli()}
	for _, line := range lines[1:] {
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		n, e := strconv.ParseUint(strings.TrimSuffix(strings.TrimSpace(value), "."), 10, 64)
		if e != nil {
			continue
		}
		switch key {
		case "Pages free", "Pages inactive", "Pages speculative":
			h.AvailableBytes += n * page
		case "Pages wired down":
			h.WiredBytes = n * page
		case "Pages occupied by compressor":
			h.CompressorBytes = n * page
		}
	}
	if h.AvailableBytes == 0 {
		return h, errors.New("host_unknown")
	}
	return h, nil
}
func resourceRSSRecord(r *resourceTrialReport, p resourceRSSSample) {
	r.Samples = append(r.Samples, p)
	if r.BaselineBytes == 0 {
		r.BaselineBytes = p.Bytes
	}
	r.FinalBytes = p.Bytes
	if p.Bytes > r.PeakBytes {
		r.PeakBytes = p.Bytes
		r.PeakAtMS = p.AtMS
	}
}
func TestPrivacyKnownResourceRSSAccounting(t *testing.T) {
	r := resourceTrialReport{}
	resourceRSSRecord(&r, resourceRSSSample{AtMS: 10, Bytes: 30})
	resourceRSSRecord(&r, resourceRSSSample{AtMS: 20, Bytes: 40})
	resourceRSSRecord(&r, resourceRSSSample{AtMS: 30, Bytes: 35})
	if r.BaselineBytes != 30 || r.FinalBytes != 35 || r.PeakBytes != 40 || r.PeakAtMS != 20 || len(r.Samples) != 3 {
		t.Fatal("case=rss_accounting")
	}
}
func TestPrivacyKnownResourceTrial(t *testing.T) {
	if os.Getenv("MODELROUTER_RESOURCE_TRIAL") != "actual-v1" {
		t.Skip("explicit actual resource trial only")
	}
	output := os.Getenv("MODELROUTER_RESOURCE_REPORT")
	if output == "" || !filepath.IsAbs(output) {
		t.Fatal("case=report_path")
	}
	cases := strings.Split(os.Getenv("MODELROUTER_RESOURCE_CASES"), ",")
	if len(cases) == 1 && cases[0] == "" {
		cases = []string{"representative", "shared8", "disjoint8", "shared64", "disjoint64"}
	}
	var reports []resourceTrialReport
	for _, mode := range cases {
		switch mode {
		case "representative", "shared8", "disjoint8", "shared64", "disjoint64", "guard_probe":
		default:
			t.Fatal("case=unknown_trial_case")
		}
		r := resourceRunTrial(t, mode)
		reports = append(reports, r)
		// Keep all completed and failed closed evidence, without runtime text.
		raw, _ := json.MarshalIndent(reports, "", "  ")
		if os.WriteFile(output, append(raw, '\n'), 0600) != nil {
			t.Fatal("case=report_write")
		}
		if r.Code != "pass" {
			t.Fatalf("case=resource_trial mode=%s code=%s", mode, r.Code)
		}
	}
}
func resourceRunTrial(t *testing.T, mode string) (report resourceTrialReport) {
	report = resourceTrialReport{Case: mode, Code: "incomplete", StartedMS: time.Now().UnixMilli(), GoMemLimit: "2GiB", RSSGuardBytes: 11 << 28}
	host, err := resourceReadHost()
	report.HostBefore = host
	if err != nil {
		report.Code = "host_unknown"
		return
	}
	// This is a trial watchdog, never a product admission bound. Reserve host
	// margin and require room for the unavoidable distinct trie plus its queue.
	if host.AvailableBytes > 384<<20 {
		report.RSSGuardBytes = min(report.RSSGuardBytes, host.AvailableBytes-(384<<20))
	}
	minimumGuard := uint64(1 << 30)
	if mode == "disjoint64" {
		minimumGuard = 19 << 27
	}
	if report.RSSGuardBytes < minimumGuard || host.AvailableBytes < report.RSSGuardBytes+(384<<20) {
		report.Code = "host_headroom"
		return
	}
	dir := t.TempDir()
	binary, err := os.Executable()
	if err != nil {
		report.Code = "worker_executable"
		return
	}
	cmd := exec.Command(binary, "-test.run=^TestPrivacyKnownResourceTrialWorker$", "-test.count=1", "-test.timeout=240s")
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + dir, "TMPDIR=" + dir, "GOMEMLIMIT=" + report.GoMemLimit, "MODELROUTER_RESOURCE_WORKER=actual-v1", "MODELROUTER_RESOURCE_CASE=" + mode}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	input, err := cmd.StdinPipe()
	if err != nil {
		report.Code = "worker_input"
		return
	}
	reader, afterStart, err := resourceOutputPipe(cmd)
	if err != nil {
		input.Close()
		report.Code = "worker_output"
		return
	}
	defer reader.Close()
	cmd.Stderr = io.Discard
	events := make(chan resourceEvent, 32)
	readDone := make(chan struct{})
	readEOF := make(chan struct{})
	readBad := make(chan struct{}, 1)
	go func() {
		defer close(readDone)
		s := bufio.NewScanner(reader)
		s.Buffer(make([]byte, 1024), 4096)
		for s.Scan() {
			line := s.Text()
			if !strings.HasPrefix(line, "RESOURCE_EVENT ") {
				continue
			}
			var e resourceEvent
			if json.Unmarshal([]byte(strings.TrimPrefix(line, "RESOURCE_EVENT ")), &e) != nil {
				select {
				case readBad <- struct{}{}:
				default:
				}
				continue
			}
			events <- e
		}
		if s.Err() != nil {
			select {
			case readBad <- struct{}{}:
			default:
			}
			if _, err := io.Copy(io.Discard, reader); err != nil {
				return
			}
		}
		close(readEOF)
	}()
	if cmd.Start() != nil {
		afterStart()
		reader.Close()
		<-readDone
		report.Code = "worker_start"
		return
	}
	afterStart()
	report.PID = cmd.Process.Pid
	identity, err := resourceBirth(report.PID)
	if err != nil {
		cmd.Process.Kill()
		cmd.Wait()
		reader.Close()
		<-readDone
		report.Code = "worker_identity"
		return
	}
	report.Identity = hex.EncodeToString(identity[:])
	exited, watchStop, watchDone := resourceWatchExit(func() bool { return resourceZombie(report.PID, identity) })
	defer func() { close(watchStop); <-watchDone }()
	joined := false
	defer func() {
		if !joined {
			report.GuardCode = report.Code
			report.CancelRequested = true
			if now, e := resourceBirth(report.PID); e == nil && now == identity {
				report.SamplerStoppedBeforeExit = true
			}
			start := time.Now()
			result := resourceStopOwned(func() { _, e := io.WriteString(input, "CANCEL\n"); report.CancelWriteSucceeded = e == nil }, exited, func() {
				if now, e := resourceBirth(report.PID); e == nil && now == identity {
					report.TermSent = syscall.Kill(-report.PID, syscall.SIGTERM) == nil
				}
			}, func() {
				if now, e := resourceBirth(report.PID); e == nil && now == identity {
					report.KillSent = syscall.Kill(-report.PID, syscall.SIGKILL) == nil
				}
			}, cmd.Wait, 3*time.Second)
			report.LeaderUnreapedUntilSignalsDone = true
			report.KernelZombieObserved = result.Reaped
			joined = result.Reaped
			if !joined {
				report.Code = "worker_exit_unconfirmed"
				reader.Close()
			}
			report.CooperativeCancelJoined = result.Cooperative
			report.TermAttempted = result.TermSent
			report.KillAttempted = result.KillSent
			report.CancelJoinMS = time.Since(start).Milliseconds()
			// Drain closed events through EOF after Wait, including the worker's
			// operation/control-reader join acknowledgement. No raw text persists.
			consume := func(e resourceEvent) {
				report.Events = append(report.Events, e)
				if e.Stage == "guard_cancel_joined" && e.ActiveBytes == 0 {
					report.GuardCancelAcknowledged = true
				}
			}
			for {
				select {
				case e := <-events:
					consume(e)
				case <-readDone:
					for len(events) > 0 {
						consume(<-events)
					}
					goto drained
				}
			}
		drained:
			if mode == "guard_probe" && report.GuardCode == "controlled_guard" && result.Cooperative && result.Reaped && result.ExitClean && report.CancelWriteSucceeded && report.GuardCancelAcknowledged {
				report.Code = "pass"
			}
		}
		input.Close()
		<-readDone
		report.WorkerJoined = joined
		report.ReaderJoined = true
		report.FinishedMS = time.Now().UnixMilli()
		report.HostAfter, _ = resourceReadHost()
	}()

	stage := "starting"
	started := false
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	deadline := time.NewTimer(230 * time.Second)
	defer deadline.Stop()
	ticks := 0
	sample := func() bool {
		rss, e := resourceRSS(report.PID, identity)
		if e != nil {
			report.Code = e.Error()
			return false
		}
		now := time.Now().UnixMilli()
		resourceRSSRecord(&report, resourceRSSSample{AtMS: now, ElapsedMS: now - report.StartedMS, Stage: stage, Bytes: rss})
		if rss > report.RSSGuardBytes {
			report.Code = "rss_guard"
			return false
		}
		return true
	}
	for {
		select {
		case e := <-events:
			report.Events = append(report.Events, e)
			stage = e.Stage
			if stage == "guard_probe_running" {
				report.Code = "controlled_guard"
				return
			}
			if stage == "ready" && !started {
				if !sample() {
					return
				}
				if _, err = io.WriteString(input, "START\n"); err != nil {
					report.Code = "worker_handshake"
					return
				}
				started = true
			}
			if stage == "complete" {
				if !sample() {
					return
				}
				report.SamplerStoppedBeforeExit = true
				ticker.Stop()
				if _, err = io.WriteString(input, "ACK\n"); err != nil {
					report.Code = "worker_final_ack"
					return
				}
				select {
				case <-exited:
				case <-time.After(3 * time.Second):
					report.Code = "worker_final_join_guard"
					return
				}
				// No more signals are possible after this Wait/reap.
				report.LeaderUnreapedUntilSignalsDone = true
				report.KernelZombieObserved = true
				err = cmd.Wait()
				joined = true
				if err != nil {
					report.Code = "worker_failed"
					return
				}
				natural, forced := false, false
				for _, s := range report.Samples {
					natural = natural || s.Stage == "natural_final"
					forced = forced || s.Stage == "forced_gc_diagnostic"
				}
				if !natural || !forced || len(report.Samples) < 3 {
					report.Code = "stage_samples_missing"
					return
				}
				report.Code = "pass"
				return
			}
		case <-ticker.C:
			if !sample() {
				return
			}
			ticks++
			if ticks%20 == 0 {
				h, e := resourceReadHost()
				if e != nil {
					report.Code = "host_unknown"
					return
				}
				if h.AvailableBytes < 256<<20 {
					report.Code = "host_pressure_guard"
					return
				}
			}
		case <-readBad:
			report.Code = "worker_event_shape"
			return
		case <-readEOF:
			report.Code = "worker_early_exit"
			return
		case <-deadline.C:
			report.Code = "wall_clock_guard"
			return
		}
	}
}

type resourceStopResult struct{ Cooperative, TermSent, KillSent, ExitClean, Reaped bool }

// Kernel zombie state is observed independently of Wait. The leader remains unreaped until
// cancellation, TERM and KILL choices are complete, preventing PID/PGID reuse
// from crossing an identity check and a later signal.
func resourceStopOwned(cancel func(), exited <-chan struct{}, term, kill func(), wait func() error, grace time.Duration) (r resourceStopResult) {
	cancel()
	select {
	case <-exited:
		r.Cooperative = true
	case <-time.After(grace):
		term()
		r.TermSent = true
		select {
		case <-exited:
		case <-time.After(grace):
			kill()
			r.KillSent = true
			select {
			case <-exited:
			case <-time.After(grace):
				return
			}
		}
	}
	// Only the kernel-zombie channel authorizes Wait/reaping; EOF alone does
	// not prove an unexpectedly live worker has exited.
	r.ExitClean = wait() == nil
	r.Reaped = true
	return
}

func TestPrivacyKnownResourceGuardOrder(t *testing.T) {
	var order []string
	exited := make(chan struct{})
	r := resourceStopOwned(func() { order = append(order, "cancel"); close(exited) }, exited, func() { order = append(order, "term") }, func() { order = append(order, "kill") }, func() error { order = append(order, "wait"); return nil }, time.Millisecond)
	if !r.Cooperative || r.TermSent || r.KillSent || len(order) != 2 || order[0] != "cancel" || order[1] != "wait" {
		t.Fatal("case=guard_cancel_before_signal_and_wait")
	}
}
func TestPrivacyKnownResourceGuardFallback(t *testing.T) {
	for _, forceKill := range []bool{false, true} {
		var order []string
		exited := make(chan struct{})
		r := resourceStopOwned(func() { order = append(order, "cancel") }, exited, func() {
			order = append(order, "term")
			if !forceKill {
				close(exited)
			}
		}, func() { order = append(order, "kill"); close(exited) }, func() error { order = append(order, "wait"); return nil }, time.Millisecond)
		n := 3
		if forceKill {
			n = 4
		}
		if r.Cooperative || !r.TermSent || r.KillSent != forceKill || len(order) != n || order[0] != "cancel" || order[1] != "term" || order[n-1] != "wait" {
			t.Fatal("case=guard_fallback_signal_before_wait")
		}
	}
}

func TestPrivacyKnownResourceGuardNoUnconfirmedWait(t *testing.T) {
	exited := make(chan struct{})
	waited := false
	r := resourceStopOwned(func() {}, exited, func() {}, func() {}, func() error { waited = true; return nil }, time.Millisecond)
	if waited || r.Reaped || !r.KillSent {
		t.Fatal("case=unconfirmed_exit_must_not_reap")
	}
}
func TestPrivacyKnownResourceExitWatcher(t *testing.T) {
	exited, stop, done := resourceWatchExit(func() bool { return true })
	select {
	case <-exited:
	case <-time.After(time.Second):
		t.Fatal("case=exit_watch_observation")
	}
	close(stop)
	<-done
	_, stop, done = resourceWatchExit(func() bool { return false })
	close(stop)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("case=exit_watch_join")
	}
}

func resourceOutputPipe(cmd *exec.Cmd) (io.ReadCloser, func(), error) {
	reader, writer, err := os.Pipe()
	if err != nil {
		return nil, func() {}, err
	}
	// Parent-owned pipes are not registered in Cmd.parentIOPipes, so Wait
	// cannot close a delayed scanner's descriptor or discard its final ACK.
	cmd.Stdout = writer
	return reader, func() { _ = writer.Close() }, nil
}
func TestPrivacyKnownResourceDelayedFinalAck(t *testing.T) {
	const line = `RESOURCE_EVENT {"stage":"guard_cancel_joined","active_bytes":0}`
	cmd := exec.Command("/usr/bin/printf", "%s\n", line)
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	reader, afterStart, err := resourceOutputPipe(cmd)
	if err != nil {
		t.Fatal("case=ack_pipe_setup")
	}
	defer reader.Close()
	gate, done := make(chan struct{}), make(chan bool, 1)
	go func() {
		<-gate
		s := bufio.NewScanner(reader)
		ok := s.Scan() && s.Text() == line
		for s.Scan() {
		}
		done <- ok && s.Err() == nil
	}()
	if cmd.Start() != nil {
		afterStart()
		close(gate)
		<-done
		t.Fatal("case=ack_child_start")
	}
	afterStart()
	err = cmd.Wait() // Deliberately finish/reap before allowing the scanner to read.
	close(gate)
	if ok := <-done; err != nil || !ok {
		t.Fatal("case=delayed_final_ack_lost")
	}
}
