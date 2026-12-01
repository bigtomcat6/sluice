package app

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"sluice/internal/config"
	"sluice/internal/control"
	"sluice/internal/session"
	"sluice/internal/store"
)

const (
	snapshotInterval     = time.Second
	snapshotHistoryGrace = 10 * time.Second
	maxSnapshotSessions  = 100
	maxDisplayString     = 256
	maxConfigPathLength  = 4096
	coverageRetained     = "retained_records"
	jsMaxSafeInteger     = int64(1)<<53 - 1
)

// routingHistory is the accepted projection of one successful routing read:
// the history-backed snapshot fields, after metadata/history validation and
// the byte bound. A transient read failure replays it verbatim, so no fresh
// live allocation fact is attached to a stale binding and a read rejected by
// validation or size is never retained.
type routingHistory struct {
	sessions                []control.RoutingSession
	recentRequests          []control.RoutingRequest
	routeStats              []control.RouteStats
	routeStatsWindowSeconds int64
	counts                  control.Counts
	usage                   *control.UsageToday
	truncated               control.Truncated
}

func routingHistoryFromSnapshot(s control.Snapshot) routingHistory {
	return routingHistory{
		sessions: s.Sessions, recentRequests: s.RecentRequests, routeStats: s.RouteStats,
		routeStatsWindowSeconds: s.RouteStatsWindowSeconds, counts: s.Counts,
		usage: s.UsageTodayUTC, truncated: s.Truncated,
	}
}

// routingHistoryCache is the last accepted history and the read-completion
// instant it served. A transient read failure may reuse it only inside
// snapshotHistoryGrace, and a replay never labels a prior UTC day's usage as
// today.
type routingHistoryCache struct {
	at      time.Time
	history routingHistory
}

// SnapshotProducer owns a 1-Hz cache, also refreshed synchronously after use.
// Only the producer reads SQL; REST/SSE receive independent copies of its
// immutable, bounded projection. logger is optional and used only for one safe
// failure diagnostic per outage streak.
type SnapshotProducer struct {
	loaded     *config.Loaded
	runtime    *session.Runtime
	ready      func() bool
	core       func() control.CoreIdentity
	configPath string
	store      *store.Store
	dispatcher *Dispatcher
	queue      *store.CompletionQueue
	epoch      string
	sequence   atomic.Int64
	latest     atomic.Pointer[control.Snapshot]
	now        func() time.Time
	// graceNow samples the read-completion and fallback-decision instants of
	// the history grace window. It is separate from now so tick scheduling and
	// projection time never count against the window; the default time.Now
	// carries a monotonic reading that wall-clock changes cannot extend.
	graceNow func() time.Time
	logger   *slog.Logger
	// snapshotFailed suppresses repeated failure diagnostics until a successful
	// generation resets the streak. Diagnostics never affect publication.
	snapshotFailed atomic.Bool
	historyMu      sync.Mutex
	history        *routingHistoryCache
	genMu          sync.Mutex
	pubMu          sync.Mutex
	draining       bool // guarded by pubMu; terminal publication cannot be overwritten
	stop           chan struct{}
	stopOnce       sync.Once
	lifeMu         sync.Mutex
	life           producerLife
	done           chan struct{}
	doneOnce       sync.Once
}

type producerLife int

const (
	producerNew producerLife = iota
	producerRunning
	producerStopped
)

func (p *SnapshotProducer) Latest(_ context.Context) (control.Snapshot, error) {
	if snapshot := p.latest.Load(); snapshot != nil {
		return cloneSnapshot(*snapshot), nil
	}
	return control.Snapshot{}, control.ErrSnapshotUnavailable
}

