package store

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"strings"
)

// allocationBaseAttempts is the frozen legacy fourth-send prefix carried in
// request_allocations.record_json. Higher attempts live in
// request_attempt_overflow so that no permit rewrites a growing base record.
const allocationBaseAttempts = 4

const allocationOverflowQueryBatch = 256

// allocationOverflowRow is one persisted attempt/wait fact above the base
// prefix. scope is empty for a wait-only row that exists before its attempt
// starts; path is nil exactly then and for a legacy-scope attempt.
type allocationOverflowRow struct {
	scope       string
	path        *AllocationPath
	capacity    *int64
	upstream429 *int64
}

func (r allocationOverflowRow) attempt() bool { return r.scope != "" }

func (r allocationOverflowRow) empty() bool {
	return r.scope == "" && r.capacity == nil && r.upstream429 == nil
}

// allocationAttemptRow is the real durable send row used to prove the attempt
// prefix. The store owns the allocation facts; callers only assert deltas.
type allocationAttemptRow struct {
	provider string
	model    string
}

// allocationFacts is the complete in-memory attempt/wait evidence the store
// owns for one request. The base record and overflow rows are only its bounded
// persistence split; validation and replay always use the merged facts.
type allocationFacts struct {
	attempts map[int64]AllocationAttempt
	waits    map[string]int64
	waitNums map[int64]bool
	durable  map[int64]allocationOverflowRow
	// inferred marks attempts reconstructed from a real send row without any
	// durable allocation scope/path. A caller may still prove and refine one
	// into the allocation snapshot it actually recorded; the inferred form is
	// never treated as durable evidence that forbids the upgrade.
	inferred map[int64]bool
}

func newAllocationFacts(base *AllocationRecord, overflow map[int64]allocationOverflowRow) (*allocationFacts, error) {
	f := &allocationFacts{
		attempts: make(map[int64]AllocationAttempt, len(overflow)),
		waits:    make(map[string]int64, 2*len(overflow)),
		waitNums: make(map[int64]bool),
		durable:  overflow,
		inferred: make(map[int64]bool),
	}
	if base != nil {
		for _, attempt := range base.Attempts {
			if attempt.Number < 1 || attempt.Number > MaxAttempts {
				return nil, storeErr(CodeSchemaMalformed, "allocation record invalid")
			}
			f.attempts[attempt.Number] = attempt
		}
		for _, wait := range base.Waits {
			if wait.Attempt < 1 || wait.Attempt > MaxAttempts {
				return nil, storeErr(CodeSchemaMalformed, "allocation record invalid")
			}
			f.setWait(wait.Attempt, wait.Kind, wait.ElapsedMS)
		}
	}
	for number, row := range overflow {
		if number <= allocationBaseAttempts || number > MaxAttempts {
			return nil, storeErr(CodeSchemaMalformed, "allocation overflow row invalid")
		}
		if row.attempt() {
			if _, exists := f.attempts[number]; exists {
				return nil, storeErr(CodeSchemaMalformed, "allocation attempt evidence duplicated")
			}
			f.attempts[number] = AllocationAttempt{Number: number, Scope: row.scope, Path: row.path}
		}
		if row.capacity != nil {
			f.setWait(number, "capacity", *row.capacity)
		}
		if row.upstream429 != nil {
			f.setWait(number, "upstream_429", *row.upstream429)
		}
	}
	return f, nil
}

func (f *allocationFacts) setWait(attempt int64, kind string, elapsed int64) {
	f.waits[allocationWaitKey(attempt, kind)] = elapsed
	f.waitNums[attempt] = true
}

// fillLegacy reconstructs the authoritative attempt prefix from the real send
// rows. A send without durable allocation evidence is a legacy attempt: it has
// no allocation path and never invents one during entry.
func (f *allocationFacts) fillLegacy(rows map[int64]allocationAttemptRow, limit int64) error {
	if limit > MaxAttempts {
		limit = MaxAttempts
	}
	for number := int64(1); number <= limit; number++ {
		if _, exists := f.attempts[number]; exists {
			continue
		}
		if _, exists := rows[number]; !exists {
			return allocationConflict("the durable attempt prefix changed")
		}
		f.attempts[number] = AllocationAttempt{Number: number, Scope: "legacy"}
		f.inferred[number] = true
	}
	return nil
}

