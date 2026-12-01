package journal

// DetailStats is the read-only memory accounting of the bounded detail store.
// It reports counts and charged bytes only: no record ID, fragment, original or
// request content. The values are the same accounting detailSnapshot exposes to
// tests, so the two can never disagree.
type DetailStats struct {
	Records int
	Snips   int
	Bodies  int
	Bytes   int64
}

// DetailStats reports the current detail-store usage under the journal state
// lock. It takes only that short lock and performs no I/O.
func (j *Journal) DetailStats() DetailStats {
	if j == nil {
		return DetailStats{}
	}
	records, snips, bodies, bytes := j.detailSnapshot()
	return DetailStats{Records: records, Snips: snips, Bodies: bodies, Bytes: bytes}
}
