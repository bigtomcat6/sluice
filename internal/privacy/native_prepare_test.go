package privacy

import (
	"bytes"
	"context"
	"testing"

	"sluice/internal/jsonstrict"
	"sluice/internal/protocol"
)

// TestNativePrivacyPreparedPolicy proves the native entry uses the same frozen
// service policy, provider exemption, fail-closed paths and Prepared lifecycle
// as Chat.
func TestNativePrivacyPreparedPolicy(t *testing.T) {
	const secret = "NATIVE_PREPARED_SECRET"
	fixture := newServiceFixture(t, func(settings *Settings) {
		settings.Words = []string{secret}
		settings.UnmaskedProviders = []string{"synthetic-local"}
	}, false)
	body := []byte(`{"instructions":"value ` + secret + ` here","input":"hello"}`)
	meta := RequestMeta{ProviderID: "synthetic-remote", BaseURL: "https://api.synthetic.example/v1"}

	prep, err := fixture.svc.PrepareProtocol(context.Background(), fixture.svc.Freeze(), meta, protocol.OpenAIResponses, body)
	if err != nil {
		t.Fatalf("prepare protocol failed: code=%s", privacyErrorCode(t, err))
	}
	if prep.Body() == nil || bytes.Contains(prep.Body(), []byte(secret)) {
		t.Fatal("native prepare did not mask its instructions slot")
	}
	placeholder := preparedPlaceholder(t, "native-prepared", "TERM", prep)
	restorer := prep.Restorer()
	result, err := restorer.RestoreText("value "+placeholder+" here", PlainText)
	if err != nil || result.Text != "value "+secret+" here" {
		t.Fatalf("native mapping did not restore its own prepared value: err=%v", err)
	}
	if len(prep.Body()) > jsonstrict.MaxBytes {
		t.Fatal("native prepared body exceeds the request bound")
	}
	prep.Close()
	prep.Close()
	if prep.Body() != nil || prep.Restorer() != nil {
		t.Fatal("closed native Prepared still exposes body or restorer")
	}

	exempt, err := fixture.svc.PrepareProtocol(context.Background(), fixture.svc.Freeze(), RequestMeta{
		ProviderID: "synthetic-local",
		BaseURL:    "http://127.0.0.1:11434",
	}, protocol.Ollama, []byte(`{"model":"m","messages":[{"role":"user","content":"`+secret+`"}]}`))
	if err != nil || exempt == nil {
		t.Fatalf("exempt native prepare failed: prep=%t err=%v", exempt != nil, err)
	}
	if !bytes.Contains(exempt.Body(), []byte(secret)) || exempt.Restorer() != nil {
		t.Fatal("provider exemption did not preserve native text without a restorer")
	}
	exempt.Close()

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	canceled, err := fixture.svc.PrepareProtocol(canceledCtx, fixture.svc.Freeze(), meta, protocol.Gemini, []byte(`{"contents":[{"parts":[{"text":"`+secret+`"}]}]}`))
	if err == nil || canceled == nil || canceled.Body() != nil || canceled.Restorer() != nil {
		t.Fatal("canceled native prepare reported a dispatchable success")
	}
	canceled.Close()

	for _, invalid := range [][]byte{
		[]byte(`{"instructions":"` + secret + `","input":`),
		[]byte(`{"instructions":"` + secret + `","instructions":"` + secret + `","input":"x"}`),
	} {
		prep, err := fixture.svc.PrepareProtocol(context.Background(), fixture.svc.Freeze(), meta, protocol.OpenAIResponses, invalid)
		if err == nil || prep == nil || prep.Body() != nil || prep.Restorer() != nil {
			t.Fatalf("invalid native input did not fail closed: prep=%t err=%v", prep != nil, err)
		}
		prep.Close()
	}
}
