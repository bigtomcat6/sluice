package app

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"sort"
	"strconv"
	"time"

	"sluice/internal/capacity"
	"sluice/internal/config"
	"sluice/internal/configured"
	"sluice/internal/control"
	"sluice/internal/imagecapability"
	"sluice/internal/lifecycle"
	"sluice/internal/routepolicy"
	"sluice/internal/session"
	"sluice/internal/store"
)

// coreStateForPhase maps the lifecycle phase to the existing snapshot
// core.state contract. Awaiting activation projects running so old clients do
// not receive an unknown enum; readiness remains false and the precise phase is
// exposed only by the lifecycle surface.
func coreStateForPhase(phase lifecycle.Phase) string {
	if phase == lifecycle.PhaseDraining {
		return "draining"
	}
	return "running"
}

func newRoutingSnapshotProducer(cfg config.Loaded, path string, st *store.Store, d *Dispatcher, q *store.CompletionQueue, runtime *session.Runtime) (*SnapshotProducer, error) {
	return newRoutingSnapshotProducerWithBudget(cfg, path, st, d, q, runtime, nil)
}

func newRoutingSnapshotProducerWithBudget(cfg config.Loaded, path string, st *store.Store, d *Dispatcher, q *store.CompletionQueue, runtime *session.Runtime, check func(control.Snapshot) error) (*SnapshotProducer, error) {
	if cfg.SchemaVersion != 4 || cfg.Graph == nil || st == nil || d == nil || d.router == nil || q == nil || runtime == nil || runtime.Load() == nil {
		return nil, errors.New("app: invalid routing snapshot dependencies")
	}
	if clean, err := displayString(path, maxConfigPathLength); err != nil || clean != path {
		return nil, errors.New("control_snapshot_invalid")
	}
	build := control.CoreBuild{Version: Version, Commit: Commit}
	if _, err := control.CheckCoreBuild(build, build); err != nil {
		return nil, err
	}
	epoch, err := newEpoch()
	if err != nil {
		return nil, err
	}
	p := &SnapshotProducer{loaded: &cfg, runtime: runtime, configPath: path, store: st, dispatcher: d, queue: q, epoch: epoch, now: time.Now, stop: make(chan struct{}), done: make(chan struct{})}
	view, s := p.captureRoutingStatic(time.Now().UTC())
	clearProviderCapabilities(&s)
	if err := validateRoutingStaticSnapshotBudget(cfg, view, path, s); err != nil {
		return nil, err
	}
	if check != nil {
		if err := check(s); err != nil {
			return nil, err
		}
	}
	return p, nil
}

func (p *SnapshotProducer) routingStaticSnapshot(now time.Time) control.Snapshot {
	_, s := p.captureRoutingStatic(now)
	return s
}

// captureRoutingStatic takes the decision read lock exactly once, captures the
// immutable view plus every publication-sensitive selection/observation summary
// the static projection reads, then releases the lock before any store read or
// JSON serialization. Holding the read lock for the whole capture means a
// publication (write lock) can never swap the view between the revision and the
// selection it reports, so the projection and its validator always see one
// consistent (view, selection) pair. The returned view is the authority the
// caller must use for validation and history-bound decisions; never re-load the
// runtime midway.
func (p *SnapshotProducer) captureRoutingStatic(now time.Time) (*configured.View, control.Snapshot) {
	p.runtime.DecisionRW.RLock()
	view := p.runtime.Load()
	s := p.routingStaticSnapshotForView(now, view)
	p.runtime.DecisionRW.RUnlock()
	// The display-only freeze field can require a local credential read. Use
	// the captured graph without holding the publication lock across that I/O.
	if freeze := p.dispatcher.quotaFreeze; freeze != nil {
		for i := range s.Providers {
			row := &s.Providers[i]
			if provider, ok := view.Graph().Provider(row.ID); ok {
				if active, ok := freeze.activeFor(provider); ok {
					row.QuotaFrozenUntil = active.Until.UTC().Format(time.RFC3339Nano)
				}
			}
		}
	}
	return view, s
}

// routingStaticSnapshotForView projects one already-captured immutable view. The
// caller must hold the decision read lock (see captureRoutingStatic) so the
// selection/finishing/observation facts are consistent with view.
func (p *SnapshotProducer) routingStaticSnapshotForView(now time.Time, view *configured.View) control.Snapshot {
	return p.routingStaticProjection(now, view, false)
}

