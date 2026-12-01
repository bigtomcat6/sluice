package verify

import "hard-audit-v3-go/internal/contract"

// Seconds are relative to 1970-01-01; nanos never narrow the Gregorian range.
func ParseUTC(s string) (Instant, contract.Code) {
	bad := contract.ETimePrecision
	if len(s) < 20 || len(s) > 30 || s[4] != '-' || s[7] != '-' || s[10] != 'T' || s[13] != ':' || s[16] != ':' || s[len(s)-1] != 'Z' {
		return Instant{}, bad
	}
	n := [6]int64{}
	for i, p := range [][2]int{{0, 4}, {5, 7}, {8, 10}, {11, 13}, {14, 16}, {17, 19}} {
		for j := p[0]; j < p[1]; j++ {
			if s[j] < '0' || s[j] > '9' {
				return Instant{}, bad
			}
			n[i] = n[i]*10 + int64(s[j]-'0')
		}
	}
	y, m, d := n[0], n[1], n[2]
	if y < 1 || m < 1 || m > 12 || n[3] > 23 || n[4] > 59 || n[5] > 59 {
		return Instant{}, bad
	}
	days := [12]int64{31, 28, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31}
	if y%4 == 0 && (y%100 != 0 || y%400 == 0) {
		days[1] = 29
	}
	if d < 1 || d > days[m-1] {
		return Instant{}, bad
	}
	prior := y - 1
	total := 365*prior + prior/4 - prior/100 + prior/400 + d - 1
	for i := int64(1); i < m; i++ {
		total += days[i-1]
	}
	nanos := uint32(0)
	if len(s) > 20 {
		if len(s) < 22 || s[19] != '.' {
			return Instant{}, bad
		}
		for i := 20; i < len(s)-1; i++ {
			if s[i] < '0' || s[i] > '9' {
				return Instant{}, bad
			}
			nanos = nanos*10 + uint32(s[i]-'0')
		}
		for i := len(s) - 21; i < 9; i++ {
			nanos *= 10
		}
	}
	return Instant{Seconds: (total-719162)*86400 + n[3]*3600 + n[4]*60 + n[5], Nanos: nanos}, ""
}
func CompareInstant(a, b Instant) int {
	if a.Seconds < b.Seconds || a.Seconds == b.Seconds && a.Nanos < b.Nanos {
		return -1
	}
	if a.Seconds > b.Seconds || a.Seconds == b.Seconds && a.Nanos > b.Nanos {
		return 1
	}
	return 0
}
func shifted(a Instant, seconds int64) Instant { return Instant{a.Seconds + seconds, a.Nanos} }

