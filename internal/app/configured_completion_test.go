package app

import (
	"sluice/internal/gateway"
	"sluice/internal/session"
	"testing"
	"time"
)

func TestConfiguredGenericCompletionClassification(t *testing.T) {
	c := completionForRequest(&session.RequestSelection{}, gateway.RelayResult{RawUsage: []byte(`{"prompt_tokens":3,"completion_tokens":2}`), TerminalState: gateway.TerminalCompleted}, nil, time.Now())
	if c.Usage.State == nil || *c.Usage.State != "partial" {
		t.Fatalf("generic completion: %+v", c)
	}
	c = completionForRequest(&session.RequestSelection{}, gateway.RelayResult{RawUsage: []byte(`{"prompt_tokens":3,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":0}}`), TerminalState: gateway.TerminalCompleted}, nil, time.Now())
	if *c.Usage.State != "complete" || c.Usage.CachedTokens == nil || *c.Usage.CachedTokens != 0 {
		t.Fatalf("generic inherited prices or lost known zero: %+v", c)
	}
}

func TestHotCompletionUsesFrozenRequestAndNulls(t *testing.T) {
	sel := &session.RequestSelection{RequestID: "00000000000000000000000000000001"}
	at := time.Unix(100, 0)
	c := completionForRequest(sel, gateway.RelayResult{CommitState: gateway.CommitNo, TerminalState: gateway.TerminalFailed, ErrorCode: "internal_error"}, nil, at)
	if c.RequestID != sel.RequestID || c.DispatchAtMS != nil || c.DurationMS != nil || c.UpstreamStatus != nil || c.FinishedAtMS == nil || *c.FinishedAtMS != 100000 {
		t.Fatal("failure invented metadata")
	}
	c = completionForRequest(sel, gateway.RelayResult{CommitState: gateway.CommitYes, TerminalState: gateway.TerminalCompleted, StartedAt: at, FinishedAt: at.Add(time.Second), RawUsage: []byte(`{"prompt_tokens":3,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":0}}`)}, &at, at.Add(time.Second))
	if c.DispatchAtMS == nil || *c.DispatchAtMS != 100000 || c.DurationMS == nil || *c.DurationMS != 1000 || c.Usage.CachedTokens == nil || *c.Usage.CachedTokens != 0 || c.Status != "completed" {
		t.Fatal("timing or known zero lost")
	}
}
