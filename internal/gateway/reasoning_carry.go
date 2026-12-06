package gateway

import (
	"encoding/json"
	"errors"
	"math"

	"sluice/internal/configured"
	"sluice/internal/protocol"
	"sluice/internal/reasoningcarry"
	"sluice/internal/requestbudget"
	"sluice/internal/upstream"
)

const (
	CodeCarryState       = "reasoning_carry_state_required"
	CodeCarryUnavailable = "reasoning_carry_unavailable"
	CodeCarryRejected    = "reasoning_carry_rejected"
	carryStateDetail     = "reasoning history cannot be verified; restore the Router state directory or start a new session"
	carryWriteDetail     = "sealed reasoning could not be saved; restore the Router state directory before continuing"
	carryRejectDetail    = "the upstream rejected replayed sealed reasoning"
	carryInclude         = `["reasoning.encrypted_content"]`
)

// ReasoningCarryRequest is request-local proof established before selection.
// Only authenticated records from this route are eligible for restoration.
type ReasoningCarryRequest struct {
	store                  *reasoningcarry.Store
	endpoint, model, chain string
	ownerErr               error
	records                map[string]reasoningcarry.Record
	explicitChange         bool
}

// AdmitReasoningCarry inspects only Chat's validated call/result ID slots. The
// owner function uses the current session header to identify each issuing link.
func AdmitReasoningCarry(req *ValidatedRequest, store *reasoningcarry.Store, endpoint string, owner func(string) (string, error)) error {
	if sourceProtocol(*req) != protocol.OpenAIChat {
		return nil
	}
	chain, ownerErr := owner(endpoint)
	c := &ReasoningCarryRequest{store: store, endpoint: endpoint, model: req.Model, chain: chain, ownerErr: ownerErr}
	req.Carry = c
	var messages []json.RawMessage
	if err := decodeStructuralFields(req.Body, map[string]any{"messages": &messages}); err != nil {
		return errf(CodeCarryState, carryStateDetail)
	}
	seen := make(map[string]bool)
	reader := store.Reader()
	var total int64
	load := func(id string) error {
		if !reasoningcarry.HasPrefix(id) || seen[id] {
			return nil
		}
		if c.ownerErr != nil {
			return c.ownerErr
		}
		if !reasoningcarry.ValidID(id) || len(seen) >= 256 {
			return errf(CodeCarryState, carryStateDetail)
		}
		record, err := reader.Load(id)
		if err != nil {
			return errf(CodeCarryState, carryStateDetail)
		}
		ownerChain := chain
		if record.Endpoint != endpoint {
			ownerChain, err = owner(record.Endpoint)
		}
		if err != nil || ownerChain != record.Chain {
			return errf(CodeCarryState, carryStateDetail)
		}
		seen[id] = true
		// A changed binding alone does not prove that the client chose another link.
		if req.Model == endpoint && record.Model == record.Endpoint && req.Model != record.Model {
			c.explicitChange = true
			return nil
		}
		if c.records == nil {
			c.records = make(map[string]reasoningcarry.Record)
		}
		for _, item := range record.Items {
			total += int64(len(item.Ciphertext) + len(item.Summary) + len(item.ID))
		}
		if total > req.bodyLimits().HardCapLimit() {
			return errf(CodeBodyTooLarge, "sealed reasoning history exceeds the size limit")
		}
		c.records[id] = record
		return nil
	}
	for _, msg := range messages {
		_, ids, err := chatToolMessage(msg)
		if err != nil {
			return err
		}
		for _, id := range ids {
			if err := load(id); err != nil {
				return err
			}
		}
	}
	return sizeRefusal(req.bodyLimits().ReserveConservative(requestCarryBound(req, total)))
}

func requestCarryBound(req *ValidatedRequest, total int64) int64 {
	if total == 0 {
		return 0
	}
	return int64(len(req.Body)) + 6*total
}

func carryIssuer(route configured.Route) reasoningcarry.Issuer {
	id, _ := configured.ProtocolForAPI(route.API)
	base, _ := configured.CanonicalBaseURL(route.BaseURL)
	return reasoningcarry.Issuer{ProviderID: route.ProviderID, Protocol: string(id), CanonicalURL: base + "/responses", WireModel: route.UpstreamModel, Credential: route.Credential}
}

