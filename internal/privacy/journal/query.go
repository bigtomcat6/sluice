package journal

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

// maxDetailResponseBytes is the approved payload/reveal wire budget. It is only
// applied on those two paths; the record list keeps its own 256 KiB bound and is
// never widened by this number.
const maxDetailResponseBytes = 8 << 20

// maxDistributionEntries bounds each summary distribution independently.
const maxDistributionEntries = 200

// Summary aggregates the retained records of the requested whole-day window.
// The result states the observed range and an explicit coverage; it never
// invents zero counts for a range it could not read.
func (j *Journal) Summary(ctx context.Context, days int) (Summary, error) {
	if j == nil {
		return Summary{}, ErrUnavailable
	}
	if ctx == nil {
		return Summary{}, ErrCanceled
	}
	if err := ctx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return Summary{}, ErrTimeout
		}
		return Summary{}, ErrCanceled
	}
	if days <= 0 {
		days = productionRetainDays
	}
	if days > productionRetainDays {
		return Summary{}, ErrInvalid
	}
	now := j.now().UTC()
	from := startOfDayUTC(now.AddDate(0, 0, -(days - 1)))
	out := Summary{
		From:       from,
		To:         now,
		Coverage:   CoverageComplete,
		ByKind:     map[string]uint64{},
		BySource:   map[string]uint64{},
		ByProvider: map[string]uint64{},
		ByLink:     map[string]uint64{},
	}
	j.mu.Lock()
	partial := j.partial
	clearedAt := j.clearedAt
	evictedThrough := j.evictedThrough
	evictedCount := j.evictedCount
	diskFailed := j.diskFailed
	pending := append([]diskLine(nil), j.pendingGap...)
	j.mu.Unlock()
	seen := make(map[string]struct{}, 64)
	if partial {
		out.Coverage = CoveragePartial
	}
	if !clearedAt.IsZero() && clearedAt.After(from) {
		// Records before a clear are intentionally gone; the range starts at
		// the clear point instead of claiming earlier coverage.
		from = clearedAt
		out.From = clearedAt
	}

	if diskFailed || !j.hasDisk() {
		out.Coverage = CoverageUnavailable
	} else {
		var files []dayFile
		err := j.withRoot(func(root *os.Root) error {
			var listErr error
			files, listErr = dayFiles(root, j.fs)
			return listErr
		})
		if err != nil {
			out.Coverage = CoverageUnavailable
		} else {
			if !evictedThrough.IsZero() && !startOfDayUTC(from).After(evictedThrough) {
				// The window reaches behind the newest evicted day, so part of
				// it was deliberately dropped and cannot be proven.
				out.Coverage = CoveragePartial
			}
			oldest := j.oldestRetainedDay(files)
			if len(files) > 0 && startOfDayUTC(from).Before(oldest) {
				out.Coverage = CoveragePartial
			}
			for _, file := range files {
				if file.day.Before(startOfDayUTC(from)) {
					continue
				}
				if err := j.scanSummaryFile(file, from, seen, &out); err != nil {
					out.Coverage = CoverageUnavailable
					break
				}
			}
			if len(files) == 0 && clearedAt.IsZero() {
				// No durable history and no clear boundary: nothing proves this
				// window was ever observed, so an empty result is unavailable,
				// not a confident zero.
				out.Coverage = CoverageUnavailable
			}
		}
	}

	// In-memory summaries that have not reached the disk are still real
	// observations; they are merged so a queue or disk failure is not reported
	// as a missing request.
	for _, record := range j.recentRecords() {
		if record.Time.Before(from) || record.Time.After(now) {
			continue
		}
		if _, ok := seen[record.ID]; ok {
			continue
		}
		seen[record.ID] = struct{}{}
		out.RecordedRequests++
		out.Counts = out.Counts.add(recordCounts(record))
		addDistribution(out.ByProvider, record.Provider, 1, &out.Truncated)
		addDistribution(out.ByLink, record.Link, 1, &out.Truncated)
		for _, entry := range record.agg.Entries {
			addDistribution(out.ByKind, entry.Kind, entry.Count, &out.Truncated)
			addDistribution(out.BySource, entry.By, entry.Count, &out.Truncated)
		}
	}
	// A loss that is still only queued is just as real as a persisted one. A
	// flushed gap left the pending list, so it is never counted twice.
	for _, gap := range pending {
		if gap.At == nil || gap.At.Before(from) || gap.At.After(now) {
			continue
		}
		out.Dropped += gap.Count
	}
	if !evictedThrough.IsZero() && !startOfDayUTC(from).After(evictedThrough) {
		out.Dropped += evictedCount
	}
	if out.Coverage == CoverageUnavailable && (out.RecordedRequests > 0 || !clearedAt.IsZero()) {
		// Live or deliberately cleared state is an observation, but without a
		// durable day file the window cannot be proven complete.
		out.Coverage = CoveragePartial
	}
	return out, nil
}

