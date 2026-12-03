use crate::{error::Code, settings::SettingsStore};
use base64::{engine::general_purpose::STANDARD, Engine};
use serde::{Deserialize, Serialize};
use std::{
    collections::HashMap,
    hash::{DefaultHasher, Hash, Hasher},
    sync::{Arc, Mutex},
    time::{Duration, Instant},
};
use tauri::ipc::Channel;
use tokio::sync::oneshot;

/// One native-only lifecycle read. Its absolute HTTP sub-budget covers both
/// headers and the complete body; progress never resets that budget.
pub(crate) async fn lifecycle_get(
    target: &crate::services::ContractTarget,
    deadline: Instant,
) -> Result<crate::services::CoreLifecycle, Code> {
    crate::services::before_deadline(deadline)?;
    let end = deadline.min(Instant::now() + Duration::from_secs(1));
    let read = async {
        crate::services::before_deadline(end)?;
        let http = crate::services::http()?;
        crate::services::before_deadline(end)?;
        let authorization = target.token.authorization()?;
        crate::services::before_deadline(end)?;
        let mut response = http
            .get(format!("http://{}/api/v3/core/lifecycle", target.address()))
            .header(reqwest::header::AUTHORIZATION, authorization)
            .header(reqwest::header::ACCEPT, "application/json")
            .timeout(end.saturating_duration_since(Instant::now()))
            .send()
            .await
            .map_err(|error| {
                if error.is_timeout() {
                    Code::Timeout
                } else {
                    Code::ConnectFailed
                }
            })?;
        crate::services::before_deadline(end)?;
        if response.status() != reqwest::StatusCode::OK {
            return Err(Code::ConnectFailed);
        }
        if response
            .content_length()
            .is_some_and(|length| length > 64 * 1024)
        {
            return Err(Code::TooLarge);
        }
        let mut raw = Vec::new();
        loop {
            crate::services::before_deadline(end)?;
            let chunk = response.chunk().await.map_err(|error| {
                if error.is_timeout() {
                    Code::Timeout
                } else {
                    Code::Io
                }
            })?;
            crate::services::before_deadline(end)?;
            let Some(chunk) = chunk else {
                break;
            };
            if raw.len() + chunk.len() > 64 * 1024 {
                return Err(Code::TooLarge);
            }
            raw.extend_from_slice(&chunk);
        }
        crate::services::before_deadline(end)?;
        let lifecycle = crate::services::decode_lifecycle(&raw)?;
        crate::services::before_deadline(end)?;
        Ok(lifecycle)
    };
    tokio::time::timeout_at(tokio::time::Instant::from_std(end), read)
        .await
        .map_err(|_| Code::Timeout)?
}

pub(crate) mod concurrency;
pub(crate) mod usage;

#[derive(Deserialize)]
#[serde(tag = "kind", rename_all = "snake_case", deny_unknown_fields)]
pub enum Route {
    Snapshot {},
    ProcessStatus {},
    ClientActivity {},
    FailoverCapabilities {},
    RoutingExtensions {},
    RuntimeImageRefusals {},
    ProviderHealth {
        provider: String,
    },
    Events {},
    Select {
        endpoint: String,
        account: String,
        #[serde(default)]
        config_revision: Option<String>,
    },
    StrictScopes {},
    StrictSelect {
        scope: String,
        selection_revision: u64,
        endpoint: String,
        provider: String,
        model: String,
    },
    StrictRevoke {
        scope: String,
    },
    Unpin {
        endpoint: String,
    },
    RoutingPreview {
        body: String,
    },
    ProviderRecency {},
    Model {
        endpoint: String,
        model: String,
    },
    Quota {
        provider: String,
        refresh: bool,
    },
    QuotaValue {
        #[serde(default, deserialize_with = "non_null")]
        provider: Option<String>,
        #[serde(default, deserialize_with = "non_null")]
        window: Option<String>,
        #[serde(default, deserialize_with = "non_null")]
        from: Option<String>,
        #[serde(default, deserialize_with = "non_null")]
        to: Option<String>,
    },
    QuotaExpiring {
        within_hours: u16,
    },
    UsageValue {},
    UsageConcurrency {
        #[serde(default, deserialize_with = "non_null")]
        provider: Option<String>,
        #[serde(default, deserialize_with = "non_null")]
        day_start: Option<String>,
    },
    QuotaAuthGet {
        provider: String,
    },
    QuotaAuthStart {
        provider: String,
        config_revision: String,
    },
    QuotaAuthPoll {
        provider: String,
        attempt_id: String,
    },
    QuotaAuthConfirm {
        provider: String,
        attempt_id: String,
        config_revision: String,
    },
    QuotaAuthCancel {
        provider: String,
        attempt_id: String,
    },
    QuotaAuthRemove {
        provider: String,
        binding_revision: String,
    },
    ConfigGet {},
    ConfigPut {
        body: String,
    },
    ProviderModelsList {
        provider: String,
        limit: u16,
        cursor: Option<String>,
        // Optional models.dev provider key: 1-64 ASCII lowercase slug
        // `[a-z0-9][a-z0-9._-]*`. It is an identifier, never a URL or a
        // second request destination.
        catalog_provider: Option<String>,
    },
    ProviderModelsRefresh {
        provider: String,
    },
    CatalogRefresh {},
    ModelsPreview {
        body: String,
    },
    // Batch model-limit lookup from Core's local models.dev snapshot. The body
    // is opaque JSON validated by Core; no credential or upstream is involved.
    ModelsDescribe {
        body: String,
    },
    HistoryQuery {
        body: String,
    },
    HistoryDetail {
        request_id: String,
    },
    PrivacyGet {},
    PrivacyPut {
        body: String,
    },
    PrivacyPreview {
        body: String,
    },
    PrivacyModel {
        operation: ModelOperation,
        #[serde(default, deserialize_with = "non_null")]
        model_id: Option<PrivacyModelId>,
        #[serde(default, deserialize_with = "non_null")]
        base_revision: Option<String>,
    },
    MaskingSummary {
        days: u8,
    },
    MaskingRecords {
        query: MaskingQuery,
    },
    MaskingRecord {
        id: String,
    },
    MaskingPayload {
        id: String,
    },
    MaskingReveal {
        id: String,
        body: String,
    },
    MaskingClear {},
    UsageCache {
        request: usage::cache::UsageCacheRequest,
    },
    UsageCalendar {
        query: usage::calendar::UsageCalendarQuery,
    },
    UsageSummary {
        query: usage::UsageQuery,
    },
    UsageQuery {
        query: usage::UsagePageQuery,
    },
}

#[derive(Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum ModelOperation {
    Download,
    Cancel,
    Remove,
}

/// Fixed local privacy model identities. The route can only name one of these
/// values; it never supplies a path, URL, or arbitrary artifact selector.
/// Deserialization accepts only the exact JSON string, so an externally tagged
/// map such as `{"astrlink-guard":null}` cannot be rewritten into a valid ID.
#[derive(Debug, Serialize, PartialEq, Eq)]
pub enum PrivacyModelId {
    #[serde(rename = "astrlink-guard")]
    AstrlinkGuard,
    #[serde(rename = "privacy-filter-q8")]
    PrivacyFilterQ8,
}

impl<'de> Deserialize<'de> for PrivacyModelId {
    fn deserialize<D: serde::Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        match String::deserialize(deserializer)?.as_str() {
            "astrlink-guard" => Ok(Self::AstrlinkGuard),
            "privacy-filter-q8" => Ok(Self::PrivacyFilterQ8),
            _ => Err(serde::de::Error::custom("unknown privacy model id")),
        }
    }
}

fn non_null<'de, D: serde::Deserializer<'de>, T: Deserialize<'de>>(
    d: D,
) -> Result<Option<T>, D::Error> {
    T::deserialize(d).map(Some)
}

#[derive(Default, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct MaskingQuery {
    #[serde(default, deserialize_with = "non_null")]
    cursor: Option<String>,
    #[serde(default, deserialize_with = "non_null")]
    limit: Option<u16>,
    #[serde(default, deserialize_with = "non_null")]
    days: Option<u8>,
    #[serde(default, deserialize_with = "non_null")]
    provider: Option<String>,
    #[serde(default, deserialize_with = "non_null")]
    model: Option<String>,
    #[serde(default, deserialize_with = "non_null")]
    link: Option<String>,
    #[serde(default, deserialize_with = "non_null")]
    kind: Option<String>,
    #[serde(default, deserialize_with = "non_null")]
    by: Option<String>,
    #[serde(default, deserialize_with = "non_null")]
    action: Option<String>,
}

