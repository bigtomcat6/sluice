package modelcatalog

// comparisonState counts only fields known on both sides. A field known on
// exactly one side makes the comparison incomplete: partial absence never
// becomes equality.
type comparisonState struct {
	comparable int
	oneSided   int
	differing  []string
}

func (s *comparisonState) intField(name string, provider, reference *int64) {
	if provider == nil && reference == nil {
		return
	}
	if provider == nil || reference == nil {
		s.oneSided++
		return
	}
	s.comparable++
	if *provider != *reference {
		s.differing = append(s.differing, name)
	}
}

func (s *comparisonState) boolField(name string, provider, reference *bool) {
	if provider == nil && reference == nil {
		return
	}
	if provider == nil || reference == nil {
		s.oneSided++
		return
	}
	s.comparable++
	if *provider != *reference {
		s.differing = append(s.differing, name)
	}
}

func (s *comparisonState) modalitiesField(name string, provider, reference *[]string) {
	if provider == nil && reference == nil {
		return
	}
	if provider == nil || reference == nil {
		s.oneSided++
		return
	}
	s.comparable++
	if modalityKey(*provider) != modalityKey(*reference) {
		s.differing = append(s.differing, name)
	}
}

// compareCatalogDetails uses only the reference row resolved by the configured
// official template ID and the exact upstream model ID. Fields are compared in
// a fixed order so differing_fields is deterministic.
func compareCatalogDetails(details *CatalogItemDetails, reference *metadataRow) CatalogItemComparison {
	comparison := CatalogItemComparison{
		Status:          ComparisonUnknown,
		DifferingFields: []string{},
		ReferenceSource: ComparisonReferenceModelsDev,
	}
	if details == nil || reference == nil {
		return comparison
	}
	if reference.provider != "" {
		provider := reference.provider
		comparison.OfficialProvider = &provider
	}
	id := reference.item.UpstreamID
	comparison.OfficialID = &id

	state := comparisonState{differing: []string{}}
	state.intField("context_window", details.ContextWindow, reference.contextWindow)
	state.intField("max_input_tokens", details.MaxInputTokens, reference.maxInputTokens)
	state.intField("max_output_tokens", details.MaxOutputTokens, reference.maxOutputTokens)
	state.modalitiesField("input_modalities", details.InputModalities, reference.inputModalities)
	state.modalitiesField("output_modalities", details.OutputModalities, reference.outputModalities)
	state.boolField("tools", details.Tools, reference.item.Capabilities.Tools)
	state.boolField("vision", details.Vision, reference.item.Capabilities.Vision)
	state.boolField("reasoning", details.Reasoning, reference.item.Capabilities.Reasoning)

	comparison.DifferingFields = state.differing
	switch {
	case len(state.differing) > 0:
		comparison.Status = ComparisonDifferent
	case state.comparable > 0 && state.oneSided == 0:
		comparison.Status = ComparisonSame
	}
	return comparison
}
