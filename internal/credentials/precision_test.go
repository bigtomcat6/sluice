package credentials

import (
	"os"
	"slices"
	"strings"
	"testing"
)

// TestPrecisionNormalizationAndDiskContract covers B §14.1-3: the canonical
// twelve-entry grammar, the nil/empty distinction and the flat private disk
// contract. The API wire layer is Task 18/19; here we freeze the pure functions
// and the accounts.json representation only.
func TestPrecisionNormalizationAndDiskContract(t *testing.T) {
	t.Run("normalize", func(t *testing.T) {
		if got, err := NormalizeQuantizations(nil); err != nil || got != nil {
			t.Fatalf("nil must mean default: %v, %v", got, err)
		}
		if _, err := NormalizeQuantizations([]string{}); err == nil {
			t.Fatal("non-nil empty slice must be rejected, not default")
		}
		if got, err := NormalizeQuantizations([]string{"fp8"}); err != nil || !slices.Equal(got, []string{"fp8"}) {
			t.Fatalf("fp8 = %v, %v", got, err)
		}
		want := []string{"int4", "int8", "fp4", "mxfp4", "nvfp4", "fp6", "fp8", "mxfp8", "fp16", "bf16", "fp32", "unknown"}
		shuffled := []string{"unknown", "fp32", "bf16", "fp16", "mxfp8", "fp8", "fp6", "nvfp4", "mxfp4", "fp4", "int8", "int4"}
		got, err := NormalizeQuantizations(shuffled)
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("enum/order = %v, %v; want %v", got, err, want)
		}
		got, err = NormalizeQuantizations([]string{" FP8 ", "bf16", "FP8", " bf16 "})
		if err != nil || !slices.Equal(got, []string{"fp8", "bf16"}) {
			t.Fatalf("trim/lower/dedup/order = %v, %v", got, err)
		}
		for _, bad := range [][]string{{""}, {"   "}, {"default"}, {"any"}, {"*"}, {"not-a-quantization"}, {"fp8", ""}} {
			if _, err := NormalizeQuantizations(bad); err == nil {
				t.Fatalf("accepted invalid quantization set %q", bad)
			}
		}
	})

	t.Run("parse precision", func(t *testing.T) {
		for _, tc := range []struct {
			in   string
			want []string
		}{
			{"default", nil},
			{"DEFAULT", nil},
			{" fp8 ", []string{"fp8"}},
			{"fp8", []string{"fp8"}},
			{"fp8,bf16", []string{"fp8", "bf16"}},
			{"BF16, FP8", []string{"fp8", "bf16"}},
			{"unknown", []string{"unknown"}},
			{"mxfp8, fp8", []string{"fp8", "mxfp8"}},
		} {
			got, err := ParsePrecision(tc.in)
			if err != nil || !slices.Equal(got, tc.want) {
				t.Fatalf("ParsePrecision(%q) = %v, %v; want %v", tc.in, got, err, tc.want)
			}
		}
		for _, bad := range []string{
			"", "   ", "fp8,", ",fp8", "fp8,,bf16", "fp8，bf16",
			`["fp8"]`, "*", "default,fp8", "any", "fp8,not-a-quantization", `{"fp8":true}`,
		} {
			if _, err := ParsePrecision(bad); err == nil {
				t.Fatalf("ParsePrecision(%q) accepted invalid input", bad)
			}
		}
	})

	t.Run("disk contract", func(t *testing.T) {
		path := newAccountsPath(t)
		orDefault := AccountFile{Version: 1, Accounts: []Account{
			{ID: "or", Provider: "openrouter", Auth: AccountAuth{Type: AuthTypeAPI, Key: sentinelAccountKeyA}},
		}}
		mustWriteAccounts(t, path, orDefault)
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "openrouter_quantizations") {
			t.Fatalf("default precision must be omitted on disk: %s", raw)
		}

		orCanonical := AccountFile{Version: 1, Accounts: []Account{
			{ID: "or", Provider: "openrouter", Auth: AccountAuth{Type: AuthTypeAPI, Key: sentinelAccountKeyA}, OpenRouterQuantizations: []string{"fp8", "bf16"}},
		}, Retired: []string{}}
		mustWriteAccounts(t, path, orCanonical)
		back := readAccountsFile(t, path)
		if !slices.Equal(back.Accounts[0].OpenRouterQuantizations, []string{"fp8", "bf16"}) {
			t.Fatalf("canonical array roundtrip = %v", back.Accounts[0].OpenRouterQuantizations)
		}
		if back.Retired == nil || len(back.Retired) != 0 {
			t.Fatalf("retired must stay a non-nil empty array: %#v", back.Retired)
		}

		for _, tc := range []struct{ name, raw string }{
			{"openrouter null", `{"version":1,"accounts":[{"id":"or","provider":"openrouter","type":"api","key":"` + sentinelAccountKeyA + `","openrouter_quantizations":null}],"retired":[]}`},
			{"openrouter empty array", `{"version":1,"accounts":[{"id":"or","provider":"openrouter","type":"api","key":"` + sentinelAccountKeyA + `","openrouter_quantizations":[]}],"retired":[]}`},
			{"openrouter non-canonical case", `{"version":1,"accounts":[{"id":"or","provider":"openrouter","type":"api","key":"` + sentinelAccountKeyA + `","openrouter_quantizations":["FP8"]}],"retired":[]}`},
			{"openrouter duplicate entry", `{"version":1,"accounts":[{"id":"or","provider":"openrouter","type":"api","key":"` + sentinelAccountKeyA + `","openrouter_quantizations":["fp8","fp8"]}],"retired":[]}`},
			{"non-openrouter explicit null", `{"version":1,"accounts":[{"id":"cc","provider":"commandcode","type":"api","key":"` + sentinelAccountKeyA + `","openrouter_quantizations":null}],"retired":[]}`},
			{"non-openrouter array", `{"version":1,"accounts":[{"id":"cc","provider":"commandcode","type":"api","key":"` + sentinelAccountKeyA + `","openrouter_quantizations":["fp8"]}],"retired":[]}`},
			{"wrong type scalar", `{"version":1,"accounts":[{"id":"or","provider":"openrouter","type":"api","key":"` + sentinelAccountKeyA + `","openrouter_quantizations":"fp8"}],"retired":[]}`},
			{"mixed types", `{"version":1,"accounts":[{"id":"or","provider":"openrouter","type":"api","key":"` + sentinelAccountKeyA + `","openrouter_quantizations":["fp8",5]}],"retired":[]}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				p := newAccountsPath(t)
				writeAccountsRaw(t, p, tc.raw)
				if _, err := ReadAccounts(p); err == nil {
					t.Fatal("invalid precision disk contract accepted")
				}
			})
		}

		t.Run("write rejects invalid precision", func(t *testing.T) {
			for _, doc := range []AccountFile{
				{Version: 1, Accounts: []Account{{ID: "cc", Provider: "commandcode", Auth: AccountAuth{Type: AuthTypeAPI, Key: sentinelAccountKeyA}, OpenRouterQuantizations: []string{"fp8"}}}},
				{Version: 1, Accounts: []Account{{ID: "or", Provider: "openrouter", Auth: AccountAuth{Type: AuthTypeAPI, Key: sentinelAccountKeyA}, OpenRouterQuantizations: []string{"FP8"}}}},
				{Version: 1, Accounts: []Account{{ID: "or", Provider: "openrouter", Auth: AccountAuth{Type: AuthTypeAPI, Key: sentinelAccountKeyA}, OpenRouterQuantizations: []string{}}}},
				{Version: 1, Accounts: []Account{{ID: "or", Provider: "openrouter", Auth: AccountAuth{Type: AuthTypeAPI, Key: sentinelAccountKeyA}, OpenRouterQuantizations: []string{"any"}}}},
			} {
				p := newAccountsPath(t)
				res, err := WriteAccounts(p, doc)
				if err == nil || res.Committed {
					t.Fatalf("invalid precision document committed: %+v", doc)
				}
			}
		})

		t.Run("retired unchanged and non-nil", func(t *testing.T) {
			p := newAccountsPath(t)
			mustWriteAccounts(t, p, AccountFile{Version: 1, Accounts: []Account{
				{ID: "cc", Provider: "commandcode", Auth: AccountAuth{Type: AuthTypeAPI, Key: sentinelAccountKeyA}},
			}, Retired: []string{"gone", "also-gone"}})
			back := readAccountsFile(t, p)
			if !slices.Equal(back.Retired, []string{"gone", "also-gone"}) {
				t.Fatalf("retired = %v", back.Retired)
			}
		})
	})
}