// overlay applies the caller's delta. Omitted facts stay untouched, a repeated
// attempt must match exactly, waits are cumulative and never move backwards.
// trusted lets an internal transaction assert an already-persisted prefix; a
// new allocation-scoped attempt outside the current ordinal is never inferred
// from a caller snapshot.
func (f *allocationFacts) overlay(supplied AllocationRecord, current, newAttempt int64, rows map[int64]allocationAttemptRow, trusted bool) error {
	for _, attempt := range supplied.Attempts {
		if previous, exists := f.attempts[attempt.Number]; exists {
			if previous.Scope == attempt.Scope && allocationPathEqual(previous.Path, attempt.Path) {
				continue
			}
			if !f.inferred[attempt.Number] {
				return allocationConflict("allocation attempt evidence changed")
			}
			// Refine a legacy reconstruction with the allocation snapshot the
			// caller actually recorded. The real send row still proves the
			// provider, so this never invents provenance for a foreign send.
			row, ok := rows[attempt.Number]
			if !ok || attempt.Scope != "allocation" {
				return allocationConflict("allocation attempt evidence changed")
			}
			if leaf := allocationAttemptLeafProvider(attempt.Path); leaf != "" && leaf != row.provider {
				return allocationConflict("allocation attempt provider changed")
			}
			delete(f.inferred, attempt.Number)
			f.attempts[attempt.Number] = attempt
			continue
		}
		switch {
		case newAttempt != 0 && attempt.Number == newAttempt:
			// The current ordinal is the only new allocation fact a start may
			// introduce. Its real row was inserted in this same transaction.
			if _, exists := rows[attempt.Number]; !exists || newAttempt != current {
				return allocationConflict("allocation attempt evidence is unproven")
			}
		case trusted:
			// Internal terminal/entry writers may assert a full prefix. The
			// normalizer already enforces the closed scope/path pairs.
		case attempt.Scope == "legacy":
			// A legacy assertion is only a restatement of the real send row.
			if _, exists := rows[attempt.Number]; !exists {
				return allocationConflict("allocation attempt evidence is unproven")
			}
		default:
			return allocationConflict("allocation attempt evidence is unproven")
		}
		f.attempts[attempt.Number] = attempt
	}
	for _, wait := range supplied.Waits {
		key := allocationWaitKey(wait.Attempt, wait.Kind)
		if previous, exists := f.waits[key]; exists && wait.ElapsedMS < previous {
			return allocationConflict("allocation wait evidence changed")
		}
		f.setWait(wait.Attempt, wait.Kind, wait.ElapsedMS)
	}
	return nil
}

// validateLeafProviders proves every allocation attempt names the provider the
// real send row recorded. requireAll rejects an allocation fact whose send row
// is missing; a delta write only validates the rows it actually read.
func (f *allocationFacts) validateLeafProviders(rows map[int64]allocationAttemptRow, requireAll bool) error {
	for number, attempt := range f.attempts {
		if attempt.Scope != "allocation" {
			continue
		}
		row, exists := rows[number]
		if !exists {
			if requireAll {
				return allocationConflict("allocation attempt evidence is incomplete")
			}
			continue
		}
		if leaf := allocationAttemptLeafProvider(attempt.Path); leaf != "" && leaf != row.provider {
			return allocationConflict("allocation attempt provider changed")
		}
	}
	return nil
}

func (f *allocationFacts) fullRecord(metadata AllocationRecord) AllocationRecord {
	out := AllocationRecord{
		Version: metadata.Version, Sequence: metadata.Sequence,
		Scope: metadata.Scope, State: metadata.State, Reason: metadata.Reason,
	}
	if metadata.Path != nil {
		path := *metadata.Path
		out.Path = &path
	}
	numbers := make([]int64, 0, len(f.attempts))
	for number := range f.attempts {
		numbers = append(numbers, number)
	}
	sort.Slice(numbers, func(i, j int) bool { return numbers[i] < numbers[j] })
	for _, number := range numbers {
		out.Attempts = append(out.Attempts, f.attempts[number])
	}
	for number := int64(1); number <= MaxAttempts; number++ {
		if !f.waitNums[number] {
			continue
		}
		for _, kind := range []string{"capacity", "upstream_429"} {
			if elapsed, exists := f.waits[allocationWaitKey(number, kind)]; exists {
				out.Waits = append(out.Waits, AllocationWait{Attempt: number, Kind: kind, ElapsedMS: elapsed})
			}
		}
	}
	return out
}