// Candidate projection retains valid current authority and predicts alignLocked's
// first-account/absence fallback without publishing or persisting any selection.
func (p *SnapshotProducer) routingStaticProjection(now time.Time, view *configured.View, candidate bool) control.Snapshot {
	ready := true
	if p.ready != nil {
		ready = p.ready()
	}
	s := control.Snapshot{APIVersion: control.APIVersion, CoreBuild: control.CoreBuild{Version: Version, Commit: Commit}, ServerEpoch: p.epoch, Sequence: "0", GeneratedAt: now.UTC().Format(time.RFC3339Nano), ConfigRevision: view.Revision(), DataState: control.DataStateUnavailable,
		Settings: control.Settings{ConfigPath: p.configPath, DataAddr: p.loaded.Server.DataAddr, ControlAddr: p.loaded.Server.ControlAddr}, Status: control.Status{Ready: ready, TelemetryDegraded: p.queue.TelemetryDegraded()}, Providers: []control.ProviderConfig{}, Endpoints: []control.EndpointConfig{}, Selections: []control.SelectionSummary{}, Sessions: []control.RoutingSession{}, RecentRequests: []control.RoutingRequest{}}
	s.RouteStats, s.RouteStatsWindowSeconds = []control.RouteStats{}, 900
	if p.core != nil {
		c := p.core()
		s.Core = &c
	}
	s.Status.InflightRequests = p.runtime.InflightRequestsLocked()
	graph := view.Graph()
	capacityEngine := p.runtime.Capacity()
	credentialStates := make(map[string]string)
	for _, observation := range p.dispatcher.router.CredentialObservations() {
		credentialStates[observation.ProviderID] = string(observation.State)
	}
	for _, provider := range graph.Providers() {
		v := control.ProviderConfig{ID: provider.ID, Name: sanitizeDisplay(provider.Name), API: provider.API, CredentialSource: provider.Credential.Kind, Models: []control.ModelConfig{}}
		for _, id := range provider.AdditionalProtocols {
			v.AdditionalProtocols = append(v.AdditionalProtocols, string(id))
		}
		v.CredentialState = credentialStates[provider.ID]
		if v.CredentialState == "" {
			v.CredentialState = string(session.CredentialNotChecked)
		}
		v.BaseURL, v.CacheTTLSeconds = provider.BaseURL, provider.CacheTTLSeconds
		if provider.TemplateID != "" {
			v.Preset = ptrString(provider.TemplateID)
		}
		// One identity per provider: deriving it per model would re-hash the
		// whole configured model list for every row.
		identity := imagecapability.IdentityFor(provider)
		for _, id := range provider.ModelIDs() {
			m := provider.Models[id]
			model := control.ModelConfig{ID: id, Upstream: m.WireModel, ContextLimit: m.Limit.Context, OutputLimit: m.Limit.Output, ResponsesOnly: m.ResponsesOnly}
			if !candidate {
				model.Capabilities = providerModelCapabilitiesFor(identity, m, p.dispatcher.imageEvidence)
			}
			v.Models = append(v.Models, model)
		}
		s.Providers = append(s.Providers, v)
	}
	startup := p.dispatcher.router.StartupSelections()
	for _, ep := range graph.Endpoints() {
		current, hasSelection := p.dispatcher.router.CurrentSelection(ep.ID) // one atomic row: provider, time and generation travel together
		if candidate {
			_, routeErr := graph.Route(ep.ID, current.ProviderID)
			if !hasSelection || routeErr != nil {
				generation := int64(1)
				if hasSelection && current.Generation < math.MaxInt64 {
					generation = current.Generation + 1
				}
				if len(ep.Upstreams) == 0 || hasSelection && current.Generation == math.MaxInt64 {
					hasSelection = false
				} else {
					current = store.EndpointSelection{EndpointID: ep.ID, ProviderID: ep.Upstreams[0].Provider, Generation: generation, SelectedAtMS: now.UnixMilli()}
					hasSelection = true
				}
			}
		}
		v := control.EndpointConfig{ID: ep.ID, Default: ep.Default, Models: append([]string{}, ep.Models...), Model: ep.Model, ContextLimit: ep.Limit.Context, OutputLimit: ep.Limit.Output, Upstreams: []control.UpstreamConfig{}}
		if advertised, ok := graph.AdvertisedSpec(ep.ID); ok {
			v.Capabilities = &control.EndpointCapabilities{Tools: advertised.Tools, Images: advertised.Images, Reasoning: advertised.Reasoning}
		}
		if limit, ok := graph.OpenCodeLimit(ep.ID); ok {
			v.OpenCodeLimit = &control.OpenCodeLimit{Context: limit.Context, Input: cloneInt64Ptr(limit.Input), Output: limit.Output}
		}
		for _, u := range ep.Upstreams {
			v.Upstreams = append(v.Upstreams, control.UpstreamConfig{Provider: u.Provider, Model: u.Model})
		}
		s.Endpoints = append(s.Endpoints, v)
		selection := control.SelectionSummary{Endpoint: ep.ID, Default: ep.Default, FinishingSessions: map[string]int64{}}
		if hasSelection {
			selection.Current = current.ProviderID
			selection.Generation = strconv.FormatInt(current.Generation, 10)
			selection.SelectedAt = time.UnixMilli(current.SelectedAtMS).UTC().Format(time.RFC3339Nano)
			selection.FinishingSessions = p.dispatcher.router.FinishingSessions(ep.ID, current.ProviderID)
		}
		for _, initial := range startup {
			if initial.Selection.EndpointID == ep.ID {
				selection.ResetFrom = cloneStringPtr(initial.PreviousInvalid)
			}
		}
		// Legacy internal graphs have no policy/attempt count. Do not
		// invent a v5 routing object for that explicitly absent declaration.
		if ep.Attempts != 0 {
			compiled := graph.RoutePolicy()
			allocationShape := allocationCardsShape{}
			allocationRoute := false
			if compiled != nil {
				allocationShape = allocationCardsShapeFor(compiled.Policy(), compiled, ep.Route, now)
				allocationRoute = allocationShape.hasAllocation
			}
			if allocationRoute {
				// An allocation route has no single balanced global primary.
				// The tree branch replaces the old planar routing object; a
				// legacy route below keeps its original fields and bytes.
				//
				// The static shape check runs before any tree expansion. An
				// over-bound shape is reported truncated using only the tree-free
				// pin metadata, so the snapshot never materializes the giant
				// execution tree merely to discard it. A legal small branch still
				// expands once under the decision read lock.
				switch {
				case allocationShape.nodes > allocationProjectionMaxNodes:
					preview := allocationTruncatedPreview(now)
					if !candidate {
						if pin, ok := p.dispatcher.router.RoutingPinAtLocked(ep.ID); ok {
							preview.Pin = routingPinWire(pin)
						}
					}
					selection.Allocation = &preview
				case candidate && compiled != nil:
					preview := allocationPreviewForCards(graph, compiled, allocationShape, ep.Route, ep.Model, "", now, capacityEngine, p.dispatcher.health)
					selection.Allocation = &preview
				default:
					var observation session.RoutingObservation
					observed := false
					if !candidate {
						observation, observed = p.dispatcher.router.RoutingObservationAtLocked(ep.ID, now)
					}
					if observed && observation.Tree != nil {
						preview := allocationPreviewFromTree(graph, *observation.Tree, ep.Model, allocationPinProvider(observation.Pin), now, capacityEngine, p.dispatcher.health)
						preview.Pin = routingPinWire(observation.Pin)
						selection.Allocation = &preview
						break
					}
					// The route statically reaches allocation but this instant's
					// tree is unavailable. Keep that explicit rather than
					// publishing a flat legacy plan as if it were the tree.
					selection.Allocation = &control.AllocationPreview{
						State:     "unavailable",
						AsOf:      allocationInstant(now),
						Tree:      nil,
						Loads:     []control.AllocationLoad{},
						Decisions: []control.AllocationDecisionWire{},
						Pin:       routingPinWire(observation.Pin),
					}
				}
			} else {
				plan, _ := graph.Plan(ep.ID, now)
				routing := &control.SelectionRouting{Plan: previewPlanItems(plan), Attempts: ep.Attempts, Primary: control.RoutingPrimary{Provider: selection.Current, By: "plan"}, Unavailable: []control.RoutingUnavailable{}, ScheduleErrors: append([]routepolicy.ScheduleError{}, plan.Errors...)}
				observed := false
				if !candidate {
					if observation, ok := p.dispatcher.router.RoutingObservationAtLocked(ep.ID, now); ok {
						observed = true
						routing.Plan = previewPlanItems(observation.Plan)
						routing.NextChange = previewPlanChange(observation.NextChange)
						routing.ScheduleErrors = append([]routepolicy.ScheduleError{}, observation.Plan.Errors...)
						for _, unavailable := range observation.Unavailable {
							routing.Unavailable = append(routing.Unavailable, control.RoutingUnavailable{Provider: unavailable.Provider, Reason: unavailable.Reason})
						}
						if pin := observation.Pin; pin != nil {
							routing.Pin = routingPinWire(pin)
							if pin.Provider == selection.Current {
								routing.Primary.By = "pin"
							}
						}
					}
				}
				if !observed {
					next, _ := graph.NextPlanChange(ep.ID, now)
					routing.NextChange = previewPlanChange(next)
				}
				selection.Routing = routing
			}
		}
		s.Selections = append(s.Selections, selection)
	}
	if !candidate {
		// Capacity is sampled while the decision read lock is held, so scopes
		// and holds describe the same published graph as the rows above. The
		// candidate projection validates a future graph whose limits are not
		// installed yet, so it deliberately carries no live capacity block.
		var capacitySnapshot capacity.Snapshot
		if capacityEngine != nil {
			capacitySnapshot = capacityEngine.Snapshot(capacity.MaxSnapshotHolds)
		}
		s.Capacity = projectCapacitySnapshot(capacitySnapshot)
	}
	return s
}