func (c *ReasoningCarryRequest) targetCanSeal(route configured.Route) bool {
	if c == nil || len(c.records) == 0 {
		return false
	}
	id, _ := configured.ProtocolForAPI(route.API)
	return id == protocol.OpenAIResponses && upstream.IsOfficialTarget(route, id)
}

func (c *ReasoningCarryRequest) sealedRecord(route configured.Route, rec reasoningcarry.Record) bool {
	if !c.targetCanSeal(route) || route.EndpointID != rec.Endpoint {
		return false
	}
	return carryIssuer(route) == rec.Issuer
}

func (c *ReasoningCarryRequest) hasSealed(route configured.Route) bool {
	if c == nil {
		return false
	}
	for _, rec := range c.records {
		if c.sealedRecord(route, rec) {
			return true
		}
	}
	return false
}

func (c *ReasoningCarryRequest) hasSummary() bool {
	if c == nil {
		return false
	}
	for _, rec := range c.records {
		for _, item := range rec.Items {
			if item.Summary != "" {
				return true
			}
		}
	}
	return false
}

func (c *ReasoningCarryRequest) restore(req *protocol.Request, route configured.Route) ([]string, error) {
	if c == nil || len(c.records) == 0 {
		return nil, nil
	}
	var losses []string
	var restored int
	for i := range req.Messages {
		parts := req.Messages[i].Parts
		out := make([]protocol.Part, 0, len(parts))
		var text []protocol.Part
		var round string
		textPosition := -1
		for _, part := range parts {
			if rec, ok := c.records[part.ID]; part.Kind == protocol.PartToolCall && ok && rec.HasText {
				textPosition = rec.BeforeCall
				break
			}
		}
		position := 0
		for _, part := range parts {
			switch part.Kind {
			case protocol.PartText:
				if req.Messages[i].Role == protocol.RoleAssistant {
					text = append(text, part)
					continue
				}
			case protocol.PartToolCall:
				rec, ok := c.records[part.ID]
				if ok {
					if position != rec.BeforeCall || round != "" && round != rec.Round {
						return nil, errf(CodeCarryState, carryStateDetail)
					}
					round = rec.Round
					sealed := c.sealedRecord(route, rec)
					for _, item := range rec.Items {
						restoredPart := protocol.Part{Kind: protocol.PartThinking, Origin: protocol.OpenAIResponses, ID: item.ID, Text: item.Summary}
						if sealed {
							restoredPart.Opaque = item.Ciphertext
						} else {
							// A foreign target may keep the summary text only.
							// The ciphertext is valid only for its issuer.
							losses = mergeLosses(losses, []string{protocol.LossThinkingSignature})
						}
						out = append(out, restoredPart)
					}
					if rec.HasText && position == textPosition {
						for j := range text {
							text[j].Phase, text[j].HasPhase, text[j].PhaseNull = rec.Phase, rec.HasPhase, rec.PhaseNull
						}
					}
					if sealed {
						part.ID = rec.Original
					}
					restored++
				}
				if textPosition < 0 || position == textPosition {
					out = append(out, text...)
					text = nil
				}
				position++
			case protocol.PartToolResult:
				if rec, ok := c.records[part.CallID]; ok && c.sealedRecord(route, rec) {
					part.CallID = rec.Original
				}
			}
			out = append(out, part)
		}
		req.Messages[i].Parts = append(out, text...)
	}
	if restored != len(c.records) {
		return nil, errf(CodeCarryState, carryStateDetail)
	}
	return losses, nil
}

