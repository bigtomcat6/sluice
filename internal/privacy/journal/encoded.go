package journal

import (
	"encoding/json"
	"sluice/internal/privacy"
)

// Leave room for the small GET/List wire envelope (including a cursor), the
// JSONL newline, and late Finish fields when Prepared first bounds its rows.
// At final publication all late fields, including payload availability, are
// already set. Aggregation lives outside the wire Record and is included here.
const recordEnvelopeReserve = 4096

// boundRecordValues encodes each candidate row once, never a growing full
// record. Dropping whole rows preserves canonical replacement identity. Counts
// and agg were computed from the complete hit list before this detail-only cut.
func boundRecordValues(record *Record) {
	values := record.Values
	record.Values = nil
	line := diskLine{Version: diskLineVersion, Kind: lineKindRecord, Record: record}
	if !record.agg.empty() {
		line.Agg = &record.agg
	}
	envelope, err := json.Marshal(line)
	remaining := maxLineBytes - recordEnvelopeReserve - len(envelope)
	retained := 0
	if err == nil {
		for _, hit := range values {
			if retained >= maxRecordValues {
				break
			}
			row, err := json.Marshal(hit)
			if err != nil || len(row)+1 > remaining {
				break
			}
			remaining -= len(row) + 1
			retained++
		}
	}
	record.Values = append([]privacy.Hit(nil), values[:retained]...)
	record.ExtraValues += len(values) - retained
	record.Truncated = record.Truncated || retained < len(values)
}
