use super::*;

/// One fixed control path only. The WebView cannot choose a URL, method or
/// timeout; this module owns the request/response shape and reuses the shared
/// usage transport for authentication, cancellation and target checks.
pub(super) const PATH: &str = "/api/v3/usage/cache";
const BUDGET_BYTES: i64 = 1_073_741_824;
// The fixed 371-day prewarm window plus up to 1002 selected local dates.
const MAX_DAYS: usize = 1373;

#[derive(Clone, Copy, Debug, PartialEq, Eq, Deserialize, Serialize)]
#[serde(rename_all = "snake_case")]
pub enum CacheAction {
    Read,
    Prepare,
    Rebuild,
    Retry,
}

#[derive(Clone, Debug, PartialEq, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
pub struct UsageCacheFilters {
    pub endpoint: UsageSelector,
    pub provider: UsageSelector,
    pub model: UsageSelector,
    #[serde(default, skip_serializing_if = "Optional::is_none")]
    pub status: Optional<RequestStatus>,
    #[serde(default, skip_serializing_if = "Optional::is_none")]
    pub error_code: Optional<String>,
    #[serde(default, skip_serializing_if = "Optional::is_none")]
    pub session_hash: Optional<String>,
    /// The shared calendar filter input may carry `source`; cache state itself is
    /// UTC-only, so this is passed through unchanged and never invents legacy
    /// cache identity.
    #[serde(default, skip_serializing_if = "Optional::is_none")]
    pub source: Optional<calendar::UsageCalendarSource>,
}

impl UsageCacheFilters {
    fn validate(&self) -> Result<(), Code> {
        validate_selector(&self.endpoint)?;
        validate_selector(&self.provider)?;
        validate_selector(&self.model)?;
        if self
            .error_code
            .0
            .as_deref()
            .is_some_and(|value| !valid_error_code(value))
            || self
                .session_hash
                .0
                .as_deref()
                .is_some_and(|value| !valid_hex(value, 64))
        {
            return Err(Code::SettingsInvalid);
        }
        Ok(())
    }
}

#[derive(Clone, Debug, PartialEq, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
pub struct UsageCacheRange {
    pub from: String,
    pub to: String,
}

impl UsageCacheRange {
    fn validate(&self) -> Result<(), Code> {
        if !valid_text(&self.from, 64) || !valid_text(&self.to, 64) {
            return Err(Code::SettingsInvalid);
        }
        let from = parse_rfc3339_ms(&self.from).ok_or(Code::SettingsInvalid)?;
        let to = parse_rfc3339_ms(&self.to).ok_or(Code::SettingsInvalid)?;
        let span = to.checked_sub(from).ok_or(Code::SettingsInvalid)?;
        if span <= 0 || span > MAX_DAY_SPAN_MS {
            return Err(Code::SettingsInvalid);
        }
        Ok(())
    }
}

#[derive(Clone, Debug, PartialEq, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
pub struct UsageCacheRequest {
    pub filters: UsageCacheFilters,
    pub timezone: String,
    pub action: CacheAction,
    #[serde(default, skip_serializing_if = "Optional::is_none")]
    pub generation: Optional<String>,
    #[serde(default, skip_serializing_if = "Optional::is_none")]
    pub range: Optional<UsageCacheRange>,
}

impl UsageCacheRequest {
    fn validate(&self) -> Result<(), Code> {
        self.filters.validate()?;
        if !valid_timezone(&self.timezone) {
            return Err(Code::SettingsInvalid);
        }
        if self
            .generation
            .0
            .as_deref()
            .is_some_and(|value| !valid_text(value, 128))
        {
            return Err(Code::SettingsInvalid);
        }
        if self.action == CacheAction::Retry && self.generation.0.is_none() {
            return Err(Code::SettingsInvalid);
        }
        if let Some(range) = &self.range.0 {
            range.validate()?;
        }
        Ok(())
    }
}

pub(crate) fn body(request: &UsageCacheRequest) -> Result<Vec<u8>, Code> {
    request.validate()?;
    let body = serde_json::to_vec(request).map_err(|_| Code::SettingsInvalid)?;
    if body.len() > MAX_REQUEST_BYTES {
        return Err(Code::TooLarge);
    }
    Ok(body)
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Deserialize, Serialize)]
#[serde(rename_all = "snake_case")]
pub enum CacheState {
    Missing,
    Running,
    Ready,
    Failed,
    TimezoneMismatch,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Deserialize, Serialize)]
#[serde(rename_all = "snake_case")]
pub enum CacheDayState {
    Pending,
    Running,
    Ready,
    Failed,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Deserialize, Serialize)]
