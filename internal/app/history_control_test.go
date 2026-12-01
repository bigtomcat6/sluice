package app

import (
	"context"
	"encoding/json"
	"fmt"
	"sluice/internal/control"
	"sluice/internal/store"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

func historyControlFixture(t *testing.T) (*store.Store, control.HistoryAPI) {
	t.Helper()
	st, err := openFixtureStore(t, filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	now := time.Date(2026, 10, 28, 0, 0, 0, 0, time.UTC)
	for i := 1; i <= 3; i++ {
		in := store.TurnStartInput{RequestID: fmt.Sprintf("%032x", i), Binding: store.TurnBinding{SessionHash: strings.Repeat("a", 64), EndpointID: "build", ProviderID: "a", ModelID: "m", CreatedAtMS: now.UnixMilli() - 1000, LastActivityAtMS: now.UnixMilli() - 1000}, UpstreamModel: "m", ConfigRevision: strings.Repeat("b", 64), TurnKind: "new_turn", Decision: "new_session", SelectionGeneration: 1, StartedAtMS: now.UnixMilli() - 1000}
		if err := st.StartTurn(context.Background(), in); err != nil {
			t.Fatal(err)
		}
	}
	api, err := historyForControl(st, "epoch-a", func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	return st, api
}
func TestHistoryCursorFilterAndEpoch(t *testing.T) {
	st, api := historyControlFixture(t)
	ctx := context.Background()
	page, err := api.Query(ctx, control.HistoryQuery{Limit: 1})
	if err != nil || len(page.Items) != 1 || page.NextCursor == nil {
		t.Fatalf("%+v %v", page, err)
	}
	next, err := api.Query(ctx, control.HistoryQuery{Limit: 1, Cursor: *page.NextCursor})
	if err != nil || next.Items[0].RequestID == page.Items[0].RequestID {
		t.Fatalf("%+v %v", next, err)
	}
	if _, err := api.Query(ctx, control.HistoryQuery{Limit: 1, Cursor: *page.NextCursor, Provider: "b"}); err == nil {
		t.Fatal("cursor allowed different filters")
	}
	other, err := historyForControl(st, "epoch-b", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	_, err = other.Query(ctx, control.HistoryQuery{Cursor: *page.NextCursor})
	if e, ok := err.(*control.ConfigError); !ok || e.Code != "history_cursor_expired" || e.Status != 409 {
		t.Fatalf("epoch error=%v", err)
	}
	cursor := *page.NextCursor
	cursor = cursor[:len(cursor)-2] + "__"
	if _, err := api.Query(ctx, control.HistoryQuery{Cursor: cursor}); err == nil {
		t.Fatal("tampered cursor accepted")
	}
}
func TestHistoryInvalidRangesAndFilters(t *testing.T) {
	_, api := historyControlFixture(t)
	for _, q := range []control.HistoryQuery{{Limit: 101}, {Limit: -1}, {From: "not-a-time"}, {To: "2027-01-01T00:00:00Z"}, {From: "2026-01-01T00:00:00Z"}, {Provider: "bad'"}, {SessionHash: "raw-session"}, {Status: "bad"}, {ErrorCode: "secret prose"}} {
		if _, err := api.Query(context.Background(), q); err == nil {
			t.Fatalf("invalid query accepted: %+v", q)
		}
	}
}
func TestHistoryByteBoundContinuation(t *testing.T) {
	st, api := historyControlFixture(t)
	ctx := context.Background()
	for i := 100; i < 205; i++ {
		in := store.TurnStartInput{RequestID: fmt.Sprintf("%032x", i), Binding: store.TurnBinding{SessionHash: strings.Repeat("c", 64), EndpointID: strings.Repeat("e", 64), ProviderID: strings.Repeat("p", 64), ModelID: strings.Repeat("m", 64), CreatedAtMS: 1793145599000, LastActivityAtMS: 1793145599000}, UpstreamModel: strings.Repeat("u", 256), ConfigRevision: strings.Repeat("d", 64), TurnKind: "new_turn", Decision: "new_session", SelectionGeneration: 1, StartedAtMS: 1793145599000}
		if e := st.StartTurn(ctx, in); e != nil {
			t.Fatal(e)
		}
	}
	seen := map[string]bool{}
	q := control.HistoryQuery{Limit: 100}
	for {
		p, e := api.Query(ctx, q)
		if e != nil {
			t.Fatal(e)
		}
		raw, _ := json.Marshal(p)
		if len(raw) > control.MaxHistoryPageBytes {
			t.Fatal("page bytes", len(raw))
		}
		for _, row := range p.Items {
			if seen[row.RequestID] {
				t.Fatal("duplicate pagination")
			}
			seen[row.RequestID] = true
		}
		if p.NextCursor == nil {
			break
		}
		q.Cursor = *p.NextCursor
	}
	if len(seen) != 108 {
		t.Fatal("continuation skipped row", len(seen))
	}
}

func TestHistoryAttemptUsageSafeIntegerProjection(t *testing.T) {
	const safe int64 = 9007199254740991
	for _, tc := range []struct {
		name  string
		value *int64
		want  *int64
		known bool
	}{
		{"missing", nil, nil, false}, {"zero", ptrInt64(0), ptrInt64(0), true},
		{"safe_boundary", ptrInt64(safe), ptrInt64(safe), true},
		{"one_over", ptrInt64(safe + 1), nil, false},
		{"int64_max", ptrInt64(9223372036854775807), nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, api := historyControlFixture(t)
			ctx := context.Background()
			id := fmt.Sprintf("%032x", 1)
			at := int64(1793145599000)
			if e := st.StartAttempt(ctx, store.AttemptStart{RequestID: id, Number: 1, ProviderID: "a", ModelID: "m", UpstreamModel: "m", ConfigRevision: strings.Repeat("b", 64), Reason: "initial", StartedAtMS: at}); e != nil {
				t.Fatal(e)
			}
			state := "complete"
			if tc.value == nil {
				state = "missing"
			}
			u := store.CompletionUsage{PromptTokens: tc.value, CachedTokens: tc.value, OutputTokens: tc.value, State: &state}
			out := store.AttemptOutcome{RequestID: id, Number: 1, FinishedAtMS: at + 1000, Status: "completed", CommitState: "yes", Usage: u}
			provider, upstream := "a", "m"
			if _, e := st.FinalizeFailover(ctx, store.FailoverFinalization{Completion: store.Completion{RequestID: id, FinishedAtMS: ptrInt64(at + 1000), Status: "completed", CommitState: "yes", Usage: u}, FinalAttempt: &out, EffectiveProvider: &provider, EffectiveUpstream: &upstream, State: "not_needed"}); e != nil {
				t.Fatal(e)
			}
			detail, e := api.Detail(ctx, id)
			if e != nil {
				t.Fatal(e)
			}
			raw, e := json.Marshal(detail)
			if e != nil {
				t.Fatal(e)
			}
			var envelope map[string]json.RawMessage
			if e = json.Unmarshal(raw, &envelope); e != nil {
				t.Fatal(e)
			}
			var attempts []map[string]json.RawMessage
			if e = json.Unmarshal(envelope["attempts"], &attempts); e != nil || len(attempts) != 1 {
				t.Fatal(string(raw), e)
			}
			for _, name := range []string{"prompt_tokens", "cached_tokens", "output_tokens"} {
				expected := "null"
				if tc.want != nil {
					expected = strconv.FormatInt(*tc.want, 10)
				}
				if string(attempts[0][name]) != expected {
					t.Errorf("%s = %s, want %s", name, attempts[0][name], expected)
				}
			}
			if detail.AttemptUsage == nil || detail.AttemptUsage.Known != tc.known {
				t.Fatalf("total known = %#v", detail.AttemptUsage)
			}
			stored, e := st.ReadAttempts(ctx, id)
			if e != nil || len(stored) != 1 {
				t.Fatal(stored, e)
			}
			for _, v := range []*int64{stored[0].PromptTokens, stored[0].CachedTokens, stored[0].OutputTokens} {
				if !reflect.DeepEqual(v, tc.value) {
					t.Fatal("projection changed durable usage", stored[0])
				}
			}
		})
	}
}

func TestHistoryAttemptProjectionPreservesOtherFieldsAndUnknownTotal(t *testing.T) {
	st, api := historyControlFixture(t)
	ctx := context.Background()
	id := fmt.Sprintf("%032x", 1)
	at := int64(1793145599000)
	huge := int64(9223372036854775807)
	for n, provider := range []string{"a", "b"} {
		number := int64(n + 1)
		reason := "initial"
		if n == 1 {
			reason = "retryable_http"
		}
		if e := st.StartAttempt(ctx, store.AttemptStart{RequestID: id, Number: number, ProviderID: provider, ModelID: "m", UpstreamModel: provider + "/m", ConfigRevision: strings.Repeat("b", 64), Reason: reason, StartedAtMS: at + int64(n)}); e != nil {
			t.Fatal(e)
		}
		usage := store.CompletionUsage{PromptTokens: ptrInt64(20), CachedTokens: ptrInt64(0), OutputTokens: ptrInt64(5), State: ptrString("complete")}
		status, commit, code, httpStatus := "completed", "yes", (*string)(nil), int64(200)
		if n == 0 {
			usage.PromptTokens = &huge
			usage.OutputTokens = &huge
			status, commit, code, httpStatus = "failed", "no", ptrString("upstream_unavailable"), 503
		}
		out := store.AttemptOutcome{RequestID: id, Number: number, FinishedAtMS: at + 10 + int64(n), Status: status, CommitState: commit, UpstreamStatus: &httpStatus, TTFTMS: ptrInt64(0), ErrorCode: code, Usage: usage}
		if n == 0 {
			if e := st.FinishAttempt(ctx, out); e != nil {
				t.Fatal(e)
			}
		} else {
			upstream := "b/m"
			if _, e := st.FinalizeFailover(ctx, store.FailoverFinalization{Completion: store.Completion{RequestID: id, FinishedAtMS: &out.FinishedAtMS, Status: "completed", CommitState: "yes", Usage: usage}, FinalAttempt: &out, EffectiveProvider: &provider, EffectiveUpstream: &upstream, State: "used"}); e != nil {
				t.Fatal(e)
			}
		}
	}
	d, e := api.Detail(ctx, id)
	if e != nil || len(d.Attempts) != 2 {
		t.Fatal(d, e)
	}
	first, last := d.Attempts[0], d.Attempts[1]
	if first.PromptTokens != nil || first.OutputTokens != nil || first.CachedTokens == nil || *first.CachedTokens != 0 {
		t.Fatal("unsafe and zero counters", first)
	}
	if first.Provider != "a" || first.Model != "m" || first.Reason != "initial" || first.Status != "failed" || first.ErrorCode == nil || *first.ErrorCode != "upstream_unavailable" || first.UpstreamStatus == nil || *first.UpstreamStatus != 503 || first.TTFTMS == nil || *first.TTFTMS != 0 || first.FinishedAtMS == nil || *first.FinishedAtMS != at+10 || first.RecoveredAtMS != nil {
		t.Fatal("attempt facts lost", first)
	}
	if last.Number != 2 || last.Provider != "b" || last.PromptTokens == nil || *last.PromptTokens != 20 || last.OutputTokens == nil || *last.OutputTokens != 5 || d.Request.EffectiveProvider == nil || *d.Request.EffectiveProvider != "b" {
		t.Fatal("successful backup facts lost", d)
	}
	if d.AttemptUsage == nil || d.AttemptUsage.Known || d.AttemptUsage.PromptTokens != nil || d.AttemptUsage.CachedTokens != nil || d.AttemptUsage.OutputTokens != nil {
		t.Fatal("unsafe total became zero/known", d.AttemptUsage)
	}
}