func allocationPinProvider(pin *session.Pin) string {
	if pin == nil {
		return ""
	}
	return pin.Provider
}

func routingPinWire(pin *session.Pin) *control.RoutingPin {
	if pin == nil {
		return nil
	}
	out := &control.RoutingPin{Provider: pin.Provider, PinnedAt: pin.PinnedAt.UTC().Format(time.RFC3339Nano)}
	if pin.ExpiresAt != nil {
		out.ExpiresAt = ptrString(pin.ExpiresAt.UTC().Format(time.RFC3339Nano))
	}
	return out
}

func (p *SnapshotProducer) generateRoutingSnapshot(ctx context.Context, now time.Time) error {
	view, s := p.captureRoutingStatic(now)
	s.Sequence = strconv.FormatInt(p.sequence.Add(1), 10)
	data, err := p.store.ReadRoutingSnapshot(ctx, now.UnixMilli())
	// The grace window runs from this read's completion, never the tick start:
	// a slow failed read must not shorten an already-retained window.
	completed := p.graceTime()
	if err == nil {
		s = p.projectRoutingSnapshotHistory(view, s, data)
	} else if cached, ok := p.recentRoutingHistory(p.graceTime(), err); ok {
		s = replayRoutingHistory(s, cached.history, now)
	}
	if validateRoutingSnapshotMetadata(*p.loaded, view, p.configPath, s) != nil {
		unavailableRoutingData(&s)
	}
	bounded := boundRoutingSnapshot(s)
	switch {
	case err != nil:
		// An ordinary outage keeps the accepted cache for its bounded window.
		// A classified rejection is corruption or invalid aggregate metadata:
		// drop the cache so no later transient failure can mask it with old
		// history, and stay unavailable until a real read succeeds.
		if !snapshotHistoryGraceEligible(err) {
			p.forgetRoutingHistory()
		}
	case bounded.DataState == control.DataStateReady:
		p.rememberRoutingHistory(completed, routingHistoryFromSnapshot(*bounded))
	default:
		// A successful read rejected by metadata/history validation or the
		// byte bound drops the cache, so a following failure cannot revive
		// data this tick refused to publish.
		p.forgetRoutingHistory()
	}
	p.pubMu.Lock()
	if !p.draining {
		p.latest.Store(bounded)
	}
	p.pubMu.Unlock()
	return err
}

