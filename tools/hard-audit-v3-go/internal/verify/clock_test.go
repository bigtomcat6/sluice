package verify

import (
	"fmt"
	"hard-audit-v3-go/internal/contract"
	"hard-audit-v3-go/internal/testfixture"
	"testing"
	"time"
)

func TestCalendar(t *testing.T) {
	for y := 1; y <= 9999; y++ {
		for _, md := range [][2]int{{1, 1}, {2, 28}, {2, 29}, {12, 31}} {
			s := fmt.Sprintf("%04d-%02d-%02dT23:59:59.123456789Z", y, md[0], md[1])
			want, err := time.Parse(time.RFC3339Nano, s)
			got, code := ParseUTC(s)
			if err != nil {
				if code != contract.ETimePrecision {
					t.Fatal(s, code)
				}
				continue
			}
			if code != "" || got.Seconds != want.Unix() || got.Nanos != 123456789 {
				t.Fatal(s, got, code)
			}
		}
	}
	for _, s := range []string{"0000-01-01T00:00:00Z", "2026-02-29T00:00:00Z", "1900-02-29T00:00:00Z", "2026-01-01T00:00:60Z", "2026-01-01T24:00:00Z", "2026-01-01T00:00:00+00:00", "2026-01-01T00:00:00.Z", "2026-01-01T00:00:00.1234567890Z", "2026-13-01T00:00:00Z", "2026-01-00T00:00:00Z"} {
		if _, c := ParseUTC(s); c != contract.ETimePrecision {
			t.Fatal(s, c)
		}
	}
	for n := 1; n <= 9; n++ {
		s := "2000-02-29T00:00:00." + "123456789"[:n] + "Z"
		got, c := ParseUTC(s)
		want, _ := time.Parse(time.RFC3339Nano, s)
		if c != "" || got.Nanos != uint32(want.Nanosecond()) {
			t.Fatal(s)
		}
	}
	a, _ := ParseUTC("0001-01-01T00:00:00Z")
	b, _ := ParseUTC("9999-12-31T23:59:59.999999999Z")
	if CompareInstant(a, b) != -1 || CompareInstant(b, a) != 1 || CompareInstant(b, b) != 0 {
		t.Fatal("comparison")
	}
}

func TestClockBoundary(t *testing.T) {
	c := testfixture.GoBoundary(1)
	for _, m := range []struct {
		key  string
		path []string
		x    contract.Value
	}{
		{"invalid_state", []string{"requests", "#", "state"}, contract.StringValue("INVALID")},
		{"missing_state", []string{"requests", "#", "state"}, contract.StringValue("MISSING")},
		{"null_source", []string{"requests", "#", "source_receipt_sha256"}, contract.NullValue()},
		{"unknown_band", []string{"requests", "#", "current_band"}, contract.StringValue("UNKNOWN")},
		{"cross_band", []string{"requests", "#", "current_band"}, contract.StringValue("OFF_PEAK")},
		{"generation", []string{"requests", "#", "generation"}, contract.UintValue(2)},
		{"target", []string{"requests", "#", "target"}, contract.StringValue("UNKNOWN")},
		{"retry", []string{"requests", "#", "retry_count"}, contract.UintValue(1)},
		{"fallback", []string{"requests", "#", "fallback_count"}, contract.UintValue(1)},
		{"commit", []string{"requests", "#", "commit"}, contract.StringValue("NO")},
		{"actual", []string{"requests", "#", "actual_post"}, contract.UintValue(0)},
		{"dispatch_count", []string{"requests", "#", "app_dispatch_count"}, contract.UintValue(0)},
		{"source_upper", []string{"requests", "#", "source_upper"}, contract.UintValue(0)},
		{"semantic_lower", []string{"requests", "#", "semantic_lower"}, contract.UintValue(0)},
		{"completion_before", []string{"requests", "#", "completion_utc"}, contract.StringValue("2026-10-04T23:57:00Z")},
		{"completion_equal", []string{"requests", "#", "completion_utc"}, contract.StringValue("2026-10-04T23:58:00Z")},
		{"dispatch_outside", []string{"requests", "#", "dispatch_utc"}, contract.StringValue("2026-10-04T23:57:00Z")},
		{"null_interval", []string{"requests", "#", "router_interval", "lower"}, contract.NullValue()},
		{"wide_interval", []string{"requests", "#", "router_interval", "upper"}, contract.StringValue("2026-10-04T23:58:02Z")},
		{"TTL", []string{"session_created_utc"}, contract.StringValue("2026-10-04T00:00:00Z")},
	} {
		t.Run(m.key, func(t *testing.T) {
			b, _ := contract.ParseBundle(c.Bundle)
			var g contract.GoBoundary
			for _, p := range b.Members {
				if p.LogicalName == "go-boundary.json" {
					v := registrySet(registryValue(t, p.Data), m.path, m.x)
					raw := registryBytes(t, v)
					if code := contract.ValidateDocument("GO_BOUNDARY_V2", v); code != "" {
						t.Fatal("invalid test schema", code)
					}
					decodeTest(t, raw, &g)
				}
			}
			r := trusted(t, c)
			r.snapshot.RequestReceipts = nil
			for _, q := range g.Requests {
				r.snapshot.RequestReceipts = append(r.snapshot.RequestReceipts, contract.RequestReceipt{Run: g.Run, RequestFacts: q.RequestFacts})
			}
			if code := checkComplete(g, r.snapshot); code != contract.ETimePrecision {
				t.Fatal(code)
			}
		})
	}
	t.Run("independent_dispatch", func(t *testing.T) {
		g, r := goTest(t, c)
		g.Requests[0].DispatchUTC = stringPtr("2026-10-04T23:57:59Z")
		g.Requests[0].DispatchInterval = contract.Interval{Lower: stringPtr("2026-10-04T23:57:59Z"), Upper: stringPtr("2026-10-04T23:58:00Z")}
		receiptGo(&r, g)
		if code := checkComplete(g, r.snapshot); code != "" {
			t.Fatal(code)
		}
	})
	t.Run("router_not_dispatch_upper", func(t *testing.T) {
		g, r := goTest(t, c)
		g.Requests[0].RouterAdmissionUTC = stringPtr("2026-10-04T23:58:50Z")
		g.Requests[0].RouterInterval = contract.Interval{Lower: stringPtr("2026-10-04T23:58:50Z"), Upper: stringPtr("2026-10-04T23:58:51Z")}
		g.Requests[0].CompletionUTC = stringPtr("2026-10-04T23:58:52Z")
		receiptGo(&r, g)
		if checkComplete(g, r.snapshot) != contract.ETimePrecision {
			t.Fatal("router window bypass")
		}
	})
	t.Run("weekday", func(t *testing.T) {
		r := trusted(t, c)
		r.snapshot.ClockAuthority.Weekday = 3
		if !hasCode(VerifyBundle(c.Bundle, r), contract.ETimePrecision) {
			t.Fatal("weekday")
		}
	})
}

