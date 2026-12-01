package journal

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"sluice/internal/privacy"
)

// TestJournalRecordsReuseFactsOnly proves the masking record exposes the reuse
// count and the source detector's fixed identity without ever retaining the
// reused text, a value or a position.
func TestJournalRecordsReuseFactsOnly(t *testing.T) {
	const oldText = "employee Alice Example"
	current := &fakeDetector{identity: privacy.ModelIdentity{ModelSHA256: strings.Repeat("a", 64), DetectorVersion: "guard-v1", Target: "darwin-arm64"}}
	other := &fakeDetector{
		identity: privacy.ModelIdentity{ModelSHA256: strings.Repeat("b", 64), DetectorVersion: "filter-v1", Target: "darwin-arm64"},
		cached:   map[string][]privacy.Found{oldText: {{Start: 9, End: 22, Label: "private_person"}}},
	}
	p := newPipelineWithDetectors(t, func(s *privacy.Settings) {
		s.Personal = true
		s.ModelEnabled = true
	}, current, other)
	j, _ := openTestJournal(t, Options{})
	meta := testMeta()
	ticket := j.Begin(meta, p.policy)
	prep := p.prepareMasked(t, meta, chatBody(oldText))
	ticket.Prepared(prep)
	prep.Close()
	ticket.Finish(Outcome{FinishedAt: meta.StartedAt, DispatchAttempted: true})
	record, err := j.Get(context.Background(), meta.RequestID)
	if err != nil {
		t.Fatalf("case=journal-reuse-get code=%s", codeOf(t, err))
	}
	if record.ReusedTexts != 1 || record.ReusedModelArtifact == nil || *record.ReusedModelArtifact != other.identity {
		t.Fatalf("case=journal-reuse-facts count=%d", record.ReusedTexts)
	}
	if record.ModelArtifact == nil || *record.ModelArtifact != current.identity {
		t.Fatal("case=journal-reuse-current-identity")
	}
	encoded, err := json.Marshal(record)
	if err != nil {
		t.Fatal("case=journal-reuse-marshal")
	}
	if strings.Contains(string(encoded), oldText) || strings.Contains(string(encoded), "Alice") {
		t.Fatal("case=journal-reuse-text-leaked")
	}
	if len(record.Values) == 0 || record.Values[0].Placeholder == "" {
		t.Fatal("case=journal-reuse-hit-missing")
	}
}