func (p *SnapshotProducer) graceTime() time.Time {
	if p.graceNow != nil {
		return p.graceNow()
	}
	return time.Now()
}

// replayRoutingHistory restores the accepted projection verbatim: sessions,
// requests, route stats, counts and truncation are exactly what the accepting
// tick published, so a stale binding never gains a fresh live allocation fact.
// Prior-day usage is dropped. Live-only allocation waits are not retained:
// a request may have been admitted or cancelled since the last successful read.
func replayRoutingHistory(s control.Snapshot, h routingHistory, now time.Time) control.Snapshot {
	s.DataState = control.DataStateReady
	s.Sessions = h.sessions
	s.RecentRequests = h.recentRequests
	s.RouteStats = h.routeStats
	s.RouteStatsWindowSeconds = h.routeStatsWindowSeconds
	s.Counts = h.counts
	s.UsageTodayUTC = h.usage
	if s.UsageTodayUTC != nil && s.UsageTodayUTC.Day != now.UTC().Format("2006-01-02") {
		s.UsageTodayUTC = nil
	}
	s.Truncated = h.truncated
	return s
}

// rememberRoutingHistory retains the latest accepted projection for the
// bounded failure grace window. generate is serialized by genMu.
func (p *SnapshotProducer) rememberRoutingHistory(completed time.Time, history routingHistory) {
	p.historyMu.Lock()
	p.history = &routingHistoryCache{at: completed, history: history}
	p.historyMu.Unlock()
}

