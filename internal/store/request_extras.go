package store

import (
	"context"
	"strings"
)

// RequestExtras is the nullable routing-extension fact set for one request
// record. Nil means unknown or not applicable; every owning feature fills only
// its own members at request finalization.
type RequestExtras struct {
	PatienceWaitMS        *int64
	ImageFallback         *string
	ImagesDescribed       *int64
	ImagesDescribedCached *int64
	DescriberProviderID   *string
	DescriberModelID      *string
	DescriberPromptTokens *int64
	DescriberOutputTokens *int64
	DescriberMS           *int64
	CtxSystemTokens       *int64
	CtxToolsTokens        *int64
	CtxReadTokens         *int64
	CtxToolResultTokens   *int64
	CtxConversationTokens *int64
	CtxImageTokens        *int64
}

func validateRequestExtras(e RequestExtras) error {
	for _, value := range []*int64{
		e.PatienceWaitMS, e.ImagesDescribed, e.ImagesDescribedCached,
		e.DescriberPromptTokens, e.DescriberOutputTokens, e.DescriberMS,
		e.CtxSystemTokens, e.CtxToolsTokens, e.CtxReadTokens, e.CtxToolResultTokens,
		e.CtxConversationTokens, e.CtxImageTokens,
	} {
		if value != nil && *value < 0 {
			return storeErr(CodeInvalidInput, "request extras must not be negative")
		}
	}
	if e.ImageFallback != nil && *e.ImageFallback != "note" && *e.ImageFallback != "describe" {
		return storeErr(CodeInvalidInput, "image fallback must be note or describe")
	}
	if (e.DescriberProviderID == nil) != (e.DescriberModelID == nil) {
		return storeErr(CodeInvalidInput, "describer identity must be paired")
	}
	for _, id := range []*string{e.DescriberProviderID, e.DescriberModelID} {
		if id != nil && !configuredIDRE.MatchString(*id) {
			return storeErr(CodeInvalidInput, "describer identity invalid")
		}
	}
	if e.ImagesDescribed != nil && e.ImagesDescribedCached != nil && *e.ImagesDescribedCached > *e.ImagesDescribed {
		return storeErr(CodeInvalidInput, "cached descriptions cannot exceed descriptions")
	}
	return nil
}

// SetRequestExtras writes only the supplied nullable facts. It never changes
// terminal status or another feature's columns.
func (s *Store) SetRequestExtras(ctx context.Context, requestID string, e RequestExtras) error {
	if !validHex(requestID, 32) {
		return storeErr(CodeInvalidInput, "request id invalid")
	}
	if err := validateRequestExtras(e); err != nil {
		return err
	}
	fields := []struct {
		name  string
		value any
	}{
		{"patience_wait_ms", e.PatienceWaitMS}, {"image_fallback", e.ImageFallback},
		{"images_described", e.ImagesDescribed}, {"images_described_cached", e.ImagesDescribedCached},
		{"describer_provider_id", e.DescriberProviderID}, {"describer_model_id", e.DescriberModelID},
		{"describer_prompt_tokens", e.DescriberPromptTokens}, {"describer_output_tokens", e.DescriberOutputTokens},
		{"describer_ms", e.DescriberMS}, {"ctx_system_tokens", e.CtxSystemTokens},
		{"ctx_tools_tokens", e.CtxToolsTokens}, {"ctx_read_tokens", e.CtxReadTokens},
		{"ctx_tool_result_tokens", e.CtxToolResultTokens}, {"ctx_conversation_tokens", e.CtxConversationTokens},
		{"ctx_image_tokens", e.CtxImageTokens},
	}
	var sets []string
	var args []any
	for _, field := range fields {
		switch value := field.value.(type) {
		case *int64:
			if value == nil {
				continue
			}
		case *string:
			if value == nil {
				continue
			}
		default:
			continue
		}
		sets = append(sets, field.name+"=?")
		args = append(args, field.value)
	}
	if len(sets) == 0 {
		return nil
	}
	args = append(args, requestID)
	ctx, cancel := context.WithTimeout(ctx, attemptWriteTimeout)
	defer cancel()
	res, err := s.db.ExecContext(ctx, "UPDATE request_records SET "+strings.Join(sets, ",")+" WHERE request_id=?", args...)
	if err != nil {
		return hotWriteError(err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return storeErr(CodeRequestNotFound, "no request with this id")
	}
	return nil
}
