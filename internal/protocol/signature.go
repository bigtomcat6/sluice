package protocol

// Signed and sealed content is never migrated across protocols. Each protocol
// may only carry its own native signature or sealed block, and only on the part
// or event shape whose encoder preserves it exactly.

func signedPartRepresentable(target ID, p Part) bool {
	if p.Signature == "" && p.Opaque == "" {
		return true
	}
	switch target {
	case AnthropicMessages:
		if p.Kind != PartThinking || p.Origin != AnthropicMessages {
			return false
		}
		return p.Signature != "" && p.Opaque == "" || p.Signature == "" && p.Opaque != ""
	case OpenAIResponses:
		return p.Kind == PartThinking && p.Origin == OpenAIResponses && p.Signature == "" && p.Opaque != ""
	case Gemini:
		if p.Signature == "" || p.Opaque != "" || p.Origin != Gemini {
			return false
		}
		switch p.Kind {
		case PartText, PartThinking, PartToolCall:
			return true
		}
	}
	return false
}

func eventSignedContentRepresentable(target ID, ev Event) bool {
	switch ev.Kind {
	case EventSignature:
		return target == ev.Origin && (target == AnthropicMessages || target == Gemini)
	case EventOpaque:
		return target == ev.Origin && (target == AnthropicMessages || target == OpenAIResponses)
	}
	if ev.Signature == "" {
		return true
	}
	if target != Gemini || ev.Origin != Gemini {
		return false
	}
	// A native Gemini part carries its own signature; a tool start carries one
	// through the pending call. Other foreign embedded signatures have no field.
	return ev.GeminiPart != nil || ev.Kind == EventToolStart
}

// dropForeignRequestThinking removes a previous turn's sealed or signed
// reasoning that another protocol issued. Such a signature or ciphertext is
// valid only for the target that produced it, so a failover candidate drops it
// and reports the loss instead of refusing the whole request. Response
// encoders and every other signed part keep the strict refusal.
func dropForeignRequestThinking(req *Request, target ID, l *losses) {
	for mi := range req.Messages {
		for pi := range req.Messages[mi].Parts {
			p := &req.Messages[mi].Parts[pi]
			if p.Kind == PartThinking && p.Origin != target && (p.Signature != "" || p.Opaque != "") {
				if p.Compaction {
					l.note(LossCompaction)
				} else {
					l.note(LossThinkingSignature)
				}
				p.Signature, p.Opaque = "", ""
			}
		}
	}
}

func ensurePartSignatures(target ID, parts []Part) error {
	for _, p := range parts {
		if !signedPartRepresentable(target, p) {
			return unsupportedf("signed or sealed content cannot be converted")
		}
		// Nested tool-result content is always re-encoded as plain text; no
		// target preserves a signature there, including the origin protocol.
		if err := ensureUnsignedParts(p.Content); err != nil {
			return err
		}
	}
	return nil
}

func ensureUnsignedParts(parts []Part) error {
	for _, p := range parts {
		if p.Signature != "" || p.Opaque != "" {
			return unsupportedf("signed or sealed content cannot be converted")
		}
		if err := ensureUnsignedParts(p.Content); err != nil {
			return err
		}
	}
	return nil
}

func ensureRequestSignatures(target ID, req *Request) error {
	// System instructions are emitted as plain text in every protocol.
	if err := ensureUnsignedParts(req.System); err != nil {
		return err
	}
	for _, m := range req.Messages {
		if err := ensurePartSignatures(target, m.Parts); err != nil {
			return err
		}
	}
	return nil
}

func ensureResponseSignatures(target ID, resp *Response) error {
	return ensurePartSignatures(target, resp.Parts)
}
