use super::*;

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq, Deserialize, Serialize)]
#[serde(rename_all = "snake_case")]
pub enum UsageCalendarSource {
    #[default]
    Utc,
    Legacy,
}

#[derive(Clone, Debug, PartialEq, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
pub struct UsageCalendarQuery {
    pub endpoint: UsageSelector,
    pub provider: UsageSelector,
    pub model: UsageSelector,
    #[serde(default, skip_serializing_if = "Optional::is_none")]
    pub status: Optional<RequestStatus>,
    #[serde(default, skip_serializing_if = "Optional::is_none")]
    pub error_code: Optional<String>,
    #[serde(default, skip_serializing_if = "Optional::is_none")]
    pub session_hash: Optional<String>,
    pub timezone: String,
    #[serde(default)]
    pub source: UsageCalendarSource,
}
pub(crate) fn body(q: &UsageCalendarQuery) -> Result<Vec<u8>, Code> {
    validate_selector(&q.endpoint)?;
    validate_selector(&q.provider)?;
    validate_selector(&q.model)?;
    if !valid_timezone(&q.timezone)
        || q.error_code
            .0
            .as_ref()
            .is_some_and(|s| !valid_error_code(s))
        || q.session_hash.0.as_ref().is_some_and(|s| !valid_hex(s, 64))
    {
        return Err(Code::SettingsInvalid);
    }
    let bytes = serde_json::to_vec(q).map_err(|_| Code::SettingsInvalid)?;
    if bytes.len() > MAX_REQUEST_BYTES {
        return Err(Code::TooLarge);
    };
    Ok(bytes)
}
#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Drill {
    from_ms: i64,
    to_ms: i64,
}
#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Day {
    date: String,
    logical_requests: Nullable<Weighted>,
    counts_availability: String,
    known_tokens: UsageMetric,
    coverage: String,
    filter_coverage: String,
    detail_state: String,
    approx: bool,
    drill: Nullable<Drill>,
}
#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Calendar {
    server_epoch: String,
    query_identity: String,
    read_started: String,
    read_finished: String,
    resolved_query: UsageCalendarQuery,
    today: String,
    coverage_started: String,
    retention_days: i64,
    max_filter_groups: Nullable<SafeInt>,
    source: UsageCalendarSource,
    timezone: Nullable<String>,
    stats_version: u16,
    data_version: String,
    days: Vec<Day>,
}
pub(super) fn date(s: &str) -> Option<i64> {
    if s.len() != 10
        || s.as_bytes()[4] != b'-'
        || s.as_bytes()[7] != b'-'
        || s.bytes()
            .enumerate()
            .any(|(i, b)| i != 4 && i != 7 && !b.is_ascii_digit())
    {
        return None;
    }
    let y = s.get(0..4)?.parse::<i64>().ok()?;
    let m = s.get(5..7)?.parse::<usize>().ok()?;
    let d = s.get(8..10)?.parse::<i64>().ok()?;
    if !(1..=9999).contains(&y) || !(1..=12).contains(&m) {
        return None;
    }
    let leap = y % 4 == 0 && (y % 100 != 0 || y % 400 == 0);
    let mut months = [31, 28, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31];
    if leap {
        months[1] = 29
    };
    if d < 1 || d > months[m - 1] {
        return None;
    };
    let before = y - 1;
    Some(
        before * 365 + before / 4 - before / 100
            + before / 400
            + months[..m - 1].iter().sum::<i64>()
            + d,
    )
}
fn instant(s: &str) -> Option<i128> {
    let day = date(s.get(..10)?)?;
    if s.get(10..11)? != "T" || s.get(13..14)? != ":" || s.get(16..17)? != ":" || !s.ends_with('Z')
    {
        return None;
    }
    if !s
        .get(11..13)?
        .bytes()
        .chain(s.get(14..16)?.bytes())
        .chain(s.get(17..19)?.bytes())
        .all(|b| b.is_ascii_digit())
    {
        return None;
    }
    let h = s.get(11..13)?.parse::<i128>().ok()?;
    let m = s.get(14..16)?.parse::<i128>().ok()?;
    let sec = s.get(17..19)?.parse::<i128>().ok()?;
    if h > 23 || m > 59 || sec > 59 {
        return None;
    }
    let tail = s.get(19..s.len() - 1)?;
    let nanos = if tail.is_empty() {
        0
    } else {
        let digits = tail.strip_prefix('.')?;
        if digits.is_empty() || digits.len() > 9 || !digits.bytes().all(|c| c.is_ascii_digit()) {
            return None;
        };
        digits.parse::<i128>().ok()? * 10_i128.pow(9 - digits.len() as u32)
    };
    Some((i128::from(day) * 86400 + h * 3600 + m * 60 + sec) * 1000000000 + nanos)
}
pub(super) fn validate(bytes: &[u8]) -> Result<(), Code> {
    let c: Calendar = serde_json::from_slice(bytes).map_err(|_| Code::ConfigInvalid)?;
    let today = date(&c.today).ok_or(Code::ConfigInvalid)?;
    match c.source {
        UsageCalendarSource::Utc => match c.timezone.0.as_deref() {
            Some(timezone) if valid_timezone(timezone) => {}
            _ => return Err(Code::ConfigInvalid),
        },
        UsageCalendarSource::Legacy => {
            if c.timezone.0.is_some() || c.retention_days != 400 {
                return Err(Code::ConfigInvalid);
            }
        }
    };
    if date(&c.coverage_started).is_none()
        || c.server_epoch.is_empty()
        || c.server_epoch.len() > 256
        || !valid_hex(&c.query_identity, 64)
        || !accepted_history_retention_days(c.retention_days)
        || c.max_filter_groups.0.is_some()
        || c.stats_version != STATS_VERSION
        || !valid_loose_text(&c.data_version, 512)
        || c.days.is_empty()
        || c.days.len() > 371
    {
        return Err(Code::ConfigInvalid);
    }
    let start = instant(&c.read_started).ok_or(Code::ConfigInvalid)?;
    let end = instant(&c.read_finished).ok_or(Code::ConfigInvalid)?;
    if end < start {
        return Err(Code::ConfigInvalid);
    }
    body(&c.resolved_query)?;
    let mut previous = None;
    for d in &c.days {
        let _ = d.approx;
        let at = date(&d.date).ok_or(Code::ConfigInvalid)?;
        if at > today || previous.is_some_and(|p: i64| at - p != 1) {
            return Err(Code::ConfigInvalid);
        };
        previous = Some(at);
        if d.logical_requests.0.is_some_and(|v| !valid_weighted(v))
            || !matches!(
                d.counts_availability.as_str(),
                "available" | "numeric_unavailable"
            )
            || !matches!(d.coverage.as_str(), "complete" | "partial" | "missing")
            || !matches!(d.filter_coverage.as_str(), "complete" | "pruned")
            || !matches!(
                d.detail_state.as_str(),
                "retained" | "partial" | "summary_only" | "none" | "unknown"
            )
        {
            return Err(Code::ConfigInvalid);
        }
        validate_metric(&d.known_tokens, false, false)?;
        if let Some(b) = &d.drill.0 {
            if b.from_ms < 0
                || b.to_ms <= b.from_ms
                || b.to_ms - b.from_ms > 26 * 3600000
                || b.to_ms > MAX_SAFE_INTEGER
            {
                return Err(Code::ConfigInvalid);
            }
        }
    }
    if previous != Some(today) {
        return Err(Code::ConfigInvalid);
    };
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::{json, Value};

    fn metric() -> Value {
        json!({
            "value": 0,
            "known_samples": 0,
            "candidate_samples": 0,
            "unknown_samples": 0,
            "availability": "available"
        })
    }

    fn query() -> Value {
        json!({
            "endpoint": {"mode": "all"},
            "provider": {"mode": "all"},
            "model": {"mode": "all"},
            "timezone": "UTC"
        })
    }

    fn response() -> Value {
        json!({
            "server_epoch": "epoch-a",
            "query_identity": "a".repeat(64),
            "read_started": "2026-11-16T00:00:00Z",
            "read_finished": "2026-11-16T00:00:01Z",
            "resolved_query": query(),
            "today": "2026-11-16",
            "coverage_started": "2025-10-13",
            "retention_days": 400,
            "max_filter_groups": null,
            "source": "utc",
            "timezone": "UTC",
            "stats_version": 1,
            "data_version": "dv-a",
            "days": [{
                "date": "2026-11-16",
                "logical_requests": 0.5,
                "counts_availability": "available",
                "known_tokens": metric(),
                "coverage": "complete",
                "filter_coverage": "complete",
                "detail_state": "retained",
                "approx": true,
                "drill": null
            }]
        })
    }

    fn decoded(value: &Value) -> Result<(), Code> {
        validate(&serde_json::to_vec(value).unwrap())
    }

    #[test]
    fn calendar_query_requires_timezone_and_fixed_source() {
        let raw = serde_json::to_string(&query()).unwrap();
        let query: UsageCalendarQuery = serde_json::from_str(&raw).unwrap();
        assert_eq!(query.source, UsageCalendarSource::Utc);
        assert!(body(&query).is_ok());
        assert!(serde_json::from_str::<UsageCalendarQuery>(
            r#"{"endpoint":{"mode":"all"},"provider":{"mode":"all"},"model":{"mode":"all"}}"#
        )
        .is_err());
        assert!(serde_json::from_str::<UsageCalendarQuery>(
            r#"{"endpoint":{"mode":"all"},"provider":{"mode":"all"},"model":{"mode":"all"},"timezone":"UTC","source":"other"}"#
        )
        .is_err());
        assert!(serde_json::from_str::<UsageCalendarQuery>(
            r#"{"endpoint":{"mode":"all"},"provider":{"mode":"all"},"model":{"mode":"all"},"timezone":"Local"}"#
        )
        .is_ok());
        assert!(body(
            &serde_json::from_str::<UsageCalendarQuery>(
                r#"{"endpoint":{"mode":"all"},"provider":{"mode":"all"},"model":{"mode":"all"},"timezone":"Local"}"#
            )
            .unwrap()
        )
        .is_err());
        assert!(validate(b"{}").is_err());
    }

    #[test]
    fn calendar_response_requires_new_metadata_and_approx() {
        assert!(decoded(&response()).is_ok());

        // The UTC calendar keeps its single-year shape. Its retention metadata
        // may report either the legacy 400 days or the newer 1000-day fact
        // window; the day list length is unchanged.
        let mut long_history = response();
        long_history["retention_days"] = json!(1000);
        assert!(decoded(&long_history).is_ok());

        let mut legacy = response();
        legacy["source"] = json!("legacy");
        legacy["timezone"] = Value::Null;
        assert!(decoded(&legacy).is_ok());
        let mut legacy_wrong_retention = legacy.clone();
        legacy_wrong_retention["retention_days"] = json!(1000);
        assert!(decoded(&legacy_wrong_retention).is_err());
        legacy["timezone"] = json!("UTC");
        assert!(decoded(&legacy).is_err());
        let mut utc_without_timezone = response();
        utc_without_timezone["timezone"] = Value::Null;
        assert!(decoded(&utc_without_timezone).is_err());

        for (path, replacement) in [
            ("/max_filter_groups", json!(50000)),
            ("/stats_version", json!(2)),
            ("/retention_days", json!(401)),
            ("/retention_days", json!(1001)),
            ("/source", json!("other")),
            ("/days/0/approx", json!(null)),
            ("/days/0/logical_requests", json!(-1)),
            ("/days/0/known_tokens/value", json!(-1)),
            ("/days/0/known_tokens/known_samples", json!(-1)),
        ] {
            let mut invalid = response();
            *invalid.pointer_mut(path).unwrap() = replacement;
            assert!(decoded(&invalid).is_err(), "{path}");
        }
        let mut unknown_day = response();
        unknown_day["days"][0]["extra"] = json!(true);
        assert!(decoded(&unknown_day).is_err());
        let mut unknown_root = response();
        unknown_root["extra"] = json!(true);
        assert!(decoded(&unknown_root).is_err());
    }
}