func (p *SnapshotProducer) forgetRoutingHistory() {
	p.historyMu.Lock()
	p.history = nil
	p.historyMu.Unlock()
}

func (p *SnapshotProducer) recentRoutingHistory(decided time.Time, readErr error) (routingHistoryCache, bool) {
	if !snapshotHistoryGraceEligible(readErr) {
		return routingHistoryCache{}, false
	}
	p.historyMu.Lock()
	defer p.historyMu.Unlock()
	if p.history == nil {
		return routingHistoryCache{}, false
	}
	age := decided.Sub(p.history.at)
	// A negative or non-monotonic instant must never extend the window; fail
	// closed instead of refreshing it.
	if age < 0 || age > snapshotHistoryGrace {
		return routingHistoryCache{}, false
	}
	return *p.history, true
}

// snapshotHistoryGraceEligible separates an ordinary read outage, which may
// replay the last accepted history briefly, from a classified store failure.
// The producer returns only an internal timeout as a store code for a genuine
// read fault; an unclassified driver error (busy, closed pool, I/O) is an
// outage too, while malformed rows, a corrupt image, aggregate overflow and
// other validated rejections carry their own code and stay fail-closed without
// grace.
func snapshotHistoryGraceEligible(err error) bool {
	var se *store.Error
	return !errors.As(err, &se) || se.Code == store.CodeSnapshotTimeout
}

// The transaction ends before projection/serialization. Keep its error
// distinct from a complete candidate's history-dependent byte bound. The static
// (view, selection) facts were already captured atomically under the decision
// read lock; only the store history and serialization happen here, outside it.
func (p *SnapshotProducer) readRoutingSnapshotCandidate(ctx context.Context, now time.Time) (control.Snapshot, error) {
	view, s := p.captureRoutingStatic(now)
	return p.readRoutingSnapshotHistory(ctx, now, view, s)
}

// readRoutingSnapshotHistory projects the durable rows against the same frozen
// view the static capture used. The view is passed in explicitly so wait
// reachability and the session/request rows can never be judged against a
// newer publication.
func (p *SnapshotProducer) readRoutingSnapshotHistory(ctx context.Context, now time.Time, view *configured.View, s control.Snapshot) (control.Snapshot, error) {
	s.Sequence = strconv.FormatInt(p.sequence.Add(1), 10)
	data, err := p.store.ReadRoutingSnapshot(ctx, now.UnixMilli())
	if err != nil {
		return s, err
	}
	return p.projectRoutingSnapshotHistory(view, s, data), nil
}

