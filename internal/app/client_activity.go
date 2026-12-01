package app

import (
	"context"
	"sluice/internal/control"
	"regexp"
	"sync"
	"time"
)

var clientRequestID = regexp.MustCompile(`^[a-f0-9]{32}$`)

type clientTicketKey struct{}
type activityRecord struct {
	ordinal uint64
	value   control.ClientActivity
}
type ClientActivityCollector struct {
	mu             sync.Mutex
	epoch, started string
	now            func() time.Time
	sequence       uint64
	records        map[string]activityRecord
}
type ClientTicket struct {
	collector *ClientActivityCollector
	client    string
	ordinal   uint64
	finished  bool
}

func NewClientActivityCollector(epoch string, started time.Time, now func() time.Time) *ClientActivityCollector {
	if now == nil {
		now = time.Now
	}
	return &ClientActivityCollector{epoch: epoch, started: started.UTC().Format(time.RFC3339Nano), now: now, records: map[string]activityRecord{}}
}
func (c *ClientActivityCollector) ObserveStart(client string) *ClientTicket {
	if client != "opencode" {
		client = "unattributed"
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sequence++
	c.records[client] = activityRecord{c.sequence, control.ClientActivity{Client: client, LastSeenAt: c.now().UTC().Format(time.RFC3339Nano), LastAdmission: "rejected", LastOutcome: "inflight"}}
	return &ClientTicket{collector: c, client: client, ordinal: c.sequence}
}
func (t *ClientTicket) Accept(id, endpoint string) {
	if t == nil {
		return
	}
	c := t.collector
	c.mu.Lock()
	defer c.mu.Unlock()
	r := c.records[t.client]
	if r.ordinal != t.ordinal || t.finished {
		return
	}
	r.value.LastAdmission = "accepted"
	if clientRequestID.MatchString(id) {
		r.value.LastRequestID = &id
	}
	if endpoint != "" && historyID.MatchString(endpoint) {
		r.value.LastEndpoint = &endpoint
	}
	c.records[t.client] = r
}
func (t *ClientTicket) Endpoint(endpoint string) {
	if t == nil || !historyID.MatchString(endpoint) {
		return
	}
	c := t.collector
	c.mu.Lock()
	defer c.mu.Unlock()
	r := c.records[t.client]
	if r.ordinal == t.ordinal && !t.finished {
		r.value.LastEndpoint = &endpoint
		c.records[t.client] = r
	}
}
func (t *ClientTicket) Finish(outcome string) {
	if t == nil {
		return
	}
	switch outcome {
	case "inflight", "completed", "failed", "cancelled", "interrupted", "unknown":
	default:
		outcome = "unknown"
	}
	c := t.collector
	c.mu.Lock()
	defer c.mu.Unlock()
	if t.finished {
		return
	}
	t.finished = true
	r := c.records[t.client]
	if r.ordinal == t.ordinal {
		r.value.LastOutcome = outcome
		c.records[t.client] = r
	}
}
func (c *ClientActivityCollector) Snapshot() control.ClientActivityReport {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := control.ClientActivityReport{ServerEpoch: c.epoch, StartedAt: c.started, Clients: []control.ClientActivity{}}
	for _, name := range []string{"opencode", "unattributed"} {
		if r, ok := c.records[name]; ok {
			v := r.value
			if v.LastRequestID != nil {
				id := *v.LastRequestID
				v.LastRequestID = &id
			}
			if v.LastEndpoint != nil {
				ep := *v.LastEndpoint
				v.LastEndpoint = &ep
			}
			out.Clients = append(out.Clients, v)
		}
	}
	return out
}
func clientTicket(ctx context.Context) *ClientTicket {
	t, _ := ctx.Value(clientTicketKey{}).(*ClientTicket)
	return t
}