func checkBoundary(d documents, m contract.ManifestDocument, goBytes []byte, s registrySnapshot) contract.Code {
	g := d.goDoc
	a := s.ClockAuthority
	if a == nil || g.BoundaryUTC != a.BoundaryUTC {
		return contract.ETimePrecision
	}
	t, c := ParseUTC(g.BoundaryUTC)
	if c != "" {
		return c
	}
	// Year 1 starts Monday; the Unix epoch is Thursday (Monday index 3).
	day := (t.Seconds/86400 + 719162) % 7
	if t.Seconds < 0 && t.Seconds%86400 != 0 {
		day = (day + 6) % 7
	}
	if uint64(day) != a.Weekday {
		return contract.ETimePrecision
	}
	if !equalSource(d.clock, a.SourceClock) || d.clock.Candidate != m.Candidate || d.clock.PackageSHA256 != m.PackageSHA256 {
		return contract.EProvenance
	}
	if c := checkLedger(d, goBytes, s); c != "" {
		return c
	}
	return checkComplete(g, s)
}
func checkComplete(g contract.GoBoundary, s registrySnapshot) contract.Code {
	bad := contract.ETimePrecision
	if g.Observation != "COMPLETE" || len(g.Requests) != 2 || g.Requests[0].RequestID == g.Requests[1].RequestID || g.CoreEpoch == nil || g.SessionHMAC == nil || g.SessionCreatedUTC == nil {
		return bad
	}
	var pre, post *contract.Request
	for i := range g.Requests {
		q := &g.Requests[i]
		if q.PostIndex == 1 && pre == nil {
			pre = q
		} else if q.PostIndex == 2 && post == nil {
			post = q
		} else {
			return bad
		}
	}
	if pre == nil || post == nil || pre.SessionExisted == nil || *pre.SessionExisted || pre.Decision != "NEW_SESSION" || post.SessionExisted == nil || !*post.SessionExisted || post.Decision != "BINDING_REUSE" {
		return bad
	}
	if g.ProviderPostCount != 2 || len(s.RequestReceipts) != 2 {
		return contract.EProvenance
	}
	for _, q := range []*contract.Request{pre, post} {
		found := false
		for _, a := range s.RequestReceipts {
			if q.RequestID == a.RequestID {
				if a.Run != g.Run || !equalFacts(q.RequestFacts, a.RequestFacts) {
					return contract.EProvenance
				}
				found = true
			}
		}
		if !found {
			return contract.EProvenance
		}
		if !equalString(q.CoreUUID, g.CoreEpoch) || !equalString(q.SessionPseudo, g.SessionHMAC) || q.Generation == nil || *q.Generation != 1 || q.Target != "OPENCODE_GO" || q.State != "VALID" || q.Precision != "RFC3339_SECONDS" || !(q.Source == "CONTROL_RFC3339_SECONDS" || q.Source == "DISPATCH_RECEIPT") || q.Kind != "DERIVED_SECOND_INTERVAL" || q.Status != "COMPLETED" || q.Commit != "YES" || q.Error != nil || q.ReceiptState != "COMPLETE" || len(q.MissingFlags) != 0 || q.ActualPost != 1 || !uintIs(q.AppDispatchCount, 1) || !uintIs(q.SourceUpper, 1) || !uintIs(q.SemanticLower, 1) || !uintIs(q.RetryCount, 0) || !uintIs(q.FallbackCount, 0) || q.Usage.State != "COMPLETE" || !(q.CurrentBand == "PEAK" || q.CurrentBand == "OFF_PEAK") || q.SourceReceiptSHA256 == nil {
			return bad
		}
	}
	pa, pu, pc, c := requestTimes(*pre)
	if c != "" {
		return c
	}
	qa, qu, qc, c := requestTimes(*post)
	if c != "" {
		return c
	}
	t, c := ParseUTC(g.BoundaryUTC)
	if c != "" {
		return c
	}
	if CompareInstant(pa, shifted(t, -150)) < 0 || CompareInstant(pu, shifted(t, -90)) > 0 || CompareInstant(pu, shifted(t, -60)) > 0 || CompareInstant(pc, shifted(t, -30)) > 0 || CompareInstant(qa, shifted(t, 5)) < 0 || CompareInstant(qu, shifted(t, 15)) > 0 {
		return bad
	}
	created, c := ParseUTC(*g.SessionCreatedUTC)
	if c != "" {
		return c
	}
	expiry := shifted(created, 86400)
	if g.TTLSeconds != 86400 || CompareInstant(created, pa) > 0 || CompareInstant(t, expiry) > 0 || CompareInstant(qc, expiry) > 0 || s.ClockAuthority == nil || pre.CurrentBand != s.ClockAuthority.Band || post.CurrentBand != s.ClockAuthority.Band {
		return bad
	}
	return ""
}
func uintIs(v *uint64, n uint64) bool { return v != nil && *v == n }
func intervalTimes(x contract.Interval) (Instant, Instant, contract.Code) {
	if x.Lower == nil || x.Upper == nil {
		return Instant{}, Instant{}, contract.ETimePrecision
	}
	a, c := ParseUTC(*x.Lower)
	if c != "" {
		return a, Instant{}, c
	}
	b, c := ParseUTC(*x.Upper)
	if c != "" {
		return a, b, c
	}
	if b.Seconds-a.Seconds != 1 || a.Nanos != b.Nanos {
		return a, b, contract.ETimePrecision
	}
	return a, b, ""
}
func requestTimes(q contract.Request) (Instant, Instant, Instant, contract.Code) {
	bad := contract.ETimePrecision
	if q.RouterAdmissionUTC == nil || q.DispatchUTC == nil || q.CompletionUTC == nil {
		return Instant{}, Instant{}, Instant{}, bad
	}
	a, c := ParseUTC(*q.RouterAdmissionUTC)
	if c != "" {
		return a, Instant{}, Instant{}, c
	}
	d, c := ParseUTC(*q.DispatchUTC)
	if c != "" {
		return a, d, Instant{}, c
	}
	complete, c := ParseUTC(*q.CompletionUTC)
	if c != "" {
		return a, d, complete, c
	}
	al, au, c := intervalTimes(q.RouterInterval)
	if c != "" {
		return a, au, complete, c
	}
	dl, du, c := intervalTimes(q.DispatchInterval)
	if c != "" {
		return a, au, complete, c
	}
	if CompareInstant(al, a) > 0 || CompareInstant(a, au) >= 0 || CompareInstant(dl, d) > 0 || CompareInstant(d, du) >= 0 || CompareInstant(complete, a) <= 0 || CompareInstant(complete, d) <= 0 {
		return a, au, complete, bad
	}
	return a, au, complete, ""
}