// projectRoutingSnapshotHistory projects one already-read durable history onto
// the static tick. It performs no SQL, so a failed read can reuse the last
// successful data inside the grace window.
func (p *SnapshotProducer) projectRoutingSnapshotHistory(view *configured.View, s control.Snapshot, data store.RoutingSnapshotData) control.Snapshot {
	s.DataState = control.DataStateReady
	observations := p.dispatcher.router.Observations()
	observationIndex := make(map[string]int, len(observations))
	liveAllocations := make(map[string]*store.AllocationRecord, len(observations))
	for i, o := range observations {
		observationIndex[o.SessionHMAC+"\x00"+o.EndpointID] = i
		if o.AllocationRequestID != "" && o.Allocation != nil {
			// Request ids are globally unique; the session/endpoint prefix
			// makes a stale observation for another binding impossible.
			liveAllocations[o.SessionHMAC+"\x00"+o.EndpointID+"\x00"+o.AllocationRequestID] = o.Allocation
		}
	}
	// Generation comes from the request's own frozen admission metadata
	// below, never from the current selection: after a later pin moves the
	// route to generation 3, an older request's facts must still say 2.

	for _, b := range data.Bindings {
		v := control.RoutingSession{SessionHash: b.SessionHash, Endpoint: b.EndpointID, Provider: b.ProviderID, CreatedAt: time.UnixMilli(b.CreatedAtMS).UTC().Format(time.RFC3339Nano), LastActivityAt: time.UnixMilli(b.LastActivityAtMS).UTC().Format(time.RFC3339Nano)}
		v.Model = b.ModelID
		if i, ok := observationIndex[b.SessionHash+"\x00"+b.EndpointID]; ok {
			o := observations[i]
			if o.ProviderID == b.ProviderID {
				v.InflightRequests = o.Inflight
			}
			if o.AllocationRequestID != "" && o.Allocation != nil {
				// The router clears live allocation ownership whenever a new
				// turn takes the session, so this is the current request's
				// observation, not an older head's frozen path. If the same
				// request also has a durable record, the newer sequence wins
				// (equal sequences keep the live finalize_pending barrier).
				// The generation is the frozen admission generation copied
				// with the facts, not the endpoint's current pin/selection.
				record := o.Allocation
				if durable := data.Allocations[o.AllocationRequestID]; durable != nil {
					record = newestAllocationRecord(durable, record)
				}
				v.Allocation = allocationObservationFromRecord(record, o.AllocationGeneration)
			}
		}
		s.Sessions = append(s.Sessions, v)
	}
	sort.Slice(s.Sessions, func(i, j int) bool {
		a, b := s.Sessions[i], s.Sessions[j]
		at, _ := time.Parse(time.RFC3339Nano, a.LastActivityAt)
		bt, _ := time.Parse(time.RFC3339Nano, b.LastActivityAt)
		if !at.Equal(bt) {
			return at.After(bt)
		}
		if a.SessionHash != b.SessionHash {
			return a.SessionHash < b.SessionHash
		}
		return a.Endpoint < b.Endpoint
	})
	if len(s.Sessions) > maxSnapshotSessions {
		s.Sessions = s.Sessions[:maxSnapshotSessions]
	}
	for _, r := range data.RouteStats {
		s.RouteStats = append(s.RouteStats, control.RouteStats{Endpoint: r.EndpointID, Provider: r.ProviderID, Model: r.ModelID, Requests: r.Requests, UsageCompleteRequests: r.UsageCompleteRequests, PromptTokens: r.PromptTokens, CachedTokens: r.CachedTokens, SpeedRequests: r.SpeedRequests, SpeedOutputTokens: r.SpeedOutputTokens, GenerationMS: r.GenerationMS, AnswerSpeedRequests: r.AnswerSpeedRequests, AnswerSpeedOutputTokens: r.AnswerSpeedOutputTokens, AnswerGenerationMS: r.AnswerGenerationMS})
	}
	s.RouteStatsWindowSeconds = data.RouteStatsWindowSeconds
	for _, r := range data.RecentRequests {
		allocation := data.Allocations[r.RequestID]
		if live := liveAllocations[r.SessionHash+"\x00"+r.EndpointID+"\x00"+r.RequestID]; live != nil {
			allocation = newestAllocationRecord(allocation, live)
		}
		s.RecentRequests = append(s.RecentRequests, routingRequestWithAllocation(r, allocation))
	}

	s.AllocationWaiting = allocationWaitingProjection(observations, data.Allocations, view.Graph())
	s.Counts = control.Counts{SessionsTotal: jsSafeInt(data.SessionsTotal), RequestsRetainedTotal: jsSafeInt(data.RequestsRetainedTotal)}
	s.Truncated = control.Truncated{Sessions: data.SessionsTotal > int64(len(s.Sessions)), Requests: data.RequestsRetainedTotal > int64(len(s.RecentRequests))}
	s.Truncated.RouteStats = data.RouteStatsTruncated
	// A cold incremental-usage cache, or a failed tick's retained history whose
	// day is no longer today, reports no day at all. Publishing a zero-valued
	// usage block would mislabel it; omit the field like an unavailable read.
	if !data.UsageTodayOmitted && data.UsageDay != "" {
		s.UsageTodayUTC = &control.UsageToday{Day: data.UsageDay, Coverage: coverageRetained, Providers: []control.ProviderStats{}}
		for _, v := range data.Providers {
			stats := control.ProviderStats{Provider: v.ProviderID, Requests: v.Requests, Errors: v.Errors, CompleteUsageRequests: v.CompleteUsageRequests, UnknownUsageRequests: v.UnknownUsageRequests}
			if v.CompleteUsageRequests > 0 {
				stats.PromptTokens = jsSafeInt(v.PromptTokens)
				stats.CachedTokens = jsSafeInt(v.CachedTokens)
				stats.OutputTokens = jsSafeInt(v.OutputTokens)
			}
			if v.CompleteUsageRequests > 0 && v.PromptTokens > 0 {
				ratio := float64(v.CachedTokens) / float64(v.PromptTokens)
				stats.CacheHitRate = &ratio
			}
			s.UsageTodayUTC.Providers = append(s.UsageTodayUTC.Providers, stats)
		}
	}
	return s
}