fn privacy_id(value: &str, max: usize) -> bool {
    !value.is_empty()
        && value.len() <= max
        && value != "."
        && !value.contains("..")
        && value
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b"_.-".contains(&b))
}

impl MaskingQuery {
    fn pairs(&self) -> Vec<(&str, String)> {
        let mut pairs = vec![("limit", self.limit.unwrap_or(50).to_string())];
        if let Some(days) = self.days {
            pairs.push(("days", days.to_string()));
        }
        for (key, value) in [
            ("cursor", &self.cursor),
            ("provider", &self.provider),
            ("model", &self.model),
            ("link", &self.link),
            ("kind", &self.kind),
            ("by", &self.by),
            ("action", &self.action),
        ] {
            if let Some(value) = value {
                pairs.push((key, value.clone()));
            }
        }
        pairs
    }
    fn validate(&self) -> Result<(), Code> {
        if !(1..=200).contains(&self.limit.unwrap_or(50))
            || self.days.is_some_and(|d| !(1..=30).contains(&d))
        {
            return Err(Code::SettingsInvalid);
        }
        for (key, value) in self.pairs() {
            if !privacy_id(&value, if key == "cursor" { 256 } else { 128 }) {
                return Err(Code::SettingsInvalid);
            }
            if key == "by" && !["rule", "yours", "word", "model", "known"].contains(&value.as_str())
                || key == "action" && !["mask", "warn", "block"].contains(&value.as_str())
            {
                return Err(Code::SettingsInvalid);
            }
        }
        Ok(())
    }
}

/// quota_auth_revision is the reviewed 64-character lowercase hex selector.
fn quota_auth_revision(value: &str) -> bool {
    value.len() == 64
        && value
            .bytes()
            .all(|b| b.is_ascii_digit() || (b'a'..=b'f').contains(&b))
}

/// quota_auth_id is the reviewed 32-character lowercase hex selector.
fn strict_scope_id(value: &str) -> bool {
    value.len() == 32
        && value
            .bytes()
            .all(|b| b.is_ascii_digit() || (b'a'..=b'f').contains(&b))
}

fn quota_auth_id(value: &str) -> bool {
    value.len() == 32
        && value
            .bytes()
            .all(|b| b.is_ascii_digit() || (b'a'..=b'f').contains(&b))
}

impl Route {
    // Separate from the established snapshot/config budgets.
    fn privacy_policy(&self) -> Option<(usize, u64)> {
        match self {
            Self::PrivacyPreview { .. } => Some((1024 * 1024, 125)),
            Self::MaskingPayload { .. } | Self::MaskingReveal { .. } => Some((8 * 1024 * 1024, 30)),
            Self::PrivacyGet {} | Self::PrivacyPut { .. } => Some((264192, 30)),
            Self::PrivacyModel { .. }
            | Self::MaskingSummary { .. }
            | Self::MaskingRecords { .. }
            | Self::MaskingRecord { .. }
            | Self::MaskingClear {} => Some((256 * 1024, 30)),
            _ => None,
        }
    }
    fn validate(&self) -> Result<(), Code> {
        match self {
            Self::Select {
                endpoint,
                account,
                config_revision,
            } => {
                if !slug(endpoint) || !slug(account) {
                    return Err(Code::SettingsInvalid);
                }
                if config_revision
                    .as_ref()
                    .is_some_and(|revision| !quota_auth_revision(revision))
                {
                    return Err(Code::SettingsInvalid);
                }
            }
            Self::StrictSelect {
                scope,
                endpoint,
                provider,
                model,
                ..
            } if !strict_scope_id(scope)
                || !slug(endpoint)
                || !slug(provider)
                || !slug(model)
                || model != endpoint =>
            {
                return Err(Code::SettingsInvalid)
            }
            Self::StrictRevoke { scope } if !strict_scope_id(scope) => {
                return Err(Code::SettingsInvalid)
            }
            Self::Unpin { endpoint } if !slug(endpoint) => return Err(Code::SettingsInvalid),
            Self::Model { endpoint, model } if !slug(endpoint) || !slug(model) => {
                return Err(Code::SettingsInvalid)
            }
            Self::Quota { provider, .. } if !slug(provider) => return Err(Code::SettingsInvalid),
            Self::QuotaValue {
                provider,
                window,
                from,
                to,
            } => {
                quota_value_query(
                    provider.as_deref(),
                    window.as_deref(),
                    from.as_deref(),
                    to.as_deref(),
                )?;
            }
            Self::QuotaExpiring { within_hours } if !(1..=336).contains(within_hours) => {
                return Err(Code::SettingsInvalid)
            }
            Self::UsageConcurrency {
                provider,
                day_start,
            } => {
                usage_concurrency_query(provider.as_deref(), day_start.as_deref())?;
            }
            Self::QuotaAuthGet { provider } if !slug(provider) => {
                return Err(Code::SettingsInvalid)
            }
            Self::QuotaAuthStart {
                provider,
                config_revision,
            } if !slug(provider) || !quota_auth_revision(config_revision) => {
                return Err(Code::SettingsInvalid)
            }
            Self::QuotaAuthPoll {
                provider,
                attempt_id,
            }
            | Self::QuotaAuthCancel {
                provider,
                attempt_id,
            } if !slug(provider) || !quota_auth_id(attempt_id) => {
                return Err(Code::SettingsInvalid)
            }
            Self::QuotaAuthRemove {
                provider,
                binding_revision,
            } if !slug(provider) || !quota_auth_id(binding_revision) => {
                return Err(Code::SettingsInvalid)
            }
            Self::QuotaAuthConfirm {
                provider,
                attempt_id,
                config_revision,
            } if !slug(provider)
                || !quota_auth_id(attempt_id)
                || !quota_auth_revision(config_revision) =>
            {
                return Err(Code::SettingsInvalid)
            }
            Self::ProviderHealth { provider } | Self::ProviderModelsRefresh { provider }
                if !slug(provider) =>
            {
                return Err(Code::SettingsInvalid)
            }
            Self::ProviderModelsList {
                provider,
                limit,
                cursor,
                catalog_provider,
            } => {
                if !slug(provider) || !(1..=100).contains(limit) {
                    return Err(Code::SettingsInvalid);
                }
                if catalog_provider.as_ref().is_some_and(|p| !slug(p)) {
                    return Err(Code::SettingsInvalid);
                }
                // Core bounds the raw GET query to 2048 bytes. The existing
                // +24 covers `limit=100&cursor=`; also reserve the optional
                // `&catalog_provider=` selector overhead.
                if let Some(c) = cursor {
                    let catalog = catalog_provider
                        .as_ref()
                        .map_or(0, |p| p.len() + "&catalog_provider=".len());
                    if c.len() + 24 + catalog > 2048
                        || !c
                            .bytes()
                            .all(|b| b.is_ascii_alphanumeric() || b"-_.".contains(&b))
                    {
                        return Err(Code::SettingsInvalid);
                    }
                }
            }
            Self::HistoryQuery { body } if body.len() > 8 * 1024 => return Err(Code::TooLarge),
            Self::HistoryDetail { request_id }
                if request_id.len() != 32
                    || !request_id
                        .bytes()
                        .all(|b| b.is_ascii_digit() || (b'a'..=b'f').contains(&b)) =>
            {
                return Err(Code::SettingsInvalid)
            }
            Self::ConfigPut { body } if body.len() > 256 * 1024 => return Err(Code::TooLarge),
            Self::PrivacyPut { body } if body.len() > 256 * 1024 => return Err(Code::TooLarge),
            Self::PrivacyPreview { body } => {
                if body.len() > 384 * 1024 {
                    return Err(Code::TooLarge);
                }
                #[derive(Deserialize)]
                #[serde(deny_unknown_fields)]
                struct Preview {
                    base_revision: String,
                    text: String,
                    #[serde(default, deserialize_with = "non_null")]
                    settings: Option<serde_json::Value>,
                }
                let preview: Preview =
                    serde_json::from_str(body).map_err(|_| Code::SettingsInvalid)?;
                if preview.text.len() > 16 * 1024 {
                    return Err(Code::TooLarge);
                }
                if preview.base_revision.is_empty()
                    || preview.settings.as_ref().is_some_and(|s| !s.is_object())
                {
                    return Err(Code::SettingsInvalid);
                }
            }
            Self::PrivacyModel { base_revision, .. } => {
                if base_revision
                    .as_ref()
                    .is_some_and(|revision| revision.is_empty() || revision.len() > 256)
                {
                    return Err(Code::SettingsInvalid);
                }
            }
            Self::MaskingSummary { days } if !(1..=30).contains(days) => {
                return Err(Code::SettingsInvalid)
            }
            Self::MaskingRecords { query } => query.validate()?,
            Self::MaskingRecord { id } | Self::MaskingPayload { id } if !privacy_id(id, 128) => {
                return Err(Code::SettingsInvalid)
            }
            Self::MaskingReveal { id, body } => {
                if !privacy_id(id, 128) {
                    return Err(Code::SettingsInvalid);
                }
                if body.len() > 256 * 1024 {
                    return Err(Code::TooLarge);
                }
                #[derive(Deserialize)]
                #[serde(deny_unknown_fields)]
                struct Reveal {
                    hit_id: String,
                }
                let reveal: Reveal =
                    serde_json::from_str(body).map_err(|_| Code::SettingsInvalid)?;
                if !privacy_id(&reveal.hit_id, 128) {
                    return Err(Code::SettingsInvalid);
                }
            }
            Self::RoutingPreview { body } if body.len() > 256 * 1024 => return Err(Code::TooLarge),
            Self::ModelsPreview { body } if body.len() > 16 * 1024 => return Err(Code::TooLarge),
            // 200 ids x 4096 printable ASCII bytes under maximal legal JSON
            // escaping plus the small envelope; Core enforces the same 8 MiB
            // ceiling.
            Self::ModelsDescribe { body } if body.len() > 8 * 1024 * 1024 => {
                return Err(Code::TooLarge)
            }
            Self::UsageCache { request } => {
                usage::cache::body(request)?;
            }
            Self::UsageCalendar { query } => {
                usage::calendar::body(query)?;
            }
            Self::UsageSummary { query } => {
                usage::summary_body(query)?;
            }
            Self::UsageQuery { query } => {
                usage::page_body(query)?;
            }
            _ => {}
        }
        Ok(())
    }
}

