package store

import "time"

const CalendarRetentionDays = 400

// CalendarMaxFilterGroups is only a legacy row bound: new cleanup never prunes
// identities, but an already-pruned legacy archive still reports 50000 as the
// historical limit it was built with.
const CalendarMaxFilterGroups = 50000

// UsageCalendarQuery is the strict filter-only calendar selector. Timezone is
// required for both sources; a legacy day has no recoverable timezone, so its
// response reports null instead of pretending the current zone applies.
type UsageCalendarQuery struct {
	Timezone    string        `json:"timezone"`
	Source      string        `json:"source,omitempty"`
	Endpoint    UsageSelector `json:"endpoint"`
	Provider    UsageSelector `json:"provider"`
	Model       UsageSelector `json:"model"`
	Status      string        `json:"status,omitempty"`
	ErrorCode   string        `json:"error_code,omitempty"`
	SessionHash string        `json:"session_hash,omitempty"`
}
type UsageCalendarDrill struct {
	FromMS int64 `json:"from_ms"`
	ToMS   int64 `json:"to_ms"`
}
type UsageCalendarDay struct {
	Date               string              `json:"date"`
	LogicalRequests    *float64            `json:"logical_requests"`
	CountsAvailability UsageAvailability   `json:"counts_availability"`
	KnownTokens        UsageMetric         `json:"known_tokens"`
	Coverage           string              `json:"coverage"`
	FilterCoverage     string              `json:"filter_coverage"`
	DetailState        string              `json:"detail_state"`
	Drill              *UsageCalendarDrill `json:"drill"`
	Approx             bool                `json:"approx"`
}
type UsageCalendarData struct {
	Today           string             `json:"today"`
	CoverageStarted string             `json:"coverage_started"`
	RetentionDays   int                `json:"retention_days"`
	MaxFilterGroups *int               `json:"max_filter_groups"`
	Source          string             `json:"source"`
	Timezone        *string            `json:"timezone"`
	StatsVersion    int                `json:"stats_version"`
	DataVersion     string             `json:"data_version"`
	Days            []UsageCalendarDay `json:"days"`
}

func CanonicalUsageCalendarQuery(q UsageCalendarQuery) (UsageCalendarQuery, error) {
	var err error
	if q.Timezone == "" || q.Timezone == "Local" || len(q.Timezone) > 255 {
		return q, storeErr(CodeInvalidInput, "calendar timezone invalid")
	}
	if _, err := time.LoadLocation(q.Timezone); err != nil {
		return q, storeErr(CodeInvalidInput, "calendar timezone invalid")
	}
	switch q.Source {
	case "":
		q.Source = "utc"
	case "utc", "legacy":
	default:
		return q, storeErr(CodeInvalidInput, "calendar source invalid")
	}
	if q.Endpoint, err = canonicalUsageSelector(q.Endpoint); err != nil {
		return q, err
	}
	if q.Provider, err = canonicalUsageSelector(q.Provider); err != nil {
		return q, err
	}
	if q.Model, err = canonicalUsageSelector(q.Model); err != nil {
		return q, err
	}
	if q.Status != "" && !validHotField("status", q.Status) || q.ErrorCode != "" && !validErrorCode(q.ErrorCode) || q.SessionHash != "" && !validHex(q.SessionHash, 64) {
		return q, storeErr(CodeInvalidInput, "calendar filter invalid")
	}
	return q, nil
}
func (q UsageCalendarQuery) all() bool {
	return q.Endpoint.Mode == "all" && q.Provider.Mode == "all" && q.Model.Mode == "all" && q.Status == "" && q.ErrorCode == "" && q.SessionHash == ""
}
func (q UsageCalendarQuery) parentMatches(p TurnRequestRecord) bool {
	return usageSelectorMatches(q.Endpoint, p.EndpointID, configuredIDRE.MatchString(p.EndpointID)) && (q.Status == "" || q.Status == p.Status) && (q.ErrorCode == "" || p.ErrorCode != nil && q.ErrorCode == *p.ErrorCode) && (q.SessionHash == "" || q.SessionHash == p.SessionHash)
}
func calendarStart(today string) string {
	at, _ := time.Parse(time.DateOnly, today)
	weekday := (int(at.Weekday()) + 6) % 7
	return at.AddDate(0, 0, -364-weekday).Format(time.DateOnly)
}