// Freeze only the cached projection: shutdown never waits for a history read.
func (p *SnapshotProducer) freezeDraining(inflight int64) {
	p.pubMu.Lock()
	defer p.pubMu.Unlock()
	if p.draining {
		return
	}
	p.draining = true
	if current := p.latest.Load(); current != nil {
		snapshot := cloneSnapshot(*current)
		snapshot.Status.Ready = false
		snapshot.Status.InflightRequests = inflight
		if snapshot.Core != nil {
			snapshot.Core.State = "draining"
		}
		snapshot.Sequence = strconv.FormatInt(p.sequence.Add(1), 10)
		snapshot.GeneratedAt = p.now().UTC().Format(time.RFC3339Nano)
		// Lifecycle fields can grow a near-limit snapshot. Shed only the
		// additive capability fields here; the accepted history stays frozen.
		_, _ = fitProviderCapabilities(&snapshot)
		p.latest.Store(&snapshot)
	}
}

func cloneSnapshot(snapshot control.Snapshot) control.Snapshot {
	clone := snapshot
	if snapshot.Core != nil {
		c := *snapshot.Core
		clone.Core = &c
	}
	clone.RouteStats = slices.Clone(snapshot.RouteStats)
	clone.Providers = slices.Clone(snapshot.Providers)
	for i := range clone.Providers {
		clone.Providers[i].Preset = cloneStringPtr(snapshot.Providers[i].Preset)
		clone.Providers[i].Models = slices.Clone(snapshot.Providers[i].Models)
		for j := range clone.Providers[i].Models {
			capabilities := snapshot.Providers[i].Models[j].Capabilities
			if capabilities == nil {
				continue
			}
			c := *capabilities
			c.ImageUpstream = cloneBoolPtr(capabilities.ImageUpstream)
			c.InputModalities = cloneStringsPtr(capabilities.InputModalities)
			c.OutputModalities = cloneStringsPtr(capabilities.OutputModalities)
			c.RefreshedAt = cloneStringPtr(capabilities.RefreshedAt)
			c.FailedAt = cloneStringPtr(capabilities.FailedAt)
			clone.Providers[i].Models[j].Capabilities = &c
		}
	}
	clone.Endpoints = slices.Clone(snapshot.Endpoints)
	for i := range clone.Endpoints {
		clone.Endpoints[i].Models = slices.Clone(snapshot.Endpoints[i].Models)
		clone.Endpoints[i].Upstreams = slices.Clone(snapshot.Endpoints[i].Upstreams)
		if snapshot.Endpoints[i].Capabilities != nil {
			capabilities := *snapshot.Endpoints[i].Capabilities
			clone.Endpoints[i].Capabilities = &capabilities
		}
		if snapshot.Endpoints[i].OpenCodeLimit != nil {
			limit := *snapshot.Endpoints[i].OpenCodeLimit
			limit.Input = cloneInt64Ptr(limit.Input)
			clone.Endpoints[i].OpenCodeLimit = &limit
		}
	}
	clone.Selections = slices.Clone(snapshot.Selections)
	for i := range clone.Selections {
		clone.Selections[i].ResetFrom = cloneStringPtr(snapshot.Selections[i].ResetFrom)
		clone.Selections[i].FinishingSessions = maps.Clone(snapshot.Selections[i].FinishingSessions)
		clone.Selections[i].Routing = cloneSelectionRouting(snapshot.Selections[i].Routing)
	}
	clone.Capacity = cloneCapacitySnapshot(snapshot.Capacity)
	if snapshot.AllocationWaiting != nil {
		waiting := *snapshot.AllocationWaiting
		waiting.Items = slices.Clone(snapshot.AllocationWaiting.Items)
		for i := range waiting.Items {
			allocation := waiting.Items[i].Allocation
			allocation.Path = cloneAllocationPathWire(allocation.Path)
			allocation.Attempts = slices.Clone(allocation.Attempts)
			for j := range allocation.Attempts {
				allocation.Attempts[j].Path = cloneAllocationPathWire(allocation.Attempts[j].Path)
			}
			allocation.Waits = slices.Clone(allocation.Waits)
			for j := range allocation.Waits {
				allocation.Waits[j].ElapsedMS = cloneStringPtr(allocation.Waits[j].ElapsedMS)
			}
			waiting.Items[i].Allocation = allocation
		}
		clone.AllocationWaiting = &waiting
	}
	if snapshot.Sessions != nil {
		clone.Sessions = slices.Clone(snapshot.Sessions)
	}
	if snapshot.RecentRequests != nil {
		clone.RecentRequests = slices.Clone(snapshot.RecentRequests)
		for i := range clone.RecentRequests {
			request := &clone.RecentRequests[i]
			request.DispatchAt = cloneStringPtr(request.DispatchAt)
			request.UpstreamStatus = cloneInt64Ptr(request.UpstreamStatus)
			request.FinishedAt = cloneStringPtr(request.FinishedAt)
			request.FirstByteAt = cloneStringPtr(request.FirstByteAt)
			request.DurationMS = cloneInt64Ptr(request.DurationMS)
			request.TTFTMS = cloneInt64Ptr(request.TTFTMS)
			request.ErrorCode = cloneStringPtr(request.ErrorCode)
			request.Usage.PromptTokens = cloneInt64Ptr(request.Usage.PromptTokens)
			request.Usage.CachedTokens = cloneInt64Ptr(request.Usage.CachedTokens)
			request.Usage.OutputTokens = cloneInt64Ptr(request.Usage.OutputTokens)
			request.FirstTextAtMS = cloneInt64Ptr(request.FirstTextAtMS)
			request.AnswerGenerationMS = cloneInt64Ptr(request.AnswerGenerationMS)
			request.Usage.ReasoningTokens = cloneInt64Ptr(request.Usage.ReasoningTokens)
			request.Usage.State = cloneStringPtr(request.Usage.State)
		}
	}
	clone.Counts.SessionsTotal = cloneInt64Ptr(snapshot.Counts.SessionsTotal)
	clone.Counts.RequestsRetainedTotal = cloneInt64Ptr(snapshot.Counts.RequestsRetainedTotal)
	if snapshot.UsageTodayUTC != nil {
		usage := *snapshot.UsageTodayUTC
		usage.Providers = slices.Clone(snapshot.UsageTodayUTC.Providers)
		for i := range usage.Providers {
			v := &usage.Providers[i]
			v.PromptTokens = cloneInt64Ptr(v.PromptTokens)
			v.CachedTokens = cloneInt64Ptr(v.CachedTokens)
			v.OutputTokens = cloneInt64Ptr(v.OutputTokens)
			if v.CacheHitRate != nil {
				rate := *v.CacheHitRate
				v.CacheHitRate = &rate
			}
		}
		clone.UsageTodayUTC = &usage
	}
	return clone
}

