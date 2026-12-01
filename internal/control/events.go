package control

import (
	"net/http"
	"time"
)

// serveEvents streams the latest complete snapshot as `event: snapshot`, then
// each newly generated snapshot. It never replays history and never reads the
// database. Each connection polls only the immutable cache, so a slow client
// cannot delay the producer, the data path or another subscriber.
//
// Deadline support is proven before the SSE response is claimed or a subscriber
// slot is reserved. There is no separate unbounded header flush: the immediate
// first snapshot frame's synchronous, deadline-bounded write and flush commit
// the response.
func (h *Handler) serveEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		h.writeError(w, http.StatusInternalServerError, "streaming_unsupported")
		return
	}
	controller := http.NewResponseController(w)
	if err := controller.SetWriteDeadline(time.Now().Add(h.effectiveWriteLimit())); err != nil {
		// A writer without an enforceable deadline could block the handler
		// forever, so it fails closed with an ordinary bounded error before any
		// SSE header, 200, flush or subscriber reservation.
		h.writeError(w, http.StatusInternalServerError, "streaming_unsupported")
		return
	}
	if h.subscribers.Add(1) > maxSubscribers {
		h.subscribers.Add(-1)
		h.writeError(w, http.StatusTooManyRequests, "too_many_subscribers")
		return
	}
	defer h.subscribers.Add(-1)

	// Headers are only committed by the first frame write, so an unavailable
	// snapshot never leaves a dangling 200/event-stream response.
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Connection", "keep-alive")

	last := ""
	if !h.publish(w, flusher, r, &last) {
		return
	}

	pollEvery := h.pollEvery
	if pollEvery <= 0 {
		pollEvery = defaultPollEvery
	}
	ticker := time.NewTicker(pollEvery)
	defer ticker.Stop()
	var draining <-chan struct{}
	if h.core != nil {
		draining = h.core.Draining
	}
	final := func() {
		if draining != nil {
			select {
			case <-draining:
				if h.publish(w, flusher, r, &last) {
					writeFrame(w, flusher, []byte("event: core_draining\ndata: {\"state\":\"draining\"}\n\n"), h.effectiveWriteLimit())
				}
			default:
			}
		}
	}
	for {
		select {
		case <-r.Context().Done():
			final()
			return
		case <-draining:
			final()
			return
		case <-ticker.C:
			if !h.publish(w, flusher, r, &last) {
				return
			}
		}
	}
}

// effectiveWriteLimit returns the configured per-write deadline bound, falling
// back to the fixed default for a Handler built outside NewHandler.
func (h *Handler) effectiveWriteLimit() time.Duration {
	if h.writeLimit <= 0 {
		return defaultWriteLimit
	}
	return h.writeLimit
}

// publish writes the current snapshot if it is newer than the last one sent.
// A missing snapshot (not yet generated) is not an error: the connection keeps
// waiting. It returns false when the connection must be dropped.
func (h *Handler) publish(w http.ResponseWriter, flusher http.Flusher, r *http.Request, last *string) bool {
	snapshot, err := h.source.Latest(r.Context())
	if err != nil {
		return true
	}
	if snapshot.Sequence == *last {
		return true
	}
	blob, err := marshalSnapshotForClient(snapshot, CapacityEstimateRequested(r))
	if err != nil {
		return false
	}
	frame := make([]byte, 0, len(blob)+len("event: snapshot\ndata: \n\n"))
	frame = append(frame, "event: snapshot\ndata: "...)
	frame = append(frame, blob...)
	frame = append(frame, '\n', '\n')
	if !writeFrame(w, flusher, frame, h.effectiveWriteLimit()) {
		return false
	}
	*last = snapshot.Sequence
	return true
}

// writeFrame performs one synchronous, bounded SSE write. It sets the
// connection write deadline before writing and clears it afterwards. A writer
// that does not support write deadlines is dropped before any asynchronous use,
// and the ResponseWriter is never touched after the handler returns.
func writeFrame(w http.ResponseWriter, flusher http.Flusher, frame []byte, limit time.Duration) bool {
	if limit <= 0 {
		limit = defaultWriteLimit
	}
	controller := http.NewResponseController(w)
	if err := controller.SetWriteDeadline(time.Now().Add(limit)); err != nil {
		// Without a synchronously enforceable deadline a stalled write could
		// pin the handler forever, so this stream is rejected.
		return false
	}
	if _, err := w.Write(frame); err != nil {
		return false
	}
	flusher.Flush()
	// Clear the deadline so an idle connection between frames is not torn down.
	if err := controller.SetWriteDeadline(time.Time{}); err != nil {
		return false
	}
	return true
}