// ForSend checks the store immediately before transport. sensitive also covers
// a deliberate none request that still restores existing sealed history.
func (c *ReasoningCarryRequest) ForSend(route configured.Route, wire []byte) (capture *ReasoningCarryResponse, sensitive bool, err error) {
	if c == nil {
		return nil, false, nil
	}
	if route.API != "openai-responses" || !upstream.IsOfficialTarget(route, protocol.OpenAIResponses) {
		// A target that cannot carry sealed reasoning still sends the body
		// with that history dropped. Replaying records must not persist
		// upstream text that may echo the sealed summary.
		return nil, c.Replaying(), nil
	}
	var fields struct {
		Include   json.RawMessage
		Reasoning struct{ Effort string }
	}
	if json.Unmarshal(wire, &fields) != nil {
		return nil, false, errf(CodeCarryState, carryStateDetail)
	}
	sensitive = len(c.records) != 0
	var intent *protocol.Reasoning
	if fields.Reasoning.Effort != "" {
		intent = &protocol.Reasoning{Effort: fields.Reasoning.Effort}
	}
	requirement, _ := upstream.OfficialSendRequirement(route, protocol.OpenAIResponses, intent)
	if requirement == upstream.ThinkingSendNotRequired && len(fields.Include) == 0 {
		return nil, sensitive, nil
	}
	if string(fields.Include) != carryInclude || requirement == upstream.ThinkingSendNotRequired {
		return nil, sensitive, errf(CodeCarryState, carryStateDetail)
	}
	if c.ownerErr != nil {
		return nil, sensitive, c.ownerErr
	}
	if c.store.CheckWritable() != nil {
		return nil, true, errf(CodeCarryUnavailable, carryWriteDetail)
	}
	round, err := reasoningcarry.NewID()
	if err != nil {
		return nil, true, errf(CodeCarryUnavailable, carryWriteDetail)
	}
	return &ReasoningCarryResponse{store: c.store, record: reasoningcarry.Record{Version: 2, Chain: c.chain, Model: c.model, Endpoint: c.endpoint, Round: round, Issuer: carryIssuer(route)}}, true, nil
}

func (c *ReasoningCarryRequest) Replaying() bool { return c != nil && len(c.records) != 0 }

func (c *ReasoningCarryRequest) ExplicitChainChange() bool { return c != nil && c.explicitChange }

// stripInternalCarryInclude is for consumers of an already assembled body,
// never for admitting the client's Responses payload.
func stripInternalCarryInclude(id protocol.ID, body json.RawMessage) json.RawMessage {
	if id != protocol.OpenAIResponses {
		return body
	}
	top, err := decodeTopLevel(body)
	if err != nil || string(top["include"]) != carryInclude {
		return body
	}
	delete(top, "include")
	return encodeRawObject(top)
}

// CheckContext counts restored ciphertext on the final body without an instance
// media audit. The dispatch path already applies its own media/capability policy.
func (c *ReasoningCarryRequest) CheckContext(route configured.Route, wire []byte, limit int64) error {
	if !c.Replaying() {
		return nil
	}
	limit = (requestbudget.Limits{HardCap: limit}).HardCapLimit()
	if int64(len(wire)) > limit {
		return errf(CodeBodyTooLarge, "the selected request exceeds the size limit")
	}
	if !c.hasSealed(route) {
		// A target that cannot receive the ciphertext has only the ordinary
		// converted body; nothing extra is restored for this size check.
		return nil
	}
	body := stripInternalCarryInclude(protocol.OpenAIResponses, wire)
	decoded, err := decodeBudgetRequest(protocol.OpenAIResponses, body, limit)
	if err != nil {
		return selectedProtocolError(err)
	}
	budget := RequestBudget{Output: route.Limit.Output}
	if decoded.MaxTokens != nil {
		budget.Output = *decoded.MaxTokens
	}
	if err := checkCapacityInputs(route, budget); err != nil {
		return err
	}
	if budget.Output > route.Limit.Output {
		return OutputBudgetExceeded()
	}
	input := estimateDecodedInput(decoded)
	if budget.Output > math.MaxInt64-input || input+budget.Output > route.Limit.Context {
		return errf(CodeContextLengthExceeded, "the replayed reasoning and conversation exceed the selected context limit")
	}
	return nil
}

// ReasoningCarryResponse is a single relay's private accumulator. After an
// opaque item, all subsequent calls get durable IDs, even parallel siblings
// with no intervening reasoning. Late phase updates replace only the shared
// turn snapshot, not the immutable records for the IDs already delivered.
type ReasoningCarryResponse struct {
	store        *reasoningcarry.Store
	record       reasoningcarry.Record
	seenOpaque   bool
	summary      map[string]string
	summaryBytes int
	textID       string
	textPhase    reasoningcarry.Phase
	issuedText   map[string][]int
	phases       map[int]reasoningcarry.Phase
	phasesDirty  bool
}

func (c *ReasoningCarryResponse) opaque(id, text, summary string) error {
	if len(c.record.Items) >= reasoningcarry.MaxItems {
		return errf(CodeCarryUnavailable, carryWriteDetail)
	}
	c.seenOpaque = true
	c.record.Items = append(c.record.Items, reasoningcarry.Item{ID: id, Ciphertext: text, Summary: summary})
	return nil
}

