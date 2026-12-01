package store

import "testing"

func TestUsageCalendarMetricMerge(t *testing.T) {
	a := calendarTokenTotals{}
	a.add([]usageUnit{{View: UsageUnitView{DispatchStarted: boolPtr(true)}, Usage: usageCompleteUsage(ptrI(10), ptrI(4), ptrI(3), "complete")}})
	if v := a.metrics(); v.KnownTokens.Value == nil || *v.KnownTokens.Value != 13 {
		t.Fatalf("tokens = %+v", v)
	}
	b := calendarTokenTotals{}
	b.add([]usageUnit{{Usage: usageCompleteUsage(ptrI(0), nil, nil, "partial")}})
	a.merge(b)
	if v := a.metrics(); v.KnownTokens.Availability != usagePartial || v.KnownTokens.Value == nil || *v.KnownTokens.Value != 13 {
		t.Fatalf("partial=%+v", v)
	}
	c := calendarTokenTotals{}
	c.add([]usageUnit{{View: UsageUnitView{DispatchStarted: boolPtr(false)}, Usage: CompletionUsage{}}})
	if v := c.metrics(); v.Input.Availability != usageEmpty {
		t.Fatal(v)
	}
	d := calendarTokenTotals{}
	d.add([]usageUnit{{Usage: usageCompleteUsage(ptrI(maxUsageSafeInteger), nil, ptrI(1), "complete")}})
	a.merge(d)
	if v := a.metrics(); v.KnownTokens.Availability != usageNumericUnavailable || v.KnownTokens.Value != nil {
		t.Fatal(v)
	}
}
