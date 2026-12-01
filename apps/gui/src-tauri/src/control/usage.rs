pub(crate) mod cache;
pub(crate) mod calendar;
use super::{ControlClient, ControlEvent, Inner, Route};
use crate::error::Code;
use base64::{engine::general_purpose::STANDARD, Engine};
use serde::{
    de::{self, Visitor},
    Deserialize, Deserializer, Serialize, Serializer,
};
use std::{fmt, time::Duration};
use tauri::ipc::Channel;
use tokio::sync::watch;

/// Page and calendar reads share one native deadline. Summary has its own
/// larger bound because it scans every matching parent; the channel transport
/// and typed export page never accept a caller supplied URL or timeout.
pub(super) const USAGE_TIMEOUT: Duration = Duration::from_secs(5);
const USAGE_SUMMARY_TIMEOUT: Duration = Duration::from_secs(10);
const MAX_REQUEST_BYTES: usize = 8 * 1024;
const MAX_RESPONSE_BYTES: usize = 256 * 1024;
/// A successful summary may carry up to 1002 day buckets across 1000 days;
/// every other route keeps the original 256 KiB bound.
const MAX_SUMMARY_RESPONSE_BYTES: usize = 2_097_152;
const MAX_SAFE_INTEGER: i64 = 9_007_199_254_740_991;
const SUMMARY_PATH: &str = "/api/v3/usage/summary";
const QUERY_PATH: &str = "/api/v3/usage/requests/query";
const DETAIL_RETENTION_HOURS: u16 = 72;
const MAX_HOUR_SPAN_MS: i64 = 14 * 24 * 60 * 60 * 1_000;
const MAX_DAY_SPAN_MS: i64 = 1000 * 24 * 60 * 60 * 1_000;
const STATS_VERSION: u16 = 1;

/// Core grew its UTC fact retention from 400 to 1000 days while older builds
/// still answer 400. Both values are valid metadata; neither is rewritten.
fn accepted_history_retention_days(value: i64) -> bool {
    matches!(value, 400 | 1000)
}

pub(super) struct UsageExchange {
    status: u16,
    body: Vec<u8>,
}

impl UsageExchange {
    fn is_success(&self) -> bool {
        (200..=299).contains(&self.status)
    }
    fn is_redirection(&self) -> bool {
        (300..=399).contains(&self.status)
    }
}

#[derive(Clone, Copy)]
pub(super) enum UsageKind {
    Cache,
    Calendar,
    Summary,
    Page,
}

#[derive(Clone)]
pub(super) enum UsageRoute {
    Cache(cache::UsageCacheRequest),
    Calendar(calendar::UsageCalendarQuery),
    Summary(UsageQuery),
    Query(UsagePageQuery),
}

impl UsageRoute {
    fn kind(&self) -> UsageKind {
        match self {
            Self::Cache(_) => UsageKind::Cache,
            Self::Calendar(_) => UsageKind::Calendar,
            Self::Summary(_) => UsageKind::Summary,
            Self::Query(_) => UsageKind::Page,
        }
    }
}

fn usage_route_timeout(route: &UsageRoute) -> Duration {
    match route.kind() {
        UsageKind::Summary => USAGE_SUMMARY_TIMEOUT,
        UsageKind::Cache | UsageKind::Calendar | UsageKind::Page => USAGE_TIMEOUT,
    }
}

/// Optional is absent when the JSON field is absent, but an explicit null is a
/// contract error. This keeps the query wire shape identical to Go's omitempty
/// fields without accepting null as a synonym for absence.
#[derive(Clone, Debug, PartialEq)]
pub struct Optional<T>(pub Option<T>);

impl<T> Default for Optional<T> {
    fn default() -> Self {
        Self(None)
    }
}

impl<T> Optional<T> {
    fn is_none(&self) -> bool {
        self.0.is_none()
    }
}

impl<T: Serialize> Serialize for Optional<T> {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        self.0.serialize(serializer)
    }
}

impl<'de, T: Deserialize<'de>> Deserialize<'de> for Optional<T> {
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        T::deserialize(deserializer).map(|value| Self(Some(value)))
    }
}

/// Nullable is required in the JSON object and may explicitly be null. A missing
/// field is not silently converted into null or zero.
#[derive(Clone, Debug, PartialEq)]
pub struct Nullable<T>(pub Option<T>);

impl<T: Serialize> Serialize for Nullable<T> {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        self.0.serialize(serializer)
    }
}

#[derive(Deserialize)]
#[serde(untagged)]
enum NullableRaw<T> {
    Null(()),
    Value(T),
}

impl<'de, T: Deserialize<'de>> Deserialize<'de> for Nullable<T> {
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        match NullableRaw::deserialize(deserializer)? {
            NullableRaw::Null(()) => Ok(Self(None)),
            NullableRaw::Value(value) => Ok(Self(Some(value))),
        }
    }
}

/// Integer wire values are non-negative JavaScript-safe integers. Floats,
/// negative values, and bare integers above 2^53-1 are rejected before export.
#[derive(Clone, Copy, Debug, PartialEq, Eq, PartialOrd, Ord, Hash, Serialize)]
#[serde(transparent)]
pub struct SafeInt(pub i64);

struct SafeIntVisitor;

impl Visitor<'_> for SafeIntVisitor {
    type Value = SafeInt;

    fn expecting(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
        formatter.write_str("a non-negative JavaScript-safe integer")
    }

    fn visit_u64<E: de::Error>(self, value: u64) -> Result<Self::Value, E> {
        if value <= MAX_SAFE_INTEGER as u64 {
            Ok(SafeInt(value as i64))
        } else {
            Err(E::custom("integer is not JavaScript-safe"))
        }
    }

    fn visit_i64<E: de::Error>(self, value: i64) -> Result<Self::Value, E> {
        if (0..=MAX_SAFE_INTEGER).contains(&value) {
            Ok(SafeInt(value))
        } else {
            Err(E::custom("integer is not JavaScript-safe"))
        }
    }
}

impl<'de> Deserialize<'de> for SafeInt {
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        deserializer.deserialize_any(SafeIntVisitor)
    }
}

/// Weighted aggregate counts and sample counts may be fractional. The value is
/// still a non-negative finite JavaScript-safe number; per-request rows add an
/// integer check on top of this shared bound.
#[derive(Clone, Copy, Debug, PartialEq, PartialOrd, Serialize)]
#[serde(transparent)]
pub struct Weighted(pub f64);

struct WeightedVisitor;

impl Visitor<'_> for WeightedVisitor {
    type Value = Weighted;

    fn expecting(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
        formatter.write_str("a non-negative finite JavaScript-safe number")
    }

    fn visit_u64<E: de::Error>(self, value: u64) -> Result<Self::Value, E> {
        if value <= MAX_SAFE_INTEGER as u64 {
            Ok(Weighted(value as f64))
        } else {
            Err(E::custom("number is not JavaScript-safe"))
        }
    }

    fn visit_i64<E: de::Error>(self, value: i64) -> Result<Self::Value, E> {
        if (0..=MAX_SAFE_INTEGER).contains(&value) {
            Ok(Weighted(value as f64))
        } else {
            Err(E::custom("number is not JavaScript-safe"))
        }
    }

    fn visit_f64<E: de::Error>(self, value: f64) -> Result<Self::Value, E> {
        if value.is_finite() && (0.0..=MAX_SAFE_INTEGER as f64).contains(&value) {
            Ok(Weighted(value))
        } else {
            Err(E::custom(
                "number is not a non-negative JavaScript-safe number",
            ))
        }
    }
}

impl<'de> Deserialize<'de> for Weighted {
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        deserializer.deserialize_any(WeightedVisitor)
    }
}

fn valid_weighted(value: Weighted) -> bool {
    value.0.is_finite() && (0.0..=MAX_SAFE_INTEGER as f64).contains(&value.0)
}

#[derive(Clone, Debug, PartialEq, Eq, Deserialize, Serialize)]
#[serde(rename_all = "snake_case")]
pub enum TimeKind {
    Today,
    #[serde(rename = "7d")]
    SevenDays,
    #[serde(rename = "14d")]
    FourteenDays,
    Custom,
}

#[derive(Clone, Debug, PartialEq, Eq, Deserialize, Serialize)]
#[serde(rename_all = "snake_case")]
pub enum SelectorMode {
    All,
    Key,
    Unknown,
    Other,
}

#[derive(Clone, Debug, PartialEq, Eq, Deserialize, Serialize)]
#[serde(rename_all = "snake_case")]
pub enum BucketSize {
    Hour,
    Day,
}

#[derive(Clone, Debug, PartialEq, Eq, Deserialize, Serialize)]
#[serde(rename_all = "snake_case")]
pub enum SortOrder {
    Tokens,
    Dispatch,
}

#[derive(Clone, Debug, PartialEq, Eq, Deserialize, Serialize)]
#[serde(rename_all = "snake_case")]
pub enum RequestStatus {
    Inflight,
    Completed,
    Failed,
    Cancelled,
    Interrupted,
}

#[derive(Clone, Debug, PartialEq, Eq, Deserialize, Serialize)]
#[serde(rename_all = "snake_case")]
pub enum TurnKind {
    NewTurn,
    Continuation,
}

#[derive(Clone, Debug, PartialEq, Eq, Deserialize, Serialize)]
#[serde(rename_all = "snake_case")]
pub enum ClientKind {
    Opencode,
}

#[derive(Clone, Debug, PartialEq, Eq, Deserialize, Serialize)]
#[serde(rename_all = "snake_case")]
pub enum DecisionKind {
    NewSession,
    SameProvider,
    FollowSelection,
    TurnContinuation,
    ForcedSwitch,
    FollowAfterFailure,
    CacheExpired,
}

#[derive(Clone, Debug, PartialEq, Eq, Deserialize, Serialize)]
#[serde(rename_all = "snake_case")]
pub enum CommitState {
    No,
    Yes,
    Unknown,
}

#[derive(Clone, Debug, PartialEq, Eq, Deserialize, Serialize)]
#[serde(rename_all = "snake_case")]
pub enum FailoverState {
    Attempting,
    NotNeeded,
    Used,
    Failed,
    AllCooling,
}

#[derive(Clone, Debug, PartialEq, Eq, Deserialize, Serialize)]
#[serde(rename_all = "snake_case")]
pub enum UsageAvailability {
    Available,
    Partial,
    Empty,
    Unknown,
    NumericUnavailable,
}

#[derive(Clone, Debug, PartialEq, Eq, Deserialize, Serialize)]
#[serde(rename_all = "snake_case")]
pub enum EvidenceSource {
    Observed,
    Response,
    Usage,
    Unknown,
}

#[derive(Clone, Debug, PartialEq, Eq, Deserialize, Serialize)]
#[serde(rename_all = "snake_case")]
pub enum CoverageCompleteness {
    Complete,
    Incomplete,
    Unknown,
}

#[derive(Clone, Debug, PartialEq, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
pub struct UsageTimeSelection {
    pub kind: TimeKind,
    pub timezone: String,
    #[serde(default, skip_serializing_if = "Optional::is_none")]
    pub from: Optional<String>,
    #[serde(default, skip_serializing_if = "Optional::is_none")]
    pub to: Optional<String>,
}

#[derive(Clone, Debug, PartialEq, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
pub struct UsageSelector {
    pub mode: SelectorMode,
    #[serde(default, skip_serializing_if = "Optional::is_none")]
    pub key: Optional<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub excluded: Vec<String>,
}

#[derive(Clone, Debug, PartialEq, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
pub struct UsageQuery {
    pub time: UsageTimeSelection,
    pub endpoint: UsageSelector,
    pub provider: UsageSelector,
    pub model: UsageSelector,
    #[serde(default, skip_serializing_if = "Optional::is_none")]
    pub status: Optional<RequestStatus>,
    #[serde(default, skip_serializing_if = "Optional::is_none")]
    pub error_code: Optional<String>,
    #[serde(default, skip_serializing_if = "Optional::is_none")]
    pub session_hash: Optional<String>,
    pub bucket: BucketSize,
    pub sort: SortOrder,
}

#[derive(Clone, Debug, PartialEq, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
pub struct UsagePageQuery {
    pub query: UsageQuery,
    #[serde(default, skip_serializing_if = "Optional::is_none")]
    pub limit: Optional<u16>,
    #[serde(default, skip_serializing_if = "Optional::is_none")]
    pub cursor: Optional<String>,
}

#[derive(Clone, Debug, PartialEq, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
pub struct UsageBucket {
    pub from_ms: SafeInt,
    pub to_ms: SafeInt,
    pub label: String,
}

#[derive(Clone, Debug, PartialEq, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
pub struct UsageMetric {
    pub value: Nullable<Weighted>,
    pub known_samples: Nullable<Weighted>,
    pub candidate_samples: Nullable<Weighted>,
    pub unknown_samples: Nullable<Weighted>,
    pub availability: UsageAvailability,
}

#[derive(Clone, Debug, PartialEq, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
pub struct UsageMetrics {
    pub logical_requests: UsageMetric,
    pub completed: UsageMetric,
    pub failed: UsageMetric,
    pub cancelled: UsageMetric,
    pub interrupted: UsageMetric,
    pub inflight: UsageMetric,
    pub retry_succeeded: UsageMetric,
    pub retry_unknown: UsageMetric,
    pub dispatch_confirmed: UsageMetric,
    pub dispatch_false: UsageMetric,
    pub dispatch_unknown: UsageMetric,
    pub dispatch_coverage: UsageMetric,
    pub attempt_failed: UsageMetric,
    pub attempt_cancelled: UsageMetric,
    pub attempt_interrupted: UsageMetric,
    pub input: UsageMetric,
    pub output: UsageMetric,
    pub cached: UsageMetric,
    pub known_tokens: UsageMetric,
    pub input_output_coverage: UsageMetric,
    pub cache_rate: UsageMetric,
    pub logical_elapsed: UsageMetric,
    pub attempt_ttft: UsageMetric,
    pub throughput: UsageMetric,
    #[serde(default, skip_serializing_if = "Optional::is_none")]
    pub answer_throughput: Optional<UsageMetric>,
}

#[derive(Clone, Debug, PartialEq, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
pub struct UsageUnitView {
    pub number: Nullable<SafeInt>,
    pub provider: Nullable<String>,
    pub model: Nullable<String>,
    pub upstream_model: Nullable<String>,
    pub dispatch_started: Nullable<bool>,
    pub evidence_source: EvidenceSource,
}

#[derive(Clone, Debug, PartialEq, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
pub struct UsageTrendMetrics {
    pub logical_requests: Nullable<Weighted>,
    pub dispatch_confirmed: Nullable<Weighted>,
    pub dispatch_unknown: Nullable<Weighted>,
    pub counts_availability: UsageAvailability,
    pub input: UsageMetric,
    pub output: UsageMetric,
    pub known_tokens: UsageMetric,
}

#[derive(Clone, Debug, PartialEq, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
pub struct UsageRankMetrics {
    pub logical_requests: Nullable<Weighted>,
    pub dispatch_confirmed: Nullable<Weighted>,
    pub dispatch_false: Nullable<Weighted>,
    pub dispatch_unknown: Nullable<Weighted>,
    pub counts_availability: UsageAvailability,
    pub input: UsageMetric,
    pub output: UsageMetric,
    pub cached: UsageMetric,
    pub known_tokens: UsageMetric,
}