pub(crate) fn slug(value: &str) -> bool {
    let first = |b: u8| b.is_ascii_lowercase() || b.is_ascii_digit();
    (1..=64).contains(&value.len())
        && first(value.as_bytes()[0])
        && value.bytes().all(|b| first(b) || b"._-".contains(&b))
}

fn two_digits(bytes: &[u8]) -> Option<u32> {
    if bytes.len() != 2 || !bytes.iter().all(u8::is_ascii_digit) {
        return None;
    }
    Some(u32::from(bytes[0] - b'0') * 10 + u32::from(bytes[1] - b'0'))
}

/// RFC3339 is checked at this boundary so a timestamp can never add, rename or
/// duplicate a query parameter. The offset form is kept; its `+` is encoded
/// when the path is built.
fn rfc3339(value: &str) -> bool {
    let bytes = value.as_bytes();
    if !(20..=36).contains(&bytes.len())
        || bytes[4] != b'-'
        || bytes[7] != b'-'
        || bytes[10] != b'T'
        || bytes[13] != b':'
        || bytes[16] != b':'
    {
        return false;
    }
    let Some(year_bytes) = bytes.get(0..4) else {
        return false;
    };
    if !year_bytes.iter().all(|b| b.is_ascii_digit()) {
        return false;
    }
    let year = year_bytes
        .iter()
        .fold(0u32, |n, b| n * 10 + u32::from(*b - b'0'));
    let (Some(month), Some(day), Some(hour), Some(minute), Some(second)) = (
        two_digits(&bytes[5..7]),
        two_digits(&bytes[8..10]),
        two_digits(&bytes[11..13]),
        two_digits(&bytes[14..16]),
        two_digits(&bytes[17..19]),
    ) else {
        return false;
    };
    if !(1..=12).contains(&month) || hour > 23 || minute > 59 || second > 59 {
        return false;
    }
    let leap = year % 4 == 0 && (year % 100 != 0 || year % 400 == 0);
    let mut months = [31, 28, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31];
    if leap {
        months[1] = 29;
    }
    if day == 0 || day > months[month as usize - 1] {
        return false;
    }
    let mut i = 19;
    if bytes[i] == b'.' {
        i += 1;
        let start = i;
        while i < bytes.len() && bytes[i].is_ascii_digit() {
            i += 1;
        }
        if i == start || i - start > 9 {
            return false;
        }
    }
    match &bytes[i..] {
        b"Z" => true,
        [sign, h1, h2, b':', m1, m2] if *sign == b'+' || *sign == b'-' => {
            let (Some(hour), Some(minute)) = (two_digits(&[*h1, *h2]), two_digits(&[*m1, *m2]))
            else {
                return false;
            };
            hour <= 23 && minute <= 59
        }
        _ => false,
    }
}

/// The value read is either the provider/window choice index or one exact
/// window selection. `provider` and `window` are a pair, and `from`/`to` are
/// only accepted with them.
fn quota_value_query(
    provider: Option<&str>,
    window: Option<&str>,
    from: Option<&str>,
    to: Option<&str>,
) -> Result<Option<String>, Code> {
    match (provider, window) {
        (None, None) if from.is_none() && to.is_none() => Ok(None),
        (Some(provider), Some(window)) if slug(provider) && slug(window) => {
            let mut query = format!("?provider={provider}&window={window}");
            for (name, value) in [("from", from), ("to", to)] {
                let Some(value) = value else { continue };
                if !rfc3339(value) {
                    return Err(Code::SettingsInvalid);
                }
                query.push('&');
                query.push_str(name);
                query.push('=');
                query.push_str(&value.replace('+', "%2B"));
            }
            Ok(Some(query))
        }
        _ => Err(Code::SettingsInvalid),
    }
}

fn quota_value_path(
    provider: Option<&str>,
    window: Option<&str>,
    from: Option<&str>,
    to: Option<&str>,
) -> Result<String, Code> {
    Ok(format!(
        "/api/v3/quota/value{}",
        quota_value_query(provider, window, from, to)?.unwrap_or_default()
    ))
}

/// strict_utc_millis accepts only YYYY-MM-DDTHH:mm:ss.SSSZ. The concurrency
/// route intentionally does not inherit the quota-value relaxed RFC3339 form:
/// its day boundary is produced by the GUI's local-midnight conversion and must
/// round-trip exactly.
fn strict_utc_millis(value: &str) -> bool {
    let bytes = value.as_bytes();
    if bytes.len() != 24
        || bytes[4] != b'-'
        || bytes[7] != b'-'
        || bytes[10] != b'T'
        || bytes[13] != b':'
        || bytes[16] != b':'
        || bytes[19] != b'.'
        || bytes[23] != b'Z'
    {
        return false;
    }
    for index in [0, 1, 2, 3, 5, 6, 8, 9, 11, 12, 14, 15, 17, 18, 20, 21, 22] {
        if !bytes[index].is_ascii_digit() {
            return false;
        }
    }
    let year = i32::from(bytes[0] - b'0') * 1000
        + i32::from(bytes[1] - b'0') * 100
        + i32::from(bytes[2] - b'0') * 10
        + i32::from(bytes[3] - b'0');
    let month = i32::from(bytes[5] - b'0') * 10 + i32::from(bytes[6] - b'0');
    let day = i32::from(bytes[8] - b'0') * 10 + i32::from(bytes[9] - b'0');
    let leap = year % 4 == 0 && (year % 100 != 0 || year % 400 == 0);
    let days = match month {
        2 if leap => 29,
        2 => 28,
        4 | 6 | 9 | 11 => 30,
        1 | 3 | 5 | 7 | 8 | 10 | 12 => 31,
        _ => return false,
    };
    if day == 0 || day > days {
        return false;
    }
    let hour = i32::from(bytes[11] - b'0') * 10 + i32::from(bytes[12] - b'0');
    let minute = i32::from(bytes[14] - b'0') * 10 + i32::from(bytes[15] - b'0');
    let second = i32::from(bytes[17] - b'0') * 10 + i32::from(bytes[18] - b'0');
    hour <= 23 && minute <= 59 && second <= 59
}

fn usage_concurrency_query(
    provider: Option<&str>,
    day_start: Option<&str>,
) -> Result<Option<String>, Code> {
    match (provider, day_start) {
        (None, None) => Ok(None),
        (Some(provider), Some(day_start)) if slug(provider) && strict_utc_millis(day_start) => {
            Ok(Some(format!("?provider={provider}&day_start={day_start}")))
        }
        _ => Err(Code::SettingsInvalid),
    }
}

