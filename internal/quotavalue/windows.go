package quotavalue

import "time"

const (
	durationHour      = 60 * 60 * 1000
	durationFiveHours = 5 * durationHour
	durationDay       = 24 * 60 * 60 * 1000
	durationWeek      = 7 * durationDay
	// Vendors describe the monthly window as a calendar month. Thirty days is
	// used only for the half-window split threshold and recent-cycle checks; the
	// reset deadline remains the authority for the actual period.
	durationMonth = 30 * durationDay
)

// windowProfile returns only durations and mechanisms proven by a shipped
// reader. An unrecognized vendor/window keeps its observations but cannot
// produce an estimate or forecast.
func windowProfile(vendor, window string) WindowInfo {
	switch vendor {
	case "opencode-go", "clinepass":
		switch window {
		case "rolling":
			return WindowInfo{Mechanism: MechanismRolling, Period: PeriodFiveHour, DurationMS: durationFiveHours}
		case "weekly":
			return WindowInfo{Mechanism: MechanismAnchored, Period: PeriodWeekly, DurationMS: durationWeek}
		case "monthly":
			return WindowInfo{Mechanism: MechanismAnchored, Period: PeriodMonthly, DurationMS: durationMonth}
		}
	case "commandcode":
		switch window {
		case "rolling":
			return WindowInfo{Mechanism: MechanismRolling, Period: PeriodFiveHour, DurationMS: durationFiveHours}
		case "weekly":
			return WindowInfo{Mechanism: MechanismAnchored, Period: PeriodWeekly, DurationMS: durationWeek}
		}
	case "amd-radeon-cloud":
		if window == "daily" {
			return WindowInfo{Mechanism: MechanismAnchored, Period: PeriodDaily, DurationMS: durationDay}
		}
	case "mistral":
		switch window {
		case "monthly-vibe", "monthly-studio":
			return WindowInfo{Mechanism: MechanismAnchored, Period: PeriodMonthly, DurationMS: durationMonth}
		}
	}
	return WindowInfo{Mechanism: MechanismUnknown, Period: PeriodUnknown}
}

func speedUnit(period string) string {
	switch period {
	case PeriodFiveHour, PeriodDaily:
		return SpeedHour
	default:
		return SpeedDay
	}
}

// recentWindowStart is the earliest cycle end included in a pool for this
// period. Monthly uses calendar months rather than 90 fixed days.
func recentWindowStart(asOfMS int64, period string) int64 {
	at := time.UnixMilli(asOfMS).UTC()
	switch period {
	case PeriodFiveHour, PeriodDaily:
		return asOfMS - 7*durationDay
	case PeriodWeekly:
		return asOfMS - 4*durationWeek
	case PeriodMonthly:
		return at.AddDate(0, -3, 0).UnixMilli()
	default:
		return asOfMS
	}
}