#[derive(Clone, Debug, PartialEq, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
pub struct UsageSeries {
    pub bucket: UsageBucket,
    pub approx: bool,
    pub metrics: UsageTrendMetrics,
}

#[derive(Clone, Debug, PartialEq, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
pub struct UsageRank {
    pub selector: UsageSelector,
    pub metrics: UsageRankMetrics,
}

#[derive(Clone, Debug, PartialEq, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
pub struct UsageRanking {
    pub items: Vec<UsageRank>,
    pub availability: UsageAvailability,
}

#[derive(Clone, Debug, PartialEq, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
pub struct UsageCoverage {
    pub detail_retention_hours: u16,
    pub terminal_cap: Nullable<SafeInt>,
    pub history_retention_days: u16,
    pub live: bool,
    pub completeness: CoverageCompleteness,
    pub evidence: String,
    pub detail_from_ms: SafeInt,
    pub detail_to_ms: SafeInt,
}

#[derive(Clone, Debug, PartialEq, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
pub struct UsageMeta {
    pub server_epoch: String,
    pub query_identity: String,
    pub resolved_from: String,
    pub resolved_to: String,
    pub timezone: String,
    pub read_started: String,
    pub read_finished: String,
    pub resolved_query: UsageQuery,
    pub coverage: UsageCoverage,
}

#[derive(Clone, Debug, PartialEq, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
pub struct ClientSession {
    pub client: ClientKind,
    pub id: String,
}

#[derive(Clone, Debug, PartialEq, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
pub struct RequestUsage {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub reasoning_tokens: Option<SafeInt>,
    pub prompt_tokens: Nullable<SafeInt>,
    pub cached_tokens: Nullable<SafeInt>,
    pub output_tokens: Nullable<SafeInt>,
    pub state: Nullable<String>,
}

#[derive(Clone, Debug, PartialEq, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
pub struct RoutingRequest {
    #[serde(default, skip_serializing_if = "Optional::is_none")]
    pub client_session: Optional<ClientSession>,
    #[serde(default, skip_serializing_if = "Optional::is_none")]
    pub active_provider: Optional<String>,
    #[serde(default, skip_serializing_if = "Optional::is_none")]
    pub effective_provider: Optional<String>,
    #[serde(default, skip_serializing_if = "Optional::is_none")]
    pub effective_upstream: Optional<String>,
    #[serde(default, skip_serializing_if = "Optional::is_none")]
    pub attempt_count: Optional<SafeInt>,
    #[serde(default, skip_serializing_if = "Optional::is_none")]
    pub failover_state: Optional<FailoverState>,
    pub model: String,
    pub endpoint: String,
    pub provider: String,
    pub turn: TurnKind,
    pub decision: DecisionKind,
    pub selection_generation: String,
    pub upstream_status: Nullable<SafeInt>,
    pub request_id: String,
    pub session_hash: String,
    pub upstream_model: String,
    pub started_at: String,
    pub dispatch_at: Nullable<String>,
    pub finished_at: Nullable<String>,
    pub first_byte_at: Nullable<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub first_text_at_ms: Option<SafeInt>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub answer_generation_ms: Option<SafeInt>,
    pub duration_ms: Nullable<SafeInt>,
    pub ttft_ms: Nullable<SafeInt>,
    pub status: RequestStatus,
    pub error_code: Nullable<String>,
    pub commit_state: CommitState,
    pub usage: RequestUsage,
}

#[derive(Clone, Debug, PartialEq, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
pub struct UsageRequestRow {
    pub request: RoutingRequest,
    pub matching_units: Vec<UsageUnitView>,
    pub metrics: UsageMetrics,
    pub logical_elapsed_ms: Nullable<SafeInt>,
    pub logical_elapsed_availability: UsageAvailability,
}

#[derive(Clone, Debug, PartialEq, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
pub struct UsageCacheStamp {
    pub timezone: String,
    pub stats_version: u16,
    pub data_version: String,
}

#[derive(Clone, Debug, PartialEq, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
pub struct UsageSummary {
    pub server_epoch: String,
    pub query_identity: String,
    pub resolved_from: String,
    pub resolved_to: String,
    pub timezone: String,
    pub read_started: String,
    pub read_finished: String,
    pub resolved_query: UsageQuery,
    pub coverage: UsageCoverage,
    pub approx: bool,
    pub cache: UsageCacheStamp,
    pub metrics: UsageMetrics,
    pub series: Vec<UsageSeries>,
    pub providers: UsageRanking,
    pub models: UsageRanking,
    pub endpoints: UsageRanking,
}

#[derive(Clone, Debug, PartialEq, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
pub struct UsageRequestPage {
    pub server_epoch: String,
    pub query_identity: String,
    pub resolved_from: String,
    pub resolved_to: String,
    pub timezone: String,
    pub read_started: String,
    pub read_finished: String,
    pub resolved_query: UsageQuery,
    pub coverage: UsageCoverage,
    pub items: Vec<UsageRequestRow>,
    pub next_cursor: Nullable<String>,
}

impl UsageSummary {
    pub fn meta(&self) -> UsageMeta {
        UsageMeta {
            server_epoch: self.server_epoch.clone(),
            query_identity: self.query_identity.clone(),
            resolved_from: self.resolved_from.clone(),
            resolved_to: self.resolved_to.clone(),
            timezone: self.timezone.clone(),
            read_started: self.read_started.clone(),
            read_finished: self.read_finished.clone(),
            resolved_query: self.resolved_query.clone(),
            coverage: self.coverage.clone(),
        }
    }
}

impl UsageRequestPage {
    pub fn meta(&self) -> UsageMeta {
        UsageMeta {
            server_epoch: self.server_epoch.clone(),
            query_identity: self.query_identity.clone(),
            resolved_from: self.resolved_from.clone(),
            resolved_to: self.resolved_to.clone(),
            timezone: self.timezone.clone(),
            read_started: self.read_started.clone(),
            read_finished: self.read_finished.clone(),
            resolved_query: self.resolved_query.clone(),
            coverage: self.coverage.clone(),
        }
    }
}

fn valid_id(value: &str) -> bool {
    let bytes = value.as_bytes();
    (1..=64).contains(&bytes.len())
        && (bytes[0].is_ascii_lowercase() || bytes[0].is_ascii_digit())
        && bytes
            .iter()
            .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b"._-".contains(b))
}

fn valid_hex(value: &str, len: usize) -> bool {
    value.len() == len
        && value
            .bytes()
            .all(|b| b.is_ascii_digit() || (b'a'..=b'f').contains(&b))
}

fn valid_error_code(value: &str) -> bool {
    (1..=64).contains(&value.len())
        && value
            .bytes()
            .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'_')
}

fn valid_text(value: &str, max: usize) -> bool {
    (1..=max).contains(&value.len()) && !value.chars().any(char::is_control)
}

fn valid_upstream_model(value: &str) -> bool {
    (1..=256).contains(&value.len()) && value.bytes().all(|b| (0x20..=0x7e).contains(&b))
}

/// The logical client session id is kept verbatim. It is printable ASCII with
/// no spaces or comma (the CSV/projection delimiter), bounded to 256 bytes.
fn valid_client_session_id(value: &str) -> bool {
    (1..=256).contains(&value.len())
        && value
            .bytes()
            .all(|b| (0x21..=0x7e).contains(&b) && b != b',')
}

/// The control API accepts an explicit IANA timezone. Its real offset is Core's
/// authority; native only enforces the reviewed wire shape.
pub(crate) fn valid_timezone(value: &str) -> bool {
    !value.is_empty()
        && value.len() <= 255
        && value != "Local"
        && !value.chars().any(char::is_control)
}

fn valid_loose_text(value: &str, max: usize) -> bool {
    value.len() <= max && !value.chars().any(char::is_control)
}

fn valid_date_parts(year: i64, month: i64, day: i64) -> bool {
    if !(1..=9999).contains(&year) || !(1..=12).contains(&month) || day < 1 {
        return false;
    }
    let leap = year % 4 == 0 && (year % 100 != 0 || year % 400 == 0);
    let mut months = [31, 28, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31];
    if leap {
        months[1] = 29;
    }
    day <= months[(month - 1) as usize]
}

fn days_from_civil(year: i64, month: i64, day: i64) -> i64 {
    let year = if month <= 2 { year - 1 } else { year };
    let era = if year >= 0 { year } else { year - 399 } / 400;
    let year_of_era = year - era * 400;
    let month_prime = (month + 9) % 12;
    let day_of_year = (153 * month_prime + 2) / 5 + day - 1;
    let day_of_era = year_of_era * 365 + year_of_era / 4 - year_of_era / 100 + day_of_year;
    era * 146_097 + day_of_era - 719_468
}

/// RFC3339 with an explicit numeric offset (or `Z`) and optional fractional
/// seconds. IANA-offset correctness stays with Core; this bounds the wire value
/// so a custom cache range can enforce its duration before it is sent.
pub(crate) fn parse_rfc3339_ms(value: &str) -> Option<i64> {
    let bytes = value.as_bytes();
    if !(20..=64).contains(&bytes.len())
        || bytes[4] != b'-'
        || bytes[7] != b'-'
        || bytes[10] != b'T'
        || bytes[13] != b':'
        || bytes[16] != b':'
        || !bytes[..4].iter().all(u8::is_ascii_digit)
        || !bytes[5..7].iter().all(u8::is_ascii_digit)
        || !bytes[8..10].iter().all(u8::is_ascii_digit)
        || !bytes[11..13].iter().all(u8::is_ascii_digit)
        || !bytes[14..16].iter().all(u8::is_ascii_digit)
        || !bytes[17..19].iter().all(u8::is_ascii_digit)
    {
        return None;
    }
    let year = value.get(0..4)?.parse::<i64>().ok()?;
    let month = value.get(5..7)?.parse::<i64>().ok()?;
    let day = value.get(8..10)?.parse::<i64>().ok()?;
    let hour = value.get(11..13)?.parse::<i64>().ok()?;
    let minute = value.get(14..16)?.parse::<i64>().ok()?;
    let second = value.get(17..19)?.parse::<i64>().ok()?;
    if !valid_date_parts(year, month, day) || hour > 23 || minute > 59 || second > 59 {
        return None;
    }
    let mut index = 19;
    let mut fraction_ms = 0i64;
    if bytes.get(index) == Some(&b'.') {
        let start = index + 1;
        index = start;
        while bytes.get(index).is_some_and(u8::is_ascii_digit) {
            index += 1;
        }
        let digits = value.get(start..index)?;
        if digits.is_empty() || digits.len() > 9 {
            return None;
        }
        let nanos = digits.parse::<i64>().ok()? * 10_i64.pow(9 - digits.len() as u32);
        fraction_ms = nanos / 1_000_000;
    }
    let zone = value.get(index..)?;
    let offset_seconds = if zone == "Z" {
        0
    } else {
        let zone = zone.as_bytes();
        if zone.len() != 6
            || !(zone[0] == b'+' || zone[0] == b'-')
            || zone[3] != b':'
            || !zone[1..3]
                .iter()
                .chain(zone[4..6].iter())
                .all(u8::is_ascii_digit)
        {
            return None;
        }
        let zone_hour = value.get(index + 1..index + 3)?.parse::<i64>().ok()?;
        let zone_minute = value.get(index + 4..index + 6)?.parse::<i64>().ok()?;
        if zone_hour > 23 || zone_minute > 59 {
            return None;
        }
        let seconds = zone_hour * 3_600 + zone_minute * 60;
        if zone[0] == b'-' {
            -seconds
        } else {
            seconds
        }
    };
    let seconds = days_from_civil(year, month, day) * 86_400 + hour * 3_600 + minute * 60 + second
        - offset_seconds;
    seconds.checked_mul(1_000)?.checked_add(fraction_ms)
}

fn validate_time_selection(time: &UsageTimeSelection, bucket: &BucketSize) -> Result<(), Code> {
    if !valid_timezone(&time.timezone) {
        return Err(Code::SettingsInvalid);
    }
    for value in [&time.from.0, &time.to.0].into_iter().flatten() {
        if !valid_text(value, 64) {
            return Err(Code::SettingsInvalid);
        }
    }
    match time.kind {
        TimeKind::Custom => {
            let (Some(from), Some(to)) = (time.from.0.as_deref(), time.to.0.as_deref()) else {
                return Err(Code::SettingsInvalid);
            };
            let from = parse_rfc3339_ms(from).ok_or(Code::SettingsInvalid)?;
            let to = parse_rfc3339_ms(to).ok_or(Code::SettingsInvalid)?;
            let span = to.checked_sub(from).ok_or(Code::SettingsInvalid)?;
            let limit = match bucket {
                BucketSize::Hour => MAX_HOUR_SPAN_MS,
                BucketSize::Day => MAX_DAY_SPAN_MS,
            };
            if span <= 0 || span > limit {
                return Err(Code::SettingsInvalid);
            }
        }
        TimeKind::Today | TimeKind::SevenDays | TimeKind::FourteenDays => {
            if time.from.0.is_some() || time.to.0.is_some() {
                return Err(Code::SettingsInvalid);
            }
        }
    }
    Ok(())
}

fn validate_selector(selector: &UsageSelector) -> Result<(), Code> {
    match selector.mode {
        SelectorMode::All | SelectorMode::Unknown => {
            if selector.key.0.is_some() || !selector.excluded.is_empty() {
                return Err(Code::SettingsInvalid);
            }
        }
        SelectorMode::Key => {
            if selector.key.0.as_deref().is_none_or(|key| !valid_id(key))
                || !selector.excluded.is_empty()
            {
                return Err(Code::SettingsInvalid);
            }
        }
        SelectorMode::Other => {
            if selector.key.0.is_some() || !(1..=20).contains(&selector.excluded.len()) {
                return Err(Code::SettingsInvalid);
            }
            for (index, key) in selector.excluded.iter().enumerate() {
                if !valid_id(key) || selector.excluded[..index].contains(key) {
                    return Err(Code::SettingsInvalid);
                }
            }
        }
    }
    Ok(())
}

impl UsageQuery {
    fn validate(&self) -> Result<(), Code> {
        validate_time_selection(&self.time, &self.bucket)?;
        validate_selector(&self.endpoint)?;
        validate_selector(&self.provider)?;
        validate_selector(&self.model)?;
        if let Some(code) = self.error_code.0.as_deref() {
            if !valid_error_code(code) {
                return Err(Code::SettingsInvalid);
            }
        }
        if let Some(hash) = self.session_hash.0.as_deref() {
            if !valid_hex(hash, 64) {
                return Err(Code::SettingsInvalid);
            }
        }
        Ok(())
    }
}

impl UsagePageQuery {
    fn validate(&self) -> Result<(), Code> {
        self.query.validate()?;
        if let Some(limit) = self.limit.0 {
            if !(1..=100).contains(&limit) {
                return Err(Code::SettingsInvalid);
            }
        }
        if let Some(cursor) = self.cursor.0.as_deref() {
            if cursor.len() > 2048 || cursor.chars().any(char::is_control) {
                return Err(Code::SettingsInvalid);
            }
        }
        Ok(())
    }
}

fn validate_optional_weighted(value: &Nullable<Weighted>) -> Result<(), Code> {
    if value.0.is_some_and(|value| !valid_weighted(value)) {
        return Err(Code::ConfigInvalid);
    }
    Ok(())
}

