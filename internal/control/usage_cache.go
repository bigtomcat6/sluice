package control

import "sluice/internal/store"

const UsageCachePath = "/api/v3/usage/cache"

// The native GUI transport asks for optional measured details with exactly one
// fixed header value. Detail bytes are never accepted from the request body.
const (
	usageCacheDetailsHeader = "X-ModelRouter-Usage-Details"
	usageCacheDetailsValue  = "1"
)

const (
	UsageCacheActionRead    = "read"
	UsageCacheActionPrepare = "prepare"
	UsageCacheActionRebuild = "rebuild"
	UsageCacheActionRetry   = "retry"

	UsageCacheStateMissing          = "missing"
	UsageCacheStateRunning          = "running"
	UsageCacheStateReady            = "ready"
	UsageCacheStateFailed           = "failed"
	UsageCacheStateTimezoneMismatch = "timezone_mismatch"

	UsageDayStatePending = "pending"
	UsageDayStateRunning = "running"
	UsageDayStateReady   = "ready"
	UsageDayStateFailed  = "failed"
)

// UsageCacheFilters is the calendar filter shape without timezone. The view's
// timezone is a sibling so a timezone confirmation is explicit and scoped to
// this request, never a Core-global setting.
type UsageCacheFilters struct {
	Endpoint    store.UsageSelector `json:"endpoint"`
	Provider    store.UsageSelector `json:"provider"`
	Model       store.UsageSelector `json:"model"`
	Status      string              `json:"status,omitempty"`
	ErrorCode   string              `json:"error_code,omitempty"`
	SessionHash string              `json:"session_hash,omitempty"`
	// Source is the optional calendar source carried by the frontend/native
	// IPC filter shape. Cache preparation is UTC-only; legacy is read-only.
	Source string `json:"source,omitempty"`
}

type UsageCacheRange struct {
	From string `json:"from"`
	To   string `json:"to"`
}

type UsageCacheQuery struct {
	Filters    UsageCacheFilters `json:"filters"`
	Timezone   string            `json:"timezone"`
	Action     string            `json:"action"`
	Generation string            `json:"generation,omitempty"`
	Range      *UsageCacheRange  `json:"range,omitempty"`
	// IncludeDetails is set by the handler from the fixed request header and is
	// never accepted from JSON. The app uses it to skip optional measurement.
	IncludeDetails bool `json:"-"`
}

type UsageCacheDay struct {
	Date        string  `json:"date"`
	State       string  `json:"state"`
	DataVersion *string `json:"data_version"`
}

type UsageCacheRanges struct {
	Today    string `json:"today"`
	SevenDay string `json:"7d"`
	Fourteen string `json:"14d"`
	Custom   string `json:"custom"`
}

// UsageCacheProgress is an optional, measured count. It is absent when the
// producer cannot prove it or when the work has no units.
type UsageCacheProgress struct {
	CompletedUnits int64 `json:"completed_units"`
	TotalUnits     int64 `json:"total_units"`
}

// UsageCacheStorage byte details are a measured split of UsedBytes. They are
// all absent or all present; absent means the split is unavailable.
type UsageCacheStorage struct {
	BudgetBytes     int64  `json:"budget_bytes"`
	UsedBytes       *int64 `json:"used_bytes"`
	RecentBytes     *int64 `json:"recent_bytes,omitempty"`
	CompressedBytes *int64 `json:"compressed_bytes,omitempty"`
	UnknownBytes    *int64 `json:"unknown_bytes,omitempty"`
	State           string `json:"state"`
}

type UsageCacheStatus struct {
	ServerEpoch     string              `json:"server_epoch"`
	CacheKey        string              `json:"cache_key"`
	Generation      *string             `json:"generation"`
	StatsVersion    int                 `json:"stats_version"`
	CacheTimezone   *string             `json:"cache_timezone"`
	CurrentTimezone string              `json:"current_timezone"`
	State           string              `json:"state"`
	Days            []UsageCacheDay     `json:"days"`
	Ranges          UsageCacheRanges    `json:"ranges"`
	Progress        *UsageCacheProgress `json:"progress,omitempty"`
	Storage         UsageCacheStorage   `json:"storage"`
}

// stripUsageCacheStatusDetails keeps the legacy envelope byte-compatible for a
// caller that did not opt in, even if the service measured details anyway.
func stripUsageCacheStatusDetails(status *UsageCacheStatus) {
	status.Progress = nil
	status.Storage.RecentBytes = nil
	status.Storage.CompressedBytes = nil
	status.Storage.UnknownBytes = nil
}

// sanitizeUsageCacheStatusDetails drops only the measured block that cannot
// satisfy the wire contract. Absence is the documented "unavailable" state, so
// an optional measurement bug never turns a usable cache status into an
// unparseable success or a failed read.
func sanitizeUsageCacheStatusDetails(status *UsageCacheStatus) {
	if !validUsageCacheProgress(status.Progress) {
		status.Progress = nil
	}
	if !validUsageCacheStorageBytes(status.Storage) {
		status.Storage.RecentBytes = nil
		status.Storage.CompressedBytes = nil
		status.Storage.UnknownBytes = nil
	}
}

// validUsageCacheProgress accepts absence, or a trustworthy non-empty range.
func validUsageCacheProgress(progress *UsageCacheProgress) bool {
	return progress == nil || progress.CompletedUnits >= 0 && progress.TotalUnits > 0 &&
		progress.CompletedUnits <= progress.TotalUnits && progress.TotalUnits <= maxCapacityInteger
}

// validUsageCacheStorageBytes accepts absence, or three measured parts that are
// each safe non-negative integers and reconcile exactly with used_bytes.
func validUsageCacheStorageBytes(storage UsageCacheStorage) bool {
	present := 0
	for _, value := range []*int64{storage.RecentBytes, storage.CompressedBytes, storage.UnknownBytes} {
		if value != nil {
			present++
		}
	}
	if present == 0 {
		return true
	}
	if present != 3 || storage.UsedBytes == nil {
		return false
	}
	var total int64
	for _, value := range []*int64{storage.RecentBytes, storage.CompressedBytes, storage.UnknownBytes} {
		if *value < 0 || *value > maxCapacityInteger {
			return false
		}
		total += *value
	}
	return total == *storage.UsedBytes
}
