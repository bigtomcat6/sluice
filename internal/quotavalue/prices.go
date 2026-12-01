package quotavalue

import "time"

// OfficialReference is a vendor-published plan value. It is a reference, not a
// billing promise: per-model limits can differ from the general plan.
type OfficialReference struct {
	Value      float64 `json:"value"`
	Currency   string  `json:"currency"`
	Source     string  `json:"source"`
	SourceDate string  `json:"source_date"`
}

// IsDeepSeekPeak reports whether a 30-minute UTC bucket start is in DeepSeek's
// weekday peak schedule: Monday through Friday UTC [01:00,04:00) and
// [06:00,10:00). Weekend buckets are off-peak. Official holidays are not
// modeled, so a weekday holiday bucket still reads as peak here.
func IsDeepSeekPeak(bucketMS int64) bool {
	t := time.UnixMilli(bucketMS).UTC()
	if t.Weekday() == time.Saturday || t.Weekday() == time.Sunday {
		return false
	}
	minute := t.Hour()*60 + t.Minute()
	return (minute >= 1*60 && minute < 4*60) || (minute >= 6*60 && minute < 10*60)
}

const deepSeekCNYSource = "https://api-docs.deepseek.com/zh-cn/quick_start/pricing"

// deepSeekCNYEffectiveMS is the earliest date this checkout has evidence for
// the GUI's verified CNY table (2026-10-21 UTC), not a claimed vendor launch or
// price-change date. Buckets before it remain unpriced rather than estimated.
var deepSeekCNYEffectiveMS = time.Date(2026, time.October, 21, 0, 0, 0, 0, time.UTC).UnixMilli()

// deepSeekRate is the value form of Rate so callers can never alias package
// state through the returned pointers. Values are CNY per million tokens.
type deepSeekRate struct {
	input  float64
	hit    float64
	output float64
}

type datedDeepSeekRate struct {
	effectiveMS int64
	low         deepSeekRate
	high        deepSeekRate
}

// deepSeekOfficialPrices is the dated Core copy of the GUI's verified table.
// The GUI columns are [uncached input, output, cache hit]; deepSeekRate stores
// them as input, hit, output to match Rate. Rows are ordered oldest first.
//
// The official page was re-checked on 2026-11-25 (USD low 0.15/0.003/0.60,
// high 0.30/0.006/1.20); this table stays in CNY and never converts currency.
// The deepseek-v4-pro row is kept even though no model mapping uses it, so an
// official row cannot silently become a fuzzy contribution.
var deepSeekOfficialPrices = map[string][]datedDeepSeekRate{
	"deepseek-flash": {{
		effectiveMS: deepSeekCNYEffectiveMS,
		low:         deepSeekRate{input: 1, hit: 0.02, output: 4},
		high:        deepSeekRate{input: 2, hit: 0.04, output: 8},
	}},
	"deepseek-v4-pro": {{
		effectiveMS: deepSeekCNYEffectiveMS,
		low:         deepSeekRate{input: 4.5, hit: 0.15, output: 13.5},
		high:        deepSeekRate{input: 9, hit: 0.3, output: 27},
	}},
}

// deepSeekOfficialByModel is the complete router-model to official-row map.
// There is deliberately no prefix, family or upstream guessing.
var deepSeekOfficialByModel = map[string]string{
	"deepseek-v4.1-flash": "deepseek-flash",
}

// DeepSeekQuotes returns the dated official CNY low and high prices for one
// router model at a bucket. It returns nil, nil for an unmapped model or a
// bucket before the earliest evidenced price.
func DeepSeekQuotes(modelID string, bucketMS int64) (low, high *Rate) {
	officialID, ok := deepSeekOfficialByModel[modelID]
	if !ok {
		return nil, nil
	}
	low, high, ok = deepSeekOfficialRates(officialID, bucketMS)
	if !ok {
		return nil, nil
	}
	return low, high
}

// deepSeekOfficialRates resolves one official row without applying the model
// mapping. Tests use it to verify a row that intentionally has no mapping.
func deepSeekOfficialRates(officialID string, bucketMS int64) (low, high *Rate, ok bool) {
	rows := deepSeekOfficialPrices[officialID]
	for i := len(rows) - 1; i >= 0; i-- {
		if bucketMS >= rows[i].effectiveMS {
			return deepSeekRateCopy(rows[i].low, rows[i].effectiveMS), deepSeekRateCopy(rows[i].high, rows[i].effectiveMS), true
		}
	}
	return nil, nil, false
}

func deepSeekRateCopy(price deepSeekRate, effectiveMS int64) *Rate {
	input, hit, output := price.input, price.hit, price.output
	return &Rate{Input: &input, Hit: &hit, Output: &output, EffectiveMS: effectiveMS, Source: deepSeekCNYSource}
}

const (
	openCodeGoVendor     = "opencode-go"
	openCodeGoSource     = "https://opencode.ai/docs/go"
	openCodeGoSourceDate = "2026-11-25"
)

// openCodeGoReferenceEffectiveMS is the date the plan page was actually
// verified for this task, not the plan's launch date. Earlier buckets stay
// unreferenced instead of borrowing a later policy.
var openCodeGoReferenceEffectiveMS = time.Date(2026, time.November, 25, 0, 0, 0, 0, time.UTC).UnixMilli()

// openCodeGoReferenceValues maps the reader's exact window ids: rolling is the
// five-hour window, weekly and monthly are themselves.
var openCodeGoReferenceValues = map[string]float64{
	"rolling": 12,
	"weekly":  30,
	"monthly": 60,
}

// OpenCodeGoReference returns the general-plan reference value in USD for the
// exact vendor and window ids. It is nil for an unknown id or a time before the
// 2026-11-25 verification date. Per-model limits can differ; this is not a
// billing promise.
func OpenCodeGoReference(vendor, window string, asOfMS int64) *OfficialReference {
	if vendor != openCodeGoVendor || asOfMS < openCodeGoReferenceEffectiveMS {
		return nil
	}
	value, ok := openCodeGoReferenceValues[window]
	if !ok {
		return nil
	}
	return &OfficialReference{Value: value, Currency: CurrencyUSD, Source: openCodeGoSource, SourceDate: openCodeGoSourceDate}
}
