package store

import (
	"context"
	"database/sql"
	"strings"
)

type HistoryQuery struct {
	FromMS, ToMS                                              int64
	Limit                                                     int
	Endpoint, Provider, Model, SessionHash, Status, ErrorCode string
	AfterTimeMS                                               *int64
	AfterID                                                   string
}
type HistoryPage struct {
	Items       []TurnRequestRecord
	Allocations map[string]*AllocationRecord
	More        bool
}
type HistoryDetail struct {
	Request    TurnRequestRecord
	Decision   DecisionTrace
	Attempts   []AttemptRecord
	Allocation *AllocationRecord
}

// historyMaxSpanMS keeps the request-history feature's own fourteen-day window;
// usage detail retention is a separate 72h policy and must not shorten it.
const historyMaxSpanMS = int64(14 * 24 * 60 * 60 * 1000)

func (s *Store) QueryHistory(ctx context.Context, q HistoryQuery) (HistoryPage, error) {
	out := HistoryPage{Items: []TurnRequestRecord{}, Allocations: map[string]*AllocationRecord{}}
	if q.FromMS < 0 || q.ToMS <= q.FromMS || q.ToMS-q.FromMS > historyMaxSpanMS || q.Limit < 1 || q.Limit > 100 {
		return out, storeErr(CodeInvalidInput, "history query invalid")
	}
	for _, id := range []string{q.Endpoint, q.Provider, q.Model} {
		if id != "" && !configuredIDRE.MatchString(id) {
			return out, storeErr(CodeInvalidInput, "history filter invalid")
		}
	}
	if q.SessionHash != "" && !validHex(q.SessionHash, 64) || q.Status != "" && !validHotField("status", q.Status) || q.ErrorCode != "" && !validErrorCode(q.ErrorCode) {
		return out, storeErr(CodeInvalidInput, "history filter invalid")
	}
	where := []string{"started_at_ms>=?", "started_at_ms<?"}
	args := []any{q.FromMS, q.ToMS}
	for _, f := range []struct{ col, value string }{{"endpoint_id", q.Endpoint}, {"provider_id", q.Provider}, {"model_id", q.Model}, {"session_hash", q.SessionHash}, {"status", q.Status}, {"error_code", q.ErrorCode}} {
		if f.value != "" {
			where = append(where, f.col+"=?")
			args = append(args, f.value)
		}
	}
	if q.AfterTimeMS != nil {
		if *q.AfterTimeMS < q.FromMS || *q.AfterTimeMS >= q.ToMS || !validHex(q.AfterID, 32) {
			return out, storeErr(CodeInvalidInput, "history boundary invalid")
		}
		where = append(where, "(started_at_ms<? OR (started_at_ms=? AND request_id>?))")
		args = append(args, *q.AfterTimeMS, *q.AfterTimeMS, q.AfterID)
	} else if q.AfterID != "" {
		return out, storeErr(CodeInvalidInput, "history boundary invalid")
	}
	args = append(args, q.Limit+1)
	ctx, cancel := context.WithTimeout(ctx, snapshotReadTimeout)
	defer cancel()
	// The page and its allocation records must come from one read snapshot, and
	// both statements must share one read connection. If the page holds its rows
	// open after a next-page probe, a second pool connection would be required
	// and a two-connection read pool could deadlock behind another reader.
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return out, storeErr(CodeSnapshotTimeout, "history query unavailable")
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, "SELECT "+hotProjection("request_records")+" FROM request_records WHERE "+strings.Join(where, " AND ")+" ORDER BY started_at_ms DESC,request_id ASC LIMIT ?", args...)
	if err != nil {
		return out, storeErr(CodeSnapshotTimeout, "history query unavailable")
	}
	defer rows.Close()
	for rows.Next() {
		r, err := scanTurnRequest(rows)
		if err != nil {
			return out, err
		}
		if len(out.Items) == q.Limit {
			out.More = true
			break
		}
		out.Items = append(out.Items, r)
	}
	if err := rows.Err(); err != nil {
		return out, storeErr(CodeSnapshotTimeout, "history query unavailable")
	}
	if err := rows.Close(); err != nil {
		return out, storeErr(CodeSnapshotTimeout, "history query unavailable")
	}
	ids := make([]string, len(out.Items))
	for i := range out.Items {
		ids[i] = out.Items[i].RequestID
	}
	allocations, err := loadAllocationRecords(ctx, tx, ids)
	if err != nil {
		return out, err
	}
	out.Allocations = allocations
	if err := tx.Commit(); err != nil {
		return out, storeErr(CodeSnapshotTimeout, "history query unavailable")
	}
	return out, nil
}
func (s *Store) ReadHistoryDetail(ctx context.Context, id string) (HistoryDetail, error) {
	if !validHex(id, 32) {
		return HistoryDetail{}, storeErr(CodeInvalidInput, "request id invalid")
	}
	ctx, cancel := context.WithTimeout(ctx, snapshotReadTimeout)
	defer cancel()
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return HistoryDetail{}, storeErr(CodeSnapshotTimeout, "history read unavailable")
	}
	defer tx.Rollback()
	r, err := loadTurnRequest(ctx, tx, id)
	if err != nil {
		return HistoryDetail{}, err
	}
	d, err := readDecision(ctx, tx, id)
	if err != nil {
		return HistoryDetail{}, err
	}
	attempts, err := readAttempts(ctx, tx, id)
	if err != nil {
		return HistoryDetail{}, err
	}
	// Single-request detail is the one reader that needs the complete attempt
	// evidence; bulk history pages stay on the bounded base record.
	allocation, err := loadAllocationRecordFull(ctx, tx, id)
	if err != nil {
		return HistoryDetail{}, err
	}
	if err := tx.Commit(); err != nil {
		return HistoryDetail{}, storeErr(CodeSnapshotTimeout, "history read unavailable")
	}
	return HistoryDetail{Request: r, Decision: d, Attempts: attempts, Allocation: allocation}, nil
}