func (j *Journal) oldestRetainedDay(files []dayFile) time.Time {
	if len(files) == 0 {
		return time.Time{}
	}
	return files[len(files)-1].day
}

// scanSummaryFile aggregates one day file. Gap lines inside the window make the
// result partial; a corrupt line means the range cannot be proven complete.
func (j *Journal) scanSummaryFile(file dayFile, from time.Time, seen map[string]struct{}, out *Summary) error {
	corrupt := false
	err := j.withRoot(func(root *os.Root) error {
		var scanErr error
		corrupt, scanErr = scanDay(root, j.fs, file.name, func(line diskLine) error {
			switch line.Kind {
			case lineKindGap:
				if line.At.Before(from) {
					return nil
				}
				out.Dropped += line.Count
				// Any gap inside the requested window is a real loss of that
				// window's evidence, including a gap that states records
				// discarded from an oversized day file.
				out.Coverage = CoveragePartial
			case lineKindRecord:
				record := line.Record
				if record == nil || record.Time.Before(from) {
					return nil
				}
				if _, ok := seen[record.ID]; ok {
					// A summary still held in memory has already been counted.
					return nil
				}
				seen[record.ID] = struct{}{}
				out.RecordedRequests++
				out.Counts = out.Counts.add(recordCounts(*record))
				addDistribution(out.ByProvider, record.Provider, 1, &out.Truncated)
				addDistribution(out.ByLink, record.Link, 1, &out.Truncated)
				for _, entry := range record.agg.Entries {
					addDistribution(out.ByKind, entry.Kind, entry.Count, &out.Truncated)
					addDistribution(out.BySource, entry.By, entry.Count, &out.Truncated)
				}
				if record.Time.After(out.To) {
					out.To = record.Time
				}
			}
			return nil
		})
		return scanErr
	})
	if err != nil {
		return err
	}
	if corrupt {
		out.Coverage = CoveragePartial
	}
	return nil
}

func addDistribution(dist map[string]uint64, key string, count uint64, truncated *bool) {
	if count == 0 {
		return
	}
	if key == "" {
		key = "unknown"
	}
	if _, ok := dist[key]; !ok && len(dist) >= maxDistributionEntries {
		*truncated = true
		return
	}
	dist[key] += count
}

// List returns one strictly bounded page. Filters are exact matches; days
// bounds the window to whole UTC days ending now. Records are returned newest
// first and the cursor continues strictly after the last returned record.
func (j *Journal) List(ctx context.Context, query Query) (Page, error) {
	if j == nil {
		return Page{}, ErrUnavailable
	}
	if ctx == nil {
		return Page{}, ErrCanceled
	}
	if err := ctx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return Page{}, ErrTimeout
		}
		return Page{}, ErrCanceled
	}
	if err := query.validate(); err != nil {
		return Page{}, err
	}
	limit := query.Limit
	if limit == 0 {
		limit = defaultPageLimit
	}
	now := j.now().UTC()
	windowEnd := now
	afterTime := time.Time{}
	afterID := ""
	if query.Cursor != "" {
		cursor, err := decodeCursor(query.Cursor)
		if err != nil {
			return Page{}, ErrInvalid
		}
		windowEnd = cursor.end
		afterTime = cursor.time
		afterID = cursor.id
	}
	from := time.Time{}
	if query.Days > 0 {
		from = startOfDayUTC(windowEnd.AddDate(0, 0, -(query.Days - 1)))
	} else if !j.clearedAtTime().IsZero() {
		from = j.clearedAtTime()
	} else {
		from = startOfDayUTC(windowEnd.AddDate(0, 0, -(productionRetainDays - 1)))
	}

	records, coverage, err := j.collect(ctx, from, windowEnd, query, limit+1)
	if err != nil {
		return Page{}, err
	}
	page := Page{Coverage: coverage}
	// Strict total order: time descending, then ID descending. The cursor is
	// therefore unambiguous even for records sharing a timestamp.
	sort.SliceStable(records, func(a, b int) bool {
		if records[a].Time.Equal(records[b].Time) {
			return records[a].ID > records[b].ID
		}
		return records[a].Time.After(records[b].Time)
	})
	filtered := records[:0]
	for _, record := range records {
		if !afterTime.IsZero() {
			if record.Time.After(afterTime) {
				continue
			}
			if record.Time.Equal(afterTime) && record.ID >= afterID {
				continue
			}
		}
		filtered = append(filtered, record)
	}
	records = filtered

	for i, record := range records {
		if i >= limit {
			page.Truncated = true
			page.NextCursor = encodeCursor(windowEnd, records[i-1].Time, records[i-1].ID)
			break
		}
		record.PayloadAvailable = j.detailAvailable(record.ID)
		candidate := append(append([]Record(nil), page.Records...), record)
		if encodedRecordsSize(candidate)+recordEnvelopeReserve > maxPageBytes {
			page.Truncated = true
			if i > 0 {
				page.NextCursor = encodeCursor(windowEnd, records[i-1].Time, records[i-1].ID)
			} else {
				page.Records = candidate
			}
			break
		}
		page.Records = candidate
	}
	return page, nil
}