func TestBoundaryEdges(t *testing.T) {
	for _, name := range []string{"distinct_requests", "shared_core", "shared_session", "pre_decision", "post_decision", "post_session", "pre_lower_outside", "pre_upper_outside", "durable_outside", "post_lower_outside", "post_upper_outside", "completion_dispatch_equal", "session_after_pre", "fraction7", "fraction8", "fraction9", "lower_edges", "upper_edges"} {
		t.Run(name, func(t *testing.T) {
			g, r := goTest(t, testfixture.GoBoundary(1))
			pre, post := &g.Requests[0], &g.Requests[1]
			want := contract.ETimePrecision
			switch name {
			case "distinct_requests":
				post.RequestID = pre.RequestID
			case "shared_core":
				pre.CoreUUID = stringPtr("00000000-0000-0000-0000-000000000000")
			case "shared_session":
				pre.SessionPseudo = stringPtr("0000000000000000000000000000000000000000000000000000000000000000")
			case "pre_decision":
				pre.Decision = "BINDING_REUSE"
			case "post_decision":
				post.Decision = "NEW_SESSION"
			case "post_session":
				v := false
				post.SessionExisted = &v
			case "pre_lower_outside":
				pre.RouterAdmissionUTC = stringPtr("2026-10-04T23:57:29Z")
				pre.RouterInterval = contract.Interval{Lower: pre.RouterAdmissionUTC, Upper: stringPtr("2026-10-04T23:57:30Z")}
			case "pre_upper_outside":
				pre.RouterAdmissionUTC = stringPtr("2026-10-04T23:58:30Z")
				pre.RouterInterval = contract.Interval{Lower: pre.RouterAdmissionUTC, Upper: stringPtr("2026-10-04T23:58:31Z")}
			case "durable_outside":
				pre.CompletionUTC = stringPtr("2026-10-04T23:59:30.000000001Z")
			case "post_lower_outside":
				post.RouterAdmissionUTC = stringPtr("2026-10-05T00:00:04Z")
				post.RouterInterval = contract.Interval{Lower: post.RouterAdmissionUTC, Upper: stringPtr("2026-10-05T00:00:05Z")}
			case "post_upper_outside":
				post.RouterAdmissionUTC = stringPtr("2026-10-05T00:00:15Z")
				post.RouterInterval = contract.Interval{Lower: post.RouterAdmissionUTC, Upper: stringPtr("2026-10-05T00:00:16Z")}
			case "completion_dispatch_equal":
				pre.CompletionUTC = pre.DispatchUTC
			case "session_after_pre":
				g.SessionCreatedUTC = stringPtr("2026-10-04T23:58:00.000000001Z")
			case "fraction7", "fraction8", "fraction9":
				want = ""
				n := int(name[len(name)-1] - '0')
				post.CompletionUTC = stringPtr("2026-10-05T00:00:10." + "123456789"[:n] + "Z")
			case "lower_edges":
				want = ""
				pre.RouterAdmissionUTC = stringPtr("2026-10-04T23:57:30Z")
				pre.RouterInterval = contract.Interval{Lower: pre.RouterAdmissionUTC, Upper: stringPtr("2026-10-04T23:57:31Z")}
				post.RouterAdmissionUTC = stringPtr("2026-10-05T00:00:05Z")
				post.RouterInterval = contract.Interval{Lower: post.RouterAdmissionUTC, Upper: stringPtr("2026-10-05T00:00:06Z")}
			case "upper_edges":
				want = ""
				pre.RouterAdmissionUTC = stringPtr("2026-10-04T23:58:29Z")
				pre.RouterInterval = contract.Interval{Lower: pre.RouterAdmissionUTC, Upper: stringPtr("2026-10-04T23:58:30Z")}
				pre.CompletionUTC = stringPtr("2026-10-04T23:59:30Z")
				post.RouterAdmissionUTC = stringPtr("2026-10-05T00:00:14Z")
				post.RouterInterval = contract.Interval{Lower: post.RouterAdmissionUTC, Upper: stringPtr("2026-10-05T00:00:15Z")}
				post.CompletionUTC = stringPtr("2026-10-05T00:00:16Z")
			}
			receiptGo(&r, g)
			if code := checkComplete(g, r.snapshot); code != want {
				t.Fatal(code, want)
			}
		})
	}
}
