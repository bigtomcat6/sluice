package health

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"sluice/internal/upstream"
)

func TestCoolingReadOnlyDoesNotMutateTracker(t *testing.T) {
	now := time.Unix(100000, 0)
	tracker := NewTracker(Options{Now: func() time.Time { return now }})
	tracker.ReplaceProviders(map[string]string{"p": "cfg"})
	id := tracker.Identity("cfg", "p", "m", "synthetic")
	finishFailure(tracker.Begin(id), upstream.FailureTemporary, upstream.ScopeCandidate, upstream.PenaltyT30, "")
	tracker.mu.Lock()
	used, sequence, clock := tracker.used, tracker.sequence, tracker.lastObserved
	before, _ := json.Marshal(tracker.entries[id.digest].buckets)
	tracker.mu.Unlock()
	read := tracker.CoolingReadOnly("cfg", "p", "m")
	if read == nil || !read.Equal(now.Add(30*time.Second)) {
		t.Fatal("cooling observation missing")
	}
	*read = time.Time{}
	now = now.Add(time.Hour)
	if tracker.CoolingReadOnly("cfg", "p", "m") != nil || tracker.CoolingReadOnly("other", "p", "m") != nil {
		t.Fatal("stale cooling must not be returned")
	}
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	after, _ := json.Marshal(tracker.entries[id.digest].buckets)
	if used != tracker.used || sequence != tracker.sequence || clock != tracker.lastObserved || !reflect.DeepEqual(before, after) {
		t.Fatal("preview touched LRU, time or buckets")
	}
}

func TestCoolingReadOnlyCredentialScopeWithoutModelObservation(t *testing.T) {
	now := time.Unix(100000, 0)
	tracker := NewTracker(Options{Now: func() time.Time { return now }})
	tracker.ReplaceProviders(map[string]string{"p": "cfg"})
	id := tracker.Identity("cfg", "p", "observed-model", "synthetic")
	for i := 0; i < 2; i++ {
		finishFailure(tracker.Begin(id), upstream.FailureCredential, upstream.ScopeCredential, upstream.PenaltyA300, "")
	}
	until := tracker.CoolingReadOnly("cfg", "p", "unobserved-model")
	if until == nil || !until.Equal(now.Add(300*time.Second)) {
		t.Fatal("known credential cooling applies to models with no candidate entry")
	}
}