// record splits the merged facts into the bounded base row and only the
// overflow rows whose facts changed. Unchanged overflow rows are never written.
func (f *allocationFacts) record(metadata AllocationRecord) (AllocationRecord, map[int64]allocationOverflowRow, error) {
	full := f.fullRecord(metadata)
	base := allocationBaseRecord(full)
	desired := allocationFullOverflow(full)
	changed := make(map[int64]allocationOverflowRow)
	for number, row := range desired {
		if row.empty() {
			continue
		}
		if previous, exists := f.durable[number]; !exists || !allocationOverflowRowEqual(previous, row) {
			changed[number] = row
		}
	}
	if _, err := normalizeAllocationRecord(base); err != nil {
		return AllocationRecord{}, nil, err
	}
	return base, changed, nil
}

// allocationBaseRecord keeps only the bounded legacy fourth-send prefix in
// request_allocations.record_json.
func allocationBaseRecord(r AllocationRecord) AllocationRecord {
	out := AllocationRecord{Version: r.Version, Sequence: r.Sequence, Scope: r.Scope, State: r.State, Reason: r.Reason}
	if r.Path != nil {
		path := *r.Path
		out.Path = &path
	}
	for _, attempt := range r.Attempts {
		if attempt.Number > allocationBaseAttempts {
			continue
		}
		copied := attempt
		if attempt.Path != nil {
			path := *attempt.Path
			copied.Path = &path
		}
		out.Attempts = append(out.Attempts, copied)
	}
	for _, wait := range r.Waits {
		if wait.Attempt <= allocationBaseAttempts {
			out.Waits = append(out.Waits, wait)
		}
	}
	return out
}

// allocationFullOverflow projects the per-attempt facts above the base prefix
// back into the overflow row shape.
func allocationFullOverflow(r AllocationRecord) map[int64]allocationOverflowRow {
	out := make(map[int64]allocationOverflowRow)
	for _, attempt := range r.Attempts {
		if attempt.Number <= allocationBaseAttempts {
			continue
		}
		row := out[attempt.Number]
		row.scope = attempt.Scope
		if attempt.Scope == "allocation" && attempt.Path != nil {
			path := *attempt.Path
			row.path = &path
		}
		out[attempt.Number] = row
	}
	for _, wait := range r.Waits {
		if wait.Attempt <= allocationBaseAttempts {
			continue
		}
		row := out[wait.Attempt]
		value := wait.ElapsedMS
		if wait.Kind == "capacity" {
			row.capacity = &value
		} else {
			row.upstream429 = &value
		}
		out[wait.Attempt] = row
	}
	return out
}

func allocationOverflowRowEqual(a, b allocationOverflowRow) bool {
	return a.scope == b.scope && allocationPathEqual(a.path, b.path) &&
		allocationInt64Equal(a.capacity, b.capacity) &&
		allocationInt64Equal(a.upstream429, b.upstream429)
}