/// `value_integer` is true for a single request's count column; ratio and rate
/// metrics stay fractional. `sample_integer` is true for every per-request
/// sample, while aggregate samples may be weighted fractions of a frozen
/// 30-minute UTC bucket.
fn validate_metric(
    metric: &UsageMetric,
    value_integer: bool,
    sample_integer: bool,
) -> Result<(), Code> {
    if metric
        .value
        .0
        .is_some_and(|value| !valid_weighted(value) || (value_integer && value.0.fract() != 0.0))
    {
        return Err(Code::ConfigInvalid);
    }
    for sample in [
        metric.known_samples.0,
        metric.candidate_samples.0,
        metric.unknown_samples.0,
    ]
    .into_iter()
    .flatten()
    {
        if !valid_weighted(sample) || (sample_integer && sample.0.fract() != 0.0) {
            return Err(Code::ConfigInvalid);
        }
    }
    if let (Some(known), Some(candidate), Some(unknown)) = (
        metric.known_samples.0,
        metric.candidate_samples.0,
        metric.unknown_samples.0,
    ) {
        let total = known.0 + unknown.0;
        let matches = if sample_integer {
            total == candidate.0
        } else {
            // Go derives every sample from the same weights. A relative
            // tolerance accepts float representation without weakening the
            // non-negative/finite/safe bound above.
            (total - candidate.0).abs() <= 8.0 * f64::EPSILON * candidate.0.abs().max(1.0)
        };
        if !matches {
            return Err(Code::ConfigInvalid);
        }
    }
    Ok(())
}

impl UsageMetrics {
    fn validate_aggregate(&self) -> Result<(), Code> {
        self.validate_common(false)
    }

    fn validate_request(&self) -> Result<(), Code> {
        self.validate_common(true)
    }

    fn validate_common(&self, request: bool) -> Result<(), Code> {
        for metric in [
            &self.logical_requests,
            &self.completed,
            &self.failed,
            &self.cancelled,
            &self.interrupted,
            &self.inflight,
            &self.retry_succeeded,
            &self.retry_unknown,
            &self.dispatch_confirmed,
            &self.dispatch_false,
            &self.dispatch_unknown,
            &self.attempt_failed,
            &self.attempt_cancelled,
            &self.attempt_interrupted,
            &self.input,
            &self.output,
            &self.cached,
            &self.known_tokens,
        ] {
            validate_metric(metric, request, request)?;
        }
        for metric in [
            &self.dispatch_coverage,
            &self.input_output_coverage,
            &self.cache_rate,
            &self.logical_elapsed,
            &self.attempt_ttft,
            &self.throughput,
        ] {
            validate_metric(metric, false, request)?;
        }
        if let Some(metric) = &self.answer_throughput.0 {
            validate_metric(metric, false, request)?;
        }
        Ok(())
    }
}

impl UsageTrendMetrics {
    fn validate(&self) -> Result<(), Code> {
        for value in [
            &self.logical_requests,
            &self.dispatch_confirmed,
            &self.dispatch_unknown,
        ] {
            validate_optional_weighted(value)?;
        }
        validate_metric(&self.input, false, false)?;
        validate_metric(&self.output, false, false)?;
        validate_metric(&self.known_tokens, false, false)
    }
}

impl UsageRankMetrics {
    fn validate(&self) -> Result<(), Code> {
        for value in [
            &self.logical_requests,
            &self.dispatch_confirmed,
            &self.dispatch_false,
            &self.dispatch_unknown,
        ] {
            validate_optional_weighted(value)?;
        }
        validate_metric(&self.input, false, false)?;
        validate_metric(&self.output, false, false)?;
        validate_metric(&self.cached, false, false)?;
        validate_metric(&self.known_tokens, false, false)
    }
}

impl UsageBucket {
    fn validate(&self) -> Result<(), Code> {
        if self.to_ms.0 <= self.from_ms.0 || !valid_text(&self.label, 64) {
            return Err(Code::ConfigInvalid);
        }
        Ok(())
    }
}

impl UsageSelector {
    fn validate_response(&self) -> Result<(), Code> {
        validate_selector(self).map_err(|_| Code::ConfigInvalid)
    }
}

impl UsageRank {
    fn validate(&self) -> Result<(), Code> {
        self.selector.validate_response()?;
        self.metrics.validate()
    }
}

impl UsageRanking {
    fn validate(&self) -> Result<(), Code> {
        if self.items.len() > 22 {
            return Err(Code::ConfigInvalid);
        }
        for item in &self.items {
            item.validate()?;
        }
        Ok(())
    }
}

impl UsageCoverage {
    fn validate(&self) -> Result<(), Code> {
        if self.detail_retention_hours != DETAIL_RETENTION_HOURS
            || self.terminal_cap.0.is_some()
            || !accepted_history_retention_days(i64::from(self.history_retention_days))
            || !self.live
            || self.evidence.len() > 64
            || self.evidence.chars().any(char::is_control)
            || self.detail_to_ms.0 < self.detail_from_ms.0
        {
            return Err(Code::ConfigInvalid);
        }
        Ok(())
    }
}

impl UsageCacheStamp {
    fn validate(&self) -> Result<(), Code> {
        if !valid_timezone(&self.timezone)
            || self.stats_version != STATS_VERSION
            || !valid_loose_text(&self.data_version, 512)
        {
            return Err(Code::ConfigInvalid);
        }
        Ok(())
    }
}

impl UsageMeta {
    fn validate(&self) -> Result<(), Code> {
        if !valid_text(&self.server_epoch, 64)
            || !valid_hex(&self.query_identity, 64)
            || !valid_text(&self.resolved_from, 64)
            || !valid_text(&self.resolved_to, 64)
            || !valid_text(&self.timezone, 255)
            || !valid_text(&self.read_started, 64)
            || !valid_text(&self.read_finished, 64)
        {
            return Err(Code::ConfigInvalid);
        }
        self.resolved_query
            .validate()
            .map_err(|_| Code::ConfigInvalid)?;
        self.coverage.validate()
    }
}

impl RequestUsage {
    fn validate(&self) -> Result<(), Code> {
        if let Some(state) = self.state.0.as_deref() {
            if !valid_text(state, 64) {
                return Err(Code::ConfigInvalid);
            }
        }
        Ok(())
    }
}

impl RoutingRequest {
    fn validate(&self) -> Result<(), Code> {
        if !valid_id(&self.model)
            || !valid_id(&self.endpoint)
            || !valid_id(&self.provider)
            || !valid_text(&self.selection_generation, 64)
            || !valid_hex(&self.request_id, 32)
            || !valid_hex(&self.session_hash, 64)
            || !valid_text(&self.started_at, 64)
            || (!self.upstream_model.is_empty() && !valid_upstream_model(&self.upstream_model))
        {
            return Err(Code::ConfigInvalid);
        }
        for value in [
            &self.dispatch_at.0,
            &self.finished_at.0,
            &self.first_byte_at.0,
        ]
        .into_iter()
        .flatten()
        {
            if !valid_text(value, 64) {
                return Err(Code::ConfigInvalid);
            }
        }
        for value in [&self.active_provider.0, &self.effective_provider.0]
            .into_iter()
            .flatten()
        {
            if !valid_id(value) {
                return Err(Code::ConfigInvalid);
            }
        }
        if let Some(value) = self.effective_upstream.0.as_deref() {
            if !valid_upstream_model(value) {
                return Err(Code::ConfigInvalid);
            }
        }
        if let Some(session) = &self.client_session.0 {
            if !valid_client_session_id(&session.id) {
                return Err(Code::ConfigInvalid);
            }
        }
        if let Some(code) = self.error_code.0.as_deref() {
            if !valid_text(code, 64) {
                return Err(Code::ConfigInvalid);
            }
        }
        self.usage.validate()
    }
}

impl UsageUnitView {
    fn validate(&self) -> Result<(), Code> {
        for value in [&self.provider.0, &self.model.0].into_iter().flatten() {
            if !valid_id(value) {
                return Err(Code::ConfigInvalid);
            }
        }
        if let Some(value) = self.upstream_model.0.as_deref() {
            if !valid_upstream_model(value) {
                return Err(Code::ConfigInvalid);
            }
        }
        Ok(())
    }
}

impl UsageRequestRow {
    fn validate(&self) -> Result<(), Code> {
        self.request.validate()?;
        // A route dispatches at most four candidates, so four matching units are
        // a legal row; five prove a contract violation.
        if self.matching_units.len() > 4 {
            return Err(Code::ConfigInvalid);
        }
        for unit in &self.matching_units {
            unit.validate()?;
        }
        self.metrics.validate_request()
    }
}

impl UsageSeries {
    fn validate(&self) -> Result<(), Code> {
        self.bucket.validate()?;
        self.metrics.validate()
    }
}

impl UsageSummary {
    fn validate(&self) -> Result<(), Code> {
        self.meta().validate()?;
        self.cache.validate()?;
        self.metrics.validate_aggregate()?;
        let max_points = match self.resolved_query.bucket {
            BucketSize::Hour => 337,
            BucketSize::Day => 1002,
        };
        if self.series.len() > max_points {
            return Err(Code::ConfigInvalid);
        }
        for series in &self.series {
            series.validate()?;
        }
        self.providers.validate()?;
        self.models.validate()?;
        self.endpoints.validate()
    }
}

impl UsageRequestPage {
    fn validate(&self) -> Result<(), Code> {
        self.meta().validate()?;
        if self.items.len() > 100 {
            return Err(Code::ConfigInvalid);
        }
        for item in &self.items {
            item.validate()?;
        }
        if let Some(cursor) = self.next_cursor.0.as_deref() {
            if !valid_text(cursor, 2048) {
                return Err(Code::ConfigInvalid);
            }
        }
        Ok(())
    }
}

#[allow(dead_code)] // Consumed by the native/TS adaptation boundary in later tasks.
pub(crate) fn parse_query(raw: &str) -> Result<UsageQuery, Code> {
    if raw.len() > MAX_REQUEST_BYTES {
        return Err(Code::TooLarge);
    }
    let query: UsageQuery = serde_json::from_str(raw).map_err(|_| Code::SettingsInvalid)?;
    query.validate()?;
    Ok(query)
}

#[allow(dead_code)] // Consumed by the native/TS adaptation boundary in later tasks.
pub(crate) fn parse_page_query(raw: &str) -> Result<UsagePageQuery, Code> {
    if raw.len() > MAX_REQUEST_BYTES {
        return Err(Code::TooLarge);
    }
    let query: UsagePageQuery = serde_json::from_str(raw).map_err(|_| Code::SettingsInvalid)?;
    query.validate()?;
    Ok(query)
}

pub(super) fn summary_body(query: &UsageQuery) -> Result<Vec<u8>, Code> {
    query.validate()?;
    let body = serde_json::to_vec(query).map_err(|_| Code::SettingsInvalid)?;
    if body.len() > MAX_REQUEST_BYTES {
        return Err(Code::TooLarge);
    }
    Ok(body)
}

pub(super) fn page_body(query: &UsagePageQuery) -> Result<Vec<u8>, Code> {
    query.validate()?;
    let body = serde_json::to_vec(query).map_err(|_| Code::SettingsInvalid)?;
    if body.len() > MAX_REQUEST_BYTES {
        return Err(Code::TooLarge);
    }
    Ok(body)
}

fn body_for_route(route: &UsageRoute) -> Result<(&'static str, Vec<u8>), Code> {
    match route {
        UsageRoute::Cache(request) => Ok((cache::PATH, cache::body(request)?)),
        UsageRoute::Calendar(query) => Ok(("/api/v3/usage/calendar", calendar::body(query)?)),
        UsageRoute::Summary(query) => Ok((SUMMARY_PATH, summary_body(query)?)),
        UsageRoute::Query(query) => Ok((QUERY_PATH, page_body(query)?)),
    }
}

fn decode_summary(bytes: &[u8]) -> Result<UsageSummary, Code> {
    let summary: UsageSummary = serde_json::from_slice(bytes).map_err(|_| Code::ConfigInvalid)?;
    summary.validate()?;
    Ok(summary)
}

fn decode_page(bytes: &[u8]) -> Result<UsageRequestPage, Code> {
    let page: UsageRequestPage = serde_json::from_slice(bytes).map_err(|_| Code::ConfigInvalid)?;
    page.validate()?;
    Ok(page)
}

fn validate_success_body(kind: UsageKind, bytes: &[u8]) -> Result<(), Code> {
    match kind {
        UsageKind::Cache => cache::validate(bytes),
        UsageKind::Calendar => calendar::validate(bytes),
        UsageKind::Summary => decode_summary(bytes).map(|_| ()),
        UsageKind::Page => decode_page(bytes).map(|_| ()),
    }
}

fn validate_error_body(bytes: &[u8]) -> Result<Vec<u8>, Code> {
    #[derive(Deserialize)]
    #[serde(deny_unknown_fields)]
    #[allow(dead_code)] // Accepted for the documented ConfigError shape; never forwarded.
    struct ErrorBody {
        code: String,
        #[serde(default)]
        message: String,
        #[serde(default)]
        path: String,
        #[serde(default)]
        reason: String,
    }
    #[derive(Deserialize)]
    #[serde(deny_unknown_fields)]
    struct ErrorEnvelope {
        error: ErrorBody,
    }
    let body: ErrorEnvelope = serde_json::from_slice(bytes).map_err(|_| Code::ConfigInvalid)?;
    if !valid_error_code(&body.error.code) {
        return Err(Code::ConfigInvalid);
    }
    // The validated code is the only server error field the WebView may see.
    // message/path/reason can contain private configuration and are dropped.
    serde_json::to_vec(&serde_json::json!({"error": {"code": body.error.code}}))
        .map_err(|_| Code::Io)
}

#[allow(dead_code)] // Used by the typed export page introduced with T8.
fn http_code(status: u16) -> Code {
    match status {
        401 | 403 => Code::TokenInvalid,
        413 => Code::TooLarge,
        300..=399 => Code::RedirectRefused,
        400 | 404 | 405 | 409 => Code::SettingsInvalid,
        _ => Code::Io,
    }
}

fn send_error(error: reqwest::Error) -> Code {
    if error.is_timeout() {
        Code::Timeout
    } else {
        Code::ConnectFailed
    }
}

fn chunk_error(error: reqwest::Error) -> Code {
    if error.is_timeout() {
        Code::Timeout
    } else {
        Code::Io
    }
}

async fn wait_cancelled(cancel: &mut watch::Receiver<bool>) {
    loop {
        if *cancel.borrow() {
            return;
        }
        if cancel.changed().await.is_err() {
            return;
        }
    }
}

fn deadline_expired(deadline: tokio::time::Instant) -> bool {
    tokio::time::Instant::now() >= deadline
}

/// The selected native target and private credential that authenticated one
/// usage exchange. This is comparison material only: it has no Debug/Serialize
/// implementation and never reaches a channel event, typed result, or error.
struct UsageTarget {
    paths: crate::paths::CorePaths,
    addr: String,
    authorization: reqwest::header::HeaderValue,
}

impl UsageTarget {
    fn capture(settings: &crate::settings::SettingsStore) -> Result<Self, Code> {
        let paths = settings.core_paths()?;
        let addr = paths.control_addr()?;
        let token = paths.read_token()?;
        Ok(Self {
            paths,
            addr,
            authorization: token.authorization()?,
        })
    }

