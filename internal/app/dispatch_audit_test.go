package app

import (
	"context"
	"net/http/httptest"
	"testing"

	"sluice/internal/gateway"
	"sluice/internal/protocol"
)

func TestBeginPrivacyKeepsAdmissionAuditMemo(t *testing.T) {
	req, err := gateway.ValidateRequest([]byte(`{"model":"router","messages":[{"role":"user","content":"hello"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	memo := req.AuditCache()
	if memo == nil {
		t.Fatal("validated request did not create an audit memo")
	}
	ctx := protocol.WithRequestAuditCache(context.Background(), memo)
	d := &Dispatcher{}
	ctx, _, finish := d.beginPrivacy(ctx, httptest.NewRecorder(), nil)
	defer finish(nil)
	if got := protocol.RequestAuditCacheFrom(ctx); got != memo {
		t.Fatal("dispatch replaced the admission memo")
	}
}