func (c *ReasoningCarryResponse) call(id string) (string, error) {
	defer func() {
		c.record.BeforeCall++
		c.record.HasText = false
		c.textID = ""
		c.textPhase = reasoningcarry.Phase{}
	}()
	if !c.seenOpaque {
		return id, nil
	}
	if c.record.HasText {
		if c.phases == nil {
			c.phases = make(map[int]reasoningcarry.Phase)
			c.issuedText = make(map[string][]int)
		}
		pos := c.record.BeforeCall
		c.phases[pos] = c.textPhase
		c.phasesDirty = true
		// Responses emits ToolStart in a separate frame from phase updates.
		// Persist this call's text position before exposing its replacement ID.
		if err := c.flushPhases(); err != nil {
			return "", err
		}
		c.issuedText[c.textID] = append(c.issuedText[c.textID], pos)
	}
	replacement, err := reasoningcarry.NewID()
	if err == nil {
		c.record.Original, c.record.Replacement = id, replacement
		err = c.store.Save(c.record)
	}
	if err != nil {
		return "", errf(CodeCarryUnavailable, carryWriteDetail)
	}
	c.record.Items = nil
	return replacement, nil
}

func (c *ReasoningCarryResponse) text(id string, phase reasoningcarry.Phase) {
	if !c.record.HasText {
		c.record.HasText, c.textID = true, id
	}
	c.updatePhase(id, phase)
}

func (c *ReasoningCarryResponse) updatePhase(id string, phase reasoningcarry.Phase) {
	if !phase.Set {
		return
	}
	if c.record.HasText && id == c.textID {
		c.textPhase = phase
	}
	for _, pos := range c.issuedText[id] {
		if c.phases[pos] != phase {
			c.phases[pos] = phase
			c.phasesDirty = true
		}
	}
}

func (c *ReasoningCarryResponse) flushPhases() error {
	if !c.phasesDirty {
		return nil
	}
	if err := c.store.SavePhases(c.record.Round, c.phases); err != nil {
		return errf(CodeCarryUnavailable, carryWriteDetail)
	}
	c.phasesDirty = false
	return nil
}

func (c *ReasoningCarryResponse) parts(resp *protocol.Response) (*protocol.Response, error) {
	out := *resp
	out.Parts = nil
	for _, part := range resp.Parts {
		switch part.Kind {
		case protocol.PartThinking:
			if part.Origin == protocol.OpenAIResponses && part.Opaque != "" {
				if err := c.opaque(part.ID, part.Opaque, part.Text); err != nil {
					return nil, err
				}
				continue
			}
		case protocol.PartText:
			if part.Text != "" {
				c.text(part.ID, reasoningcarry.Phase{Value: part.Phase, Set: part.HasPhase, Null: part.PhaseNull})
			}
		case protocol.PartToolCall:
			id, err := c.call(part.ID)
			if err != nil {
				return nil, err
			}
			part.ID = id
		}
		out.Parts = append(out.Parts, part)
	}
	if err := c.flushPhases(); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *ReasoningCarryResponse) event(ev protocol.Event) (protocol.Event, bool, error) {
	switch ev.Kind {
	case protocol.EventThinking:
		if c.summary == nil {
			c.summary = make(map[string]string)
		}
		c.summaryBytes += len(ev.Text)
		if c.summaryBytes > reasoningcarry.MaxRecordBytes {
			return ev, false, errf(CodeCarryUnavailable, carryWriteDetail)
		}
		c.summary[ev.ID] += ev.Text
		return ev, false, nil
	case protocol.EventOpaque:
		return ev, false, c.opaque(ev.ID, ev.Text, c.summary[ev.ID])
	case protocol.EventText:
		if ev.Text != "" {
			c.text(ev.ID, reasoningcarry.Phase{Value: ev.Phase, Set: ev.HasPhase, Null: ev.PhaseNull})
		}
	case protocol.EventPhase:
		c.updatePhase(ev.ID, reasoningcarry.Phase{Value: ev.Phase, Set: ev.HasPhase, Null: ev.PhaseNull})
	case protocol.EventToolStart:
		var err error
		ev.ID, err = c.call(ev.ID)
		return ev, true, err
	}
	return ev, true, nil
}

func carryRelayFailure(err error) (*Error, bool) {
	var e *Error
	ok := errors.As(err, &e) && (e.Code == CodeCarryUnavailable || e.Code == CodeCarryRejected)
	return e, ok
}