#[serde(rename_all = "snake_case")]
pub enum CacheRangeState {
    Pending,
    Running,
    Ready,
    Failed,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Deserialize, Serialize)]
#[serde(rename_all = "snake_case")]
pub enum CacheStorageState {
    WithinBudget,
    OverBudget,
    Unavailable,
}

#[derive(Clone, Debug, PartialEq, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
pub struct UsageCacheDay {
    pub date: String,
    pub state: CacheDayState,
    pub data_version: Nullable<String>,
}

#[derive(Clone, Debug, PartialEq, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
pub struct UsageCacheRanges {
    pub today: CacheRangeState,
    #[serde(rename = "7d")]
    pub seven_days: CacheRangeState,
    #[serde(rename = "14d")]
    pub fourteen_days: CacheRangeState,
    pub custom: CacheRangeState,
}

#[derive(Clone, Debug, PartialEq, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
pub struct UsageCacheProgress {
    pub completed_units: SafeInt,
    pub total_units: SafeInt,
}

#[derive(Clone, Debug, PartialEq, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
pub struct UsageCacheStorage {
    pub budget_bytes: SafeInt,
    pub used_bytes: Nullable<SafeInt>,
    /// Measured byte attribution. The three fields are all present or all
    /// absent, and when present they reconcile exactly with `used_bytes`.
    #[serde(default, skip_serializing_if = "Optional::is_none")]
    pub recent_bytes: Optional<SafeInt>,
    #[serde(default, skip_serializing_if = "Optional::is_none")]
    pub compressed_bytes: Optional<SafeInt>,
    #[serde(default, skip_serializing_if = "Optional::is_none")]
    pub unknown_bytes: Optional<SafeInt>,
    pub state: CacheStorageState,
}

#[derive(Clone, Debug, PartialEq, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
pub struct UsageCacheResponse {
    pub server_epoch: String,
    pub cache_key: String,
    pub generation: Nullable<String>,
    pub stats_version: u16,
    pub cache_timezone: Nullable<String>,
    pub current_timezone: String,
    pub state: CacheState,
    pub days: Vec<UsageCacheDay>,
    pub ranges: UsageCacheRanges,
    /// Optional measured work progress; absent when unavailable or empty.
    #[serde(default, skip_serializing_if = "Optional::is_none")]
    pub progress: Optional<UsageCacheProgress>,
    pub storage: UsageCacheStorage,
}

impl UsageCacheResponse {
    fn validate(&self) -> Result<(), Code> {
        if !valid_text(&self.server_epoch, 64)
            || !valid_text(&self.cache_key, 128)
            || self
                .generation
                .0
                .as_deref()
                .is_some_and(|value| !valid_text(value, 128))
            || self.stats_version != STATS_VERSION
            || self
                .cache_timezone
                .0
                .as_deref()
                .is_some_and(|value| !valid_timezone(value))
            || !valid_timezone(&self.current_timezone)
            || self.days.len() > MAX_DAYS
            || self.storage.budget_bytes.0 != BUDGET_BYTES
        {
            return Err(Code::ConfigInvalid);
        }
        let mut previous = "";
        for day in &self.days {
            if calendar::date(&day.date).is_none() || day.date.as_str() <= previous {
                return Err(Code::ConfigInvalid);
            }
            previous = &day.date;
            if day
                .data_version
                .0
                .as_deref()
                .is_some_and(|value| !valid_loose_text(value, 512))
            {
                return Err(Code::ConfigInvalid);
            }
        }
        if let Some(progress) = &self.progress.0 {
            if progress.total_units.0 <= 0 || progress.completed_units.0 > progress.total_units.0 {
                return Err(Code::ConfigInvalid);
            }
        }
        let bytes = [
            &self.storage.recent_bytes,
            &self.storage.compressed_bytes,
            &self.storage.unknown_bytes,
        ];
        let present = bytes.iter().filter(|value| value.0.is_some()).count();
        if present == 0 {
            return Ok(());
        }
        let used = self.storage.used_bytes.0.ok_or(Code::ConfigInvalid)?;
        let mut total = 0i64;
        for value in bytes {
            total = total
                .checked_add(value.0.ok_or(Code::ConfigInvalid)?.0)
                .ok_or(Code::ConfigInvalid)?;
        }
        if total != used.0 {
            return Err(Code::ConfigInvalid);
        }
        Ok(())
    }
}