func cloneStringPtr(value *string) *string {
	if value == nil {
		return nil
	}
	clone := *value
	return &clone
}
func cloneStringsPtr(value *[]string) *[]string {
	if value == nil {
		return nil
	}
	clone := slices.Clone(*value)
	return &clone
}
func cloneInt64Ptr(value *int64) *int64 {
	if value == nil {
		return nil
	}
	clone := *value
	return &clone
}

func cloneSelectionRouting(in *control.SelectionRouting) *control.SelectionRouting {
	if in == nil {
		return nil
	}
	out := *in
	out.Plan = slices.Clone(in.Plan)
	for i := range out.Plan {
		out.Plan[i].Source = slices.Clone(in.Plan[i].Source)
	}
	out.Unavailable = slices.Clone(in.Unavailable)
	out.ScheduleErrors = slices.Clone(in.ScheduleErrors)
	if in.Pin != nil {
		pin := *in.Pin
		pin.ExpiresAt = cloneStringPtr(in.Pin.ExpiresAt)
		out.Pin = &pin
	}
	if in.NextChange != nil {
		next := *in.NextChange
		next.At = cloneStringPtr(in.NextChange.At)
		next.CheckedUntil = cloneStringPtr(in.NextChange.CheckedUntil)
		out.NextChange = &next
	}
	return &out
}