    /// Re-reads the native selection and credential after a held response.
    /// Config/state paths, the verified Core identity, the control address and
    /// token rotation must all be unchanged before the bytes can be released.
    fn current(&self, settings: &crate::settings::SettingsStore) -> Result<bool, Code> {
        let paths = settings.core_paths()?;
        if paths != self.paths || paths.control_addr()? != self.addr {
            return Ok(false);
        }
        let token = paths.read_token()?;
        let authorization = token.authorization()?;
        Ok(secret_eq(
            self.authorization.as_bytes(),
            authorization.as_bytes(),
        ))
    }
}

fn secret_eq(left: &[u8], right: &[u8]) -> bool {
    left.len() == right.len()
        && left
            .iter()
            .zip(right)
            .fold(0u8, |difference, (left, right)| difference | (left ^ right))
            == 0
}

impl Route {
    pub(super) fn usage_route(&self) -> Option<UsageRoute> {
        match self {
            Self::UsageCache { request } => Some(UsageRoute::Cache(request.clone())),
            Self::UsageCalendar { query } => Some(UsageRoute::Calendar(query.clone())),
            Self::UsageSummary { query } => Some(UsageRoute::Summary(query.clone())),
            Self::UsageQuery { query } => Some(UsageRoute::Query(query.clone())),
            _ => None,
        }
    }
}

impl Inner {
    pub(super) async fn usage_exchange(
        &self,
        route: UsageRoute,
        cancel: watch::Receiver<bool>,
    ) -> Result<UsageExchange, Code> {
        let timeout = usage_route_timeout(&route);
        self.usage_exchange_with_timeout(route, cancel, timeout)
            .await
    }

    async fn usage_exchange_with_timeout(
        &self,
        route: UsageRoute,
        cancel: watch::Receiver<bool>,
        timeout: Duration,
    ) -> Result<UsageExchange, Code> {
        let (path, body) = body_for_route(&route)?;
        let kind = route.kind();
        let deadline = tokio::time::Instant::now() + timeout;
        let mut cancel = cancel;
        // Manager authority observation is blocking IPC. It must never run on
        // the async runtime, and a cancellation must be able to abandon the
        // wait without accepting its target bytes.
        let target = {
            let settings = self.settings.clone();
            tokio::select! {
                biased;
                _ = wait_cancelled(&mut cancel) => return Err(Code::Timeout),
                result = tokio::time::timeout_at(
                    deadline,
                    tauri::async_runtime::spawn_blocking(move || UsageTarget::capture(&settings)),
                ) => match result {
                    Err(_) => return Err(Code::Timeout),
                    Ok(Err(_)) => return Err(Code::Io),
                    Ok(Ok(result)) => result?,
                },
            }
        };
        if deadline_expired(deadline) {
            return Err(Code::Timeout);
        }
        let addr = target.addr.clone();
        let authorization = target.authorization.clone();
        let exchange = tokio::select! {
            biased;
            _ = wait_cancelled(&mut cancel) => return Err(Code::Timeout),
            result = tokio::time::timeout_at(deadline, async {
                let mut request = self
                    .http
                    .post(format!("http://{addr}{path}"))
                    .header(reqwest::header::AUTHORIZATION, authorization)
                    .header(reqwest::header::ACCEPT, "application/json")
                    .header(reqwest::header::CONTENT_TYPE, "application/json");
                // Only the cache status opts into measured details. The value
                // is fixed here; the WebView cannot set or influence it.
                if matches!(kind, UsageKind::Cache) {
                    request = request.header("X-ModelRouter-Usage-Details", "1");
                }
                let request = request.body(body);
                let mut response = request.send().await.map_err(send_error)?;
                if response.status().is_redirection() {
                    return Ok(UsageExchange {
                        status: response.status().as_u16(),
                        body: Vec::new(),
                    });
                }
                // Only a successful summary may carry the larger 1002-bucket
                // payload; an error body or any other route stays at 256 KiB.
                let max_bytes = if matches!(kind, UsageKind::Summary) && response.status().is_success() {
                    MAX_SUMMARY_RESPONSE_BYTES
                } else {
                    MAX_RESPONSE_BYTES
                };
                if response
                    .content_length()
                    .is_some_and(|size| size > max_bytes as u64)
                {
                    return Err(Code::TooLarge);
                }
                let mut received = 0usize;
                let mut bytes = Vec::new();
                while let Some(chunk) = response.chunk().await.map_err(chunk_error)? {
                    received = received.checked_add(chunk.len()).ok_or(Code::TooLarge)?;
                    if received > max_bytes {
                        return Err(Code::TooLarge);
                    }
                    bytes.extend_from_slice(&chunk);
                }
                Ok(UsageExchange {
                    status: response.status().as_u16(),
                    body: bytes,
                })
            }) => match result {
                Err(_) => return Err(Code::Timeout),
                Ok(result) => result?,
            },
        };
        if deadline_expired(deadline) {
            return Err(Code::Timeout);
        }
        if *cancel.borrow() {
            return Err(Code::Timeout);
        }
        // The post-response identity read has the same blocking manager path.
        // Bytes are released only after it returns, still on the same deadline
        // and cancellation guard.
        let unchanged = {
            let settings = self.settings.clone();
            tokio::select! {
                biased;
                _ = wait_cancelled(&mut cancel) => return Err(Code::Timeout),
                result = tokio::time::timeout_at(
                    deadline,
                    tauri::async_runtime::spawn_blocking(move || target.current(&settings)),
                ) => match result {
                    Err(_) => return Err(Code::Timeout),
                    Ok(Err(_)) => return Err(Code::Io),
                    Ok(Ok(result)) => result?,
                },
            }
        };
        if !unchanged {
            return Err(Code::ConnectFailed);
        }
        if deadline_expired(deadline) {
            return Err(Code::Timeout);
        }
        if *cancel.borrow() {
            return Err(Code::Timeout);
        }
        Ok(exchange)
    }

    pub(super) async fn usage_transfer(
        &self,
        id: &str,
        route: UsageRoute,
        channel: &Channel<ControlEvent>,
    ) -> Result<(), Code> {
        let kind = route.kind();
        let (_cancel_tx, cancel) = watch::channel(false);
        let exchange = self.usage_exchange(route, cancel).await?;
        if exchange.is_redirection() {
            return Err(Code::RedirectRefused);
        }
        let body = if exchange.is_success() {
            validate_success_body(kind, &exchange.body)?;
            exchange.body
        } else if exchange.body.is_empty() {
            Vec::new()
        } else {
            validate_error_body(&exchange.body)?
        };
        self.emit(
            id,
            channel,
            ControlEvent::Head {
                status: exchange.status,
            },
        )?;
        if !body.is_empty() {
            self.emit(
                id,
                channel,
                ControlEvent::Chunk {
                    base64: STANDARD.encode(&body),
                },
            )?;
        }
        Ok(())
    }
}

impl ControlClient {
    #[allow(dead_code)] // Reached through usage_page from the T8 export manager.
    pub(super) async fn usage_request_bytes(
        &self,
        route: UsageRoute,
        cancel: watch::Receiver<bool>,
    ) -> Result<Vec<u8>, Code> {
        let exchange = self.0.usage_exchange(route, cancel).await?;
        if exchange.is_success() {
            Ok(exchange.body)
        } else {
            Err(http_code(exchange.status))
        }
    }