// encodedRecordsSize is the real encoded size of a page's record array, so the
// approved 256 KiB budget is measured on the bytes that would be served rather
// than on an estimate.
func encodedRecordsSize(records []Record) int {
	raw, err := json.Marshal(records)
	if err != nil {
		return maxPageBytes + 1
	}
	return len(raw)
}

// collect merges durable day records and the in-memory overlay, applying every
// exact filter and the window.
func (j *Journal) collect(ctx context.Context, from, to time.Time, query Query, want int) ([]Record, Coverage, error) {
	out := make([]Record, 0, want)
	coverage := CoverageComplete
	j.mu.Lock()
	partial := j.partial
	diskFailed := j.diskFailed
	clearedAt := j.clearedAt
	evictedThrough := j.evictedThrough
	j.mu.Unlock()
	if partial {
		coverage = CoveragePartial
	}
	if !evictedThrough.IsZero() && !startOfDayUTC(from).After(evictedThrough) {
		coverage = CoveragePartial
	}
	seen := make(map[string]struct{}, want)
	for _, record := range j.recentRecords() {
		if err := ctx.Err(); err != nil {
			return nil, CoverageUnavailable, ErrCanceled
		}
		if !matchesQuery(record, from, to, query) {
			continue
		}
		seen[record.ID] = struct{}{}
		out = append(out, record)
	}
	if diskFailed || !j.hasDisk() {
		if len(out) == 0 {
			coverage = CoverageUnavailable
		}
		return out, coverage, nil
	}
	var files []dayFile
	err := j.withRoot(func(root *os.Root) error {
		var listErr error
		files, listErr = dayFiles(root, j.fs)
		return listErr
	})
	if err != nil {
		return nil, CoverageUnavailable, nil
	}
	covered := false
	for _, file := range files {
		if file.day.Before(startOfDayUTC(from)) {
			continue
		}
		covered = true
		corrupt := false
		scanErr := j.withRoot(func(root *os.Root) error {
			var innerErr error
			corrupt, innerErr = scanDay(root, j.fs, file.name, func(line diskLine) error {
				if err := ctx.Err(); err != nil {
					return err
				}
				switch line.Kind {
				case lineKindGap:
					// A durable loss inside the requested window means the list
					// cannot be proven to contain every record, even when the
					// summary is partial for the same reason.
					if line.At == nil || line.At.Before(from) || line.At.After(to) {
						return nil
					}
					coverage = CoveragePartial
					return nil
				case lineKindRecord:
					if line.Record == nil {
						return nil
					}
					record := *line.Record
					if !matchesQuery(record, from, to, query) {
						return nil
					}
					if _, ok := seen[record.ID]; ok {
						return nil
					}
					seen[record.ID] = struct{}{}
					out = append(out, record)
					return nil
				default:
					return nil
				}
			})
			return innerErr
		})
		if scanErr != nil {
			if errors.Is(scanErr, context.Canceled) || errors.Is(scanErr, context.DeadlineExceeded) {
				return nil, CoverageUnavailable, ErrCanceled
			}
			return nil, CoverageUnavailable, nil
		}
		if corrupt {
			coverage = CoveragePartial
		}
	}
	oldest := j.oldestRetainedDay(files)
	if len(files) > 0 && startOfDayUTC(from).Before(oldest) {
		coverage = CoveragePartial
	}
	if len(files) == 0 && clearedAt.IsZero() && len(out) == 0 {
		// Nothing durable and nothing live: the window is not proven, so it is
		// unavailable rather than an empty complete page.
		coverage = CoverageUnavailable
	} else if !covered {
		coverage = CoveragePartial
	}
	return out, coverage, nil
}