fn usage_concurrency_path(provider: Option<&str>, day_start: Option<&str>) -> Result<String, Code> {
    Ok(format!(
        "/api/v3/usage/concurrency{}",
        usage_concurrency_query(provider, day_start)?.unwrap_or_default()
    ))
}

/// quota_auth_body serializes one exact operation body and enforces the
/// reviewed 4 KiB login-control bound before it can reach the wire. The fields
/// come from the enum, so the WebView can never supply an arbitrary body.
fn quota_auth_body<T: Serialize>(body: &T) -> Result<Vec<u8>, Code> {
    let body = serde_json::to_vec(body).map_err(|_| Code::Io)?;
    if body.len() > 4 * 1024 {
        return Err(Code::TooLarge);
    }
    Ok(body)
}

#[derive(Clone, Debug, Serialize, Deserialize, PartialEq, Eq)]
#[serde(tag = "kind", rename_all = "snake_case")]
pub enum ControlEvent {
    Head { status: u16 },
    Chunk { base64: String },
    End,
    Error { code: Code },
}

#[derive(Default)]
struct Requests {
    next: u64,
    active: HashMap<String, oneshot::Sender<()>>,
}

#[cfg(debug_assertions)]
type TrialTask = (
    tauri::async_runtime::JoinHandle<()>,
    &'static str,
    Arc<std::sync::atomic::AtomicU8>,
);

struct Inner {
    settings: Arc<SettingsStore>,
    http: reqwest::Client,
    requests: Mutex<Requests>,
    identity_observer: Mutex<Option<IdentityObserver>>,
    snapshot_authority: Mutex<Option<SnapshotAuthority>>,
    #[cfg(test)]
    snapshot_pause: Mutex<Option<Arc<SnapshotPause>>>,
    #[cfg(debug_assertions)]
    trial_tasks: Mutex<Vec<TrialTask>>,
    #[cfg(debug_assertions)]
    trial_closed: std::sync::atomic::AtomicBool,
}

pub(crate) type IdentityObserver = Arc<dyn Fn(Option<&str>) + Send + Sync>;

/// Native-only export authority. It binds the verified snapshot epoch to the
/// exact verified Core target revision, so an old snapshot response can never
/// be combined with paths from a later target.
#[derive(Clone)]
pub(crate) struct SnapshotAuthority {
    revision: u64,
    target: String,
    server_epoch: String,
}

impl SnapshotAuthority {
    pub(crate) fn core_identity(&self) -> String {
        let mut hash = DefaultHasher::new();
        self.target.hash(&mut hash);
        self.server_epoch.hash(&mut hash);
        format!("{:016x}", hash.finish())
    }
}

fn target_fingerprint(paths: &crate::paths::CorePaths) -> Result<String, Code> {
    let address = paths.control_addr().map_err(|_| Code::ExportUnavailable)?;
    let mut hash = DefaultHasher::new();
    paths.config.hash(&mut hash);
    paths.state.hash(&mut hash);
    address.hash(&mut hash);
    match &paths.verified {
        Some(verified) => {
            true.hash(&mut hash);
            verified.identity.pid.hash(&mut hash);
            verified.identity.started_at.hash(&mut hash);
            verified.control_addr.hash(&mut hash);
            verified.data_addr.hash(&mut hash);
        }
        None => false.hash(&mut hash),
    }
    Ok(format!("{:016x}", hash.finish()))
}

/// Test seam only. It pauses a verified snapshot observation between the
/// native target verification/adoption and the authority commit, so a test can
/// drive a target transition through that exact window on a real thread.
#[cfg(test)]
#[derive(Default)]
pub(crate) struct SnapshotPause {
    entered: Mutex<bool>,
    entered_changed: std::sync::Condvar,
    released: Mutex<bool>,
    release_changed: std::sync::Condvar,
}

#[cfg(test)]
impl SnapshotPause {
    fn enter(&self) {
        *self.entered.lock().unwrap() = true;
        self.entered_changed.notify_all();
        let mut released = self.released.lock().unwrap();
        while !*released {
            released = self.release_changed.wait(released).unwrap();
        }
    }

    pub(crate) fn wait_entered(&self) {
        let started = std::time::Instant::now();
        let mut entered = self.entered.lock().unwrap();
        while !*entered {
            let remaining = Duration::from_secs(5).saturating_sub(started.elapsed());
            assert!(
                !remaining.is_zero(),
                "snapshot observation did not reach the authority commit boundary"
            );
            let (guard, _) = self
                .entered_changed
                .wait_timeout(entered, remaining)
                .unwrap();
            entered = guard;
        }
    }

    pub(crate) fn release(&self) {
        *self.released.lock().unwrap() = true;
        self.release_changed.notify_all();
    }
}