pub(super) fn validate(bytes: &[u8]) -> Result<(), Code> {
    let response: UsageCacheResponse =
        serde_json::from_slice(bytes).map_err(|_| Code::ConfigInvalid)?;
    response.validate()
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::{json, Value};

    fn request_json() -> Value {
        json!({
            "filters": {
                "endpoint": {"mode": "all"},
                "provider": {"mode": "all"},
                "model": {"mode": "all"}
            },
            "timezone": "America/New_York",
            "action": "prepare"
        })
    }

    fn request() -> UsageCacheRequest {
        serde_json::from_value(request_json()).unwrap()
    }

    fn response_json() -> Value {
        json!({
            "server_epoch": "epoch-a",
            "cache_key": "cache-a",
            "generation": "gen-a",
            "stats_version": 1,
            "cache_timezone": "America/New_York",
            "current_timezone": "America/New_York",
            "state": "ready",
            "days": [{"date": "2026-11-16", "state": "ready", "data_version": "dv-a"}],
            "ranges": {"today": "ready", "7d": "ready", "14d": "pending", "custom": "failed"},
            "storage": {"budget_bytes": 1073741824, "used_bytes": 123, "state": "within_budget"}
        })
    }

    fn decoded(value: &Value) -> Result<(), Code> {
        validate(&serde_json::to_vec(value).unwrap())
    }

    fn accepted(value: &Value) -> bool {
        serde_json::from_value::<UsageCacheRequest>(value.clone())
            .map(|request| body(&request).is_ok())
            .unwrap_or(false)
    }

    #[test]
    fn cache_request_is_fixed_shape_and_bounded() {
        let raw = serde_json::to_string(&request()).unwrap();
        let parsed: UsageCacheRequest = serde_json::from_str(&raw).unwrap();
        assert!(body(&parsed).is_ok());
        assert_eq!(
            serde_json::to_value(&parsed).unwrap(),
            request_json(),
            "known fields and action keep the shared wire shape"
        );

        let mut value = request_json();
        value["action"] = json!("read");
        assert!(accepted(&value));
        value["action"] = json!("delete");
        assert!(!accepted(&value));
        value["action"] = json!("prepare");
        value["extra"] = json!(true);
        assert!(!accepted(&value));
        value = request_json();
        value.as_object_mut().unwrap().remove("timezone");
        assert!(!accepted(&value));
        value = request_json();
        value["timezone"] = json!("Local");
        assert!(!accepted(&value));
        value["timezone"] = json!("");
        assert!(!accepted(&value));
        value = request_json();
        value["filters"]["provider"] = json!({"mode": "unknown", "key": "x"});
        assert!(!accepted(&value));
        value = request_json();
        value["filters"]["source"] = json!("legacy");
        assert!(accepted(&value));
        assert_eq!(
            serde_json::to_value(serde_json::from_value::<UsageCacheRequest>(value).unwrap())
                .unwrap()["filters"]["source"],
            json!("legacy")
        );

        // Retry must carry the failed task's generation; other actions need not.
        value = request_json();
        value["action"] = json!("retry");
        assert!(!accepted(&value));
        value["generation"] = json!("gen-a");
        assert!(accepted(&value));
        value["generation"] = json!("");
        assert!(!accepted(&value));
    }

    #[test]
    fn cache_range_requires_real_offsets_and_thousand_days() {
        let mut value = request_json();
        value["action"] = json!("prepare");
        value["range"] = json!({
            "from": "2026-11-01T01:00:00-04:00",
            "to": "2026-11-02T01:00:00-05:00"
        });
        assert!(accepted(&value));
        value["range"] = json!({
            "from": "2026-11-01T05:00:00.123456789Z",
            "to": "2026-11-01T06:00:00Z"
        });
        assert!(accepted(&value));
        for range in [
            json!({"from": "2026-11-01T05:00:00", "to": "2026-11-01T06:00:00Z"}),
            json!({"from": "2026-11-01t05:00:00Z", "to": "2026-11-01T06:00:00Z"}),
            json!({"from": "2026-11-01T05:00:00z", "to": "2026-11-01T06:00:00Z"}),
            json!({"from": "2026-11-01T05:00:00+5:00", "to": "2026-11-01T06:00:00Z"}),
            json!({"from": "2026-11-01T05:00:00+05:0", "to": "2026-11-01T06:00:00Z"}),
            json!({"from": "2026-02-30T05:00:00Z", "to": "2026-03-01T05:00:00Z"}),
            json!({"from": "2026-11-01T05:00:00Z", "to": "2026-11-01T05:00:00Z"}),
            json!({"from": "2026-11-02T05:00:00Z", "to": "2026-11-01T05:00:00Z"}),
            json!({"from": "2026-11-01T05:00:00Z", "to": "2029-07-28T05:00:00.001Z"}),
            json!({"from": "2026-11-01T05:00:00Z", "to": "2026-11-01T06:00:00Z", "extra": 1}),
        ] {
            value["range"] = range;
            assert!(!accepted(&value));
        }
        value["range"] = json!({"from": "2026-11-01T05:00:00Z", "to": "2026-11-16T05:00:00Z"});
        assert!(accepted(&value));
        value["range"] = json!({"from": "2026-11-01T05:00:00Z", "to": "2029-07-28T05:00:00Z"});
        assert!(accepted(&value));
    }

    #[test]
    fn cache_response_strict_and_nullable() {
        assert!(decoded(&response_json()).is_ok());
        let mut value = response_json();
        value["generation"] = Value::Null;
        value["cache_timezone"] = Value::Null;
        value["storage"]["used_bytes"] = Value::Null;
        value["days"][0]["data_version"] = Value::Null;
        assert!(decoded(&value).is_ok());

        for (path, replacement) in [
            ("/state", json!("unknown")),
            ("/stats_version", json!(2)),
            ("/storage/budget_bytes", json!(1073741823)),
            ("/storage/state", json!("full")),
            ("/ranges/7d", json!("done")),
            ("/days/0/state", json!("done")),
            ("/days/0/date", json!("2026-02-30")),
            ("/days/0/data_version", json!(1)),
            ("/cache_key", json!("")),
            ("/current_timezone", json!("Local")),
        ] {
            let mut invalid = response_json();
            *invalid.pointer_mut(path).unwrap() = replacement;
            assert!(decoded(&invalid).is_err(), "{path}");
        }

        let mut unknown = response_json();
        unknown["extra"] = json!(true);
        assert!(decoded(&unknown).is_err());
        let mut missing = response_json();
        missing.as_object_mut().unwrap().remove("ranges");
        assert!(decoded(&missing).is_err());
        let mut duplicate = response_json();
        duplicate["days"].as_array_mut().unwrap().push(json!({
            "date": "2026-11-16", "state": "pending", "data_version": null
        }));
        assert!(decoded(&duplicate).is_err());
        let mut too_many = response_json();
        too_many["days"] = Value::Array(Vec::new());
        'dates: for year in 2022..=2026 {
            for month in 1..=12 {
                for day in 1..=28 {
                    too_many["days"].as_array_mut().unwrap().push(json!({
                        "date": format!("{year:04}-{month:02}-{day:02}"),
                        "state": "pending",
                        "data_version": null
                    }));
                    if too_many["days"].as_array().unwrap().len() == MAX_DAYS + 1 {
                        break 'dates;
                    }
                }
            }
        }
        let days = too_many["days"].as_array_mut().unwrap();
        assert_eq!(days.len(), MAX_DAYS + 1);
        let last = days.pop().unwrap();
        assert!(decoded(&too_many).is_ok());
        too_many["days"].as_array_mut().unwrap().push(last);
        assert!(decoded(&too_many).is_err());
    }

    #[test]
    fn cache_response_accepts_measured_details() {
        let mut value = response_json();
        value["progress"] = json!({"completed_units": 2, "total_units": 5});
        value["storage"] = json!({
            "budget_bytes": 1073741824,
            "used_bytes": 600,
            "recent_bytes": 100,
            "compressed_bytes": 200,
            "unknown_bytes": 300,
            "state": "within_budget"
        });
        assert!(decoded(&value).is_ok());

        // Each detail shape is optional, but a present block must be coherent.
        for (path, replacement) in [
            ("/progress/total_units", json!(0)),
            ("/progress/completed_units", json!(6)),
            ("/progress/completed_units", json!(-1)),
            ("/progress/completed_units", json!(9007199254740992i64)),
            ("/storage/used_bytes", json!(601)),
            ("/storage/unknown_bytes", json!(301)),
            ("/storage/used_bytes", Value::Null),
        ] {
            let mut invalid = value.clone();
            *invalid.pointer_mut(path).unwrap() = replacement.clone();
            assert!(decoded(&invalid).is_err(), "{path} = {replacement}");
        }

        // All three byte details or none: a partial block is not a valid
        // measurement, and explicit null is not a synonym for absence.
        for removed in ["recent_bytes", "compressed_bytes", "unknown_bytes"] {
            let mut invalid = value.clone();
            invalid["storage"].as_object_mut().unwrap().remove(removed);
            assert!(decoded(&invalid).is_err(), "missing {removed}");
        }
        for (field, replacement) in [
            ("recent_bytes", Value::Null),
            ("compressed_bytes", Value::Null),
            ("unknown_bytes", Value::Null),
        ] {
            let mut invalid = value.clone();
            invalid["storage"][field] = replacement;
            assert!(decoded(&invalid).is_err(), "null {field}");
        }
        let mut progress_null = value.clone();
        progress_null["progress"] = Value::Null;
        assert!(decoded(&progress_null).is_err());

        // The legacy envelope stays valid unchanged.
        assert!(decoded(&response_json()).is_ok());
    }
}
