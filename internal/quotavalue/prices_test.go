package quotavalue

import (
	"encoding/json"
	"testing"
	"time"
)

const (
	testPriceDeepSeekSource   = "https://api-docs.deepseek.com/zh-cn/quick_start/pricing"
	testPriceOpenCodeGoSource = "https://opencode.ai/docs/go"
)

func priceUTCMs(year int, month time.Month, day, hour, minute int) int64 {
	return time.Date(year, month, day, hour, minute, 0, 0, time.UTC).UnixMilli()
}

func TestIsDeepSeekPeakWeekdayUTCWindows(t *testing.T) {
	for _, tc := range []struct {
		name string
		at   int64
		want bool
	}{
		{"Monday before the first window", priceUTCMs(2026, time.October, 19, 0, 30), false},
		{"Monday first window start", priceUTCMs(2026, time.October, 19, 1, 0), true},
		{"Monday first window half-hour", priceUTCMs(2026, time.October, 19, 3, 30), true},
		{"Monday first window end", priceUTCMs(2026, time.October, 19, 4, 0), false},
		{"Monday between windows", priceUTCMs(2026, time.October, 19, 5, 30), false},
		{"Monday second window start", priceUTCMs(2026, time.October, 19, 6, 0), true},
		{"Monday second window half-hour", priceUTCMs(2026, time.October, 19, 9, 30), true},
		{"Monday second window end", priceUTCMs(2026, time.October, 19, 10, 0), false},
		{"Thursday second window half-hour", priceUTCMs(2026, time.October, 22, 6, 30), true},
		{"Friday second window half-hour", priceUTCMs(2026, time.October, 23, 9, 30), true},
		{"Saturday first window is off-peak", priceUTCMs(2026, time.October, 24, 1, 0), false},
		{"Saturday second window is off-peak", priceUTCMs(2026, time.October, 24, 6, 0), false},
		{"Sunday second window is off-peak", priceUTCMs(2026, time.October, 25, 9, 30), false},
		{"next Monday first window", priceUTCMs(2026, time.October, 26, 1, 0), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsDeepSeekPeak(tc.at); got != tc.want {
				t.Fatalf("IsDeepSeekPeak(%s) = %v, want %v", time.UnixMilli(tc.at).UTC().Format(time.RFC3339), got, tc.want)
			}
		})
	}
}

func TestDeepSeekQuotesDatedMappingAndValues(t *testing.T) {
	effective := priceUTCMs(2026, time.October, 21, 0, 0)
	for _, earlier := range []int64{-1, 0, effective - 1, effective - 30*60*1000} {
		low, high := DeepSeekQuotes("deepseek-v4.1-flash", earlier)
		if low != nil || high != nil {
			t.Fatalf("DeepSeekQuotes before the evidenced date returned low=%+v high=%+v", low, high)
		}
	}

	for _, at := range []int64{effective, priceUTCMs(2026, time.November, 25, 12, 0)} {
		low, high := DeepSeekQuotes("deepseek-v4.1-flash", at)
		priceCheckDeepSeekRate(t, "low", low, 1, 0.02, 4, effective)
		priceCheckDeepSeekRate(t, "high", high, 2, 0.04, 8, effective)
	}

	for _, modelID := range []string{
		"deepseek-v4-flash",
		"deepseek-v4-flash-vision-exp",
		"deepseek-v4-pro",
		"deepseek-flash",
		"DeepSeek-V4.1-Flash",
		" deepseek-v4.1-flash",
		"",
	} {
		low, high := DeepSeekQuotes(modelID, effective)
		if low != nil || high != nil {
			t.Fatalf("DeepSeekQuotes(%q) guessed a mapping: low=%+v high=%+v", modelID, low, high)
		}
	}
}

func TestDeepSeekOfficialTableKeepsTheOtherGUIProRow(t *testing.T) {
	effective := priceUTCMs(2026, time.October, 21, 0, 0)
	low, high, ok := deepSeekOfficialRates("deepseek-v4-pro", effective)
	if !ok {
		t.Fatal("the dated GUI table lost deepseek-v4-pro")
	}
	priceCheckDeepSeekRate(t, "pro low", low, 4.5, 0.15, 13.5, effective)
	priceCheckDeepSeekRate(t, "pro high", high, 9, 0.3, 27, effective)
}

func TestDeepSeekQuotesReturnsIndependentRates(t *testing.T) {
	at := priceUTCMs(2026, time.October, 21, 0, 0)
	low, _ := DeepSeekQuotes("deepseek-v4.1-flash", at)
	*low.Input = 99
	*low.Hit = 99
	*low.Output = 99
	again, _ := DeepSeekQuotes("deepseek-v4.1-flash", at)
	priceCheckDeepSeekRate(t, "reloaded low", again, 1, 0.02, 4, at)
}

func priceCheckDeepSeekRate(t *testing.T, label string, got *Rate, input, hit, output float64, effective int64) {
	t.Helper()
	if got == nil {
		t.Fatalf("%s rate is nil", label)
	}
	if got.Input == nil || *got.Input != input || got.Hit == nil || *got.Hit != hit || got.Output == nil || *got.Output != output {
		t.Fatalf("%s rate = %+v, want input=%v hit=%v output=%v", label, got, input, hit, output)
	}
	if got.EffectiveMS != effective {
		t.Fatalf("%s effective_ms = %d, want %d", label, got.EffectiveMS, effective)
	}
	if got.Source != testPriceDeepSeekSource {
		t.Fatalf("%s source = %q, want %q", label, got.Source, testPriceDeepSeekSource)
	}
}

func TestOpenCodeGoReferenceDatedWindows(t *testing.T) {
	effective := priceUTCMs(2026, time.November, 25, 0, 0)
	for window, value := range map[string]float64{"rolling": 12, "weekly": 30, "monthly": 60} {
		ref := OpenCodeGoReference("opencode-go", window, effective)
		if ref == nil {
			t.Fatalf("%s reference is nil at the verification date", window)
		}
		if ref.Value != value || ref.Currency != "USD" || ref.Source != testPriceOpenCodeGoSource || ref.SourceDate != "2026-11-25" {
			t.Fatalf("%s reference = %+v", window, ref)
		}
		if later := OpenCodeGoReference("opencode-go", window, priceUTCMs(2026, time.December, 1, 0, 0)); later == nil || later.Value != value {
			t.Fatalf("%s reference after the verification date = %+v", window, later)
		}
	}

	if ref := OpenCodeGoReference("opencode-go", "weekly", effective-1); ref != nil {
		t.Fatalf("reference before the verification date = %+v", ref)
	}
	for _, vendor := range []string{"", "opencode", "OpenCode Go", "opencode-go ", "OPENCODE-GO"} {
		if ref := OpenCodeGoReference(vendor, "weekly", effective); ref != nil {
			t.Fatalf("vendor %q guessed a reference: %+v", vendor, ref)
		}
	}
	for _, window := range []string{"", "5h", "5-hour", "week", "month", "monthly-vibe"} {
		if ref := OpenCodeGoReference("opencode-go", window, effective); ref != nil {
			t.Fatalf("window %q guessed a reference: %+v", window, ref)
		}
	}
}

func TestOfficialReferenceJSONUsesSnakeCase(t *testing.T) {
	ref := OpenCodeGoReference("opencode-go", "rolling", priceUTCMs(2026, time.November, 25, 0, 0))
	encoded, err := json.Marshal(ref)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"value":12,"currency":"USD","source":"https://opencode.ai/docs/go","source_date":"2026-11-25"}`
	if string(encoded) != want {
		t.Fatalf("JSON = %s, want %s", encoded, want)
	}
}