func allocationInt64Equal(a, b *int64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// allocationOverflowNumbers returns the distinct overflow attempt numbers the
// supplied record can touch. Only these rows are read; the growing prefix is
// never loaded per permit.
func allocationOverflowNumbers(r AllocationRecord) []int64 {
	seen := make(map[int64]bool, len(r.Attempts)+len(r.Waits))
	out := make([]int64, 0, len(r.Attempts)+len(r.Waits))
	add := func(n int64) {
		if n <= allocationBaseAttempts || seen[n] {
			return
		}
		seen[n] = true
		out = append(out, n)
	}
	for _, attempt := range r.Attempts {
		add(attempt.Number)
	}
	for _, wait := range r.Waits {
		add(wait.Attempt)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func loadAllocationOverflowRows(ctx context.Context, q allocationRowsQueryer, requestID string, numbers []int64) (map[int64]allocationOverflowRow, error) {
	out := make(map[int64]allocationOverflowRow, len(numbers))
	if len(numbers) == 0 {
		return out, nil
	}
	for start := 0; start < len(numbers); start += allocationOverflowQueryBatch {
		end := start + allocationOverflowQueryBatch
		if end > len(numbers) {
			end = len(numbers)
		}
		batch := numbers[start:end]
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(batch)), ",")
		args := make([]any, 0, len(batch)+1)
		args = append(args, requestID)
		for _, n := range batch {
			args = append(args, n)
		}
		rows, err := q.QueryContext(ctx,
			`SELECT attempt_no,scope,path_json,capacity_wait_ms,upstream_429_wait_ms FROM request_attempt_overflow WHERE request_id=? AND attempt_no IN (`+placeholders+`)`,
			args...)
		if err != nil {
			return nil, hotWriteError(err)
		}
		for rows.Next() {
			number, row, err := scanAllocationOverflowRow(rows)
			if err != nil {
				rows.Close()
				return nil, err
			}
			out[number] = row
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, hotWriteError(err)
		}
	}
	return out, nil
}

func loadAllocationOverflowAll(ctx context.Context, q allocationRowsQueryer, requestID string) (map[int64]allocationOverflowRow, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT attempt_no,scope,path_json,capacity_wait_ms,upstream_429_wait_ms FROM request_attempt_overflow WHERE request_id=? ORDER BY attempt_no`, requestID)
	if err != nil {
		return nil, hotWriteError(err)
	}
	defer rows.Close()
	out := make(map[int64]allocationOverflowRow)
	for rows.Next() {
		number, row, err := scanAllocationOverflowRow(rows)
		if err != nil {
			return nil, err
		}
		if _, exists := out[number]; exists {
			return nil, storeErr(CodeSchemaMalformed, "allocation overflow row invalid")
		}
		out[number] = row
	}
	if err := rows.Err(); err != nil {
		return nil, hotWriteError(err)
	}
	return out, nil
}

func scanAllocationOverflowRow(scanner rowScanner) (int64, allocationOverflowRow, error) {
	var (
		number      int64
		scope       sql.NullString
		path        sql.NullString
		capacity    sql.NullInt64
		upstream429 sql.NullInt64
	)
	if err := scanner.Scan(&number, &scope, &path, &capacity, &upstream429); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, allocationOverflowRow{}, err
		}
		return 0, allocationOverflowRow{}, hotWriteError(err)
	}
	if number < allocationBaseAttempts+1 || number > MaxAttempts {
		return 0, allocationOverflowRow{}, storeErr(CodeSchemaMalformed, "allocation overflow row invalid")
	}
	var row allocationOverflowRow
	if scope.Valid {
		if scope.String != "legacy" && scope.String != "allocation" {
			return 0, allocationOverflowRow{}, storeErr(CodeSchemaMalformed, "allocation overflow row invalid")
		}
		row.scope = scope.String
	}
	if path.Valid {
		if !scope.Valid {
			return 0, allocationOverflowRow{}, storeErr(CodeSchemaMalformed, "allocation overflow row invalid")
		}
		decoded, err := decodeAllocationContinuation(path.String)
		if err != nil {
			return 0, allocationOverflowRow{}, err
		}
		row.path = &decoded
	}
	if row.scope == "allocation" && row.path == nil || row.scope != "allocation" && row.path != nil {
		return 0, allocationOverflowRow{}, storeErr(CodeSchemaMalformed, "allocation overflow row invalid")
	}
	if capacity.Valid {
		if capacity.Int64 < 0 {
			return 0, allocationOverflowRow{}, storeErr(CodeSchemaMalformed, "allocation overflow row invalid")
		}
		value := capacity.Int64
		row.capacity = &value
	}
	if upstream429.Valid {
		if upstream429.Int64 < 0 {
			return 0, allocationOverflowRow{}, storeErr(CodeSchemaMalformed, "allocation overflow row invalid")
		}
		value := upstream429.Int64
		row.upstream429 = &value
	}
	if row.empty() {
		return 0, allocationOverflowRow{}, storeErr(CodeSchemaMalformed, "allocation overflow row invalid")
	}
	return number, row, nil
}

// allocationEntryAttemptNumbers returns the distinct attempt numbers whose real
// send row this entry must prove: the tail and every touched attempt or wait
// that belongs to a real send.
func allocationEntryAttemptNumbers(r AllocationRecord, overflow map[int64]allocationOverflowRow, count int64) []int64 {
	seen := make(map[int64]bool, len(r.Attempts)+len(overflow))
	out := make([]int64, 0, len(r.Attempts)+len(overflow))
	add := func(number int64) {
		if seen[number] {
			return
		}
		seen[number] = true
		out = append(out, number)
	}
	for _, attempt := range r.Attempts {
		add(attempt.Number)
	}
	if count > allocationBaseAttempts {
		add(count)
	}
	for _, wait := range r.Waits {
		if wait.Attempt > allocationBaseAttempts && wait.Attempt <= count {
			add(wait.Attempt)
		}
	}
	for number, row := range overflow {
		if row.attempt() {
			add(number)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// loadAllocationAttemptRows reads the real durable send prefix up to limit and
// proves it starts at one without gaps. Entry uses the full bound; per-permit
// writes only need the bounded base prefix plus the current row.
func loadAllocationAttemptRows(ctx context.Context, q allocationRowsQueryer, requestID string, limit int64) (map[int64]allocationAttemptRow, error) {
	if limit > MaxAttempts {
		limit = MaxAttempts
	}
	rows, err := q.QueryContext(ctx,
		`SELECT attempt_no,provider_id,model_id FROM request_attempts WHERE request_id=? AND attempt_no<=? ORDER BY attempt_no`, requestID, limit)
	if err != nil {
		return nil, hotWriteError(err)
	}
	defer rows.Close()
	out := make(map[int64]allocationAttemptRow, limit)
	expected := int64(1)
	for rows.Next() {
		var number int64
		var row allocationAttemptRow
		if err := rows.Scan(&number, &row.provider, &row.model); err != nil {
			return nil, hotWriteError(err)
		}
		if number != expected || !configuredIDRE.MatchString(row.provider) || !configuredIDRE.MatchString(row.model) {
			return nil, allocationConflict("the durable attempt prefix changed")
		}
		out[number] = row
		expected++
	}
	if err := rows.Err(); err != nil {
		return nil, hotWriteError(err)
	}
	return out, nil
}

// loadAllocationAttemptRowsFor reads only the caller-asserted real send rows.
// The durable allocation prefix stays authoritative for every omitted attempt;
// a later entry must not scan the whole growing history under the writer.
func loadAllocationAttemptRowsFor(ctx context.Context, q allocationRowsQueryer, requestID string, numbers []int64) (map[int64]allocationAttemptRow, error) {
	out := make(map[int64]allocationAttemptRow, len(numbers))
	if len(numbers) == 0 {
		return out, nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(numbers)), ",")
	args := make([]any, 0, len(numbers)+1)
	args = append(args, requestID)
	for _, number := range numbers {
		if number < 1 || number > MaxAttempts {
			return nil, storeErr(CodeSchemaMalformed, "allocation attempt row invalid")
		}
		args = append(args, number)
	}
	rows, err := q.QueryContext(ctx,
		`SELECT attempt_no,provider_id,model_id FROM request_attempts WHERE request_id=? AND attempt_no IN (`+placeholders+`)`,
		args...)
	if err != nil {
		return nil, hotWriteError(err)
	}
	defer rows.Close()
	for rows.Next() {
		var number int64
		var row allocationAttemptRow
		if err := rows.Scan(&number, &row.provider, &row.model); err != nil {
			return nil, hotWriteError(err)
		}
		if number < 1 || number > MaxAttempts || !configuredIDRE.MatchString(row.provider) || !configuredIDRE.MatchString(row.model) {
			return nil, allocationConflict("allocation attempt row invalid")
		}
		out[number] = row
	}
	if err := rows.Err(); err != nil {
		return nil, hotWriteError(err)
	}
	return out, nil
}

func loadAllocationAttemptRow(ctx context.Context, q allocationRowQueryer, requestID string, number int64) (allocationAttemptRow, error) {
	var row allocationAttemptRow
	if err := q.QueryRowContext(ctx,
		`SELECT provider_id,model_id FROM request_attempts WHERE request_id=? AND attempt_no=?`, requestID, number,
	).Scan(&row.provider, &row.model); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return allocationAttemptRow{}, allocationConflict("allocation attempt row is missing")
		}
		return allocationAttemptRow{}, hotWriteError(err)
	}
	if !configuredIDRE.MatchString(row.provider) || !configuredIDRE.MatchString(row.model) {
		return allocationAttemptRow{}, storeErr(CodeSchemaMalformed, "allocation attempt row invalid")
	}
	return row, nil
}

// allocationSuppliedFactsMatch proves that an equal-sequence retry repeats
// facts the durable record already holds. Omitted attempts and waits stay
// omitted; every supplied fact must match exactly.
func allocationSuppliedFactsMatch(base *AllocationRecord, overflow map[int64]allocationOverflowRow, r AllocationRecord) bool {
	if base == nil || base.Scope != r.Scope || base.State != r.State || base.Reason != r.Reason ||
		!allocationPathEqual(base.Path, r.Path) {
		return false
	}
	facts, err := newAllocationFacts(base, overflow)
	if err != nil {
		return false
	}
	for _, attempt := range r.Attempts {
		durable, exists := facts.attempts[attempt.Number]
		if !exists || durable.Scope != attempt.Scope || !allocationPathEqual(durable.Path, attempt.Path) {
			return false
		}
	}
	for _, wait := range r.Waits {
		elapsed, exists := facts.waits[allocationWaitKey(wait.Attempt, wait.Kind)]
		if !exists || elapsed != wait.ElapsedMS {
			return false
		}
	}
	return true
}

// writeAllocationFactsTx writes the bounded base row and only the overflow
// rows whose facts actually changed.
func writeAllocationFactsTx(ctx context.Context, tx *sql.Tx, requestID string, base AllocationRecord, changed map[int64]allocationOverflowRow) error {
	normalized, err := normalizeAllocationRecord(base)
	if err != nil {
		return err
	}
	raw, err := allocationRecordBytes(normalized)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO request_allocations(request_id,record_json) VALUES(?,?) ON CONFLICT(request_id) DO UPDATE SET record_json=excluded.record_json`,
		requestID, string(raw)); err != nil {
		return hotWriteError(err)
	}
	numbers := make([]int64, 0, len(changed))
	for number := range changed {
		numbers = append(numbers, number)
	}
	sort.Slice(numbers, func(i, j int) bool { return numbers[i] < numbers[j] })
	for _, number := range numbers {
		row := changed[number]
		if row.empty() {
			continue
		}
		var scope, path any
		if row.scope != "" {
			scope = row.scope
		}
		if row.path != nil {
			encoded, err := allocationPathJSON(*row.path)
			if err != nil {
				return err
			}
			path = encoded
		}
		var capacity, upstream429 any
		if row.capacity != nil {
			capacity = *row.capacity
		}
		if row.upstream429 != nil {
			upstream429 = *row.upstream429
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO request_attempt_overflow(request_id,attempt_no,scope,path_json,capacity_wait_ms,upstream_429_wait_ms) VALUES(?,?,?,?,?,?) ON CONFLICT(request_id,attempt_no) DO UPDATE SET scope=excluded.scope,path_json=excluded.path_json,capacity_wait_ms=excluded.capacity_wait_ms,upstream_429_wait_ms=excluded.upstream_429_wait_ms`,
			requestID, number, scope, path, capacity, upstream429); err != nil {
			return hotWriteError(err)
		}
	}
	return nil
}

// validateAllocationOverflowRows applies the same authoritative decoding used
// at read time to every persisted overflow row. Startup must accept a wide
// scope/path row instead of treating its text columns as integers.
func validateAllocationOverflowRows(ctx context.Context, q schemaQueryer) error {
	rows, err := q.QueryContext(ctx,
		`SELECT attempt_no,scope,path_json,capacity_wait_ms,upstream_429_wait_ms FROM request_attempt_overflow`)
	if err != nil {
		return storeErr(CodeSchemaMalformed, "allocation overflow rows unreadable")
	}
	defer rows.Close()
	for rows.Next() {
		if _, _, err := scanAllocationOverflowRow(rows); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return storeErr(CodeSchemaMalformed, "allocation overflow rows unreadable")
	}
	return nil
}
