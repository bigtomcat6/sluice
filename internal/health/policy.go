package health

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"sluice/internal/upstream"
)

// t30, c60 and a300 are fixed tiers. Only R consumes Retry-After.
const (
	t30Duration  = 30 * time.Second
	c60Duration  = 60 * time.Second
	a300Duration = 300 * time.Second
	recentWindow = 60 * time.Second
)

// Cooldown parses at most one trimmed Retry-After value. It is used only for a
// validated RateLimit failure; the HTTP status parameter is retained for the
// existing call boundary and never grants a different tier.
func Cooldown(status int, raw string, now time.Time) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 128 {
		return t30Duration
	}
	seconds := int64(30)
	if n, e := strconv.ParseUint(raw, 10, 63); e == nil {
		seconds = int64(n)
	} else if stamp, e := http.ParseTime(raw); e == nil {
		delta := stamp.Sub(now)
		seconds = int64(delta / time.Second)
		if delta > 0 && delta%time.Second != 0 {
			seconds++
		}
	} else {
		return t30Duration
	}
	return time.Duration(max(int64(1), min(int64(300), seconds))) * time.Second
}

func penaltyDuration(penalty upstream.Penalty, raw string, now time.Time) time.Duration {
	switch penalty {
	case upstream.PenaltyT30:
		return t30Duration
	case upstream.PenaltyR:
		return Cooldown(http.StatusTooManyRequests, raw, now)
	case upstream.PenaltyC60:
		return c60Duration
	case upstream.PenaltyA300:
		return a300Duration
	default:
		return 0
	}
}

// noteOrdinary400 retains one plain request-shaped 400 per distinct inbound
// session inside the recent window. It reports whether at least three distinct
// sessions are retained, which is the only condition that cools a candidate.
// Same-session repeats refresh their instant instead of counting again, and the
// count depends only on completion instants: an intervening success does not
// erase the episode.
func noteOrdinary400(e *entry, now time.Time, digest string, sequence uint64) bool {
	if e == nil || digest == "" {
		return false
	}
	keep := e.ordinary400[:0]
	for _, ev := range e.ordinary400 {
		if now.Sub(ev.at) <= recentWindow {
			keep = append(keep, ev)
		}
	}
	e.ordinary400 = keep
	for i := range e.ordinary400 {
		if e.ordinary400[i].digest != digest {
			continue
		}
		e.ordinary400[i].at, e.ordinary400[i].sequence = now, sequence
		return len(e.ordinary400) >= 3
	}
	if len(e.ordinary400) >= maxOrdinary400Sessions {
		oldest := 0
		for i := range e.ordinary400 {
			if e.ordinary400[i].at.Before(e.ordinary400[oldest].at) {
				oldest = i
			}
		}
		e.ordinary400 = append(e.ordinary400[:oldest], e.ordinary400[oldest+1:]...)
	}
	e.ordinary400 = append(e.ordinary400, ordinary400Evidence{digest: digest, at: now, sequence: sequence})
	return len(e.ordinary400) >= 3
}

// applyOrdinary400Penalty applies the fixed T30 batch cooldown. The threshold
// is wall-clock batch evidence, not a dispatch-ordered terminal, so it bypasses
// the per-class sequence fence: a newer failure must not suppress a batch whose
// third distinct session finishes later. A covering success must also reach the
// newest contributing dispatch to clear this batch's cooldown.
func applyOrdinary400Penalty(e *entry, now time.Time) {
	if e == nil {
		return
	}
	class := e.classes[upstream.FailureTemporary]
	if class == nil {
		class = &classState{}
		e.classes[upstream.FailureTemporary] = class
	}
	for _, ev := range e.ordinary400 {
		class.ordinary400RecoveryFloor = max(class.ordinary400RecoveryFloor, ev.sequence)
	}
	class.ordinary400Until = now.Add(t30Duration)
}

