package store

import "testing"

// Complete counters classify every candidate, so known+unknown must equal the
// candidate count even when the counter is a weighted aggregate. The GUI and
// native decoders reject any complete metric that reports a known sample total
// different from its candidate total.
func TestUsageWeightedCompleteCountsKeepKnownSamplesEqualCandidates(t *testing.T) {
	var a usageWeightedAccumulator
	parent := usageParentFact{
		Logical: 3, Completed: 2, Failed: 1,
		RetryCandidate: 2, RetryDecided: 1, RetrySucceeded: 0, RetryUnknown: 1,
	}
	units := []usageUnitFact{{
		DispatchCandidates: 3, DispatchConfirmed: 2, DispatchFalse: 1,
		AttemptCandidates: 2, AttemptFailed: 1,
	}}
	if err := a.addGroup(parent, units, 1); err != nil {
		t.Fatal(err)
	}
	m := a.metrics()
	for name, metric := range map[string]UsageMetric{
		"logical_requests":   m.LogicalRequests,
		"completed":          m.Completed,
		"failed":             m.Failed,
		"retry_unknown":      m.RetryUnknown,
		"dispatch_confirmed": m.DispatchConfirmed,
		"dispatch_false":     m.DispatchFalse,
		"dispatch_unknown":   m.DispatchUnknown,
		"attempt_failed":     m.AttemptFailed,
	} {
		if metric.KnownSamples == nil || metric.CandidateSamples == nil || metric.UnknownSamples == nil {
			t.Fatalf("%s samples = %+v", name, metric)
		}
		if *metric.KnownSamples+*metric.UnknownSamples != *metric.CandidateSamples {
			t.Fatalf("%s known=%v unknown=%v candidate=%v", name, *metric.KnownSamples, *metric.UnknownSamples, *metric.CandidateSamples)
		}
	}
	if *m.LogicalRequests.KnownSamples != 3 || *m.LogicalRequests.UnknownSamples != 0 {
		t.Fatalf("logical complete samples = %+v", m.LogicalRequests)
	}
}