// hasDisk reports whether durable files can still be inspected: a pinned root
// is open, or a closed journal can reopen its verified private directory for a
// bounded read.
func (j *Journal) hasDisk() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.root != nil || (j.closed && j.dir != "")
}

func matchesQuery(record Record, from, to time.Time, query Query) bool {
	if !from.IsZero() && record.Time.Before(from) {
		return false
	}
	if !to.IsZero() && record.Time.After(to) {
		return false
	}
	if query.Provider != "" && record.Provider != query.Provider {
		return false
	}
	if query.Model != "" && record.Model != query.Model {
		return false
	}
	if query.Link != "" && record.Link != query.Link {
		return false
	}
	if query.Kind == "" && query.By == "" && query.Action == "" {
		return true
	}
	for _, hit := range record.Values {
		if query.Kind != "" && hit.Kind != query.Kind {
			continue
		}
		if query.By != "" && hit.By != query.By {
			continue
		}
		if query.Action != "" && hit.Action != query.Action {
			continue
		}
		return true
	}
	return false
}

// Get returns one durable or still-pending summary without any content.
func (j *Journal) Get(ctx context.Context, recordID string) (Record, error) {
	if j == nil {
		return Record{}, ErrUnavailable
	}
	if ctx == nil {
		return Record{}, ErrCanceled
	}
	if err := ctx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return Record{}, ErrTimeout
		}
		return Record{}, ErrCanceled
	}
	if recordID == "" || len(recordID) > maxRecordIDBytes || !safeToken(recordID) {
		return Record{}, ErrInvalid
	}
	for _, record := range j.recentRecords() {
		if record.ID == recordID {
			record.PayloadAvailable = j.detailAvailable(record.ID)
			return record, nil
		}
	}
	if !j.hasDisk() {
		return Record{}, ErrUnavailable
	}
	var files []dayFile
	if err := j.withRoot(func(root *os.Root) error {
		var listErr error
		files, listErr = dayFiles(root, j.fs)
		return listErr
	}); err != nil {
		return Record{}, ErrUnavailable
	}
	var found Record
	ok := false
	for _, file := range files {
		scanErr := j.withRoot(func(root *os.Root) error {
			_, innerErr := scanDay(root, j.fs, file.name, func(line diskLine) error {
				if ok || line.Kind != lineKindRecord || line.Record == nil {
					return nil
				}
				if line.Record.ID != recordID {
					return nil
				}
				// The in-memory detail is the only source of payload
				// availability; a record persisted by an earlier process has
				// no detail.
				// Keep scanning so the newest duplicate wins.
				found = *line.Record
				ok = true
				return nil
			})
			return innerErr
		})
		if scanErr != nil {
			return Record{}, ErrUnavailable
		}
		if ok {
			found.PayloadAvailable = j.detailAvailable(recordID)
			return found, nil
		}
	}
	return Record{}, ErrNotFound
}

// Payload returns the bounded in-memory body and masked fragments of one
// record. Retained work may wait for the packer within ctx. An evicted,
// never-dispatched or absent detail is not found.
func (j *Journal) Payload(ctx context.Context, recordID string) (Payload, error) {
	if j == nil {
		return Payload{}, ErrUnavailable
	}
	if ctx == nil {
		return Payload{}, ErrCanceled
	}
	if err := ctx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return Payload{}, ErrTimeout
		}
		return Payload{}, ErrCanceled
	}
	if recordID == "" || len(recordID) > maxRecordIDBytes || !safeToken(recordID) {
		return Payload{}, ErrInvalid
	}
	if _, err := j.Get(ctx, recordID); err != nil {
		return Payload{}, err
	}
	payload, err := j.detailPayload(ctx, recordID)
	if err != nil {
		return Payload{}, err
	}
	if encodedPayloadSize(payload) > maxDetailResponseBytes {
		return Payload{}, ErrTooLarge
	}
	return payload, nil
}