#[derive(Clone)]
pub struct ControlClient(Arc<Inner>);
impl ControlClient {
    // Only the cfg(test) control client asserts reachability.
    #[cfg(test)]
    pub async fn reachable(&self) -> Result<bool, Code> {
        let capture = self.0.settings.clone();
        let paths = tauri::async_runtime::spawn_blocking(move || capture.core_paths())
            .await
            .map_err(|_| Code::Io)??;
        let addr = paths.control_addr()?;
        let token = paths.read_token()?;
        let result = self
            .0
            .http
            .get(format!("http://{addr}/api/v3/snapshot"))
            .header(reqwest::header::AUTHORIZATION, token.authorization()?)
            .header(reqwest::header::ACCEPT, "application/json")
            .timeout(Duration::from_secs(3))
            .send()
            .await;
        match result {
            Ok(_) => Ok(true), // Any HTTP response means occupied; do not decode/read the snapshot.
            Err(e) if e.is_connect() && !e.is_timeout() => Ok(false),
            Err(e) if e.is_timeout() => Err(Code::Timeout),
            Err(_) => Err(Code::ConnectFailed),
        }
    }
    /// Registers one existing native observation hook; it is not a poller or a
    /// second transport. The snapshot route already observes Core epoch when it
    /// verifies a snapshot, and export invalidation uses that same observation.
    /// `None` means the native settings/Core target transitioned and any prior
    /// epoch authority is no longer trusted.
    pub fn set_identity_observer(&self, observer: IdentityObserver) {
        if let Ok(mut slot) = self.0.identity_observer.lock() {
            *slot = Some(observer);
        }
    }
    pub(crate) fn identity_transition_observer(&self) -> Arc<dyn Fn() + Send + Sync> {
        // Weak avoids a SettingsStore -> observer -> ControlClient ->
        // SettingsStore cycle; the app-owned control client remains alive.
        let inner = Arc::downgrade(&self.0);
        Arc::new(move || {
            if let Some(inner) = inner.upgrade() {
                inner.clear_snapshot_authority();
            }
        })
    }
    /// Consumes the one coherent authority record after checking that its epoch
    /// matches and its target revision is still current.
    pub(crate) fn authority_for_epoch(&self, epoch: &str) -> Result<SnapshotAuthority, Code> {
        self.0.authority_for_epoch(epoch)
    }
    #[cfg(test)]
    pub(crate) fn record_verified_snapshot(
        &self,
        paths: &crate::paths::CorePaths,
        snapshot: &serde_json::Value,
    ) -> Result<(), Code> {
        self.0.record_verified_snapshot(paths, snapshot)
    }
    #[cfg(test)]
    pub(crate) fn set_snapshot_pause(&self, pause: Option<Arc<SnapshotPause>>) {
        if let Ok(mut slot) = self.0.snapshot_pause.lock() {
            *slot = pause;
        }
    }
    pub fn new(settings: Arc<SettingsStore>) -> Result<Self, Code> {
        let http = reqwest::Client::builder()
            .no_proxy()
            .redirect(reqwest::redirect::Policy::none())
            .retry(reqwest::retry::never())
            .referer(false)
            // A canceled pre-head HTTP/1 request must not return a live socket to the pool.
            .pool_max_idle_per_host(0)
            .connect_timeout(Duration::from_secs(3))
            .build()
            .map_err(|_| Code::Io)?;
        Ok(Self(Arc::new(Inner {
            settings,
            http,
            requests: Mutex::new(Requests::default()),
            identity_observer: Mutex::new(None),
            snapshot_authority: Mutex::new(None),
            #[cfg(test)]
            snapshot_pause: Mutex::new(None),
            #[cfg(debug_assertions)]
            trial_tasks: Mutex::new(Vec::new()),
            #[cfg(debug_assertions)]
            trial_closed: std::sync::atomic::AtomicBool::new(false),
        })))
    }
    pub fn open(&self, route: Route, channel: Channel<ControlEvent>) -> Result<String, Code> {
        route.validate()?;
        #[cfg(debug_assertions)]
        let mut trial_tasks = if self.0.settings.privacy_trial() {
            Some(self.0.trial_tasks.lock().map_err(|_| Code::Io)?)
        } else {
            None
        };
        #[cfg(debug_assertions)]
        if trial_tasks.is_some()
            && self
                .0
                .trial_closed
                .load(std::sync::atomic::Ordering::Acquire)
        {
            return Err(Code::SettingsInvalid);
        }
        #[cfg(debug_assertions)]
        if trial_tasks.as_ref().is_some_and(|tasks| tasks.len() >= 64) {
            return Err(Code::TooLarge);
        }
        #[cfg(debug_assertions)]
        if self.0.settings.privacy_trial()
            && !matches!(
                &route,
                Route::Snapshot {}
                    | Route::Events {}
                    | Route::ConfigGet {}
                    | Route::PrivacyGet {}
                    | Route::PrivacyPut { .. }
                    | Route::PrivacyPreview { .. }
                    | Route::PrivacyModel {
                        operation: ModelOperation::Cancel | ModelOperation::Remove,
                        ..
                    }
                    | Route::MaskingSummary { .. }
                    | Route::MaskingRecords { .. }
                    | Route::MaskingRecord { .. }
                    | Route::MaskingPayload { .. }
                    | Route::MaskingReveal { .. }
                    | Route::MaskingClear {}
            )
        {
            return Err(Code::SettingsInvalid);
        }
        #[cfg(debug_assertions)]
        let trial_kind = match &route {
            Route::PrivacyGet {} => "get",
            Route::PrivacyPut { .. } => "save",
            Route::PrivacyPreview { .. } => "preview",
            Route::PrivacyModel {
                operation: ModelOperation::Cancel,
                ..
            } => "model_cancel",
            Route::PrivacyModel {
                operation: ModelOperation::Remove,
                ..
            } => "model_remove",
            Route::MaskingSummary { .. } => "summary",
            Route::MaskingRecords { .. } => "records",
            Route::MaskingClear {} => "clear",
            Route::Events {} => "events",
            _ => "other",
        };
        #[cfg(debug_assertions)]
        let outcome = trial_tasks
            .as_ref()
            .map(|_| Arc::new(std::sync::atomic::AtomicU8::new(0)));
        #[cfg(debug_assertions)]
        let task_outcome = outcome.clone();
        let (tx, rx) = oneshot::channel();
        let id = {
            let mut requests = self.0.requests.lock().map_err(|_| Code::Io)?;
            requests.next = requests.next.checked_add(1).ok_or(Code::Io)?;
            let id = requests.next.to_string();
            requests.active.insert(id.clone(), tx);
            id
        };
        let inner = self.0.clone();
        let task_id = id.clone();
        let task = tauri::async_runtime::spawn(async move {
            // The biased cancel branch drops the response/request future, including its socket.
            tokio::select! {
                biased;
                _ = rx => {
                    #[cfg(debug_assertions)]
                    if let Some(outcome)=&task_outcome{outcome.store(3,std::sync::atomic::Ordering::Release);}
                }
                result = inner.transfer(&task_id, route, &channel) => {
                    #[cfg(debug_assertions)]
                    if let Some(outcome)=&task_outcome {
                        // Cancellation can remove admission after select polled
                        // rx but before transfer's serialized emit. That future
                        // then settles with Io rather than selecting rx. Only
                        // an actual cancellation removal gets this classification;
                        // the observation still requires joining this whole task.
                        let cancelled=result.is_err() && inner.requests.lock().is_ok_and(|r|!r.active.contains_key(&task_id));
                        outcome.store(if result.is_ok(){1}else if cancelled{3}else{2},std::sync::atomic::Ordering::Release);
                    }
                    let event = match result { Ok(()) => ControlEvent::End, Err(code) => ControlEvent::Error { code } };
                    let _ = inner.emit(&task_id, &channel, event);
                }
            }
            if let Ok(mut requests) = inner.requests.lock() {
                requests.active.remove(&task_id);
            }
        });
        #[cfg(debug_assertions)]
        if let (Some(tasks), Some(outcome)) = (&mut trial_tasks, outcome) {
            tasks.push((task, trial_kind, outcome));
        }
        #[cfg(not(debug_assertions))]
        drop(task);
        Ok(id)
    }
    pub fn cancel(&self, id: &str) -> Result<(), Code> {
        if let Some(cancel) = self
            .0
            .requests
            .lock()
            .map_err(|_| Code::Io)?
            .active
            .remove(id)
        {
            let _ = cancel.send(());
        }
        Ok(())
    }

    pub fn page_load(&self, event: tauri::webview::PageLoadEvent) -> Result<(), Code> {
        // Started is the document boundary; Finished may arrive after new requests start.
        if matches!(event, tauri::webview::PageLoadEvent::Started) {
            return self.cancel_all();
        }
        Ok(())
    }

    pub fn cancel_all(&self) -> Result<(), Code> {
        // Drain synchronously under the registration lock, never in a deferred cleanup task.
        let mut requests = self.0.requests.lock().map_err(|_| Code::Io)?;
        for (_, cancel) in requests.active.drain() {
            let _ = cancel.send(());
        }
        Ok(())
    }
    #[cfg(debug_assertions)]
    pub async fn trial_join(&self) -> Result<std::collections::BTreeMap<String, u32>, Code> {
        if !self.0.settings.privacy_trial() {
            return Err(Code::SettingsInvalid);
        }
        let tasks = {
            let mut tasks = self.0.trial_tasks.lock().map_err(|_| Code::Io)?;
            self.0
                .trial_closed
                .store(true, std::sync::atomic::Ordering::Release);
            std::mem::take(&mut *tasks)
        };
        let cancel_failed = self.cancel_all().is_err();
        let mut counts = std::collections::BTreeMap::new();
        let deadline = tokio::time::Instant::now() + Duration::from_secs(5);
        let mut failed = cancel_failed;
        for (mut task, kind, outcome) in tasks {
            if failed {
                task.abort();
            }
            match tokio::time::timeout_at(deadline, &mut task).await {
                Ok(Ok(())) => {}
                Ok(Err(_)) => failed = true,
                Err(_) => {
                    task.abort();
                    let _ = task.await;
                    failed = true;
                }
            }
            let value = outcome.load(std::sync::atomic::Ordering::Acquire);
            if value != 1 && value != 3 {
                failed = true;
                continue;
            }
            *counts
                .entry(format!(
                    "{kind}_{}",
                    if value == 3 {
                        "cancelled_joined"
                    } else {
                        "completed_joined"
                    }
                ))
                .or_insert(0) += 1;
        }
        if failed {
            Err(Code::Io)
        } else {
            Ok(counts)
        }
    }
}

impl Inner {
    fn record_verified_snapshot(
        &self,
        paths: &crate::paths::CorePaths,
        snapshot: &serde_json::Value,
    ) -> Result<(), Code> {
        let observed = self.settings.observe_snapshot(paths, snapshot)?;
        #[cfg(test)]
        self.pause_snapshot_commit();
        let Some(epoch) = snapshot["server_epoch"].as_str() else {
            return Ok(());
        };
        let target = target_fingerprint(&observed.paths)?;
        let committed = {
            // Clearing authority takes this same mutex after the settings
            // revision has advanced. A commit that read the old revision either
            // observes the new revision here or is removed by the waiting clear.
            let mut authority = self.snapshot_authority.lock().map_err(|_| Code::Io)?;
            let current = self.settings.target_snapshot()?;
            let current_matches = current.revision == observed.revision
                && target_fingerprint(&current.paths)? == target;
            if current_matches {
                *authority = Some(SnapshotAuthority {
                    revision: current.revision,
                    target,
                    server_epoch: epoch.to_owned(),
                });
            }
            current_matches
        };
        if committed {
            self.notify_identity_observer(Some(epoch));
        }
        Ok(())
    }

    #[cfg(test)]
    fn pause_snapshot_commit(&self) {
        let pause = self
            .snapshot_pause
            .lock()
            .ok()
            .and_then(|pause| pause.clone());
        if let Some(pause) = pause {
            pause.enter();
        }
    }

