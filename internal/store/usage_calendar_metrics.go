package store

// calendarTokenTotals persists raw evidence, never rounded metric projections.
type calendarTokenTotals struct {
	input, output            usageTokenTotal
	bothKnown, tokensUnknown int64
}
type UsageCalendarMetrics struct {
	Input       UsageMetric `json:"input"`
	Output      UsageMetric `json:"output"`
	KnownTokens UsageMetric `json:"known_tokens"`
}

func (t *calendarTokenTotals) add(units []usageUnit) {
	for _, u := range units {
		if u.View.DispatchStarted != nil && !*u.View.DispatchStarted {
			continue
		}
		p, pok := usageSafeNonNegative(u.Usage.PromptTokens)
		o, ook := usageSafeNonNegative(u.Usage.OutputTokens)
		for _, field := range []struct {
			total *usageTokenTotal
			v     int64
			known bool
		}{{&t.input, p, pok}, {&t.output, o, ook}} {
			usageAddCount(&field.total.candidate, 1)
			if field.known {
				usageAddCount(&field.total.known, 1)
				field.total.add(field.v)
			} else {
				usageAddCount(&field.total.unknown, 1)
			}
		}
		if pok && ook {
			usageAddCount(&t.bothKnown, 1)
		} else {
			usageAddCount(&t.tokensUnknown, 1)
		}
	}
}
func (t *calendarTokenTotals) merge(other calendarTokenTotals) {
	for _, pair := range []struct {
		a *usageTokenTotal
		b usageTokenTotal
	}{{&t.input, other.input}, {&t.output, other.output}} {
		usageAddCount(&pair.a.known, pair.b.known)
		usageAddCount(&pair.a.candidate, pair.b.candidate)
		usageAddCount(&pair.a.unknown, pair.b.unknown)
		pair.a.add(pair.b.sum)
		pair.a.overflow = pair.a.overflow || pair.b.overflow
	}
	usageAddCount(&t.bothKnown, other.bothKnown)
	usageAddCount(&t.tokensUnknown, other.tokensUnknown)
}
func (t calendarTokenTotals) metrics() UsageCalendarMetrics {
	a := usageAccumulator{input: t.input, output: t.output, bothKnown: t.bothKnown, knownTokensUnknown: t.tokensUnknown}
	return UsageCalendarMetrics{usageTokenMetric(t.input), usageTokenMetric(t.output), a.knownTokensMetric()}
}
