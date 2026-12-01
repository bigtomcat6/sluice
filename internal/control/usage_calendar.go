package control

import "sluice/internal/store"

const UsageCalendarPath = "/api/v3/usage/calendar"

type UsageCalendar struct {
	ServerEpoch     string                   `json:"server_epoch"`
	QueryIdentity   string                   `json:"query_identity"`
	ReadStarted     string                   `json:"read_started"`
	ReadFinished    string                   `json:"read_finished"`
	ResolvedQuery   store.UsageCalendarQuery `json:"resolved_query"`
	Today           string                   `json:"today"`
	CoverageStarted string                   `json:"coverage_started"`
	RetentionDays   int                      `json:"retention_days"`
	MaxFilterGroups *int                     `json:"max_filter_groups"`
	Source          string                   `json:"source"`
	Timezone        *string                  `json:"timezone"`
	StatsVersion    int                      `json:"stats_version"`
	DataVersion     string                   `json:"data_version"`
	Days            []store.UsageCalendarDay `json:"days"`
}