// applyFailure counts ambiguous client 403s in completion order, but a
// covering success fences off any failures dispatched before that recovery.
func applyFailure(e *entry, sequence uint64, now time.Time, r Result, client403 bool) {
	if e == nil || sequence == 0 || r.Failure.Class < upstream.FailureUnknown401 || r.Failure.Class > upstream.FailureQuota {
		return
	}
	class := e.classes[r.Failure.Class]
	if class == nil {
		class = &classState{}
		e.classes[r.Failure.Class] = class
	}
	if (!client403 && sequence < class.fence) || (client403 && sequence <= class.recoveredThrough) {
		return
	}
	class.fence = max(class.fence, sequence)
	keep := class.terminals[:0]
	for _, at := range class.terminals {
		if now.Sub(at) <= recentWindow {
			keep = append(keep, at)
		}
	}
	if client403 {
		// The current failure needs at most one additional terminal. Only
		// consume a pending rejection if it actually enters the two-instant window.
		if p := latestPendingClientRejection(e, now, class.recoveredThrough); p != nil &&
			(len(keep) == 0 || !p.pendingAt.Before(keep[len(keep)-1])) {
			keep = append(keep, p.pendingAt)
			p.pendingAt, p.pendingSeq = time.Time{}, 0
		}
	}
	class.terminals = append(keep, now)
	if len(class.terminals) > 2 {
		class.terminals = class.terminals[len(class.terminals)-2:]
	}

	duration := time.Duration(0)
	switch r.Failure.Penalty {
	case upstream.PenaltyC60, upstream.PenaltyA300:
		if class.recovery || len(class.terminals) >= 2 {
			class.recovery = true
			duration = penaltyDuration(r.Failure.Penalty, r.RetryAfter, now)
		}
	default:
		duration = penaltyDuration(r.Failure.Penalty, r.RetryAfter, now)
	}
	if duration > 0 {
		// Every effective cooling tier retains its recovery marker until a
		// covering success or identity invalidation, so expiry cannot release
		// concurrent probes.
		class.recovery = true
		if until := now.Add(duration); until.After(class.until) {
			class.until = until
		}
	}
}

// ambiguousClient403 reports whether one observed 403 belongs to the finite set
// whose meaning does not prove a shared credential or account failure: a bare
// HTTP 403 status, or the exact native permission denials whose cause can be
// specific to the caller. Explicit credential/account 403 meanings, HTTP 200
// native envelopes and every other status keep their existing shared handling.
func ambiguousClient403(r Result, f upstream.Failure) bool {
	return r.Status == http.StatusForbidden &&
		f.Class == upstream.FailureUnknown403 &&
		f.Scope == upstream.ScopeCandidate &&
		(f.Ambiguous403 || f.Evidence == upstream.EvidenceHTTPStatus)
}

// latestClientEvent is the record's most recent observed event and therefore
// the only safe eviction order when the bounded evidence set is full.
func latestClientEvent(c clientEvidence) time.Time {
	if c.successAt.After(c.rejectionAt) {
		return c.successAt
	}
	return c.rejectionAt
}

// clientEvidenceFor returns this scope's record for one client, allocating a
// bounded slot when needed. When full, a record with no live success is
// replaced before any record that still proves a healthy peer, oldest first.
func clientEvidenceFor(e *entry, digest string, now time.Time) *clientEvidence {
	if e == nil || digest == "" {
		return nil
	}
	for i := range e.clients {
		if e.clients[i].digest == digest {
			return &e.clients[i]
		}
	}
	if len(e.clients) < maxClientEvidence {
		e.clients = append(e.clients, clientEvidence{digest: digest})
		return &e.clients[len(e.clients)-1]
	}
	oldest := -1
	oldestStale := -1
	for i := range e.clients {
		rec := &e.clients[i]
		if rec.successSeq == 0 || rec.successSeq <= rec.rejectionSeq || now.Sub(rec.successAt) > recentWindow {
			if oldestStale < 0 || latestClientEvent(*rec).Before(latestClientEvent(e.clients[oldestStale])) {
				oldestStale = i
			}
		}
		if oldest < 0 || latestClientEvent(*rec).Before(latestClientEvent(e.clients[oldest])) {
			oldest = i
		}
	}
	if oldestStale >= 0 {
		oldest = oldestStale
	}
	e.clients[oldest] = clientEvidence{digest: digest}
	return &e.clients[oldest]
}

