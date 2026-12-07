package gateway

import (
	"errors"
	"sort"

	"sluice/internal/configured"
	"sluice/internal/decisions"
	"sluice/internal/protocol"
	"sluice/internal/upstream"
)

// selectedConversationOptions freezes the exact target policy the previous Go
// decode/encode seam passed to protocol.RequestOptions. The default output
// limit is only a fallback for a target that requires one; an explicit account
// override is separate so an absent value stays distinguishable from zero.
func selectedConversationOptions(req ValidatedRequest, route configured.Route, target protocol.ID, intent *protocol.Reasoning, checkOutputBound bool, output *int64) decisions.ConversationOptions {
	defaultMaxTokens := route.Limit.Output
	if output != nil {
		defaultMaxTokens = *output
	}
	if !checkOutputBound && defaultMaxTokens < 1 {
		// The policy view has no account limit. A positive placeholder lets the
		// encoder check target-required shape; it is never dispatched.
		defaultMaxTokens = 1
	}
	options := decisions.ConversationOptions{
		Model:          route.UpstreamModel,
		Stream:         req.Stream,
		Intent:         selectedConversationIntent(intent),
		Strict:         true,
		AllowMaxEffort: upstream.IsOfficialTarget(route, target),
		HardCap:        req.bodyLimits().HardCapLimit(),
	}
	if defaultMaxTokens > 0 {
		options.DefaultMaxTokens = &defaultMaxTokens
	}
	if output != nil {
		options.MaxTokensOverride = output
	}
	if checkOutputBound {
		limit := route.Limit.Output
		options.OutputLimit = &limit
	}
	if upstream.IsMistralChat(route) {
		// The final Chat preparation turns this text into a thinking block.
		options.ChatReasoningField = "reasoning_content"
	}
	return options
}

// selectedProtocolRequestOptions projects the frozen conversation policy onto
// the Go codec's option view. The same-wire Go codec path and the cross-wire
// Rust operation therefore derive their default output limit, official
// max-effort grant and Chat reasoning field from one place, never from two
// drifting copies.
func selectedProtocolRequestOptions(options decisions.ConversationOptions) protocol.RequestOptions {
	projected := protocol.RequestOptions{
		Model:              options.Model,
		Stream:             options.Stream,
		Strict:             options.Strict,
		AllowMaxEffort:     options.AllowMaxEffort,
		ChatReasoningField: options.ChatReasoningField,
	}
	if options.DefaultMaxTokens != nil {
		projected.DefaultMaxTokens = *options.DefaultMaxTokens
	}
	return projected
}

// selectedConversationIntent projects the resolved thinking intent. The zero
// Reasoning means an explicit on-without-level and stays distinct from a nil
// intent, which clears any decoded value.
func selectedConversationIntent(intent *protocol.Reasoning) *decisions.ConversationIntent {
	if intent == nil {
		return nil
	}
	projected := &decisions.ConversationIntent{Disabled: intent.Disabled, BudgetTokens: intent.BudgetTokens}
	if !intent.Disabled && intent.BudgetTokens == nil {
		projected.Effort = intent.Effort
	}
	return projected
}

// selectedCarryRecords projects the admitted, authenticated carry records. It
// never copies store, owner, issuer, endpoint or model authority: those checks
// already ran in Go, and the crate only restores the exact recorded material.
// The sealed decision is made per record against the exact target: a foreign
// record sends only summaries and no original IDs, so its sealed material can
// never reach the crate.
func selectedCarryRecords(carry *ReasoningCarryRequest, route configured.Route) []decisions.CarryRecord {
	if carry == nil || len(carry.records) == 0 {
		return nil
	}
	keys := make([]string, 0, len(carry.records))
	for replacement := range carry.records {
		keys = append(keys, replacement)
	}
	sort.Strings(keys)
	records := make([]decisions.CarryRecord, 0, len(keys))
	for _, replacement := range keys {
		record := carry.records[replacement]
		sealed := carry.sealedRecord(route, record)
		projected := decisions.CarryRecord{
			Replacement: replacement,
			Round:       record.Round,
			BeforeCall:  record.BeforeCall,
			HasText:     record.HasText,
			Sealed:      sealed,
		}
		if sealed {
			projected.Original = record.Original
		}
		if record.HasText {
			projected.Phase = &decisions.CarryPhase{Set: record.HasPhase, Null: record.PhaseNull, Value: record.Phase}
		}
		for _, item := range record.Items {
			projectedItem := decisions.CarryItem{ID: item.ID, Summary: item.Summary}
			// The ciphertext is valid only for its issuer. A foreign target
			// receives the summary and never the sealed payload.
			if sealed {
				projectedItem.Ciphertext = item.Ciphertext
			}
			projected.Items = append(projected.Items, projectedItem)
		}
		records = append(records, projected)
	}
	return records
}

// selectedConversationError maps the crate's stable conversion outcome onto the
// exact gateway categories selectedProtocolError already produced. Only a
// field-shaped refusal exposes the codec's fixed diagnostic; every other
// category keeps its pre-existing text.
func selectedConversationError(err error) error {
	if errors.Is(err, decisions.ErrConversationTooLarge) {
		return errf(CodeBodyTooLarge, "the selected request exceeds the size limit")
	}
	var failure *decisions.ConversationError
	if errors.As(err, &failure) {
		switch failure.Code {
		case decisions.ConversationCodeUnsupportedFeature:
			mapped := &Error{Code: CodeUnsupportedFeature, Detail: "the selected target cannot represent the request"}
			if failure.FieldShaped {
				mapped.reason = reasonUnsupportedField
				mapped.field = failure.Field
				mapped.clientMessage = failure.Detail
			}
			return mapped
		case decisions.ConversationCodeInvalidToolCallID:
			return &Error{Code: CodeInvalidToolHistory, Detail: "the selected request has an invalid tool history"}
		case decisions.ConversationCodeMissingMaxTokens:
			return &Error{Code: CodeInvalidRequest, Detail: "effective output limit is invalid", reason: reasonOutputLimit}
		case decisions.ConversationCodeCarryState:
			return errf(CodeCarryState, carryStateDetail)
		case decisions.ConversationCodeStreamChanged:
			return errf(CodeInvalidRequest, "the effective stream mode changed")
		case decisions.ConversationCodeTooLarge:
			return errf(CodeBodyTooLarge, "the selected request exceeds the size limit")
		}
	}
	return errf(CodeInvalidRequest, "the selected request could not be converted")
}