// Stop/Wait before Start is terminal; a later Start cannot touch SQL.
func (p *SnapshotProducer) Start(ctx context.Context) {
	p.lifeMu.Lock()
	if p.life != producerNew {
		p.lifeMu.Unlock()
		return
	}
	p.life = producerRunning
	p.lifeMu.Unlock()
	p.generate(ctx)
	go p.run(ctx)
}

func (p *SnapshotProducer) Stop() {
	p.lifeMu.Lock()
	switch p.life {
	case producerStopped:
		p.lifeMu.Unlock()
		return
	case producerNew:
		p.life = producerStopped
		p.doneOnce.Do(func() { close(p.done) })
		p.lifeMu.Unlock()
		return
	default:
		p.life = producerStopped
		p.lifeMu.Unlock()
		p.stopOnce.Do(func() { close(p.stop) })
	}
}

func (p *SnapshotProducer) Wait(ctx context.Context) error {
	if p == nil {
		return nil
	}
	p.lifeMu.Lock()
	if p.life == producerNew {
		p.life = producerStopped
		p.doneOnce.Do(func() { close(p.done) })
		p.lifeMu.Unlock()
		return nil
	}
	p.lifeMu.Unlock()
	select {
	case <-p.done:
		return nil
	default:
	}
	select {
	case <-p.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *SnapshotProducer) run(ctx context.Context) {
	defer p.doneOnce.Do(func() { close(p.done) })
	ticker := time.NewTicker(snapshotInterval)
	defer ticker.Stop()
	for {
		select {
		case <-p.stop:
			return
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.generate(ctx)
		}
	}
}

func (p *SnapshotProducer) generate(ctx context.Context) {
	p.genMu.Lock()
	defer p.genMu.Unlock()
	started := time.Now()
	err := p.generateRoutingSnapshot(ctx, p.now().UTC())
	p.reportSnapshotFailure(err, time.Since(started))
}

// reportSnapshotFailure records one safe diagnostic per failure streak. The
// caller still discards the error and publication/readiness behavior does not
// change; only a successful generation resets the streak. Cause is a stable
// code and elapsed is a duration, so no raw error, path or secret is emitted.
func (p *SnapshotProducer) reportSnapshotFailure(err error, elapsed time.Duration) {
	if err == nil {
		p.snapshotFailed.Store(false)
		return
	}
	if !p.snapshotFailed.CompareAndSwap(false, true) || p.logger == nil {
		return
	}
	p.logger.Warn("routing_snapshot_unavailable", "cause", snapshotFailureCause(err), "elapsed_ms", elapsed.Milliseconds())
}

func snapshotFailureCause(err error) string {
	var se *store.Error
	switch {
	case errors.As(err, &se) && se != nil && se.Code != "":
		return se.Code
	case errors.Is(err, context.Canceled):
		return "context_canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "context_deadline_exceeded"
	default:
		return "snapshot_read_failed"
	}
}

func displayString(value string, max int) (string, error) {
	cleaned := sanitizeDisplay(value)
	if len(cleaned) > max {
		return "", fmt.Errorf("app: a display string exceeds %d bytes", max)
	}
	return cleaned, nil
}

func sanitizeDisplay(value string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			return -1
		}
		return r
	}, value)
}

func jsSafeIntPtr(value *int64) *int64 {
	if value == nil {
		return nil
	}
	return jsSafeInt(*value)
}
func jsSafeInt(value int64) *int64 {
	if value > jsMaxSafeInteger || value < -jsMaxSafeInteger {
		return nil
	}
	return &value
}
func rfc3339Ptr(ms *int64) *string {
	if ms == nil {
		return nil
	}
	value := time.UnixMilli(*ms).UTC().Format(time.RFC3339)
	return &value
}

func newEpoch() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	raw[6] = (raw[6] & 0x0f) | 0x40
	raw[8] = (raw[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", raw[0:4], raw[4:6], raw[6:8], raw[8:10], raw[10:16]), nil
}
