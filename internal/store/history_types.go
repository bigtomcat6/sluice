package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"regexp"
)

const MaxDecisionTraceBytes = 16 << 10

type DecisionCondition struct {
	Path    string `json:"path"`
	Kind    string `json:"kind"`
	Matched bool   `json:"matched"`
}

// DecisionTrace contains only the authority captured at admission, never a
// configuration document or data derived from a prompt.
type DecisionTrace struct {
	Version               int                 `json:"version"`
	State                 string              `json:"state"`
	AdmittedProvider      string              `json:"admitted_provider"`
	SelectedProvider      string              `json:"selected_provider"`
	ConfigRevision        string              `json:"config_revision"`
	SelectedGeneration    int64               `json:"selected_generation,string"`
	Source                string              `json:"source"`
	GroupID               *string             `json:"group_id"`
	RuleID                *string             `json:"rule_id"`
	EvaluatedAtMS         *int64              `json:"evaluated_at_ms"`
	DesiredProvider       *string             `json:"desired_provider"`
	GroupState            *string             `json:"group_state"`
	BindingProvider       *string             `json:"binding_provider"`
	BindingModel          *string             `json:"binding_model"`
	CacheTTLSeconds       *int64              `json:"cache_ttl_seconds"`
	BindingLastActivityMS *int64              `json:"binding_last_activity_ms"`
	Conditions            []DecisionCondition `json:"conditions"`
}

var decisionPath = regexp.MustCompile(`^[a-z][a-z0-9_.\[\]]{0,127}$`)

func validDecisionJSON(raw string) bool {
	if len(raw) > MaxDecisionTraceBytes {
		return false
	}
	var conditions []DecisionCondition
	if json.Unmarshal([]byte(raw), &conditions) != nil || conditions == nil || len(conditions) > 128 {
		return false
	}
	for _, c := range conditions {
		if !decisionPath.MatchString(c.Path) || !(c.Kind == "all" || c.Kind == "any" || c.Kind == "weekday" || c.Kind == "time" || c.Kind == "date") {
			return false
		}
	}
	return true
}
func decisionJSON(d DecisionTrace) string {
	cs := d.Conditions
	if cs == nil {
		cs = []DecisionCondition{}
	}
	b, _ := json.Marshal(cs)
	return string(b)
}
func validateDecision(d DecisionTrace) error {
	invalid := func() error { return storeErr(CodeInvalidInput, "decision metadata invalid") }
	if d.Version != 1 || !(d.State == "complete" || d.State == "truncated" || d.State == "unavailable") || !(d.Source == "manual" || d.Source == "target_group" || d.Source == "unknown") || !configuredIDRE.MatchString(d.AdmittedProvider) || !configuredIDRE.MatchString(d.SelectedProvider) || !validHex(d.ConfigRevision, 64) || d.SelectedGeneration < 1 || !validDecisionJSON(decisionJSON(d)) {
		return invalid()
	}
	for _, id := range []*string{d.GroupID, d.RuleID, d.DesiredProvider, d.BindingProvider, d.BindingModel} {
		if id != nil && !configuredIDRE.MatchString(*id) {
			return invalid()
		}
	}
	for _, n := range []*int64{d.EvaluatedAtMS, d.BindingLastActivityMS} {
		if n != nil && *n < 0 {
			return invalid()
		}
	}
	if d.CacheTTLSeconds != nil && (*d.CacheTTLSeconds < 0 || *d.CacheTTLSeconds > 86400) {
		return invalid()
	}
	if d.GroupState != nil && !(*d.GroupState == "ready" || *d.GroupState == "pending" || *d.GroupState == "error" || *d.GroupState == "unknown") {
		return invalid()
	}
	if d.Source == "target_group" && d.GroupID == nil {
		return invalid()
	}
	return nil
}

const decisionColumns = "request_id,trace_version,trace_state,admitted_provider,selected_provider,config_revision,selected_generation,source,group_id,rule_id,evaluated_at_ms,desired_provider,group_state,binding_provider,binding_model,cache_ttl_seconds,binding_last_activity_ms,trace_json"

func insertDecision(ctx context.Context, tx *sql.Tx, id string, d DecisionTrace) error {
	_, err := tx.ExecContext(ctx, "INSERT INTO request_decisions("+decisionColumns+") VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)", id, d.Version, d.State, d.AdmittedProvider, d.SelectedProvider, d.ConfigRevision, d.SelectedGeneration, d.Source, d.GroupID, d.RuleID, d.EvaluatedAtMS, d.DesiredProvider, d.GroupState, d.BindingProvider, d.BindingModel, d.CacheTTLSeconds, d.BindingLastActivityMS, decisionJSON(d))
	return hotWriteError(err)
}
func (s *Store) ReadDecision(ctx context.Context, id string) (DecisionTrace, error) {
	if !validHex(id, 32) {
		return DecisionTrace{}, storeErr(CodeInvalidInput, "request id invalid")
	}
	ctx, cancel := context.WithTimeout(ctx, snapshotReadTimeout)
	defer cancel()
	return readDecision(ctx, s.readDB, id)
}
func readDecision(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, id string) (DecisionTrace, error) {
	var d DecisionTrace
	var requestID, raw string
	err := q.QueryRowContext(ctx, "SELECT "+hotProjection("request_decisions")+" FROM request_decisions WHERE request_id=?", id).Scan(&requestID, &d.Version, &d.State, &d.AdmittedProvider, &d.SelectedProvider, &d.ConfigRevision, &d.SelectedGeneration, &d.Source, &d.GroupID, &d.RuleID, &d.EvaluatedAtMS, &d.DesiredProvider, &d.GroupState, &d.BindingProvider, &d.BindingModel, &d.CacheTTLSeconds, &d.BindingLastActivityMS, &raw)
	if err == sql.ErrNoRows {
		return DecisionTrace{Version: 1, State: "unavailable", Source: "unknown", Conditions: []DecisionCondition{}}, nil
	}
	if err != nil {
		return DecisionTrace{}, storeErr(CodeSchemaMalformed, "decision metadata unreadable")
	}
	if json.Unmarshal([]byte(raw), &d.Conditions) != nil || validateDecision(d) != nil {
		return DecisionTrace{}, storeErr(CodeSchemaMalformed, "decision metadata invalid")
	}
	return d, nil
}