// noteClientRejection records one ambiguous 403 in observation (ticket
// sequence) order. A rejection newer than this client's recorded success
// invalidates that success in the same step, so a stale success from one client
// can never keep hiding a later rejection from another. An older rejection that
// finished behind a newer observed success is disproven and is not retained.
// pending marks a genuine rejection that was suppressed only because a healthy
// peer existed; it may join the existing two-terminal threshold once no healthy
// peer remains.
func noteClientRejection(e *entry, now time.Time, sequence uint64, digest string, pending bool) bool {
	if e == nil || digest == "" {
		return false
	}
	rec := clientEvidenceFor(e, digest, now)
	if rec == nil {
		return false
	}
	if sequence == 0 || sequence < rec.successSeq {
		return false
	}
	if sequence > rec.rejectionSeq {
		rec.rejectionAt, rec.rejectionSeq = now, sequence
	}
	// Recovery invalidates penalty evidence, not the client's ordering marker.
	if pending && sequence > rec.pendingSeq {
		class := e.classes[upstream.FailureUnknown403]
		if class == nil || sequence > class.recoveredThrough {
			rec.pendingAt, rec.pendingSeq = now, sequence
		}
	}
	return true
}

// recordClientSuccess keeps the most recent verified business success for one
// inbound client in this entry's candidate or credential scope. A success older
// than an already observed rejection cannot be restored, and a success newer
// than this client's own rejection clears that disproven evidence.
func recordClientSuccess(e *entry, now time.Time, sequence uint64, digest string) {
	if e == nil || digest == "" || sequence == 0 {
		return
	}
	rec := clientEvidenceFor(e, digest, now)
	if rec == nil || sequence < rec.successSeq || sequence < rec.rejectionSeq {
		return
	}
	rec.successAt, rec.successSeq = now, sequence
	if rec.pendingSeq < sequence {
		rec.pendingAt, rec.pendingSeq = time.Time{}, 0
	}
}

// otherClientSuccess reports whether a different inbound client has a verified
// business success in this scope within the rolling evidence window. A success
// that is older than that client's own newest rejection never vouches for the
// target.
func otherClientSuccess(e *entry, now time.Time, digest string) bool {
	if e == nil || digest == "" {
		return false
	}
	for _, rec := range e.clients {
		if rec.digest == digest || rec.successSeq == 0 || rec.successSeq <= rec.rejectionSeq {
			continue
		}
		if now.Sub(rec.successAt) <= recentWindow {
			return true
		}
	}
	return false
}

func latestPendingClientRejection(e *entry, now time.Time, recoveredThrough uint64) *clientEvidence {
	var latest *clientEvidence
	for i := range e.clients {
		rec := &e.clients[i]
		if rec.pendingSeq <= recoveredThrough || now.Sub(rec.pendingAt) > recentWindow {
			continue
		}
		if latest == nil || rec.pendingAt.After(latest.pendingAt) {
			latest = rec
		}
	}
	return latest
}

func applyRecovery(e *entry, mask upstream.ClassMask, sequence uint64) {
	if e == nil || mask == 0 || sequence == 0 {
		return
	}
	for class := upstream.FailureUnknown401; class <= upstream.FailureQuota; class++ {
		if mask&(1<<uint(class)) == 0 {
			continue
		}
		state := e.classes[class]
		if state == nil {
			state = &classState{}
			e.classes[class] = state
		}
		if sequence < state.fence {
			continue
		}
		// The terminal fence is recorded even before the class has any failure,
		// so a late first failure cannot overwrite this newer success.
		state.fence = sequence
		if class == upstream.FailureUnknown403 {
			state.recoveredThrough = sequence
			for i := range e.clients {
				if rec := &e.clients[i]; rec.pendingSeq <= sequence {
					rec.pendingAt, rec.pendingSeq = time.Time{}, 0
				}
			}
		}
		state.terminals = nil
		state.until = time.Time{}
		state.recovery = false
		if sequence >= state.ordinary400RecoveryFloor {
			state.ordinary400Until = time.Time{}
			state.ordinary400RecoveryFloor = 0
		}
	}
}

func activeUntil(now time.Time, entries ...*entry) (time.Time, bool) {
	var until time.Time
	for _, e := range entries {
		if until2, ok := entryUntil(e, now); ok && until2.After(until) {
			until = until2
		}
	}
	return until, !until.IsZero()
}

func entryUntil(e *entry, now time.Time) (time.Time, bool) {
	if e == nil {
		return time.Time{}, false
	}
	var until time.Time
	for _, class := range e.classes {
		if now.Before(class.until) && class.until.After(until) {
			until = class.until
		}
		if now.Before(class.ordinary400Until) && class.ordinary400Until.After(until) {
			until = class.ordinary400Until
		}
	}
	return until, !until.IsZero()
}

func hasRecovery(e *entry) bool {
	if e == nil {
		return false
	}
	for _, class := range e.classes {
		if class.recovery || !class.ordinary400Until.IsZero() {
			return true
		}
	}
	return false
}