// Omit optional allocation observations that do not fit; never publish a
// partial base aggregate or alter the admission/queue state.
func boundRoutingSnapshot(s control.Snapshot) *control.Snapshot {
	size, err := fitProviderCapabilities(&s)
	if err != nil || !validRoutingHistory(s) || size > control.MaxSnapshotBytes && !fitSnapshotAllocations(&s, size-control.MaxSnapshotBytes) {
		unavailableRoutingData(&s)
	}
	return &s
}

func fitProviderCapabilities(s *control.Snapshot) (int, error) {
	raw, err := json.Marshal(s)
	if err == nil && len(raw) > control.MaxSnapshotBytes {
		// Provider model capabilities are outside the static budget. Shed
		// evidence first, then effective flags, before touching legacy history.
		clearProviderCapabilityEvidence(s)
		raw, err = json.Marshal(s)
		if err == nil && len(raw) > control.MaxSnapshotBytes {
			clearProviderCapabilities(s)
			raw, err = json.Marshal(s)
		}
	}
	return len(raw), err
}

func clearProviderCapabilities(s *control.Snapshot) {
	for i := range s.Providers {
		for j := range s.Providers[i].Models {
			s.Providers[i].Models[j].Capabilities = nil
		}
	}
}

// clearProviderCapabilityEvidence drops only the optional refreshed upstream
// metadata for the wire budget. The effective tools/images/reasoning flags are
// tiny current-Core facts and remain available; the GUI renders the omitted
// optional fields as unknown.
func clearProviderCapabilityEvidence(s *control.Snapshot) {
	for i := range s.Providers {
		for j := range s.Providers[i].Models {
			c := s.Providers[i].Models[j].Capabilities
			if c == nil {
				continue
			}
			c.ImageUpstream = nil
			c.InputModalities = nil
			c.OutputModalities = nil
			c.RefreshedAt = nil
			c.FailedAt = nil
			c.RefreshError = ""
		}
	}
}

func fitSnapshotAllocations(s *control.Snapshot, excess int) bool {
	s.Sessions = slices.Clone(s.Sessions)
	s.RecentRequests = slices.Clone(s.RecentRequests)
	remove := func(observation **control.AllocationObservation) {
		if *observation != nil && excess > 0 {
			if raw, err := json.Marshal(*observation); err == nil {
				excess -= len(`,"allocation":`) + len(raw)
				*observation = nil
			}
		}
	}
	for i := len(s.RecentRequests) - 1; i >= 0 && excess > 0; i-- {
		remove(&s.RecentRequests[i].Allocation)
	}
	for i := len(s.Sessions) - 1; i >= 0 && excess > 0; i-- {
		remove(&s.Sessions[i].Allocation)
	}
	return excess <= 0
}

func unavailableRoutingData(s *control.Snapshot) {
	s.DataState = control.DataStateUnavailable
	// An unavailable snapshot omits the wait collection instead of publishing
	// a stale or empty-looking list.
	s.AllocationWaiting = nil
	s.Sessions = []control.RoutingSession{}
	s.RecentRequests = []control.RoutingRequest{}
	s.RouteStats = []control.RouteStats{}
	s.RouteStatsWindowSeconds = 900
	s.Counts = control.Counts{}
	s.UsageTodayUTC = nil
	s.Truncated = control.Truncated{}
}