    fn authority_for_epoch(&self, epoch: &str) -> Result<SnapshotAuthority, Code> {
        let authority = self.snapshot_authority.lock().map_err(|_| Code::Io)?;
        let record = authority.as_ref().ok_or(Code::ExportUnavailable)?.clone();
        if record.server_epoch != epoch {
            return Err(Code::ExportUnavailable);
        }
        let current = self.settings.target_snapshot()?;
        if current.revision != record.revision
            || target_fingerprint(&current.paths)? != record.target
        {
            return Err(Code::ExportUnavailable);
        }
        Ok(record)
    }

    fn clear_snapshot_authority(&self) {
        if let Ok(mut authority) = self.snapshot_authority.lock() {
            *authority = None;
        }
        self.notify_identity_observer(None);
    }

    fn notify_identity_observer(&self, epoch: Option<&str>) {
        let observer = self
            .identity_observer
            .lock()
            .ok()
            .and_then(|slot| slot.clone());
        if let Some(observer) = observer {
            observer(epoch);
        }
    }

    fn emit(
        &self,
        id: &str,
        channel: &Channel<ControlEvent>,
        event: ControlEvent,
    ) -> Result<(), Code> {
        // Serialize emission with cancellation: nothing new is sent after cancel returns.
        let requests = self.requests.lock().map_err(|_| Code::Io)?;
        if !requests.active.contains_key(id) {
            return Err(Code::Io);
        }
        channel.send(event).map_err(|_| Code::Io)
    }

