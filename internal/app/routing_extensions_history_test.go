package app

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"sluice/internal/store"
)

func TestHistoryDetailRoutingExtensionFacts(t *testing.T) {
	st, api := historyControlFixture(t)
	ctx := context.Background()
	id := fmt.Sprintf("%032x", 1)
	patience, described, cached := int64(4200), int64(2), int64(1)
	fallback, provider, model := "describe", "a", "m"
	prompt, output, ms := int64(900), int64(120), int64(1500)
	system, tools, read := int64(10), int64(20), int64(30)
	other, conversation, image := int64(40), int64(50), int64(60)
	if err := st.SetRequestExtras(ctx, id, store.RequestExtras{
		PatienceWaitMS: &patience, ImageFallback: &fallback, ImagesDescribed: &described, ImagesDescribedCached: &cached,
		DescriberProviderID: &provider, DescriberModelID: &model, DescriberPromptTokens: &prompt, DescriberOutputTokens: &output, DescriberMS: &ms,
		CtxSystemTokens: &system, CtxToolsTokens: &tools, CtxReadTokens: &read, CtxToolResultTokens: &other, CtxConversationTokens: &conversation, CtxImageTokens: &image,
	}); err != nil {
		t.Fatal(err)
	}
	deadline, whole := int64(30000), true
	if err := st.StartAttempt(ctx, store.AttemptStart{RequestID: id, Number: 1, ProviderID: "a", ModelID: "m", UpstreamModel: "m",
		ConfigRevision: strings.Repeat("b", 64), Reason: "initial", StartedAtMS: 1793145598000, FirstTokenDeadlineMS: &deadline, UpstreamWhole: &whole}); err != nil {
		t.Fatal(err)
	}
	detail, err := api.Detail(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	r := detail.Request
	if r.PatienceWaitMS == nil || *r.PatienceWaitMS != 4200 || r.ImageFallback == nil || *r.ImageFallback != "describe" ||
		r.ImagesDescribedCached == nil || *r.ImagesDescribedCached != 1 || r.DescriberProviderID == nil || *r.DescriberProviderID != "a" ||
		r.CtxImageTokens == nil || *r.CtxImageTokens != 60 {
		t.Fatalf("history extras = %+v", r)
	}
	if len(detail.Attempts) != 1 || detail.Attempts[0].FirstTokenDeadlineMS == nil || *detail.Attempts[0].FirstTokenDeadlineMS != 30000 ||
		detail.Attempts[0].UpstreamWhole == nil || !*detail.Attempts[0].UpstreamWhole {
		t.Fatalf("history attempt extras = %+v", detail.Attempts)
	}
}