func encodedPayloadSize(payload Payload) int {
	raw, err := json.Marshal(payload)
	if err != nil {
		return maxDetailResponseBytes + 1
	}
	return len(raw)
}

// Reveal resolves one hit ID that belongs to this record. It never accepts a
// global placeholder, another record's hit or a record ID alone.
func (j *Journal) Reveal(ctx context.Context, recordID, hitID string) (string, error) {
	if j == nil {
		return "", ErrUnavailable
	}
	if ctx == nil {
		return "", ErrCanceled
	}
	if err := ctx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return "", ErrTimeout
		}
		return "", ErrCanceled
	}
	if recordID == "" || len(recordID) > maxRecordIDBytes || !safeToken(recordID) ||
		hitID == "" || len(hitID) > maxRecordIDBytes || !safeToken(hitID) {
		return "", ErrInvalid
	}
	if _, err := j.Get(ctx, recordID); err != nil {
		return "", err
	}
	value, err := j.detailReveal(ctx, recordID, hitID)
	if err != nil {
		return "", err
	}
	if len(value) > maxDetailResponseBytes {
		return "", ErrTooLarge
	}
	return value, nil
}

// validate applies the strict query filter grammar and bounds.
func (q Query) validate() error {
	if q.Limit < 0 || q.Limit > maxPageLimit {
		return ErrInvalid
	}
	if q.Days < 0 || q.Days > productionRetainDays {
		return ErrInvalid
	}
	if len(q.Cursor) > maxCursorBytes {
		return ErrInvalid
	}
	for _, filter := range []string{q.Provider, q.Model, q.Link, q.Kind, q.By, q.Action} {
		if len(filter) > maxFilterBytes {
			return ErrInvalid
		}
		if filter != "" && !safeToken(filter) {
			return ErrInvalid
		}
	}
	if q.Action != "" && !actionNameOK(q.Action) {
		return ErrInvalid
	}
	if q.By != "" && !sourceOK(q.By) {
		return ErrInvalid
	}
	return nil
}

func sourceOK(by string) bool {
	switch by {
	case "rule", "yours", "word", "model", "known":
		return true
	default:
		return false
	}
}

// cursor is the strict, bounded page position. It also pins the window end so
// later pages describe the same range even if the clock moves.
type cursor struct {
	end  time.Time
	time time.Time
	id   string
}

// encodeCursor writes the three structural parts plus the record ID as the
// final, unsplit field. The ID grammar allows dots, so the separator count is
// fixed by SplitN rather than assumed to be three.
func encodeCursor(end, at time.Time, id string) string {
	payload := "v1." + strconv.FormatInt(end.UTC().UnixNano(), 36) + "." +
		strconv.FormatInt(at.UTC().UnixNano(), 36) + "." + id
	if len(payload) > maxCursorBytes {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString([]byte(payload))
}

func decodeCursor(raw string) (cursor, error) {
	if len(raw) > maxCursorBytes {
		return cursor{}, ErrInvalid
	}
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil || len(decoded) > maxCursorBytes {
		return cursor{}, ErrInvalid
	}
	// SplitN keeps a dotted record ID intact: the first three separators are
	// structural, everything after the third is the ID.
	parts := strings.SplitN(string(decoded), ".", 4)
	if len(parts) != 4 || parts[0] != cursorPrefix {
		return cursor{}, ErrInvalid
	}
	endNanos, err := strconv.ParseInt(parts[1], 36, 64)
	if err != nil {
		return cursor{}, ErrInvalid
	}
	atNanos, err := strconv.ParseInt(parts[2], 36, 64)
	if err != nil {
		return cursor{}, ErrInvalid
	}
	if !safeToken(parts[3]) || len(parts[3]) > maxRecordIDBytes {
		return cursor{}, ErrInvalid
	}
	return cursor{
		end:  time.Unix(0, endNanos).UTC(),
		time: time.Unix(0, atNanos).UTC(),
		id:   parts[3],
	}, nil
}

// safeFilter copies one already-short, path-free exact filter value.
func safeFilter(raw string) string {
	if raw == "" || len(raw) > maxFilterBytes || !safeToken(raw) {
		return ""
	}
	return raw
}