    async fn transfer(
        self: &Arc<Self>,
        id: &str,
        route: Route,
        channel: &Channel<ControlEvent>,
    ) -> Result<(), Code> {
        if let Some(route) = route.usage_route() {
            return self.usage_transfer(id, route, channel).await;
        }
        if matches!(route, Route::Snapshot {}) {
            crate::services::discover(self.settings.clone()).await?;
        }
        let snapshot_route = matches!(route, Route::Snapshot {});
        // The concurrency envelope is decoded before any success byte is
        // forwarded. Non-success bodies keep the ordinary streaming path.
        let concurrency_route = matches!(route, Route::UsageConcurrency { .. });
        let privacy_document = matches!(route, Route::PrivacyGet {} | Route::PrivacyPut { .. });
        // The one fixed native opt-in covers additive privacy detail fields:
        // model failure counters on the document and reuse facts on masking
        // records. An older Core ignores it; an older GUI never sends it.
        let privacy_records = matches!(
            route,
            Route::MaskingRecords { .. } | Route::MaskingRecord { .. }
        );
        let privacy_details = privacy_document || privacy_records;
        // The newer versioned opt-in asks for engine settings/capability in a
        // document and the actual engine identity on masking records. It is
        // distinct from the baseline details header, which every older native
        // client already sends; an older Core ignores this one.
        let privacy_wire = privacy_document || privacy_records;
        // The core-count negotiation applies to the full privacy document and
        // the bare cancel/remove model-status actions. It deliberately excludes
        // preview, download receipts and masking responses, which carry no
        // cores/efficiency_cores pair. An older Core ignores the header and
        // keeps the legacy status shape.
        let privacy_cores = privacy_document
            || matches!(
                route,
                Route::PrivacyModel {
                    operation: ModelOperation::Cancel | ModelOperation::Remove,
                    ..
                }
            );
        // The one fixed native opt-in for the additive estimated_used capacity
        // field applies to both complete REST and SSE snapshot reads. An older
        // Core ignores it; an older GUI never sends it and keeps the legacy
        // rate shape.
        let capacity_estimate = matches!(route, Route::Snapshot {} | Route::Events {});
        let privacy_policy = route.privacy_policy();
        let catalog_refresh = matches!(
            route,
            Route::ProviderModelsRefresh { .. }
                | Route::CatalogRefresh {}
                | Route::ModelsDescribe { .. }
        );
        let capture = self.settings.clone();
        let paths = tauri::async_runtime::spawn_blocking(move || capture.core_paths())
            .await
            .map_err(|_| Code::Io)??;
        let addr = paths.control_addr()?;
        let token = paths.read_token()?;
        let (path, accept, limit) = match &route {
            Route::Snapshot {} => (
                "/api/v3/snapshot".to_owned(),
                "application/json",
                Some(512 * 1024usize),
            ),
            Route::ProcessStatus {} => (
                "/api/v3/status/processes".to_owned(),
                "application/json",
                Some(4 * 1024usize),
            ),
            Route::ClientActivity {} => (
                "/api/v3/clients/activity".to_owned(),
                "application/json",
                Some(16 * 1024usize),
            ),
            Route::FailoverCapabilities {} => (
                "/api/v3/failover/capabilities".to_owned(),
                "application/json",
                Some(4 * 1024usize),
            ),
            Route::RoutingExtensions {} => (
                "/api/v3/routing/extensions".to_owned(),
                "application/json",
                Some(4 * 1024usize),
            ),
            Route::RuntimeImageRefusals {} => (
                "/api/v3/runtime/image-refusals".to_owned(),
                "application/json",
                Some(64 * 1024usize),
            ),
            Route::ProviderHealth { provider } => (
                format!("/api/v3/providers/{provider}/health"),
                "application/json",
                Some(32 * 1024usize),
            ),
            Route::Events {} => ("/api/v3/events".to_owned(), "text/event-stream", None),
            Route::Select { endpoint, .. } => (
                format!("/api/v3/endpoints/{endpoint}/selection"),
                "application/json",
                Some(64 * 1024usize),
            ),
            Route::Unpin { endpoint } => (
                format!("/api/v3/endpoints/{endpoint}/selection"),
                "application/json",
                Some(64 * 1024usize),
            ),
            Route::StrictScopes {} => (
                "/api/v3/opencode/scopes".to_owned(),
                "application/json",
                Some(256 * 1024usize),
            ),
            Route::StrictSelect { scope, .. } => (
                format!("/api/v3/opencode/scopes/{scope}/selection"),
                "application/json",
                Some(128 * 1024usize),
            ),
            Route::StrictRevoke { scope } => (
                format!("/api/v3/opencode/scopes/{scope}"),
                "application/json",
                Some(8 * 1024usize),
            ),
            Route::RoutingPreview { .. } => (
                "/api/v3/routing/preview".to_owned(),
                "application/json",
                Some(64 * 1024usize),
            ),
            Route::ProviderRecency {} => (
                "/api/v3/usage/provider-recency".to_owned(),
                "application/json",
                Some(256 * 1024usize),
            ),
            Route::Model { endpoint, .. } => (
                format!("/api/v3/endpoints/{endpoint}/model"),
                "application/json",
                Some(64 * 1024usize),
            ),
            Route::Quota { provider, refresh } => (
                format!(
                    "/api/v3/providers/{provider}/quota{}",
                    if *refresh { "/refresh" } else { "" }
                ),
                "application/json",
                Some(64 * 1024usize),
            ),
            Route::QuotaValue {
                provider,
                window,
                from,
                to,
            } => (
                quota_value_path(
                    provider.as_deref(),
                    window.as_deref(),
                    from.as_deref(),
                    to.as_deref(),
                )?,
                "application/json",
                // Current series plus cycle breakdowns; well above the fixed
                // per-provider quota report while still bounded.
                Some(512 * 1024usize),
            ),
            Route::QuotaExpiring { within_hours } => (
                format!("/api/v3/quota/expiring?within_hours={within_hours}"),
                "application/json",
                // The Core's whole-envelope bound; an oversized answer is
                // refused instead of silently shortening the reminder list.
                Some(64 * 1024usize),
            ),
            Route::UsageValue {} => (
                "/api/v3/usage/value".to_owned(),
                "application/json",
                // One row per account without quota windows; the same fixed
                // usage bound keeps a malformed list from growing without end.
                Some(256 * 1024usize),
            ),
            Route::UsageConcurrency {
                provider,
                day_start,
            } => (
                usage_concurrency_path(provider.as_deref(), day_start.as_deref())?,
                "application/json",
                // 16 tiers and at most 52 half-hour buckets.
                Some(64 * 1024usize),
            ),
            Route::QuotaAuthGet { provider } => (
                format!("/api/v3/providers/{provider}/quota-auth"),
                "application/json",
                Some(64 * 1024usize),
            ),
            Route::QuotaAuthStart { provider, .. } => (
                format!("/api/v3/providers/{provider}/quota-auth/start"),
                "application/json",
                Some(64 * 1024usize),
            ),
            Route::QuotaAuthPoll { provider, .. } => (
                format!("/api/v3/providers/{provider}/quota-auth/poll"),
                "application/json",
                Some(64 * 1024usize),
            ),
            Route::QuotaAuthConfirm { provider, .. } => (
                format!("/api/v3/providers/{provider}/quota-auth/confirm"),
                "application/json",
                Some(64 * 1024usize),
            ),
            Route::QuotaAuthCancel { provider, .. } => (
                format!("/api/v3/providers/{provider}/quota-auth/cancel"),
                "application/json",
                Some(64 * 1024usize),
            ),
            Route::QuotaAuthRemove { provider, .. } => (
                format!("/api/v3/providers/{provider}/quota-auth"),
                "application/json",
                Some(64 * 1024usize),
            ),
            Route::ProviderModelsList {
                provider,
                limit,
                cursor,
                catalog_provider,
            } => (
                format!(
                    "/api/v3/providers/{provider}/models/catalog?limit={limit}{}{}",
                    cursor
                        .as_ref()
                        .map(|c| format!("&cursor={c}"))
                        .unwrap_or_default(),
                    catalog_provider
                        .as_ref()
                        .map(|p| format!("&catalog_provider={p}"))
                        .unwrap_or_default()
                ),
                "application/json",
                Some(256 * 1024usize),
            ),
            Route::ProviderModelsRefresh { provider } => (
                format!("/api/v3/providers/{provider}/models/refresh"),
                "application/json",
                Some(8 * 1024usize),
            ),
            Route::CatalogRefresh {} => (
                "/api/v3/catalog/refresh".to_owned(),
                "application/json",
                Some(8 * 1024usize),
            ),
            Route::ModelsPreview { .. } => (
                "/api/v3/models/preview".to_owned(),
                "application/json",
                Some(4 * 1024 * 1024usize),
            ),
            Route::ModelsDescribe { .. } => (
                "/api/v3/models/describe".to_owned(),
                "application/json",
                Some(4 * 1024 * 1024usize),
            ),
            Route::HistoryQuery { .. } => (
                "/api/v3/history/requests/query".to_owned(),
                "application/json",
                Some(256 * 1024usize),
            ),
            Route::HistoryDetail { request_id } => (
                format!("/api/v3/history/requests/{request_id}"),
                "application/json",
                Some(32 * 1024 * 1024usize),
            ),
            Route::ConfigGet {} => (
                "/api/v3/config".to_owned(),
                "application/json",
                Some(512 * 1024usize),
            ),
            Route::ConfigPut { .. } => (
                "/api/v3/config".to_owned(),
                "application/json",
                Some(64 * 1024usize),
            ),
            Route::PrivacyGet {} | Route::PrivacyPut { .. } => {
                ("/api/v3/privacy".into(), "application/json", Some(264192))
            }
            Route::PrivacyPreview { .. } => (
                "/api/v3/privacy/preview".into(),
                "application/json",
                Some(1024 * 1024),
            ),
            Route::PrivacyModel { operation, .. } => (
                format!(
                    "/api/v3/privacy/model/{}",
                    match operation {
                        ModelOperation::Download => "download",
                        ModelOperation::Cancel => "cancel",
                        ModelOperation::Remove => "remove",
                    }
                ),
                "application/json",
                Some(256 * 1024),
            ),
            Route::MaskingSummary { days } => (
                format!("/api/v3/privacy/masking/summary?days={days}"),
                "application/json",
                Some(256 * 1024),
            ),
            Route::MaskingRecords { query } => (
                format!(
                    "/api/v3/privacy/masking/records?{}",
                    query
                        .pairs()
                        .iter()
                        .map(|(k, v)| format!("{k}={v}"))
                        .collect::<Vec<_>>()
                        .join("&")
                ),
                "application/json",
                Some(256 * 1024),
            ),
            Route::MaskingRecord { id } => (
                format!("/api/v3/privacy/masking/records/{id}"),
                "application/json",
                Some(256 * 1024),
            ),
            Route::MaskingPayload { id } => (
                format!("/api/v3/privacy/masking/records/{id}/payload"),
                "application/json",
                Some(8 * 1024 * 1024),
            ),
            Route::MaskingReveal { id, .. } => (
                format!("/api/v3/privacy/masking/records/{id}/reveal"),
                "application/json",
                Some(8 * 1024 * 1024),
            ),
            Route::MaskingClear {} => (
                "/api/v3/privacy/masking/clear".into(),
                "application/json",
                Some(256 * 1024),
            ),
            // Usage is dispatched by usage_transfer before this generic path
            // table; keep the match exhaustive without a second transport.
            Route::UsageCache { .. }
            | Route::UsageCalendar { .. }
            | Route::UsageSummary { .. }
            | Route::UsageQuery { .. } => return Err(Code::Io),
        };
        let url = format!("http://{addr}{path}");
        #[cfg(debug_assertions)]
        if let Some(step) = match &route {
            Route::Snapshot {} => Some(crate::g2_probe::Step::SnapshotSend),
            Route::Events {} => Some(crate::g2_probe::Step::EventsSend),
            Route::Select { .. } => Some(crate::g2_probe::Step::SelectSend),
            _ => None,
        } {
            crate::g2_probe::report(step, true);
        }
        #[cfg(debug_assertions)]
        let is_select = matches!(&route, Route::Select { .. });
        let mut request = match route {
            Route::Select {
                account,
                config_revision,
                ..
            } => {
                #[derive(Serialize)]
                struct Selection<'a> {
                    provider: &'a str,
                    #[serde(skip_serializing_if = "Option::is_none")]
                    config_revision: Option<&'a str>,
                }
                let body = serde_json::to_vec(&Selection {
                    provider: &account,
                    config_revision: config_revision.as_deref(),
                })
                .map_err(|_| Code::Io)?;
                self.http
                    .post(url)
                    .header(reqwest::header::CONTENT_TYPE, "application/json")
                    .body(body)
            }
            Route::Unpin { .. } => self.http.delete(url),
            Route::StrictSelect {
                selection_revision,
                endpoint,
                provider,
                model,
                ..
            } => {
                #[derive(Serialize)]
                struct StrictSelection<'a> {
                    selection_revision: u64,
                    endpoint: &'a str,
                    provider: &'a str,
                    model: &'a str,
                }
                let body = serde_json::to_vec(&StrictSelection {
                    selection_revision,
                    endpoint: &endpoint,
                    provider: &provider,
                    model: &model,
                })
                .map_err(|_| Code::Io)?;
                if body.len() > 4 * 1024 {
                    return Err(Code::TooLarge);
                }
                self.http
                    .post(url)
                    .header(reqwest::header::CONTENT_TYPE, "application/json")
                    .body(body)
            }
            Route::StrictRevoke { .. } => self.http.delete(url),
            Route::RoutingPreview { body } => self
                .http
                .post(url)
                .header(reqwest::header::CONTENT_TYPE, "application/json")
                .body(body),
            Route::Model { model, .. } => {
                #[derive(Serialize)]
                struct Model<'a> {
                    model: &'a str,
                }
                let body = serde_json::to_vec(&Model { model: &model }).map_err(|_| Code::Io)?;
                self.http
                    .post(url)
                    .header(reqwest::header::CONTENT_TYPE, "application/json")
                    .body(body)
            }
            Route::Quota { refresh: true, .. } => self.http.post(url),
            Route::QuotaAuthStart {
                config_revision, ..
            } => {
                #[derive(Serialize)]
                struct Start<'a> {
                    config_revision: &'a str,
                }
                let body = quota_auth_body(&Start {
                    config_revision: &config_revision,
                })?;
                self.http
                    .post(url)
                    .header(reqwest::header::CONTENT_TYPE, "application/json")
                    .body(body)
            }
            Route::QuotaAuthPoll { attempt_id, .. } => {
                #[derive(Serialize)]
                struct Poll<'a> {
                    attempt_id: &'a str,
                }
                let body = quota_auth_body(&Poll {
                    attempt_id: &attempt_id,
                })?;
                self.http
                    .post(url)
                    .header(reqwest::header::CONTENT_TYPE, "application/json")
                    .body(body)
            }
            Route::QuotaAuthConfirm {
                attempt_id,
                config_revision,
                ..
            } => {
                #[derive(Serialize)]
                struct Confirm<'a> {
                    attempt_id: &'a str,
                    config_revision: &'a str,
                }
                let body = quota_auth_body(&Confirm {
                    attempt_id: &attempt_id,
                    config_revision: &config_revision,
                })?;
                self.http
                    .post(url)
                    .header(reqwest::header::CONTENT_TYPE, "application/json")
                    .body(body)
            }
            Route::QuotaAuthCancel { attempt_id, .. } => {
                #[derive(Serialize)]
                struct Cancel<'a> {
                    attempt_id: &'a str,
                }
                let body = quota_auth_body(&Cancel {
                    attempt_id: &attempt_id,
                })?;
                self.http
                    .post(url)
                    .header(reqwest::header::CONTENT_TYPE, "application/json")
                    .body(body)
            }
            Route::QuotaAuthRemove {
                binding_revision, ..
            } => {
                #[derive(Serialize)]
                struct Remove<'a> {
                    binding_revision: &'a str,
                }
                let body = quota_auth_body(&Remove {
                    binding_revision: &binding_revision,
                })?;
                self.http
                    .delete(url)
                    .header(reqwest::header::CONTENT_TYPE, "application/json")
                    .body(body)
            }
            Route::ConfigPut { body } | Route::PrivacyPut { body } => self
                .http
                .put(url)
                .header(reqwest::header::CONTENT_TYPE, "application/json")
                .body(body),
            Route::PrivacyPreview { body }
            | Route::MaskingReveal { body, .. }
            | Route::HistoryQuery { body } => self
                .http
                .post(url)
                .header(reqwest::header::CONTENT_TYPE, "application/json")
                .body(body),
            Route::PrivacyModel {
                model_id,
                base_revision,
                ..
            } => {
                // Legacy callers omit both fields; the resulting `{}` keeps the
                // existing default target. Present fields are the only body
                // members, so the WebView cannot smuggle another operation.
                #[derive(Serialize)]
                struct ModelAction<'a> {
                    #[serde(skip_serializing_if = "Option::is_none")]
                    model_id: Option<PrivacyModelId>,
                    #[serde(skip_serializing_if = "Option::is_none")]
                    base_revision: Option<&'a str>,
                }
                let body = serde_json::to_vec(&ModelAction {
                    model_id,
                    base_revision: base_revision.as_deref(),
                })
                .map_err(|_| Code::Io)?;
                self.http
                    .post(url)
                    .header(reqwest::header::CONTENT_TYPE, "application/json")
                    .body(body)
            }
            Route::MaskingClear {} => self
                .http
                .post(url)
                .header(reqwest::header::CONTENT_TYPE, "application/json")
                .body("{}"),
            Route::ProviderModelsRefresh { .. } | Route::CatalogRefresh {} => self.http.post(url),
            Route::ModelsPreview { body } | Route::ModelsDescribe { body } => self
                .http
                .post(url)
                .header(reqwest::header::CONTENT_TYPE, "application/json")
                .body(body),
            _ => self.http.get(url),
        };
        request = request
            .header(reqwest::header::AUTHORIZATION, token.authorization()?)
            .header(reqwest::header::ACCEPT, accept);
        if privacy_details {
            // One fixed native opt-in for the additive detail fields. An older
            // Core ignores it and an older GUI never sends it, so both mixed
            // versions keep decoding the legacy privacy v2 shapes.
            request = request.header("X-ModelRouter-Privacy-Details", "1");
        }
        if privacy_wire {
            // Fixed versioned opt-in for engine settings/capability and the
            // actual record identity. The WebView cannot select it or supply
            // any other header; the value is constant here.
            request = request.header("X-ModelRouter-Privacy-Wire", "1");
        }
        if privacy_cores {
            // Fixed opt-in for the paired cores/efficiency_cores status fields.
            // No route input selects or values this header.
            request = request.header("X-ModelRouter-Privacy-Cores", "1");
        }
        if capacity_estimate {
            // Fixed opt-in for estimated_used on the complete snapshot and SSE
            // stream. No request value selects this or any other header.
            request = request.header("X-ModelRouter-Capacity-Estimate", "1");
        }
        drop(token);
        if limit.is_some() {
            request = request.timeout(Duration::from_secs(
                privacy_policy.map_or(if catalog_refresh { 15 } else { 10 }, |(_, seconds)| {
                    seconds
                }),
            ));
        }
        let mut response = request.send().await.map_err(|e| {
            #[cfg(debug_assertions)]
            if e.is_connect() {
                crate::g2_probe::report(crate::g2_probe::Step::ConnectFailed, true);
            }
            if e.is_timeout() {
                Code::Timeout
            } else {
                Code::ConnectFailed
            }
        })?;
        #[cfg(debug_assertions)]
        if is_select {
            crate::g2_probe::report(
                crate::g2_probe::Step::SelectOk,
                response.status().is_success(),
            );
        }
        if response.status().is_redirection() {
            return Err(Code::RedirectRefused);
        }
        let limit = if privacy_document && !response.status().is_success() {
            Some(256 * 1024)
        } else {
            limit
        };
        self.emit(
            id,
            channel,
            ControlEvent::Head {
                status: response.status().as_u16(),
            },
        )?;
        if limit.is_some_and(|limit| {
            response
                .content_length()
                .is_some_and(|size| size > limit as u64)
        }) {
            return Err(Code::TooLarge);
        }
        let mut received = 0usize;
        let mut snapshot_bytes = Vec::new();
        let mut concurrency_bytes = Vec::new();
        let concurrency_success = concurrency_route && response.status().is_success();
        while let Some(chunk) = response.chunk().await.map_err(|e| {
            if e.is_timeout() {
                Code::Timeout
            } else {
                Code::Io
            }
        })? {
            // A declared Content-Length is only an early check; every chunk
            // still counts toward the fixed route bound, including a response
            // with an absent or unhelpful declaration.
            if let Some(limit) = limit {
                received = received.checked_add(chunk.len()).ok_or(Code::TooLarge)?;
                if received > limit {
                    return Err(Code::TooLarge);
                }
            }
            if snapshot_route {
                snapshot_bytes.extend_from_slice(&chunk);
            }
            if concurrency_success {
                // The fixed concurrency envelope is decoded before any success
                // byte reaches the WebView; the existing size bound above still
                // applies to this buffer. A non-success body keeps streaming
                // through the ordinary byte path below.
                concurrency_bytes.extend_from_slice(&chunk);
                continue;
            }
            #[cfg(debug_assertions)]
            if snapshot_route && paths.privacy.is_some() {
                continue;
            }
            self.emit(
                id,
                channel,
                ControlEvent::Chunk {
                    base64: STANDARD.encode(chunk),
                },
            )?;
        }
        if concurrency_success {
            concurrency::validate_response(&concurrency_bytes)?;
            if !concurrency_bytes.is_empty() {
                self.emit(
                    id,
                    channel,
                    ControlEvent::Chunk {
                        base64: STANDARD.encode(&concurrency_bytes),
                    },
                )?;
            }
        }
        if snapshot_route && response.status().is_success() {
            #[cfg(debug_assertions)]
            if let Some(guard) = &paths.privacy {
                let value =
                    serde_json::from_slice(&snapshot_bytes).map_err(|_| Code::ConfigInvalid)?;
                guard.snapshot(&value)?;
                self.emit(
                    id,
                    channel,
                    ControlEvent::Chunk {
                        base64: STANDARD.encode(&snapshot_bytes),
                    },
                )?;
            }
            // Retain only verified target metadata from the existing snapshot, never add a poll.
            if let Ok(value) = serde_json::from_slice::<serde_json::Value>(&snapshot_bytes) {
                // Snapshot verification re-reads authority and must not block
                // this async transfer task. Only a snapshot whose native target
                // metadata was verified may establish the trusted epoch used by
                // later export authority.
                let capture = self.clone();
                let observed_paths = paths.clone();
                let _ = tauri::async_runtime::spawn_blocking(move || {
                    capture.record_verified_snapshot(&observed_paths, &value)
                })
                .await;
            }
        }
        Ok(())
    }
}

#[tauri::command]
pub fn control_open(
    route: serde_json::Value,
    channel: Channel<ControlEvent>,
    client: tauri::State<'_, ControlClient>,
) -> Result<String, Code> {
    client.open(
        serde_json::from_value(route).map_err(|_| Code::SettingsInvalid)?,
        channel,
    )
}

#[tauri::command]
pub fn control_cancel(id: String, client: tauri::State<'_, ControlClient>) -> Result<(), Code> {
    client.cancel(&id)
}

#[cfg(test)]
mod tests;
