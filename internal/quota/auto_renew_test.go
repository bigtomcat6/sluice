package quota

import "testing"

func TestAutoRenew(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status string
		cancel *bool
		want   *bool
	}{
		{"cancel at period end wins", "active", ptr(true), ptr(false)},
		{"cancel at period end with unknown status", "past_due", ptr(true), ptr(false)},
		{"canceled", "canceled", nil, ptr(false)},
		{"cancelled", "cancelled", ptr(false), ptr(false)},
		{"canceled ignores case and space", "  CaNcElEd\t", nil, ptr(false)},
		{"active renews without cancellation", "active", ptr(false), ptr(true)},
		{"trialing renews without cancellation", " TRIALING\n", ptr(false), ptr(true)},
		{"active without the flag is unknown", "active", nil, nil},
		{"past due is unknown", "past_due", ptr(false), nil},
		{"incomplete is unknown", "incomplete", nil, nil},
		{"empty status is unknown", " \t ", ptr(false), nil},
		{"unknown status with cancellation is false", "expired", ptr(true), ptr(false)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := AutoRenew(tc.status, tc.cancel)
			switch {
			case tc.want == nil:
				if got != nil {
					t.Fatalf("AutoRenew(%q, %v) = %v, want nil", tc.status, tc.cancel, *got)
				}
			case got == nil:
				t.Fatalf("AutoRenew(%q, %v) = nil, want %v", tc.status, tc.cancel, *tc.want)
			case *got != *tc.want:
				t.Fatalf("AutoRenew(%q, %v) = %v, want %v", tc.status, tc.cancel, *got, *tc.want)
			}
		})
	}
}

// TestPlanAutoRenewCopyIsIndependent pins the cached-report copy contract: a
// caller that mutates its own Plan must never change the report retained for
// later readers.
func TestPlanAutoRenewCopyIsIndependent(t *testing.T) {
	original := Report{Plan: &Plan{ID: "individual", AutoRenew: ptr(true)}}
	copied := clone(original)
	if copied.Plan == nil || copied.Plan.AutoRenew == nil || !*copied.Plan.AutoRenew {
		t.Fatalf("copy lost AutoRenew: %+v", copied.Plan)
	}
	*copied.Plan.AutoRenew = false
	if original.Plan.AutoRenew == nil || !*original.Plan.AutoRenew {
		t.Fatal("copy shares the original AutoRenew pointer")
	}
}