    #[allow(dead_code)] // The T8 export manager consumes this typed page path.
    pub async fn usage_page(
        &self,
        query: UsagePageQuery,
        cancel: watch::Receiver<bool>,
    ) -> Result<UsageRequestPage, Code> {
        let bytes = self
            .usage_request_bytes(UsageRoute::Query(query), cancel)
            .await?;
        decode_page(&bytes)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::{
        control::{ControlEvent, Route},
        manager::ManagerError,
        settings::{AuthorityObservation, CoreOwnership, Settings, SettingsStore},
    };
    use base64::{
        engine::general_purpose::{STANDARD, URL_SAFE_NO_PAD},
        Engine,
    };
    use serde_json::{json, Value};
    use std::{
        collections::VecDeque,
        fs,
        io::{Read, Write},
        net::{TcpListener, TcpStream},
        os::unix::fs::PermissionsExt,
        sync::{mpsc, Arc, Mutex},
        thread,
        time::{Duration, Instant},
    };
    use tokio::sync::{
        mpsc::{unbounded_channel, UnboundedReceiver},
        oneshot, watch,
    };

    fn query_json() -> Value {
        json!({
            "time": {
                "kind": "custom",
                "timezone": "America/New_York",
                "from": "2026-11-01T01:00:00-04:00",
                "to": "2026-11-01T01:00:00-05:00"
            },
            "endpoint": {"mode": "all"},
            "provider": {"mode": "all"},
            "model": {"mode": "all"},
            "bucket": "hour",
            "sort": "tokens"
        })
    }

    fn query() -> UsageQuery {
        serde_json::from_value(query_json()).unwrap()
    }

    fn page_query() -> UsagePageQuery {
        UsagePageQuery {
            query: query(),
            limit: Optional(Some(100)),
            cursor: Optional(Some("cursor-1".into())),
        }
    }

    fn coverage() -> UsageCoverage {
        UsageCoverage {
            detail_retention_hours: 72,
            terminal_cap: Nullable(None),
            history_retention_days: 400,
            live: true,
            completeness: CoverageCompleteness::Unknown,
            evidence: "no_coverage_ledger".into(),
            detail_from_ms: SafeInt(0),
            detail_to_ms: SafeInt(1),
        }
    }

    fn metric() -> UsageMetric {
        UsageMetric {
            value: Nullable(Some(Weighted(0.0))),
            known_samples: Nullable(Some(Weighted(0.0))),
            candidate_samples: Nullable(Some(Weighted(0.0))),
            unknown_samples: Nullable(Some(Weighted(0.0))),
            availability: UsageAvailability::Available,
        }
    }

    fn metrics() -> UsageMetrics {
        UsageMetrics {
            logical_requests: metric(),
            completed: metric(),
            failed: metric(),
            cancelled: metric(),
            interrupted: metric(),
            inflight: metric(),
            retry_succeeded: metric(),
            retry_unknown: metric(),
            dispatch_confirmed: metric(),
            dispatch_false: metric(),
            dispatch_unknown: metric(),
            dispatch_coverage: metric(),
            attempt_failed: metric(),
            attempt_cancelled: metric(),
            attempt_interrupted: metric(),
            input: metric(),
            output: metric(),
            cached: metric(),
            known_tokens: metric(),
            input_output_coverage: metric(),
            cache_rate: metric(),
            logical_elapsed: metric(),
            attempt_ttft: metric(),
            throughput: metric(),
            answer_throughput: Optional(None),
        }
    }

    fn empty_ranking() -> UsageRanking {
        UsageRanking {
            items: Vec::new(),
            availability: UsageAvailability::Empty,
        }
    }

    fn trend() -> UsageTrendMetrics {
        UsageTrendMetrics {
            logical_requests: Nullable(Some(Weighted(0.0))),
            dispatch_confirmed: Nullable(Some(Weighted(0.0))),
            dispatch_unknown: Nullable(Some(Weighted(0.0))),
            counts_availability: UsageAvailability::Available,
            input: metric(),
            output: metric(),
            known_tokens: metric(),
        }
    }

    fn series() -> UsageSeries {
        UsageSeries {
            bucket: UsageBucket {
                from_ms: SafeInt(1_000),
                to_ms: SafeInt(2_000),
                label: "2026-11-01T01:00:00-04:00".into(),
            },
            approx: false,
            metrics: trend(),
        }
    }

    fn summary() -> UsageSummary {
        UsageSummary {
            server_epoch: "epoch-a".into(),
            query_identity: "a".repeat(64),
            resolved_from: "2026-11-01T05:00:00Z".into(),
            resolved_to: "2026-11-01T06:00:00Z".into(),
            timezone: "America/New_York".into(),
            read_started: "2026-11-01T06:00:00Z".into(),
            read_finished: "2026-11-01T06:00:00.001Z".into(),
            resolved_query: query(),
            coverage: coverage(),
            approx: false,
            cache: UsageCacheStamp {
                timezone: "America/New_York".into(),
                stats_version: 1,
                data_version: "a".repeat(64),
            },
            metrics: metrics(),
            series: Vec::new(),
            providers: empty_ranking(),
            models: empty_ranking(),
            endpoints: empty_ranking(),
        }
    }

    fn request_usage() -> RequestUsage {
        RequestUsage {
            reasoning_tokens: None,
            prompt_tokens: Nullable(Some(SafeInt(10))),
            cached_tokens: Nullable(None),
            output_tokens: Nullable(Some(SafeInt(2))),
            state: Nullable(Some("complete".into())),
        }
    }

    fn routing_request() -> RoutingRequest {
        RoutingRequest {
            client_session: Optional(None),
            active_provider: Optional(None),
            effective_provider: Optional(None),
            effective_upstream: Optional(None),
            attempt_count: Optional(Some(SafeInt(1))),
            failover_state: Optional(None),
            model: "m".into(),
            endpoint: "endpoint".into(),
            provider: "provider".into(),
            turn: TurnKind::NewTurn,
            decision: DecisionKind::NewSession,
            selection_generation: "1".into(),
            upstream_status: Nullable(Some(SafeInt(200))),
            request_id: "a".repeat(32),
            session_hash: "b".repeat(64),
            upstream_model: "upstream-model".into(),
            started_at: "2026-11-01T05:00:00Z".into(),
            dispatch_at: Nullable(Some("2026-11-01T05:00:00.001Z".into())),
            finished_at: Nullable(Some("2026-11-01T05:00:01Z".into())),
            first_byte_at: Nullable(Some("2026-11-01T05:00:00.100Z".into())),
            first_text_at_ms: None,
            answer_generation_ms: None,
            duration_ms: Nullable(Some(SafeInt(1_000))),
            ttft_ms: Nullable(Some(SafeInt(100))),
            status: RequestStatus::Completed,
            error_code: Nullable(None),
            commit_state: CommitState::No,
            usage: request_usage(),
        }
    }

    fn unit() -> UsageUnitView {
        UsageUnitView {
            number: Nullable(Some(SafeInt(1))),
            provider: Nullable(Some("provider".into())),
            model: Nullable(Some("m".into())),
            upstream_model: Nullable(Some("upstream-model".into())),
            dispatch_started: Nullable(Some(true)),
            evidence_source: EvidenceSource::Observed,
        }
    }

    fn row() -> UsageRequestRow {
        UsageRequestRow {
            request: routing_request(),
            matching_units: vec![unit()],
            metrics: metrics(),
            logical_elapsed_ms: Nullable(Some(SafeInt(1_000))),
            logical_elapsed_availability: UsageAvailability::Available,
        }
    }

    fn page() -> UsageRequestPage {
        let summary = summary();
        UsageRequestPage {
            server_epoch: summary.server_epoch,
            query_identity: summary.query_identity,
            resolved_from: summary.resolved_from,
            resolved_to: summary.resolved_to,
            timezone: summary.timezone,
            read_started: summary.read_started,
            read_finished: summary.read_finished,
            resolved_query: summary.resolved_query,
            coverage: summary.coverage,
            items: vec![row()],
            next_cursor: Nullable(Some("cursor-1".into())),
        }
    }

    fn cache_request() -> cache::UsageCacheRequest {
        serde_json::from_value(json!({
            "filters": {
                "endpoint": {"mode": "all"},
                "provider": {"mode": "all"},
                "model": {"mode": "all"}
            },
            "timezone": "UTC",
            "action": "read"
        }))
        .unwrap()
    }

    fn cache_response_json() -> Value {
        json!({
            "server_epoch": "epoch-a",
            "cache_key": "cache-a",
            "generation": null,
            "stats_version": 1,
            "cache_timezone": "UTC",
            "current_timezone": "UTC",
            "state": "ready",
            "days": [{"date": "2026-11-16", "state": "ready", "data_version": "dv-a"}],
            "ranges": {"today": "ready", "7d": "ready", "14d": "ready", "custom": "pending"},
            "progress": {"completed_units": 2, "total_units": 5},
            "storage": {
                "budget_bytes": 1073741824,
                "used_bytes": 600,
                "recent_bytes": 100,
                "compressed_bytes": 200,
                "unknown_bytes": 300,
                "state": "within_budget"
            }
        })
    }

    fn encoded(value: &impl Serialize) -> Vec<u8> {
        serde_json::to_vec(value).unwrap()
    }

    #[test]
    fn usage_route_allowlist_and_bounds() {
        let raw = serde_json::to_string(&query()).unwrap();
        assert!(parse_query(&raw).is_ok());
        let mut relative = query_json();
        relative["time"] = json!({"kind":"today","timezone":"UTC"});
        assert!(parse_query(&relative.to_string()).is_ok());
        relative["time"] = json!({"kind":"14d","timezone":"UTC"});
        assert!(parse_query(&relative.to_string()).is_ok());
        relative["time"] = json!({"kind":"today","timezone":"UTC","from":"2026-11-01T00:00:00Z"});
        assert!(parse_query(&relative.to_string()).is_err());
        relative["time"] = json!({"kind":"14d","timezone":"UTC","to":"2026-11-01T00:00:00Z"});
        assert!(parse_query(&relative.to_string()).is_err());
        assert!(parse_query(r#"{"time":{},"time":{}}"#).is_err());
        assert!(parse_query(&"x".repeat(8193)).is_err());
        assert_eq!(parse_query(&"x".repeat(8193)).unwrap_err(), Code::TooLarge);

        let duplicate_nested = raw.replace(
            "\"timezone\":\"America/New_York\"",
            "\"timezone\":\"America/New_York\",\"timezone\":\"UTC\"",
        );
        assert!(parse_query(&duplicate_nested).is_err());
        let duplicate_root = raw.replacen(
            "\"bucket\":\"hour\"",
            "\"bucket\":\"hour\",\"bucket\":\"day\"",
            1,
        );
        assert!(parse_query(&duplicate_root).is_err());
        let unknown = raw.replacen("}", ",\"extra\":true}", 1);
        assert!(parse_query(&unknown).is_err());
        let null_status = raw.replacen("}", ",\"status\":null}", 1);
        assert!(parse_query(&null_status).is_err());

        let mut value = query_json();
        value["provider"] = json!({"mode":"key","key":"unknown"});
        assert!(parse_query(&value.to_string()).is_ok());
        value["provider"] = json!({"mode":"unknown","key":"unknown"});
        assert!(parse_query(&value.to_string()).is_err());
        value["provider"] = json!({"mode":"other","excluded":[]});
        assert!(parse_query(&value.to_string()).is_err());
        value["provider"] = json!({"mode":"other","excluded":["unknown"]});
        assert!(parse_query(&value.to_string()).is_ok());
        value["time"]["from"] = Value::Null;
        assert!(parse_query(&value.to_string()).is_err());

        // Custom ranges follow Core's half-open bucket limits: hour stays at
        // fourteen days and day reaches the 1000-day UTC fact window.
        let mut span = query_json();
        span["time"] = json!({
            "kind": "custom",
            "timezone": "UTC",
            "from": "2026-11-01T05:00:00Z",
            "to": "2026-11-16T05:00:00Z"
        });
        assert!(parse_query(&span.to_string()).is_err());
        span["bucket"] = json!("day");
        assert!(parse_query(&span.to_string()).is_ok());
        span["bucket"] = json!("hour");
        span["time"]["to"] = json!("2026-11-15T05:00:00Z");
        assert!(parse_query(&span.to_string()).is_ok());
        span["time"]["to"] = json!("2026-11-15T05:00:00.001Z");
        assert!(parse_query(&span.to_string()).is_err());
        span["bucket"] = json!("day");
        span["time"]["to"] = json!("2029-07-28T05:00:00Z");
        assert!(parse_query(&span.to_string()).is_ok());
        span["time"]["to"] = json!("2029-07-28T05:00:00.001Z");
        assert!(parse_query(&span.to_string()).is_err());
        span["time"]["to"] = json!("2026-11-01T05:00:00Z");
        assert!(parse_query(&span.to_string()).is_err());
        span["time"]["from"] = json!("not-a-timestamp");
        span["time"]["to"] = json!("2026-11-02T05:00:00Z");
        assert!(parse_query(&span.to_string()).is_err());

        let mut page_request = page_query();
        page_request.limit = Optional(Some(101));
        assert!(page_request.validate().is_err());
        page_request.limit = Optional(Some(1));
        page_request.cursor = Optional(Some("c".repeat(2049)));
        assert!(page_request.validate().is_err());
        page_request.cursor = Optional(None);
        page_request.limit = Optional(None);
        assert!(page_request.validate().is_ok());
        assert!(parse_page_query(&"x".repeat(8193)).is_err());
        let page_raw = serde_json::to_string(&page_query()).unwrap();
        let page_duplicate = page_raw.replace(
            "\"bucket\":\"hour\"",
            "\"bucket\":\"hour\",\"bucket\":\"day\"",
        );
        assert!(parse_page_query(&page_duplicate).is_err());

        assert!(Route::UsageSummary { query: query() }.validate().is_ok());
        assert!(Route::UsageQuery {
            query: page_query()
        }
        .validate()
        .is_ok());
        assert!(Route::UsageQuery {
            query: UsagePageQuery {
                query: query(),
                limit: Optional(Some(0)),
                cursor: Optional(None),
            }
        }
        .validate()
        .is_err());
        for value in [
            json!({"kind":"usage_summary","query":query_json(),"url":"http://example.invalid"}),
            json!({"kind":"usage_query"}),
            json!({"kind":"usage_query","query":query_json(),"limit":null}),
        ] {
            assert!(serde_json::from_value::<Route>(value).is_err());
        }

        // Summary and page requests keep their exact fixed paths and shapes.
        let expected = serde_json::to_string(&query()).unwrap();
        let response = encoded(&summary());
        let sent = response.clone();
        let (addr, server) = fake(move |mut stream, request| {
            assert!(request.starts_with("POST /api/v3/usage/summary HTTP/1.1"));
            assert!(request
                .to_ascii_lowercase()
                .contains("\r\ncontent-type: application/json"));
            assert!(request
                .to_ascii_lowercase()
                .contains("\r\nauthorization: bearer "));
            assert!(!request
                .to_ascii_lowercase()
                .contains("\r\nx-modelrouter-usage-details:"));
            assert_eq!(request.split_once("\r\n\r\n").unwrap().1, expected);
            write!(
                stream,
                "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                sent.len()
            )
            .unwrap();
            stream.write_all(&sent).unwrap();
        });
        let fixture = Fixture::new(&addr);
        let (_, mut rx) = fixture.open(Route::UsageSummary { query: query() });
        let events = tauri::async_runtime::block_on(collect(&mut rx));
        assert_eq!(events.first(), Some(&ControlEvent::Head { status: 200 }));
        assert_eq!(events.last(), Some(&ControlEvent::End));
        assert_eq!(bytes(&events), response);
        server.join().unwrap();

        let expected = serde_json::to_string(&page_query()).unwrap();
        let response = encoded(&page());
        let sent = response.clone();
        let (addr, server) = fake(move |mut stream, request| {
            assert!(request.starts_with("POST /api/v3/usage/requests/query HTTP/1.1"));
            assert!(!request
                .to_ascii_lowercase()
                .contains("\r\nx-modelrouter-usage-details:"));
            assert_eq!(request.split_once("\r\n\r\n").unwrap().1, expected);
            write!(
                stream,
                "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                sent.len()
            )
            .unwrap();
            stream.write_all(&sent).unwrap();
        });
        let fixture = Fixture::new(&addr);
        let (_, mut rx) = fixture.open(Route::UsageQuery {
            query: page_query(),
        });
        let events = tauri::async_runtime::block_on(collect(&mut rx));
        assert_eq!(events.last(), Some(&ControlEvent::End));
        assert_eq!(bytes(&events), response);
        server.join().unwrap();

        // A declared oversized page response is refused before the body is
        // buffered; only a successful summary may reach the 2 MiB bound.
        let (addr, server) = fake(move |mut stream, _| {
            write!(
                stream,
                "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                256 * 1024 + 1
            )
            .unwrap();
        });
        let fixture = Fixture::new(&addr);
        let (_, mut rx) = fixture.open(Route::UsageQuery {
            query: page_query(),
        });
        let events = tauri::async_runtime::block_on(collect(&mut rx));
        assert_eq!(
            events.last(),
            Some(&ControlEvent::Error {
                code: Code::TooLarge
            })
        );
        server.join().unwrap();

        // A close-delimited body is bounded while it is accumulated.
        let (addr, server) = fake(move |mut stream, _| {
            write!(stream, "HTTP/1.1 200 OK\r\nConnection: close\r\n\r\n").unwrap();
            let _ = stream.write_all(&vec![b'x'; 256 * 1024 + 1]);
        });
        let fixture = Fixture::new(&addr);
        let (_, mut rx) = fixture.open(Route::UsageQuery {
            query: page_query(),
        });
        let events = tauri::async_runtime::block_on(collect(&mut rx));
        assert_eq!(
            events.last(),
            Some(&ControlEvent::Error {
                code: Code::TooLarge
            })
        );
        server.join().unwrap();

        // A malformed success body is never forwarded to the renderer.
        let (addr, server) = fake(move |mut stream, _| {
            stream
                .write_all(b"HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\n{}")
                .unwrap();
        });
        let fixture = Fixture::new(&addr);
        let (_, mut rx) = fixture.open(Route::UsageSummary { query: query() });
        let events = tauri::async_runtime::block_on(collect(&mut rx));
        assert_eq!(
            events.last(),
            Some(&ControlEvent::Error {
                code: Code::ConfigInvalid
            })
        );
        assert!(bytes(&events).is_empty());
        server.join().unwrap();

        for status in [401u16, 403u16] {
            let body = br#"{"error":{"code":"forbidden"}}"#;
            let (addr, server) = fake(move |mut stream, _| {
                write!(
                    stream,
                    "HTTP/1.1 {status} Error\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                    body.len()
                )
                .unwrap();
                stream.write_all(body).unwrap();
            });
            let fixture = Fixture::new(&addr);
            let (_, mut rx) = fixture.open(Route::UsageSummary { query: query() });
            let events = tauri::async_runtime::block_on(collect(&mut rx));
            assert_eq!(events.first(), Some(&ControlEvent::Head { status }));
            assert_eq!(events.last(), Some(&ControlEvent::End));
            assert_eq!(bytes(&events), body);
            server.join().unwrap();

            let (addr, server) = fake(move |mut stream, _| {
                write!(
                    stream,
                    "HTTP/1.1 {status} Error\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                    body.len()
                )
                .unwrap();
                stream.write_all(body).unwrap();
            });
            let fixture = Fixture::new(&addr);
            let (_keep, cancel) = watch::channel(false);
            assert_eq!(
                tauri::async_runtime::block_on(fixture.client.usage_page(page_query(), cancel))
                    .err(),
                Some(Code::TokenInvalid)
            );
            server.join().unwrap();
        }
    }

    #[tokio::test(flavor = "multi_thread", worker_threads = 2)]
    async fn usage_cache_fixed_route_validation_and_cancel() {
        let expected = serde_json::to_string(&cache_request()).unwrap();
        let response = serde_json::to_vec(&cache_response_json()).unwrap();
        let sent = response.clone();
        let (addr, server) = fake(move |mut stream, request| {
            assert!(request.starts_with("POST /api/v3/usage/cache HTTP/1.1"));
            assert!(request
                .to_ascii_lowercase()
                .contains("\r\ncontent-type: application/json"));
            assert!(request
                .to_ascii_lowercase()
                .contains("\r\nauthorization: bearer "));
            assert!(request
                .to_ascii_lowercase()
                .contains("\r\nx-modelrouter-usage-details: 1"));
            assert_eq!(request.split_once("\r\n\r\n").unwrap().1, expected);
            write!(
                stream,
                "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                sent.len()
            )
            .unwrap();
            stream.write_all(&sent).unwrap();
        });
        let fixture = Fixture::new(&addr);
        let (_, mut rx) = fixture.open(Route::UsageCache {
            request: cache_request(),
        });
        let events = collect(&mut rx).await;
        assert_eq!(events.first(), Some(&ControlEvent::Head { status: 200 }));
        assert_eq!(events.last(), Some(&ControlEvent::End));
        assert_eq!(bytes(&events), response);
        server.join().unwrap();

        // A success envelope with an unknown or out-of-contract field is never
        // forwarded to the WebView.
        let mut invalid = cache_response_json();
        invalid["extra"] = json!(true);
        let invalid = serde_json::to_vec(&invalid).unwrap();
        let sent = invalid.clone();
        let (addr, server) = fake(move |mut stream, _| {
            write!(
                stream,
                "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                sent.len()
            )
            .unwrap();
            stream.write_all(&sent).unwrap();
        });
        let fixture = Fixture::new(&addr);
        let (_, mut rx) = fixture.open(Route::UsageCache {
            request: cache_request(),
        });
        let events = collect(&mut rx).await;
        assert_eq!(
            events,
            vec![ControlEvent::Error {
                code: Code::ConfigInvalid
            }]
        );
        assert!(bytes(&events).is_empty());
        server.join().unwrap();

        // A declared oversized cache envelope is refused before buffering.
        let (addr, server) = fake(move |mut stream, _| {
            write!(
                stream,
                "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                256 * 1024 + 1
            )
            .unwrap();
        });
        let fixture = Fixture::new(&addr);
        let (_, mut rx) = fixture.open(Route::UsageCache {
            request: cache_request(),
        });
        let events = collect(&mut rx).await;
        assert_eq!(
            events.last(),
            Some(&ControlEvent::Error {
                code: Code::TooLarge
            })
        );
        assert!(bytes(&events).is_empty());
        server.join().unwrap();

        // Cancellation drops the pending cache response without emitting it.
        let (ready_tx, ready_rx) = mpsc::channel();
        let (release_tx, release_rx) = mpsc::channel();
        let (addr, server) = fake(move |mut stream, _| {
            ready_tx.send(()).unwrap();
            let _ = release_rx.recv_timeout(Duration::from_secs(3));
            let _ = stream
                .write_all(b"HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\n{}");
        });
        let fixture = Fixture::new(&addr);
        let (id, mut rx) = fixture.open(Route::UsageCache {
            request: cache_request(),
        });
        ready_rx.recv_timeout(Duration::from_secs(3)).unwrap();
        fixture.client.cancel(&id).unwrap();
        release_tx.send(()).unwrap();
        assert!(tokio::time::timeout(Duration::from_secs(3), rx.recv())
            .await
            .unwrap()
            .is_none());
        server.join().unwrap();
    }

    #[test]
    fn usage_error_contract_accepts_go_config_error_and_projects_code() {
        // Exact bodies emitted by internal/app usageFailure -> the control
        // handler's writeConfigError path. TestUsageConfigErrorWire pins these
        // bytes against the real Go handler.
        const GO_400: &[u8] = b"{\"error\":{\"code\":\"invalid_cursor\",\"message\":\"\"}}\n";
        const GO_409: &[u8] = b"{\"error\":{\"code\":\"usage_cursor_expired\",\"message\":\"\"}}\n";
        const GO_503: &[u8] = b"{\"error\":{\"code\":\"usage_unavailable\",\"message\":\"\"}}\n";
        for (status, body, code) in [
            (400u16, GO_400, "invalid_cursor"),
            (409u16, GO_409, "usage_cursor_expired"),
            (503u16, GO_503, "usage_unavailable"),
        ] {
            for route in 0..4 {
                let events = error_exchange(status, body, route);
                assert_eq!(
                    events.first(),
                    Some(&ControlEvent::Head { status }),
                    "{code} route {route}"
                );
                assert_eq!(
                    events.last(),
                    Some(&ControlEvent::End),
                    "{code} route {route}"
                );
                assert_eq!(
                    bytes(&events),
                    format!("{{\"error\":{{\"code\":\"{code}\"}}}}").into_bytes(),
                    "{code} route {route}"
                );
            }
        }

        // ConfigError may also carry documented optional path/reason and a
        // message. They are accepted for the contract but never reach the
        // WebView; only the validated code is projected.
        let rich = br#"{"error":{"code":"invalid_request","message":"SECRET message /private/config","path":"request","reason":"SECRET reason token"}}"#;
        let events = error_exchange(400, rich, 0);
        assert_eq!(events.first(), Some(&ControlEvent::Head { status: 400 }));
        assert_eq!(events.last(), Some(&ControlEvent::End));
        assert_eq!(bytes(&events), br#"{"error":{"code":"invalid_request"}}"#);
        let forwarded = String::from_utf8(bytes(&events)).unwrap();
        assert!(!forwarded.contains("SECRET"));
        assert!(!forwarded.contains("/private/config"));
    }

    #[test]
    fn usage_error_contract_rejects_unknown_null_duplicate_and_malformed_fields() {
        for body in [
            br#"{"error":{"code":"usage_unavailable","message":"","extra":true}}"#.as_slice(),
            br#"{"error":{"code":"usage_unavailable"},"extra":true}"#.as_slice(),
            br#"{"error":{"code":"usage_unavailable","message":null}}"#.as_slice(),
            br#"{"error":{"code":"usage_unavailable","path":null}}"#.as_slice(),
            br#"{"error":{"code":"usage_unavailable","reason":null}}"#.as_slice(),
            br#"{"error":{"code":"usage_unavailable","code":"usage_unavailable"}}"#.as_slice(),
            br#"{"error":{"code":"usage_unavailable","\u0063ode":"usage_unavailable"}}"#.as_slice(),
            br#"{"error":{"code":"usage_unavailable"},"error":{"code":"usage_unavailable"}}"#
                .as_slice(),
            br#"{"error":{"code":null}}"#.as_slice(),
            br#"{"error":{"code":"usage_unavailable","message":"","message":""}}"#.as_slice(),
            br#"{"error":{"code":"usage_unavailable","message":1}}"#.as_slice(),
            br#"{"error":{"code":"usage_unavailable","message":{}}}"#.as_slice(),
            br#"{"error":{"code":"usage_unavailable","path":[]}}"#.as_slice(),
            br#"{"error":{"code":"usage_unavailable","reason":false}}"#.as_slice(),
            br#"{"error":{"code":"Usage_Unavailable"}}"#.as_slice(),
            br#"{"error":{"code":"usage-unavailable"}}"#.as_slice(),
            br#"{"error":{"message":""}}"#.as_slice(),
            br#"{"error":null}"#.as_slice(),
            br#"{}"#.as_slice(),
            br#"{"error":{"code":"usage_unavailable"}"#.as_slice(),
        ] {
            let events = error_exchange(503, body, 0);
            assert_eq!(
                events,
                vec![ControlEvent::Error {
                    code: Code::ConfigInvalid
                }],
                "body: {}",
                String::from_utf8_lossy(body)
            );
        }
    }

    fn error_exchange(status: u16, body: &'static [u8], route: usize) -> Vec<ControlEvent> {
        let (addr, server) = fake(move |mut stream, _| {
            write!(
                stream,
                "HTTP/1.1 {status} Error\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                body.len()
            )
            .unwrap();
            stream.write_all(body).unwrap();
        });
        let fixture = Fixture::new(&addr);
        let route = match route {
            0 => Route::UsageSummary { query: query() },
            1 => Route::UsageQuery {
                query: page_query(),
            },
            2 => Route::UsageCalendar {
                query: serde_json::from_value(json!({
                    "endpoint": {"mode": "all"},
                    "provider": {"mode": "all"},
                    "model": {"mode": "all"},
                    "timezone": "UTC"
                }))
                .unwrap(),
            },
            _ => Route::UsageCache {
                request: cache_request(),
            },
        };
        let (_, mut rx) = fixture.open(route);
        let events = tauri::async_runtime::block_on(collect(&mut rx));
        server.join().unwrap();
        events
    }

    // Captured from the real Go summary handler; the native decoder must accept
    // complete counters where every candidate sample is also a known sample.
    #[test]
    fn usage_decodes_real_go_summary_fixture() {
        let raw = include_str!("../../../../../tests/fixtures/usage/go-summary.json");
        let summary = decode_summary(raw.as_bytes()).expect("real Go summary rejected");
        let logical = summary.metrics.logical_requests;
        assert_eq!(logical.known_samples.0, Some(Weighted(1.0)));
        assert_eq!(logical.candidate_samples.0, Some(Weighted(1.0)));
        assert_eq!(logical.unknown_samples.0, Some(Weighted(0.0)));
        assert_eq!(logical.value.0, Some(Weighted(1.0)));
    }

    #[test]
    fn usage_decode_null_and_safe_integer() {
        let raw = encoded(&summary());
        assert!(decode_summary(&raw).is_ok());
        assert!(decode_page(&encoded(&page())).is_ok());
        let mut relative = serde_json::to_value(summary()).unwrap();
        relative["resolved_query"]["time"] = json!({"kind":"today","timezone":"UTC"});
        assert!(decode_summary(&serde_json::to_vec(&relative).unwrap()).is_ok());

        // Required nullable numbers keep a real null and a real zero distinct.
        let mut value = serde_json::to_value(summary()).unwrap();
        value["metrics"]["input"]["value"] = Value::Null;
        value["metrics"]["input"]["known_samples"] = Value::Null;
        value["metrics"]["input"]["candidate_samples"] = Value::Null;
        value["metrics"]["input"]["unknown_samples"] = Value::Null;
        value["metrics"]["input"]["availability"] = json!("numeric_unavailable");
        let decoded = decode_summary(&serde_json::to_vec(&value).unwrap()).unwrap();
        assert_eq!(decoded.metrics.input.value.0, None);
        assert_eq!(
            decoded.metrics.input.availability,
            UsageAvailability::NumericUnavailable
        );

        value["metrics"]["cached"]["value"] = Value::Null;
        value["metrics"]["cached"]["availability"] = json!("unknown");
        value["metrics"]["cached"]["known_samples"] = json!(0);
        value["metrics"]["cached"]["candidate_samples"] = json!(0);
        value["metrics"]["cached"]["unknown_samples"] = json!(0);
        let decoded = decode_summary(&serde_json::to_vec(&value).unwrap()).unwrap();
        assert_eq!(
            decoded.metrics.cached.unknown_samples.0,
            Some(Weighted(0.0))
        );

        value["metrics"]["input"]["value"] = json!(9007199254740992u64);
        assert!(decode_summary(&serde_json::to_vec(&value).unwrap()).is_err());
        value["metrics"]["input"]["value"] = json!(-0.5);
        assert!(decode_summary(&serde_json::to_vec(&value).unwrap()).is_err());
        value["metrics"]["input"]["value"] = json!(0.0);
        value["metrics"]["input"]["known_samples"] = json!(-1);
        assert!(decode_summary(&serde_json::to_vec(&value).unwrap()).is_err());
        value["metrics"]["input"]["known_samples"] = json!(9007199254740992u64);
        assert!(decode_summary(&serde_json::to_vec(&value).unwrap()).is_err());
        value["metrics"]["input"]["known_samples"] = json!(0);
        value["metrics"]["input"]["known_samples"] = json!(1);
        value["metrics"]["input"]["candidate_samples"] = json!(0);
        value["metrics"]["input"]["unknown_samples"] = json!(0);
        assert!(decode_summary(&serde_json::to_vec(&value).unwrap()).is_err());
        value["metrics"]["input"]["known_samples"] = json!(0);
        value["metrics"]["input"]["value"] = json!(1.5);
        assert!(decode_summary(&serde_json::to_vec(&value).unwrap()).is_ok());
        value["metrics"]["input"]["value"] = json!(0.0);
        value["metrics"]["input"]["known_samples"] = json!(0.5);
        value["metrics"]["input"]["candidate_samples"] = json!(0.5);
        value["metrics"]["input"]["unknown_samples"] = json!(0.0);
        assert!(decode_summary(&serde_json::to_vec(&value).unwrap()).is_ok());
        value["metrics"]["input"]["known_samples"] = json!(0);
        value["metrics"]["input"]["candidate_samples"] = json!(0);
        value["metrics"]["dispatch_coverage"]["value"] = json!(0.5);
        assert!(decode_summary(&serde_json::to_vec(&value).unwrap()).is_ok());

        let mut invalid_enum = value.clone();
        invalid_enum["metrics"]["input"]["availability"] = json!("other");
        assert!(decode_summary(&serde_json::to_vec(&invalid_enum).unwrap()).is_err());
        let mut null_object = value.clone();
        null_object["coverage"] = Value::Null;
        assert!(decode_summary(&serde_json::to_vec(&null_object).unwrap()).is_err());
        let mut unknown = value.clone();
        unknown["metrics"]["input"]["extra"] = json!(true);
        assert!(decode_summary(&serde_json::to_vec(&unknown).unwrap()).is_err());
        let mut missing = value.clone();
        missing["metrics"]["input"]
            .as_object_mut()
            .unwrap()
            .remove("value");
        assert!(decode_summary(&serde_json::to_vec(&missing).unwrap()).is_err());
        for (bucket, limit) in [("hour", 337), ("day", 1002)] {
            let mut full_series = value.clone();
            full_series["resolved_query"]["bucket"] = json!(bucket);
            full_series["series"] = serde_json::to_value(vec![series(); limit]).unwrap();
            assert!(decode_summary(&serde_json::to_vec(&full_series).unwrap()).is_ok());
            full_series["series"] = serde_json::to_value(vec![series(); limit + 1]).unwrap();
            assert!(decode_summary(&serde_json::to_vec(&full_series).unwrap()).is_err());
        }

        let mut page_value = serde_json::to_value(page()).unwrap();
        page_value.as_object_mut().unwrap().remove("next_cursor");
        assert!(decode_page(&serde_json::to_vec(&page_value).unwrap()).is_err());
        page_value["next_cursor"] = Value::Null;
        assert!(decode_page(&serde_json::to_vec(&page_value).unwrap()).is_ok());
        let mut page_value = serde_json::to_value(page()).unwrap();
        page_value["items"][0]["matching_units"] = serde_json::to_value(vec![unit(); 4]).unwrap();
        assert!(decode_page(&serde_json::to_vec(&page_value).unwrap()).is_ok());
        let mut page_value = serde_json::to_value(page()).unwrap();
        page_value["items"][0]["matching_units"] = serde_json::to_value(vec![unit(); 5]).unwrap();
        assert!(decode_page(&serde_json::to_vec(&page_value).unwrap()).is_err());
        let mut legacy = serde_json::to_value(page()).unwrap();
        legacy["items"][0]["request"]["attempt_count"] = json!(0);
        assert!(decode_page(&serde_json::to_vec(&legacy).unwrap()).is_ok());

        // Aggregates may weight a split bucket; a single request row keeps the
        // strict integer count/sample contract.
        let mut weighted_page = serde_json::to_value(page()).unwrap();
        weighted_page["items"][0]["metrics"]["input"]["value"] = json!(1.5);
        assert!(decode_page(&serde_json::to_vec(&weighted_page).unwrap()).is_err());
        let mut weighted_page = serde_json::to_value(page()).unwrap();
        weighted_page["items"][0]["metrics"]["input"]["known_samples"] = json!(0.5);
        weighted_page["items"][0]["metrics"]["input"]["candidate_samples"] = json!(0.5);
        weighted_page["items"][0]["metrics"]["input"]["unknown_samples"] = json!(0);
        assert!(decode_page(&serde_json::to_vec(&weighted_page).unwrap()).is_err());
        let mut weighted_page = serde_json::to_value(page()).unwrap();
        weighted_page["items"][0]["metrics"]["throughput"]["value"] = json!(1.5);
        assert!(decode_page(&serde_json::to_vec(&weighted_page).unwrap()).is_ok());

        // The new summary metadata is required, not defaulted.
        let mut summary_value = serde_json::to_value(summary()).unwrap();
        summary_value.as_object_mut().unwrap().remove("approx");
        assert!(decode_summary(&serde_json::to_vec(&summary_value).unwrap()).is_err());
        let mut summary_value = serde_json::to_value(summary()).unwrap();
        summary_value.as_object_mut().unwrap().remove("cache");
        assert!(decode_summary(&serde_json::to_vec(&summary_value).unwrap()).is_err());
        let mut summary_value = serde_json::to_value(summary()).unwrap();
        summary_value["cache"]["stats_version"] = json!(2);
        assert!(decode_summary(&serde_json::to_vec(&summary_value).unwrap()).is_err());
        let mut summary_value = serde_json::to_value(summary()).unwrap();
        summary_value["cache"]["data_version"] = json!("");
        assert!(decode_summary(&serde_json::to_vec(&summary_value).unwrap()).is_ok());
        let mut summary_value = serde_json::to_value(summary()).unwrap();
        summary_value["series"] = serde_json::to_value(vec![series()]).unwrap();
        summary_value["series"][0]
            .as_object_mut()
            .unwrap()
            .remove("approx");
        assert!(decode_summary(&serde_json::to_vec(&summary_value).unwrap()).is_err());

        // Coverage carries the fixed 72h detail window and null terminal cap.
        let mut summary_value = serde_json::to_value(summary()).unwrap();
        summary_value["coverage"]["terminal_cap"] = json!(50000);
        assert!(decode_summary(&serde_json::to_vec(&summary_value).unwrap()).is_err());
        let mut summary_value = serde_json::to_value(summary()).unwrap();
        summary_value["coverage"]["configured_retention_days"] = json!(14);
        assert!(decode_summary(&serde_json::to_vec(&summary_value).unwrap()).is_err());
        let mut summary_value = serde_json::to_value(summary()).unwrap();
        summary_value["coverage"]["detail_retention_hours"] = json!(14);
        assert!(decode_summary(&serde_json::to_vec(&summary_value).unwrap()).is_err());
        // Coverage accepts the legacy 400-day and the 1000-day UTC retention
        // metadata; an out-of-contract count is still refused.
        let mut summary_value = serde_json::to_value(summary()).unwrap();
        summary_value["coverage"]["history_retention_days"] = json!(1000);
        assert!(decode_summary(&serde_json::to_vec(&summary_value).unwrap()).is_ok());
        let mut summary_value = serde_json::to_value(summary()).unwrap();
        summary_value["coverage"]["history_retention_days"] = json!(401);
        assert!(decode_summary(&serde_json::to_vec(&summary_value).unwrap()).is_err());
        let mut summary_value = serde_json::to_value(summary()).unwrap();
        summary_value["coverage"]["history_retention_days"] = json!(1001);
        assert!(decode_summary(&serde_json::to_vec(&summary_value).unwrap()).is_err());
        let mut summary_value = serde_json::to_value(summary()).unwrap();
        summary_value["coverage"]["detail_from_ms"] = json!(1);
        summary_value["coverage"]["detail_to_ms"] = json!(0);
        assert!(decode_summary(&serde_json::to_vec(&summary_value).unwrap()).is_err());

        let raw = String::from_utf8(encoded(&summary())).unwrap();
        let nan = raw.replacen("\"value\":0.0", "\"value\":NaN", 1);
        assert!(decode_summary(nan.as_bytes()).is_err());
        let duplicate = raw.replacen('{', "{\"server_epoch\":\"dup\",", 1);
        assert!(decode_summary(duplicate.as_bytes()).is_err());
        let mut utf8 = encoded(&summary());
        let start = utf8.windows(4).position(|w| w == b"2026").unwrap();
        utf8[start] = 0xff;
        assert!(decode_summary(&utf8).is_err());
    }

    #[test]
    fn answer_tps_additive_contract() {
        let mut summary_value = serde_json::to_value(summary()).unwrap();
        let answer = serde_json::to_value(metric()).unwrap();
        summary_value["metrics"]["answer_throughput"] = answer.clone();
        let decoded = decode_summary(&serde_json::to_vec(&summary_value).unwrap()).unwrap();
        assert!(decoded.metrics.answer_throughput.0.is_some());
        assert_eq!(
            serde_json::to_value(&decoded).unwrap()["metrics"]["answer_throughput"],
            answer
        );
        summary_value["metrics"]["answer_throughput"] = serde_json::Value::Null;
        assert!(decode_summary(&serde_json::to_vec(&summary_value).unwrap()).is_err());

        let mut page_value = serde_json::to_value(page()).unwrap();
        page_value["items"][0]["metrics"]["answer_throughput"] = answer;
        for value in [
            serde_json::Value::Null,
            serde_json::json!(0),
            serde_json::json!(9007199254740991_u64),
        ] {
            page_value["items"][0]["request"]["usage"]["reasoning_tokens"] = value.clone();
            page_value["items"][0]["request"]["first_text_at_ms"] = value.clone();
            page_value["items"][0]["request"]["answer_generation_ms"] = value.clone();
            let decoded = decode_page(&serde_json::to_vec(&page_value).unwrap()).unwrap();
            let wire = serde_json::to_value(decoded).unwrap();
            if !value.is_null() {
                assert_eq!(
                    wire["items"][0]["request"]["usage"]["reasoning_tokens"],
                    value
                );
                assert_eq!(wire["items"][0]["request"]["first_text_at_ms"], value);
                assert_eq!(wire["items"][0]["request"]["answer_generation_ms"], value);
            }
        }
        for path in [
            "reasoning_tokens",
            "first_text_at_ms",
            "answer_generation_ms",
        ] {
            for value in [
                serde_json::json!(-1),
                serde_json::json!(0.5),
                serde_json::json!(9007199254740992_u64),
                serde_json::json!("0"),
            ] {
                let mut invalid = page_value.clone();
                let request = &mut invalid["items"][0]["request"];
                if path == "reasoning_tokens" {
                    request["usage"][path] = value;
                } else {
                    request[path] = value;
                }
                assert!(decode_page(&serde_json::to_vec(&invalid).unwrap()).is_err());
            }
        }
        assert!(decode_summary(&encoded(&summary())).is_ok());
        assert!(decode_page(&encoded(&page())).is_ok());
    }

    #[test]
    fn client_session_is_optional_and_strict() {
        // An old Core omits the field entirely; the page still decodes and
        // reserializes without inventing an empty session.
        let mut page_value = serde_json::to_value(page()).unwrap();
        assert!(page_value["items"][0]["request"]
            .get("client_session")
            .is_none());
        assert!(decode_page(&serde_json::to_vec(&page_value).unwrap()).is_ok());
        assert!(serde_json::to_value(page()).unwrap()["items"][0]["request"]
            .get("client_session")
            .is_none());

        let path_id = "ses_01JABCDEF";
        page_value["items"][0]["request"]["client_session"] =
            json!({"client": "opencode", "id": path_id});
        let decoded = decode_page(&serde_json::to_vec(&page_value).unwrap()).unwrap();
        let session = decoded.items[0]
            .request
            .client_session
            .0
            .clone()
            .expect("client_session");
        assert_eq!(session.client, ClientKind::Opencode);
        assert_eq!(session.id, path_id);
        assert_eq!(
            serde_json::to_value(&decoded).unwrap()["items"][0]["request"]["client_session"],
            json!({"client": "opencode", "id": path_id})
        );

        // Present means both fields, no extra field, no null, and a printable
        // ASCII id without the comma delimiter.
        for value in [
            json!({"client": "opencode"}),
            json!({"id": path_id}),
            json!({"client": "opencode", "id": path_id, "title": "guess"}),
            json!({"client": "claude", "id": path_id}),
            json!({"client": "opencode", "id": ""}),
            json!({"client": "opencode", "id": "has space"}),
            json!({"client": "opencode", "id": "has,comma"}),
            json!({"client": "opencode", "id": "é"}),
            json!({"client": "opencode", "id": "line\nbreak"}),
            Value::Null,
        ] {
            page_value["items"][0]["request"]["client_session"] = value;
            assert!(decode_page(&serde_json::to_vec(&page_value).unwrap()).is_err());
        }

        let boundary = "a".repeat(256);
        page_value["items"][0]["request"]["client_session"] =
            json!({"client": "opencode", "id": boundary});
        assert!(decode_page(&serde_json::to_vec(&page_value).unwrap()).is_ok());
        page_value["items"][0]["request"]["client_session"] =
            json!({"client": "opencode", "id": "a".repeat(257)});
        assert!(decode_page(&serde_json::to_vec(&page_value).unwrap()).is_err());
    }

    #[test]
    fn usage_deadlines_follow_route() {
        assert_eq!(USAGE_TIMEOUT, Duration::from_secs(5));
        assert_eq!(USAGE_SUMMARY_TIMEOUT, Duration::from_secs(10));
        assert_eq!(
            usage_route_timeout(&UsageRoute::Summary(query())),
            Duration::from_secs(10)
        );
        assert_eq!(
            usage_route_timeout(&UsageRoute::Query(page_query())),
            Duration::from_secs(5)
        );
        let calendar = serde_json::from_value(json!({
            "endpoint": {"mode": "all"},
            "provider": {"mode": "all"},
            "model": {"mode": "all"},
            "timezone": "UTC"
        }))
        .unwrap();
        assert_eq!(
            usage_route_timeout(&UsageRoute::Calendar(calendar)),
            Duration::from_secs(5)
        );
        assert_eq!(
            usage_route_timeout(&UsageRoute::Cache(cache_request())),
            Duration::from_secs(5)
        );
    }

    #[tokio::test(flavor = "multi_thread", worker_threads = 2)]
    async fn usage_summary_transport_uses_larger_success_bound_only() {
        // A successful summary may exceed the 256 KiB page bound because a
        // 1000-day day series can carry 1002 buckets. Bytes are random so the
        // transport, not the decoder, is the boundary under test.
        let body = vec![b'x'; 300 * 1024];
        let declared = body.len();
        let sent = body.clone();
        let (addr, server) = fake(move |mut stream, _| {
            write!(
                stream,
                "HTTP/1.1 200 OK\r\nContent-Length: {declared}\r\nConnection: close\r\n\r\n"
            )
            .unwrap();
            stream.write_all(&sent).unwrap();
        });
        let fixture = Fixture::new(&addr);
        let (_keep, cancel) = watch::channel(false);
        let exchange = fixture
            .client
            .0
            .usage_exchange_with_timeout(
                UsageRoute::Summary(query()),
                cancel,
                Duration::from_secs(10),
            )
            .await
            .expect("summary over the page bound must be accepted");
        assert_eq!(exchange.status, 200);
        assert_eq!(exchange.body.len(), 300 * 1024);
        server.join().unwrap();

        // The larger bound is summary-only: the same declared size on a page
        // route is refused before buffering.
        let (addr, server) = fake(move |mut stream, _| {
            write!(
                stream,
                "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                300 * 1024
            )
            .unwrap();
        });
        let fixture = Fixture::new(&addr);
        let (_keep, cancel) = watch::channel(false);
        assert_eq!(
            fixture
                .client
                .0
                .usage_exchange_with_timeout(
                    UsageRoute::Query(page_query()),
                    cancel,
                    Duration::from_secs(5),
                )
                .await
                .err(),
            Some(Code::TooLarge)
        );
        server.join().unwrap();

        // An error status keeps the original 256 KiB bound even on the summary
        // route, so a large failure body cannot be buffered. Only the headers
        // are sent: the client refuses on the declared length before reading,
        // and closing early must not panic this server thread.
        let (addr, server) = fake(move |mut stream, _| {
            write!(
                stream,
                "HTTP/1.1 503 Service Unavailable\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                300 * 1024
            )
            .unwrap();
        });
        let fixture = Fixture::new(&addr);
        let (_keep, cancel) = watch::channel(false);
        assert_eq!(
            fixture
                .client
                .0
                .usage_exchange_with_timeout(
                    UsageRoute::Summary(query()),
                    cancel,
                    Duration::from_secs(10),
                )
                .await
                .err(),
            Some(Code::TooLarge)
        );
        server.join().unwrap();

        // The 2 MiB summary bound is still finite.
        let (addr, server) = fake(move |mut stream, _| {
            write!(
                stream,
                "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                MAX_SUMMARY_RESPONSE_BYTES + 1
            )
            .unwrap();
        });
        let fixture = Fixture::new(&addr);
        let (_keep, cancel) = watch::channel(false);
        assert_eq!(
            fixture
                .client
                .0
                .usage_exchange_with_timeout(
                    UsageRoute::Summary(query()),
                    cancel,
                    Duration::from_secs(10),
                )
                .await
                .err(),
            Some(Code::TooLarge)
        );
        server.join().unwrap();
    }

    #[tokio::test(flavor = "multi_thread", worker_threads = 2)]
    async fn usage_page_cancel_and_identity() {
        assert_eq!(USAGE_TIMEOUT, Duration::from_secs(5));

        let response = encoded(&page());
        let (addr, server) = fake(move |mut stream, request| {
            assert!(request.starts_with("POST /api/v3/usage/requests/query HTTP/1.1"));
            write!(
                stream,
                "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                response.len()
            )
            .unwrap();
            stream.write_all(&response).unwrap();
        });
        let fixture = Fixture::new(&addr);
        let (_keep, cancel) = watch::channel(false);
        let page_result = fixture
            .client
            .usage_page(page_query(), cancel)
            .await
            .unwrap();
        assert_eq!(page_result.server_epoch, "epoch-a");
        assert_eq!(page_result.next_cursor.0.as_deref(), Some("cursor-1"));
        assert_eq!(page_result.items.len(), 1);
        assert_eq!(page_result.items[0].request.request_id, "a".repeat(32));
        assert_eq!(
            page_result.items[0].matching_units[0].provider.0.as_deref(),
            Some("provider")
        );
        server.join().unwrap();

        // An address change during the read invalidates the response.
        let (ready_tx, ready_rx) = mpsc::channel();
        let (release_tx, release_rx) = mpsc::channel();
        let response = encoded(&page());
        let (addr, server) = fake(move |mut stream, _| {
            ready_tx.send(()).unwrap();
            release_rx.recv_timeout(Duration::from_secs(3)).unwrap();
            let _ = write!(
                stream,
                "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                response.len()
            );
            let _ = stream.write_all(&response);
        });
        let fixture = Fixture::new(&addr);
        let client = fixture.client.clone();
        let (_keep, cancel) = watch::channel(false);
        let task = tokio::spawn(async move { client.usage_page(page_query(), cancel).await });
        ready_rx.recv_timeout(Duration::from_secs(3)).unwrap();
        fixture.config("127.0.0.1:19002");
        release_tx.send(()).unwrap();
        assert!(task.await.unwrap().is_err());
        server.join().unwrap();

        // Cancelling the watch releases the in-flight response.
        let (ready_tx, ready_rx) = mpsc::channel();
        let (release_tx, release_rx) = mpsc::channel();
        let response = encoded(&page());
        let (addr, server) = fake(move |mut stream, _| {
            ready_tx.send(()).unwrap();
            let _ = release_rx.recv_timeout(Duration::from_secs(3));
            let _ = write!(
                stream,
                "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                response.len()
            );
            let _ = stream.write_all(&response);
        });
        let fixture = Fixture::new(&addr);
        let (cancel_tx, cancel) = watch::channel(false);
        let client = fixture.client.clone();
        let task = tokio::spawn(async move {
            tokio::time::timeout(
                Duration::from_secs(3),
                client.usage_page(page_query(), cancel),
            )
            .await
            .unwrap()
        });
        ready_rx.recv_timeout(Duration::from_secs(3)).unwrap();
        cancel_tx.send(true).unwrap();
        assert_eq!(task.await.unwrap().err(), Some(Code::Timeout));
        release_tx.send(()).unwrap();
        server.join().unwrap();

        // Only the module-private helper accepts a test deadline.
        let (release_tx, release_rx) = mpsc::channel();
        let (addr, server) = fake(move |_stream, _| {
            let _ = release_rx.recv_timeout(Duration::from_secs(3));
        });
        let fixture = Fixture::new(&addr);
        let (_keep, cancel) = watch::channel(false);
        let started = Instant::now();
        assert_eq!(
            fixture
                .client
                .0
                .usage_exchange_with_timeout(
                    UsageRoute::Query(page_query()),
                    cancel,
                    Duration::from_millis(100)
                )
                .await
                .err(),
            Some(Code::Timeout)
        );
        assert!(started.elapsed() < Duration::from_secs(2));
        release_tx.send(()).unwrap();
        server.join().unwrap();
    }

    #[derive(Clone, Copy, Debug)]
    enum NativeChange {
        Config,
        State,
        Verified,
        Token,
    }

    #[tokio::test(flavor = "multi_thread", worker_threads = 2)]
    async fn usage_held_response_rejects_superseded_native_identity() {
        for change in [
            NativeChange::Config,
            NativeChange::State,
            NativeChange::Verified,
            NativeChange::Token,
        ] {
            for channel in [false, true] {
                let (ready_tx, ready_rx) = mpsc::channel();
                let (release_tx, release_rx) = mpsc::channel();
                let response = encoded(&page());
                let (addr, server) = fake(move |mut stream, _| {
                    ready_tx.send(()).unwrap();
                    release_rx.recv_timeout(Duration::from_secs(3)).unwrap();
                    let _ = write!(
                        stream,
                        "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                        response.len()
                    );
                    let _ = stream.write_all(&response);
                });
                let fixture = Fixture::new(&addr);
                if channel {
                    let (_, mut rx) = fixture.open(Route::UsageQuery {
                        query: page_query(),
                    });
                    ready_rx.recv_timeout(Duration::from_secs(3)).unwrap();
                    fixture.change(change);
                    release_tx.send(()).unwrap();
                    let events = collect(&mut rx).await;
                    assert_eq!(
                        events,
                        vec![ControlEvent::Error {
                            code: Code::ConnectFailed
                        }],
                        "{change:?} channel"
                    );
                } else {
                    let client = fixture.client.clone();
                    let (_keep, cancel) = watch::channel(false);
                    let task =
                        tokio::spawn(async move { client.usage_page(page_query(), cancel).await });
                    ready_rx.recv_timeout(Duration::from_secs(3)).unwrap();
                    fixture.change(change);
                    release_tx.send(()).unwrap();
                    assert_eq!(
                        task.await.unwrap().err(),
                        Some(Code::ConnectFailed),
                        "{change:?} typed"
                    );
                }
                server.join().unwrap();
            }
        }
    }

    #[tokio::test]
    async fn usage_channel_cancel_drops_response() {
        let (ready_tx, ready_rx) = mpsc::channel();
        let (release_tx, release_rx) = mpsc::channel();
        let (addr, server) = fake(move |mut stream, _| {
            ready_tx.send(()).unwrap();
            let _ = release_rx.recv_timeout(Duration::from_secs(3));
            let _ = stream
                .write_all(b"HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\n{}");
        });
        let fixture = Fixture::new(&addr);
        let (id, mut rx) = fixture.open(Route::UsageSummary { query: query() });
        ready_rx.recv_timeout(Duration::from_secs(3)).unwrap();
        fixture.client.cancel(&id).unwrap();
        release_tx.send(()).unwrap();
        assert!(tokio::time::timeout(Duration::from_secs(3), rx.recv())
            .await
            .unwrap()
            .is_none());
        server.join().unwrap();
    }

    /// A manager observation that can be held on a real blocked thread. The
    /// production path may wait up to three seconds for manager IPC; these tests
    /// prove that wait is off the async runtime and remains cancellable.
    #[derive(Default)]
    struct SlowObservation {
        gates: Mutex<VecDeque<Option<mpsc::Receiver<()>>>>,
        entered: Mutex<Option<oneshot::Sender<()>>>,
        entered_std: Mutex<Option<mpsc::Sender<()>>>,
    }

    impl SlowObservation {
        fn arm(&self) -> (oneshot::Receiver<()>, mpsc::Receiver<()>, mpsc::Sender<()>) {
            self.arm_after(0)
        }

        /// Lets the first observation through, then holds the second. Used to
        /// pause the post-response identity read without pausing capture.
        fn arm_after_one(&self) -> (oneshot::Receiver<()>, mpsc::Receiver<()>, mpsc::Sender<()>) {
            self.arm_after(1)
        }

        fn arm_after(
            &self,
            skips: usize,
        ) -> (oneshot::Receiver<()>, mpsc::Receiver<()>, mpsc::Sender<()>) {
            let mut gates = self.gates.lock().unwrap();
            gates.extend((0..skips).map(|_| None));
            let (release_tx, release_rx) = mpsc::channel();
            gates.push_back(Some(release_rx));
            drop(gates);
            let (entered_tx, entered_rx) = oneshot::channel();
            *self.entered.lock().unwrap() = Some(entered_tx);
            let (seen_tx, seen_rx) = mpsc::channel();
            *self.entered_std.lock().unwrap() = Some(seen_tx);
            (entered_rx, seen_rx, release_tx)
        }
    }

    impl CoreOwnership for SlowObservation {
        fn with_running(
            &self,
            update: &mut dyn FnMut(bool) -> Result<(), ManagerError>,
        ) -> Result<(), ManagerError> {
            update(false)
        }

        fn observe(&self) -> Result<Option<AuthorityObservation>, ManagerError> {
            let gate = self.gates.lock().unwrap().pop_front().flatten();
            if let Some(gate) = gate {
                if let Some(entered) = self.entered.lock().unwrap().take() {
                    let _ = entered.send(());
                }
                if let Some(entered) = self.entered_std.lock().unwrap().take() {
                    let _ = entered.send(());
                }
                gate.recv_timeout(Duration::from_secs(5)).unwrap();
            }
            Ok(None)
        }
    }

    #[test]
    fn slow_manager_observation_does_not_block_usage_runtime_or_cancel() {
        let owner = Arc::new(SlowObservation::default());
        let fixture = Fixture::with_owner("127.0.0.1:9", owner.clone());
        let (entered, seen, release) = owner.arm();
        let releaser = thread::spawn(move || {
            seen.recv_timeout(Duration::from_secs(3)).unwrap();
            thread::sleep(Duration::from_millis(800));
            release.send(()).unwrap();
        });
        let runtime = tokio::runtime::Builder::new_multi_thread()
            .worker_threads(1)
            .enable_all()
            .build()
            .unwrap();
        runtime.block_on(async {
            let (cancel_tx, cancel) = watch::channel(false);
            let client = fixture.client.clone();
            let task = tokio::spawn(async move { client.usage_page(page_query(), cancel).await });
            entered.await.unwrap();
            let started = Instant::now();
            tokio::time::sleep(Duration::from_millis(50)).await;
            assert!(
                started.elapsed() < Duration::from_millis(300),
                "manager observation blocked the async runtime for {:?}",
                started.elapsed()
            );
            cancel_tx.send(true).unwrap();
            let started = Instant::now();
            assert_eq!(task.await.unwrap().err(), Some(Code::Timeout));
            assert!(
                started.elapsed() < Duration::from_millis(300),
                "cancellation waited for the blocking manager observation: {:?}",
                started.elapsed()
            );
        });
        releaser.join().unwrap();
    }

    #[test]
    fn slow_manager_observation_does_not_block_channel_cancellation() {
        let owner = Arc::new(SlowObservation::default());
        let fixture = Fixture::with_owner("127.0.0.1:9", owner.clone());
        let (entered, seen, release) = owner.arm();
        let releaser = thread::spawn(move || {
            seen.recv_timeout(Duration::from_secs(3)).unwrap();
            thread::sleep(Duration::from_millis(800));
            release.send(()).unwrap();
        });
        let (id, mut rx) = fixture.open(Route::UsageSummary { query: query() });
        tauri::async_runtime::block_on(entered).unwrap();
        let started = Instant::now();
        fixture.client.cancel(&id).unwrap();
        assert!(tauri::async_runtime::block_on(rx.recv()).is_none());
        assert!(
            started.elapsed() < Duration::from_millis(300),
            "channel cancellation waited for the blocking manager observation: {:?}",
            started.elapsed()
        );
        releaser.join().unwrap();
    }

    #[test]
    fn slow_post_target_observation_is_offloaded_and_cancels_before_release() {
        let owner = Arc::new(SlowObservation::default());
        let response = encoded(&page());
        let (addr, server) = fake(move |mut stream, _| {
            write!(
                stream,
                "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                response.len()
            )
            .unwrap();
            stream.write_all(&response).unwrap();
        });
        let fixture = Fixture::with_owner(&addr, owner.clone());
        let (entered, seen, release) = owner.arm_after_one();
        let releaser = thread::spawn(move || {
            seen.recv_timeout(Duration::from_secs(3)).unwrap();
            thread::sleep(Duration::from_millis(800));
            release.send(()).unwrap();
        });
        let runtime = tokio::runtime::Builder::new_multi_thread()
            .worker_threads(1)
            .enable_all()
            .build()
            .unwrap();
        runtime.block_on(async {
            let (cancel_tx, cancel) = watch::channel(false);
            let client = fixture.client.clone();
            let task = tokio::spawn(async move { client.usage_page(page_query(), cancel).await });
            entered.await.unwrap();
            let started = Instant::now();
            tokio::time::sleep(Duration::from_millis(50)).await;
            assert!(
                started.elapsed() < Duration::from_millis(300),
                "post-response manager observation blocked the async runtime for {:?}",
                started.elapsed()
            );
            cancel_tx.send(true).unwrap();
            let started = Instant::now();
            assert_eq!(task.await.unwrap().err(), Some(Code::Timeout));
            assert!(
                started.elapsed() < Duration::from_millis(300),
                "cancellation accepted the response while its identity was unresolved: {:?}",
                started.elapsed()
            );
        });
        releaser.join().unwrap();
        server.join().unwrap();
    }

    struct Fixture {
        home: tempfile::TempDir,
        store: Arc<SettingsStore>,
        client: ControlClient,
    }

    impl Fixture {
        fn new(addr: &str) -> Self {
            let home = tempfile::tempdir().unwrap();
            let store = Arc::new(SettingsStore::new(
                home.path().into(),
                home.path().join("gui"),
                Arc::new(crate::core::CoreManager::new(home.path().join("logs"))),
            ));
            Self::with_store(home, store, addr)
        }

        fn with_owner(addr: &str, owner: Arc<dyn CoreOwnership>) -> Self {
            let home = tempfile::tempdir().unwrap();
            let store = Arc::new(SettingsStore::new(
                home.path().into(),
                home.path().join("gui"),
                owner,
            ));
            Self::with_store(home, store, addr)
        }

        fn with_store(home: tempfile::TempDir, store: Arc<SettingsStore>, addr: &str) -> Self {
            let settings = Settings {
                auto_start_core: false,
                router_source: crate::settings::RouterSource::Custom,
                router_path: String::new(),
                config_path: Some(home.path().join("config").to_str().unwrap().into()),
                state_dir: Some(home.path().join("state").to_str().unwrap().into()),
            };
            fs::create_dir(home.path().join("state")).unwrap();
            store.set(settings).unwrap();
            let fixture = Self {
                client: ControlClient::new(store.clone()).unwrap(),
                store,
                home,
            };
            fixture.config(addr);
            fixture.token();
            fixture
        }
        fn config(&self, addr: &str) {
            fs::write(
                self.home.path().join("config"),
                format!("schema_version=4\n[server]\ncontrol_addr='{addr}'"),
            )
            .unwrap();
        }
        fn token(&self) {
            self.token_byte(7);
        }
        fn token_byte(&self, byte: u8) {
            let path = self.home.path().join("state/control-token");
            fs::write(&path, URL_SAFE_NO_PAD.encode([byte; 32])).unwrap();
            fs::set_permissions(path, fs::Permissions::from_mode(0o600)).unwrap();
        }
        fn change(&self, change: NativeChange) {
            match change {
                NativeChange::Config => {
                    let addr = self.store.core_paths().unwrap().control_addr().unwrap();
                    let path = self.home.path().join("config-other");
                    fs::write(
                        &path,
                        format!("schema_version=4\n[server]\ncontrol_addr='{addr}'"),
                    )
                    .unwrap();
                    let mut settings = self.store.get().unwrap();
                    settings.config_path = Some(path.to_str().unwrap().into());
                    self.store.set(settings).unwrap();
                }
                NativeChange::State => {
                    let token = fs::read(self.home.path().join("state/control-token")).unwrap();
                    let state = self.home.path().join("state-other");
                    fs::create_dir(&state).unwrap();
                    let path = state.join("control-token");
                    fs::write(&path, token).unwrap();
                    fs::set_permissions(path, fs::Permissions::from_mode(0o600)).unwrap();
                    let mut settings = self.store.get().unwrap();
                    settings.state_dir = Some(state.to_str().unwrap().into());
                    self.store.set(settings).unwrap();
                }
                NativeChange::Verified => {
                    let paths = self.store.core_paths().unwrap();
                    let snapshot = json!({
                        "core": {"pid": 987, "started_at": 654},
                        "settings": {
                            "config_path": paths.config.to_str().unwrap(),
                            "control_addr": paths.control_addr().unwrap(),
                            "data_addr": "127.0.0.1:19001",
                        },
                    });
                    self.store.observe_snapshot(&paths, &snapshot).unwrap();
                }
                NativeChange::Token => self.token_byte(8),
            }
        }
        fn open(&self, route: Route) -> (String, UnboundedReceiver<ControlEvent>) {
            let (tx, rx) = unbounded_channel();
            let channel = tauri::ipc::Channel::new(move |body| {
                let event = body.deserialize().unwrap();
                tx.send(event)
                    .map_err(|_| tauri::Error::Io(std::io::Error::other("closed test channel")))
            });
            (self.client.open(route, channel).unwrap(), rx)
        }
    }

    fn fake(
        handler: impl FnOnce(TcpStream, String) + Send + 'static,
    ) -> (String, thread::JoinHandle<()>) {
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let addr = listener.local_addr().unwrap().to_string();
        let host = addr.clone();
        listener.set_nonblocking(true).unwrap();
        let handle = thread::spawn(move || {
            let deadline = Instant::now() + Duration::from_secs(3);
            let mut stream = loop {
                match listener.accept() {
                    Ok((stream, _)) => break stream,
                    Err(e)
                        if e.kind() == std::io::ErrorKind::WouldBlock
                            && Instant::now() < deadline =>
                    {
                        thread::sleep(Duration::from_millis(5))
                    }
                    Err(e) => panic!("fake did not receive request: {e}"),
                }
            };
            stream.set_nonblocking(false).unwrap();
            stream
                .set_read_timeout(Some(Duration::from_secs(3)))
                .unwrap();
            handler(
                stream.try_clone().unwrap(),
                read_request(&mut stream, &host),
            );
        });
        (addr, handle)
    }

    fn read_request(stream: &mut TcpStream, host: &str) -> String {
        let mut raw = Vec::new();
        loop {
            let mut buf = [0; 4096];
            let n = stream.read(&mut buf).unwrap();
            assert!(n > 0);
            raw.extend_from_slice(&buf[..n]);
            assert!(raw.len() < 264 * 1024);
            if let Some(index) = raw.windows(4).position(|x| x == b"\r\n\r\n") {
                let header = String::from_utf8_lossy(&raw[..index]).to_ascii_lowercase();
                assert!(header.contains(&format!("\r\nhost: {host}")));
                assert!(!header.contains("\r\norigin:"));
                assert!(!header.contains("\r\nreferer:"));
                let length = header
                    .lines()
                    .find_map(|line| line.strip_prefix("content-length: "))
                    .map(|n| n.parse::<usize>().unwrap())
                    .unwrap_or(0);
                if raw.len() >= index + 4 + length {
                    break;
                }
            }
        }
        String::from_utf8(raw).unwrap()
    }

    async fn collect(rx: &mut UnboundedReceiver<ControlEvent>) -> Vec<ControlEvent> {
        tokio::time::timeout(Duration::from_secs(10), async {
            let mut events = Vec::new();
            while let Some(event) = rx.recv().await {
                let terminal = matches!(event, ControlEvent::End | ControlEvent::Error { .. });
                events.push(event);
                if terminal {
                    break;
                }
            }
            events
        })
        .await
        .unwrap()
    }

    fn bytes(events: &[ControlEvent]) -> Vec<u8> {
        events
            .iter()
            .filter_map(|event| {
                if let ControlEvent::Chunk { base64 } = event {
                    Some(STANDARD.decode(base64).unwrap())
                } else {
                    None
                }
            })
            .flatten()
            .collect()
    }
}
