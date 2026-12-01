//! Quota reset reminders. The GUI owns both the toggle and the notification;
//! Core only answers which cached windows reset soon.

use crate::{error::Code, settings::SettingsStore};
use serde::{Deserialize, Serialize};
use std::{
    collections::HashSet,
    fs,
    io::{Read, Write},
    os::unix::fs::PermissionsExt,
    path::{Path, PathBuf},
    sync::{Arc, Mutex},
    time::Duration,
};
use tauri::{Emitter, Manager};

const REMINDERS_FILE: &str = "reminders.json";
const REMINDERS_FILE_LIMIT: usize = 64 * 1024;
const RETENTION_MS: i64 = 40 * 24 * 60 * 60 * 1000;
const CHECK_INTERVAL: Duration = Duration::from_secs(30 * 60);
const FIRST_CHECK_DELAY: Duration = Duration::from_secs(60);
const MAX_INDIVIDUAL: usize = 3;
const OBSERVATION_MAX_AGE_MS: i64 = 20 * 60 * 1000;

fn default_periods() -> Vec<String> {
    vec!["week".to_string(), "month".to_string()]
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(default)]
pub struct ReminderSettings {
    pub enabled: bool,
    pub hours_before: u32,
    pub min_remaining_percent: u32,
    pub periods: Vec<String>,
}

impl Default for ReminderSettings {
    fn default() -> Self {
        Self {
            enabled: true,
            hours_before: 12,
            min_remaining_percent: 30,
            periods: default_periods(),
        }
    }
}

impl ReminderSettings {
    /// Reject an invalid save instead of silently clamping it.
    pub fn validate(&self) -> Result<(), Code> {
        if !(1..=72).contains(&self.hours_before)
            || !(5..=95).contains(&self.min_remaining_percent)
            || self
                .periods
                .iter()
                .any(|period| !["short", "day", "week", "month"].contains(&period.as_str()))
        {
            return Err(Code::SettingsInvalid);
        }
        Ok(())
    }

    /// Loaded files are normalized field by field: an unknown period is
    /// dropped rather than failing the whole reminder preference.
    fn normalized(mut self) -> Self {
        if !(1..=72).contains(&self.hours_before) {
            self.hours_before = Self::default().hours_before;
        }
        if !(5..=95).contains(&self.min_remaining_percent) {
            self.min_remaining_percent = Self::default().min_remaining_percent;
        }
        let mut seen = HashSet::new();
        self.periods.retain(|period| {
            ["short", "day", "week", "month"].contains(&period.as_str())
                && seen.insert(period.clone())
        });
        self
    }
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub struct ReminderRecord {
    pub provider: String,
    pub window: String,
    pub resets_at: String,
    pub notified_at_ms: i64,
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize)]
pub struct ReminderSettingsView {
    pub enabled: bool,
    pub hours_before: u32,
    pub min_remaining_percent: u32,
    pub periods: Vec<String>,
    /// `granted`, `denied` or `unknown`. Only an explicit OS denial is
    /// reported as `denied`; a missing/undetermined answer never claims denial.
    pub permission: &'static str,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) enum PermissionStatus {
    Granted,
    Denied,
    NotDetermined,
    Unknown,
}

impl PermissionStatus {
    fn view(self) -> &'static str {
        match self {
            Self::Granted => "granted",
            Self::Denied => "denied",
            Self::NotDetermined | Self::Unknown => "unknown",
        }
    }
}

/// The small platform adapter the reminder loop depends on. macOS uses the
/// real UserNotifications authorization and delivery completion; the mock used
/// by tests never touches the OS. `send` returns true only after the OS accepted
/// the notification request, never merely after queueing a background task.
pub(crate) trait NotificationBackend: Send + Sync {
    fn status(&self) -> PermissionStatus;
    fn request(&self);
    fn send(&self, title: &str, body: &str) -> bool;
}

#[derive(Default, Serialize, Deserialize)]
#[serde(default)]
struct ReminderFile {
    settings: ReminderSettings,
    #[serde(deserialize_with = "deserialize_history")]
    sent: Vec<ReminderRecord>,
}

fn deserialize_history<'de, D: serde::Deserializer<'de>>(
    d: D,
) -> Result<Vec<ReminderRecord>, D::Error> {
    let value = serde_json::Value::deserialize(d)?;
    let serde_json::Value::Array(records) = value else {
        return Ok(Vec::new());
    };
    Ok(records
        .into_iter()
        .filter_map(|record| serde_json::from_value(record).ok())
        .collect())
}

#[derive(Deserialize, Clone, Debug)]
pub(crate) struct ExpiringWindow {
    provider: String,
    provider_name: String,
    window_id: String,
    period: String,
    used_percent: f64,
    resets_at: String,
    checked_at: String,
    stale: bool,
    remaining_value_usd: Option<f64>,
}

#[derive(Deserialize)]
struct ExpiringResponse {
    windows: Vec<ExpiringWindow>,
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub(crate) struct PlannedNotification {
    pub title: String,
    pub body: String,
    records: Vec<ReminderRecord>,
}

struct State {
    settings: ReminderSettings,
    sent: Vec<ReminderRecord>,
    permission: PermissionStatus,
    /// A record merge reached memory but not disk. The in-process dedupe stays
    /// authoritative; the next write attempt retries the whole snapshot.
    dirty: bool,
}

#[derive(Clone)]
pub struct Reminders {
    path: PathBuf,
    state: Arc<Mutex<State>>,
    backend: Arc<dyn NotificationBackend>,
}

impl Reminders {
    /// Load a possibly corrupt file leniently: unknown keys are ignored,
    /// missing fields take defaults, and a corrupt file is rewritten with the
    /// defaults instead of blocking the GUI.
    pub fn new(dir: &Path, backend: Arc<dyn NotificationBackend>) -> Self {
        let path = dir.join(REMINDERS_FILE);
        let now_ms = crate::reminders::now_ms();
        let mut raw = Vec::new();
        let (file, rewrite) = match fs::File::open(&path).and_then(|file| {
            file.take((REMINDERS_FILE_LIMIT + 1) as u64)
                .read_to_end(&mut raw)
        }) {
            Ok(_) if raw.len() <= REMINDERS_FILE_LIMIT => {
                match serde_json::from_slice::<ReminderFile>(&raw) {
                    Ok(file) => {
                        let normalized = file.settings.clone().normalized();
                        let rewrite = normalized != file.settings;
                        (
                            ReminderFile {
                                settings: normalized,
                                sent: file.sent,
                            },
                            rewrite,
                        )
                    }
                    Err(_) => (ReminderFile::default(), true),
                }
            }
            Ok(_) => (ReminderFile::default(), true),
            Err(error) if error.kind() == std::io::ErrorKind::NotFound => {
                (ReminderFile::default(), false)
            }
            Err(_) => (ReminderFile::default(), true),
        };
        let mut state = State {
            settings: file.settings,
            sent: file.sent,
            permission: PermissionStatus::Unknown,
            dirty: rewrite,
        };
        prune_records(&mut state.sent, now_ms);
        let reminders = Self {
            path,
            state: Arc::new(Mutex::new(state)),
            backend,
        };
        let _ = reminders.retry_pending();
        reminders
    }

    pub fn settings(&self) -> ReminderSettingsView {
        let state = self
            .state
            .lock()
            .unwrap_or_else(|poisoned| poisoned.into_inner());
        ReminderSettingsView {
            enabled: state.settings.enabled,
            hours_before: state.settings.hours_before,
            min_remaining_percent: state.settings.min_remaining_percent,
            periods: state.settings.periods.clone(),
            permission: state.permission.view(),
        }
    }

    pub fn set_settings(&self, settings: ReminderSettings) -> Result<ReminderSettingsView, Code> {
        settings.validate()?;
        let normalized = settings.normalized();
        // One lock covers the whole settings write: a concurrent record merge
        // either happens before this snapshot or after it, never inside it.
        let mut state = self
            .state
            .lock()
            .unwrap_or_else(|poisoned| poisoned.into_inner());
        let previous = state.settings.clone();
        let was_dirty = state.dirty;
        state.settings = normalized;
        state.dirty = true;
        if let Err(code) = self.write_locked(&mut state) {
            state.settings = previous;
            state.dirty = was_dirty;
            return Err(code);
        }
        state.dirty = false;
        Ok(ReminderSettingsView {
            enabled: state.settings.enabled,
            hours_before: state.settings.hours_before,
            min_remaining_percent: state.settings.min_remaining_percent,
            periods: state.settings.periods.clone(),
            permission: state.permission.view(),
        })
    }

    #[cfg(test)]
    fn sent(&self) -> Vec<ReminderRecord> {
        self.state
            .lock()
            .unwrap_or_else(|poisoned| poisoned.into_inner())
            .sent
            .clone()
    }

    fn record_sent(&self, records: Vec<ReminderRecord>) -> Result<(), Code> {
        if records.is_empty() {
            return Ok(());
        }
        let now = now_ms();
        // Merge, replace and persistence share one lock with settings saves.
        // A failed write never rolls back the in-memory dedupe: the same
        // reminder must not be sent twice in this process while the retry stays
        // pending for the next settings write, record merge or cycle.
        let mut state = self
            .state
            .lock()
            .unwrap_or_else(|poisoned| poisoned.into_inner());
        merge_records(&mut state.sent, records);
        prune_records(&mut state.sent, now);
        state.dirty = true;
        self.write_locked(&mut state)?;
        state.dirty = false;
        Ok(())
    }

    fn refresh_status(&self, changed: &impl Fn(&'static str)) -> PermissionStatus {
        let status = self.backend.status();
        let mut state = self
            .state
            .lock()
            .unwrap_or_else(|poisoned| poisoned.into_inner());
        let previous = std::mem::replace(&mut state.permission, status);
        drop(state);
        if previous.view() != status.view() {
            changed(status.view());
        }
        status
    }

    fn retry_pending(&self) -> Result<(), Code> {
        let mut state = self
            .state
            .lock()
            .unwrap_or_else(|poisoned| poisoned.into_inner());
        if !state.dirty {
            return Ok(());
        }
        self.write_locked(&mut state)?;
        state.dirty = false;
        Ok(())
    }

    fn plan(&self, now: i64, windows: &[ExpiringWindow]) -> Vec<PlannedNotification> {
        let state = self
            .state
            .lock()
            .unwrap_or_else(|poisoned| poisoned.into_inner());
        plan_round(now, &state.settings, &state.sent, windows)
    }

    fn deliver(
        &self,
        windows: &[ExpiringWindow],
        clock: impl Fn() -> i64,
        changed: &impl Fn(&'static str),
    ) {
        if self.plan(clock(), windows).is_empty() {
            return;
        }
        let mut status = self.refresh_status(changed);
        if status == PermissionStatus::NotDetermined {
            self.backend.request();
            // The request callback's boolean also reports OS errors as false.
            status = self.refresh_status(changed);
        }
        // Only a confirmed granted state sends. An unknown request result must
        // not fall through to the plugin's always-Ok desktop marker.
        if status != PermissionStatus::Granted {
            return;
        }
        let mut sent = Vec::new();
        // Permission may have taken arbitrarily long. Recheck the live opt-in,
        // thresholds, dedupe and the observation/reset times before sending.
        for plan in self.plan(clock(), windows) {
            if self.backend.send(&plan.title, &plan.body) {
                sent.extend(plan.records);
            }
        }
        let _ = self.record_sent(sent);
    }

    /// Caller holds the state lock. The whole snapshot is serialized and
    /// replaced atomically, so a settings save can never write back an older
    /// record list after a merge.
    fn write_locked(&self, state: &mut State) -> Result<(), Code> {
        let mut file = ReminderFile {
            settings: state.settings.clone(),
            sent: Vec::new(),
        };
        let mut size = serde_json::to_vec(&file).map_err(|_| Code::Io)?.len();
        let record_budget = REMINDERS_FILE_LIMIT.checked_sub(size).ok_or(Code::Io)?;
        let mut recent: Vec<_> = state.sent.iter().collect();
        recent.sort_unstable_by(|a, b| {
            b.notified_at_ms.cmp(&a.notified_at_ms).then_with(|| {
                (&a.provider, &a.window, &a.resets_at).cmp(&(&b.provider, &b.window, &b.resets_at))
            })
        });
        for record in recent {
            let bytes = serde_json::to_vec(record).map_err(|_| Code::Io)?.len();
            if bytes > record_budget {
                continue;
            }
            size += bytes + usize::from(!file.sent.is_empty());
            if size > REMINDERS_FILE_LIMIT {
                break;
            }
            file.sent.push(record.clone());
        }
        let raw = serde_json::to_vec(&file).map_err(|_| Code::Io)?;
        let parent = self.path.parent().ok_or(Code::Io)?;
        fs::create_dir_all(parent).map_err(|_| Code::Io)?;
        let mut temp = tempfile::NamedTempFile::new_in(parent).map_err(|_| Code::Io)?;
        temp.as_file()
            .set_permissions(fs::Permissions::from_mode(0o600))
            .map_err(|_| Code::Io)?;
        temp.write_all(&raw).map_err(|_| Code::Io)?;
        temp.as_file().sync_all().map_err(|_| Code::Io)?;
        temp.persist(&self.path).map_err(|_| Code::Io)?;
        Ok(())
    }
}

/// Merge incoming records by (provider, window, resets_at), keeping the newest
/// notification timestamp and never duplicating a period key.
fn merge_records(dst: &mut Vec<ReminderRecord>, incoming: Vec<ReminderRecord>) {
    for record in incoming {
        if let Some(existing) = dst.iter_mut().find(|existing| {
            existing.provider == record.provider
                && existing.window == record.window
                && existing.resets_at == record.resets_at
        }) {
            if record.notified_at_ms > existing.notified_at_ms {
                *existing = record;
            }
            continue;
        }
        dst.push(record);
    }
}

pub fn now_ms() -> i64 {
    std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .map(|value| i64::try_from(value.as_millis()).unwrap_or(i64::MAX))
        .unwrap_or(0)
}

fn prune_records(records: &mut Vec<ReminderRecord>, now_ms: i64) {
    records.retain(|record| now_ms.saturating_sub(record.notified_at_ms) <= RETENTION_MS);
}

/// Parse the Core's bounded response. Unknown object keys are ignored; a
/// missing required field or a non-array windows member fails the whole round,
/// which the caller turns into a silent skip.
fn parse_expiring_response(value: serde_json::Value) -> Result<Vec<ExpiringWindow>, Code> {
    serde_json::from_value::<ExpiringResponse>(value)
        .map(|response| response.windows)
        .map_err(|_| Code::Protocol)
}

/// Fetch one round through an injectable transport. A connection failure, a
/// 404 from an older Core or a malformed body all mean "skip this round".
#[cfg(test)]
fn fetch_expiring<F>(hours: u32, fetch: F) -> Option<Vec<ExpiringWindow>>
where
    F: FnOnce(&str) -> Result<serde_json::Value, Code>,
{
    let path = format!("/api/v3/quota/expiring?within_hours={hours}");
    parse_expiring_response(fetch(&path).ok()?).ok()
}

/// Decide which eligible windows deserve a notification. Records are returned
/// with their notifications so the caller can persist only successful sends.
pub(crate) fn plan_round(
    now_ms: i64,
    settings: &ReminderSettings,
    sent: &[ReminderRecord],
    windows: &[ExpiringWindow],
) -> Vec<PlannedNotification> {
    if !settings.enabled {
        return Vec::new();
    }
    let already: HashSet<(&str, &str, &str)> = sent
        .iter()
        .map(|record| {
            (
                record.provider.as_str(),
                record.window.as_str(),
                record.resets_at.as_str(),
            )
        })
        .collect();
    let limit_ms = i64::from(settings.hours_before) * 60 * 60 * 1000;
    let mut seen = HashSet::new();
    let mut eligible = Vec::new();
    for window in windows {
        if window.stale
            || parse_rfc3339_ms(&window.checked_at)
                .is_none_or(|checked_at| now_ms.saturating_sub(checked_at) > OBSERVATION_MAX_AGE_MS)
            || !settings
                .periods
                .iter()
                .any(|period| period == &window.period)
        {
            continue;
        }
        let remaining = 100.0 - window.used_percent;
        if !remaining.is_finite() || remaining < f64::from(settings.min_remaining_percent) {
            continue;
        }
        let Some(resets_at) = parse_rfc3339_ms(&window.resets_at) else {
            continue;
        };
        if resets_at <= now_ms || resets_at > now_ms.saturating_add(limit_ms) {
            continue;
        }
        let key = (
            window.provider.as_str(),
            window.window_id.as_str(),
            window.resets_at.as_str(),
        );
        if already.contains(&key) || !seen.insert(key) {
            continue;
        }
        eligible.push(window);
    }
    let split = eligible.len().min(MAX_INDIVIDUAL);
    let mut plans: Vec<PlannedNotification> = eligible[..split]
        .iter()
        .map(|window| {
            let (title, body) = notification_text(window, now_ms);
            PlannedNotification {
                title,
                body,
                records: vec![record_for(window, now_ms)],
            }
        })
        .collect();
    if eligible.len() > MAX_INDIVIDUAL {
        let extra = &eligible[MAX_INDIVIDUAL..];
        plans.push(PlannedNotification {
            title: format!("还有 {} 个额度快重置，点开看", extra.len()),
            body: String::new(),
            records: extra
                .iter()
                .map(|window| record_for(window, now_ms))
                .collect(),
        });
    }
    plans
}

fn record_for(window: &ExpiringWindow, now_ms: i64) -> ReminderRecord {
    ReminderRecord {
        provider: window.provider.clone(),
        window: window.window_id.clone(),
        resets_at: window.resets_at.clone(),
        notified_at_ms: now_ms,
    }
}

/// Notification title and body follow the approved sketch. `hours` is rounded
/// up so "0 小时" can never describe a future reset.
pub(crate) fn notification_text(window: &ExpiringWindow, now_ms: i64) -> (String, String) {
    let label = match window.period.as_str() {
        "week" => "本周",
        "month" => "本月",
        "day" => "今天",
        "short" => "5 小时",
        _ => "",
    };
    let hours = parse_rfc3339_ms(&window.resets_at)
        .map(|resets_at| {
            let remaining = resets_at.saturating_sub(now_ms);
            let rounded = (remaining as f64 / 3_600_000.0).ceil() as i64;
            rounded.max(1)
        })
        .unwrap_or(1);
    let remaining_percent = (100.0 - window.used_percent).round() as i64;
    let title = if label.is_empty() {
        format!("{} 额度 {} 小时后重置", window.provider_name, hours)
    } else {
        format!(
            "{} {}额度 {} 小时后重置",
            window.provider_name, label, hours
        )
    };
    let body = match window.remaining_value_usd {
        Some(value) if value.is_finite() => {
            format!("还剩 {}%，约 ${:.2} 会作废。", remaining_percent, value)
        }
        _ => format!("还剩 {}%。", remaining_percent),
    };
    (title, body)
}

/// RFC3339 UTC with an optional fractional second. Core emits `Z`; another
/// offset is rejected so a reminder never fires at a wrong local instant.
fn parse_rfc3339_ms(raw: &str) -> Option<i64> {
    let bytes = raw.as_bytes();
    if bytes.len() < 20
        || bytes[4] != b'-'
        || bytes[7] != b'-'
        || bytes[10] != b'T'
        || bytes[13] != b':'
        || bytes[16] != b':'
        || bytes[19] != b'Z'
    {
        return None;
    }
    let digits = |start: usize, length: usize| -> Option<i64> {
        let slice = bytes.get(start..start + length)?;
        if !slice.iter().all(u8::is_ascii_digit) {
            return None;
        }
        std::str::from_utf8(slice).ok()?.parse::<i64>().ok()
    };
    let year = digits(0, 4)?;
    let month = digits(5, 2)?;
    let day = digits(8, 2)?;
    let hour = digits(11, 2)?;
    let minute = digits(14, 2)?;
    let second = digits(17, 2)?;
    if !(1..=12).contains(&month)
        || day < 1
        || day > days_in_month(year, month)
        || hour > 23
        || minute > 59
        || second > 59
    {
        return None;
    }
    Some(
        (days_from_civil(year, month as u32, day as u32) * 86_400
            + hour * 3_600
            + minute * 60
            + second)
            * 1000,
    )
}

fn days_in_month(year: i64, month: i64) -> i64 {
    match month {
        1 | 3 | 5 | 7 | 8 | 10 | 12 => 31,
        4 | 6 | 9 | 11 => 30,
        2 if year % 4 == 0 && (year % 100 != 0 || year % 400 == 0) => 29,
        2 => 28,
        _ => 0,
    }
}

/// Howard Hinnant's civil-date conversion, 1970-01-01 based.
fn days_from_civil(year: i64, month: u32, day: u32) -> i64 {
    let year = if month <= 2 { year - 1 } else { year };
    let era = if year >= 0 { year } else { year - 399 } / 400;
    let year_of_era = year - era * 400;
    let shifted_month = i64::from((month + 9) % 12);
    let day_of_year = (153 * shifted_month + 2) / 5 + i64::from(day) - 1;
    let day_of_era = year_of_era * 365 + year_of_era / 4 - year_of_era / 100 + day_of_year;
    era * 146_097 + day_of_era - 719_468
}

async fn cycle(app: &tauri::AppHandle, settings: &Arc<SettingsStore>) {
    let Some(reminders) = app
        .try_state::<Reminders>()
        .map(|state| state.inner().clone())
    else {
        return;
    };
    // Retry any record snapshot that reached memory but not disk last round.
    let _ = reminders.retry_pending();
    let app = app.clone();
    let changed = move |permission| {
        let _ = app.emit("quota-reminder-permission", permission);
    };
    let status = reminders.refresh_status(&changed);
    let view = reminders.settings();
    if !view.enabled || status == PermissionStatus::Denied {
        return;
    }
    let Ok(paths) = settings.core_paths() else {
        return;
    };
    let path = format!("/api/v3/quota/expiring?within_hours={}", view.hours_before);
    let Ok(value) = crate::services::json(&paths, &path).await else {
        return;
    };
    let Ok(windows) = parse_expiring_response(value) else {
        return;
    };
    let _ = tauri::async_runtime::spawn_blocking(move || {
        reminders.deliver(&windows, now_ms, &changed);
        let _ = reminders.retry_pending();
    })
    .await;
}

/// Bring the main window forward and ask the webview to open Usage › USD.
fn open_usage(app: &tauri::AppHandle) {
    if let Some(window) = app.get_webview_window("main") {
        let _ = window.show();
        let _ = window.unminimize();
        let _ = window.set_focus();
        let _ = app.emit("quota-reminder-open", ());
    }
}

/// Start the GUI-owned reminder loop: one check a minute after launch, then
/// every thirty minutes. Core does not need to be running at launch.
pub fn start(app: tauri::AppHandle, settings: Arc<SettingsStore>) {
    tauri::async_runtime::spawn(async move {
        tokio::time::sleep(FIRST_CHECK_DELAY).await;
        loop {
            cycle(&app, &settings).await;
            tokio::time::sleep(CHECK_INTERVAL).await;
        }
    });
}

/// Build the platform notification adapter once during app composition.
pub(crate) fn backend(app: tauri::AppHandle) -> Arc<dyn NotificationBackend> {
    platform::backend(app)
}

/// Click-to-open handler used by the plugin fallback on non-macOS desktops.
pub fn on_notification_action(app: &tauri::AppHandle, action_id: &str) {
    if action_id == "tap" {
        open_usage(app);
    }
}

#[cfg(target_os = "macos")]
mod platform {
    use super::{NotificationBackend, PermissionStatus};
    use mac_usernotifications::blocking;
    use mac_usernotifications::AuthorizationStatus;
    use std::{sync::Arc, time::Duration};

    struct MacBackend {
        app: tauri::AppHandle,
    }

    impl NotificationBackend for MacBackend {
        fn status(&self) -> PermissionStatus {
            match blocking::get_notification_settings() {
                Ok(settings) => match settings.authorization_status {
                    AuthorizationStatus::Authorized
                    | AuthorizationStatus::Provisional
                    | AuthorizationStatus::Ephemeral => PermissionStatus::Granted,
                    AuthorizationStatus::Denied => PermissionStatus::Denied,
                    AuthorizationStatus::NotDetermined => PermissionStatus::NotDetermined,
                    AuthorizationStatus::Unknown => PermissionStatus::Unknown,
                },
                Err(_) => PermissionStatus::Unknown,
            }
        }

        fn request(&self) {
            let _ = blocking::request_auth();
        }

        fn send(&self, title: &str, body: &str) -> bool {
            // send_blocking resolves only after UNUserNotificationCenter
            // accepted the request. The handle then waits for the actual tap;
            // a dismiss/timeout never opens the usage page.
            let result = mac_usernotifications::Notification::new()
                .title(title)
                .message(body)
                .timeout(Duration::from_secs(12 * 60 * 60))
                .send_blocking();
            let Ok(handle) = result else {
                return false;
            };
            let app = self.app.clone();
            tauri::async_runtime::spawn(async move {
                if let Ok(response) = handle.response().await {
                    if response.is_default_action() {
                        super::open_usage(&app);
                    }
                }
            });
            true
        }
    }

    pub(super) fn backend(app: tauri::AppHandle) -> Arc<dyn NotificationBackend> {
        Arc::new(MacBackend { app })
    }
}

#[cfg(not(target_os = "macos"))]
mod platform {
    use super::{NotificationBackend, PermissionStatus};
    use std::sync::Arc;
    use tauri_plugin_notification::NotificationExt;

    struct PluginBackend {
        app: tauri::AppHandle,
    }

    impl NotificationBackend for PluginBackend {
        fn status(&self) -> PermissionStatus {
            PermissionStatus::Granted
        }

        fn request(&self) {}

        fn send(&self, title: &str, body: &str) -> bool {
            self.app
                .notification()
                .builder()
                .title(title)
                .body(body)
                .show()
                .is_ok()
        }
    }

    pub(super) fn backend(app: tauri::AppHandle) -> Arc<dyn NotificationBackend> {
        Arc::new(PluginBackend { app })
    }
}

#[tauri::command]
pub fn reminders_get(reminders: tauri::State<'_, Reminders>) -> ReminderSettingsView {
    reminders.settings()
}

#[tauri::command]
pub fn reminders_set(
    settings: ReminderSettings,
    reminders: tauri::State<'_, Reminders>,
) -> Result<ReminderSettingsView, Code> {
    reminders.set_settings(settings)
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::os::unix::fs::MetadataExt;

    struct FakeBackendState {
        status: PermissionStatus,
        request: PermissionStatus,
        send_ok: bool,
        sends: usize,
        requests: usize,
    }

    impl Default for FakeBackendState {
        fn default() -> Self {
            Self {
                status: PermissionStatus::Granted,
                request: PermissionStatus::Granted,
                send_ok: true,
                sends: 0,
                requests: 0,
            }
        }
    }

    struct FakeBackend {
        state: Mutex<FakeBackendState>,
        on_request: Mutex<Option<Box<dyn FnOnce() + Send>>>,
    }

    impl Default for FakeBackend {
        fn default() -> Self {
            Self {
                state: Mutex::new(FakeBackendState::default()),
                on_request: Mutex::new(None),
            }
        }
    }

    impl FakeBackend {
        fn set(&self, status: PermissionStatus, request: PermissionStatus, send_ok: bool) {
            let mut state = self.state.lock().unwrap();
            state.status = status;
            state.request = request;
            state.send_ok = send_ok;
        }

        fn counts(&self) -> (usize, usize) {
            let state = self.state.lock().unwrap();
            (state.sends, state.requests)
        }
    }

    impl NotificationBackend for FakeBackend {
        fn status(&self) -> PermissionStatus {
            self.state.lock().unwrap().status
        }

        fn request(&self) {
            if let Some(action) = self.on_request.lock().unwrap().take() {
                action();
            }
            let mut state = self.state.lock().unwrap();
            state.requests += 1;
            state.status = state.request;
        }

        fn send(&self, _title: &str, _body: &str) -> bool {
            let mut state = self.state.lock().unwrap();
            state.sends += 1;
            state.send_ok
        }
    }

    fn at(year: i64, month: i64, day: i64, hour: i64) -> i64 {
        days_from_civil(year, month as u32, day as u32) * 86_400_000 + hour * 3_600_000
    }

    fn window(
        provider: &str,
        window_id: &str,
        period: &str,
        used: f64,
        resets_at: &str,
        stale: bool,
        value: Option<f64>,
    ) -> ExpiringWindow {
        ExpiringWindow {
            provider: provider.into(),
            provider_name: format!("{provider}-name"),
            window_id: window_id.into(),
            period: period.into(),
            checked_at: "2026-12-01T12:00:00Z".into(),
            used_percent: used,
            resets_at: resets_at.into(),
            stale,
            remaining_value_usd: value,
        }
    }

    fn default_settings() -> ReminderSettings {
        ReminderSettings::default()
    }

    #[test]
    fn plans_once_per_cycle_and_again_after_reset_changes() {
        let now = at(2026, 12, 1, 12);
        let settings = default_settings();
        let windows = vec![window(
            "p1",
            "weekly",
            "week",
            59.0,
            "2026-12-01T18:00:00Z",
            false,
            Some(12.3),
        )];
        let plans = plan_round(now, &settings, &[], &windows);
        if plans.len() != 1 {
            panic!("plans={plans:?}");
        }
        assert_eq!(plans[0].title, "p1-name 本周额度 6 小时后重置");
        assert_eq!(plans[0].body, "还剩 41%，约 $12.30 会作废。");
        let sent = plans[0].records.clone();
        assert!(plan_round(now, &settings, &sent, &windows).is_empty());

        let mut moved = windows.clone();
        moved[0].resets_at = "2026-12-01T19:00:00Z".into();
        assert_eq!(plan_round(now, &settings, &sent, &moved).len(), 1);
    }

    #[test]
    fn filters_low_remaining_unselected_period_and_stale() {
        let now = at(2026, 12, 1, 12);
        let settings = default_settings();
        for (used, period, stale, resets) in [
            (80.0, "week", false, "2026-12-01T18:00:00Z"),
            (10.0, "short", false, "2026-12-01T14:00:00Z"),
            (10.0, "week", true, "2026-12-01T18:00:00Z"),
            (10.0, "week", false, "2026-12-02T01:00:00Z"),
        ] {
            let windows = vec![window("p1", "weekly", period, used, resets, stale, None)];
            assert!(
                plan_round(now, &settings, &[], &windows).is_empty(),
                "used={used} period={period} stale={stale} resets={resets}"
            );
        }
    }

    #[test]
    fn caps_individual_notifications_and_combines_the_rest() {
        let now = at(2026, 12, 1, 12);
        let windows: Vec<_> = (0..5)
            .map(|index| {
                window(
                    &format!("p{index}"),
                    "weekly",
                    "week",
                    50.0,
                    "2026-12-01T18:00:00Z",
                    false,
                    None,
                )
            })
            .collect();
        let plans = plan_round(now, &default_settings(), &[], &windows);
        assert_eq!(plans.len(), 4);
        assert_eq!(
            plans
                .iter()
                .filter(|plan| plan.title.contains("还有"))
                .count(),
            1
        );
        assert!(plans.last().unwrap().title.contains("还有 2 个额度快重置"));
        assert_eq!(
            plans.iter().map(|plan| plan.records.len()).sum::<usize>(),
            5
        );
        for plan in &plans[..3] {
            assert_eq!(plan.body, "还剩 50%。");
        }
    }

    #[test]
    fn fetch_skips_core_errors_and_ignores_unknown_fields() {
        assert!(fetch_expiring(12, |_| Err(Code::ConnectFailed)).is_none());
        let value = serde_json::json!({
            "windows": [{
                "provider": "p1", "provider_name": "P1", "window_id": "weekly",
                "period": "week", "used_percent": 59.0, "resets_at": "2026-12-01T18:00:00Z",
                "checked_at": "2026-12-01T12:00:00Z", "stale": false,
                "remaining_value_usd": null, "extra": true
            }],
            "extra": 1
        });
        let windows = fetch_expiring(12, move |_| Ok(value)).expect("windows");
        assert_eq!(windows.len(), 1);
        assert_eq!(windows[0].provider, "p1");
        assert!(fetch_expiring(12, |_| Ok(serde_json::json!({"windows":"bad"}))).is_none());
    }

    #[test]
    fn reminders_file_is_lenient_and_rewrites_corruption() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join(REMINDERS_FILE);
        fs::write(
            &path,
            br#"{"settings":{"enabled":false,"unknown":1},"sent":[{"provider":"p","window":"weekly","resets_at":"2026-12-01T18:00:00Z","notified_at_ms":1,"unknown":true}],"extra":2}"#,
        )
        .unwrap();
        let reminders = Reminders::new(dir.path(), Arc::new(FakeBackend::default()));
        let view = reminders.settings();
        assert!(!view.enabled);
        assert_eq!(view.hours_before, 12);
        assert_eq!(view.periods, vec!["week", "month"]);
        assert_eq!(
            reminders.sent().len(),
            0,
            "a 40-day-old record must be pruned"
        );

        fs::write(&path, b"{broken").unwrap();
        let reminders = Reminders::new(dir.path(), Arc::new(FakeBackend::default()));
        assert!(reminders.settings().enabled);
        let raw = fs::read(&path).unwrap();
        assert!(serde_json::from_slice::<ReminderFile>(&raw).is_ok());
        assert_eq!(
            fs::metadata(&path).unwrap().mode() & 0o777,
            0o600,
            "corrupt rewrite must be private"
        );
    }

    #[test]
    fn settings_validate_and_persist_privately() {
        let dir = tempfile::tempdir().unwrap();
        let reminders = Reminders::new(dir.path(), Arc::new(FakeBackend::default()));
        for settings in [
            ReminderSettings {
                hours_before: 0,
                ..Default::default()
            },
            ReminderSettings {
                hours_before: 73,
                ..Default::default()
            },
            ReminderSettings {
                min_remaining_percent: 4,
                ..Default::default()
            },
            ReminderSettings {
                min_remaining_percent: 96,
                ..Default::default()
            },
            ReminderSettings {
                periods: vec!["year".into()],
                ..Default::default()
            },
        ] {
            assert_eq!(reminders.set_settings(settings), Err(Code::SettingsInvalid));
        }
        let saved = ReminderSettings {
            enabled: false,
            hours_before: 24,
            min_remaining_percent: 5,
            periods: vec!["short".into(), "day".into(), "week".into(), "month".into()],
        };
        let view = reminders.set_settings(saved.clone()).unwrap();
        assert_eq!(view.hours_before, 24);
        assert_eq!(view.min_remaining_percent, 5);
        let reloaded = Reminders::new(dir.path(), Arc::new(FakeBackend::default())).settings();
        assert_eq!(reloaded.hours_before, 24);
        assert_eq!(reloaded.periods, saved.periods);
        assert_eq!(
            fs::metadata(dir.path().join(REMINDERS_FILE))
                .unwrap()
                .mode()
                & 0o777,
            0o600
        );
    }

    #[test]
    fn notification_text_omits_unknown_value() {
        let now = at(2026, 12, 1, 12);
        let window = window(
            "p1",
            "weekly",
            "week",
            65.0,
            "2026-12-01T18:00:00Z",
            false,
            None,
        );
        assert_eq!(notification_text(&window, now).1, "还剩 35%。");
    }

    #[test]
    fn permission_denial_is_explicit_and_stops_requests() {
        let dir = tempfile::tempdir().unwrap();
        let backend = Arc::new(FakeBackend::default());
        backend.set(PermissionStatus::Denied, PermissionStatus::Granted, true);
        let reminders = Reminders::new(dir.path(), backend.clone());
        reminders.deliver(
            &[window(
                "p1",
                "weekly",
                "week",
                50.0,
                "2026-12-01T18:00:00Z",
                false,
                None,
            )],
            || at(2026, 12, 1, 12),
            &|_| {},
        );
        assert_eq!(backend.counts(), (0, 0));
        assert_eq!(reminders.settings().permission, "denied");
    }

    #[test]
    fn unknown_permission_never_prompts_or_claims_denial() {
        let dir = tempfile::tempdir().unwrap();
        let backend = Arc::new(FakeBackend::default());
        backend.set(PermissionStatus::Unknown, PermissionStatus::Denied, true);
        let reminders = Reminders::new(dir.path(), backend.clone());
        reminders.deliver(
            &[window(
                "p1",
                "weekly",
                "week",
                50.0,
                "2026-12-01T18:00:00Z",
                false,
                None,
            )],
            || at(2026, 12, 1, 12),
            &|_| {},
        );
        assert_eq!(backend.counts(), (0, 0));
        assert_eq!(reminders.settings().permission, "unknown");
    }

    #[test]
    fn opt_out_during_prompt_prevents_delivery() {
        let dir = tempfile::tempdir().unwrap();
        let backend = Arc::new(FakeBackend::default());
        backend.set(
            PermissionStatus::NotDetermined,
            PermissionStatus::Granted,
            true,
        );
        let reminders = Reminders::new(dir.path(), backend.clone());
        let writer = reminders.clone();
        *backend.on_request.lock().unwrap() = Some(Box::new(move || {
            writer
                .set_settings(ReminderSettings {
                    enabled: false,
                    ..Default::default()
                })
                .unwrap();
        }));
        let windows = [window(
            "p1",
            "weekly",
            "week",
            50.0,
            "2026-12-01T18:00:00Z",
            false,
            None,
        )];
        reminders.deliver(&windows, || at(2026, 12, 1, 12), &|_| {});
        assert_eq!(backend.counts(), (0, 1));
        assert!(reminders.sent().is_empty());
    }

    #[test]
    fn prompt_result_is_read_from_os_and_only_granted_sends() {
        let windows = [window(
            "p1",
            "weekly",
            "week",
            50.0,
            "2026-12-01T18:00:00Z",
            false,
            None,
        )];
        for (result, permission, sends) in [
            (PermissionStatus::Unknown, "unknown", 0),
            (PermissionStatus::Denied, "denied", 0),
            (PermissionStatus::Granted, "granted", 1),
        ] {
            let dir = tempfile::tempdir().unwrap();
            let backend = Arc::new(FakeBackend::default());
            backend.set(PermissionStatus::NotDetermined, result, true);
            let reminders = Reminders::new(dir.path(), backend.clone());
            let updates = std::cell::RefCell::new(Vec::new());
            reminders.deliver(&windows, || at(2026, 12, 1, 12), &|status| {
                updates.borrow_mut().push(status)
            });
            assert_eq!(backend.counts(), (sends, 1));
            assert_eq!(reminders.sent().len(), sends);
            assert_eq!(reminders.settings().permission, permission);
            if result == PermissionStatus::Unknown {
                assert!(updates.borrow().is_empty());
            } else {
                assert_eq!(*updates.borrow(), [permission]);
            }
        }
    }

    #[test]
    fn observation_can_age_out_during_prompt() {
        let dir = tempfile::tempdir().unwrap();
        let backend = Arc::new(FakeBackend::default());
        backend.set(
            PermissionStatus::NotDetermined,
            PermissionStatus::Granted,
            true,
        );
        let reminders = Reminders::new(dir.path(), backend.clone());
        let windows = [window(
            "p1",
            "weekly",
            "week",
            50.0,
            "2026-12-01T18:00:00Z",
            false,
            None,
        )];
        let clock = Arc::new(std::sync::atomic::AtomicI64::new(at(2026, 12, 1, 12)));
        let prompt_clock = clock.clone();
        use std::sync::atomic::Ordering::Relaxed;
        *backend.on_request.lock().unwrap() = Some(Box::new(move || {
            prompt_clock.fetch_add(21 * 60 * 1000, Relaxed);
        }));
        reminders.deliver(&windows, || clock.load(Relaxed), &|_| {});
        assert_eq!(backend.counts(), (0, 1));
        assert!(reminders.sent().is_empty());
    }

    #[test]
    fn bounded_history_round_trips_and_keeps_preferences() {
        let dir = tempfile::tempdir().unwrap();
        let backend = Arc::new(FakeBackend::default());
        let reminders = Reminders::new(dir.path(), backend.clone());
        reminders
            .set_settings(ReminderSettings {
                enabled: false,
                hours_before: 42,
                ..Default::default()
            })
            .unwrap();
        let now = now_ms();
        let records: Vec<_> = (0..250)
            .map(|i| ReminderRecord {
                provider: format!("p{i:03}"),
                window: "测\\\"".repeat(40),
                resets_at: "2026-12-01T18:00:00Z".into(),
                notified_at_ms: now - (249 - i),
            })
            .collect();
        reminders.record_sent(records.clone()).unwrap();
        let raw = fs::read(dir.path().join(REMINDERS_FILE)).unwrap();
        assert!(
            raw.len() <= REMINDERS_FILE_LIMIT,
            "wrote {} bytes",
            raw.len()
        );
        let reloaded = Reminders::new(dir.path(), backend);
        assert!(!reloaded.settings().enabled);
        assert_eq!(reloaded.settings().hours_before, 42);
        let mut retained = reloaded.sent();
        retained.sort_by_key(|record| record.notified_at_ms);
        assert!(retained.len() > 1 && retained.len() < records.len());
        assert_eq!(retained, records[records.len() - retained.len()..]);
    }

    #[test]
    fn malformed_record_does_not_reset_preferences_or_valid_history() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join(REMINDERS_FILE);
        let valid = ReminderRecord {
            provider: "p1".into(),
            window: "weekly".into(),
            resets_at: "2026-12-01T18:00:00Z".into(),
            notified_at_ms: now_ms(),
        };
        let raw = serde_json::json!({"settings":{"enabled":false,"hours_before":42}, "sent":[{"provider":42}, valid]});
        fs::write(path, serde_json::to_vec(&raw).unwrap()).unwrap();
        let reminders = Reminders::new(dir.path(), Arc::new(FakeBackend::default()));
        assert!(!reminders.settings().enabled);
        assert_eq!(reminders.settings().hours_before, 42);
        assert_eq!(reminders.sent(), vec![valid]);
    }

    #[test]
    fn only_a_committed_send_records_dedupe() {
        let dir = tempfile::tempdir().unwrap();
        let backend = Arc::new(FakeBackend::default());
        backend.set(PermissionStatus::Granted, PermissionStatus::Granted, false);
        let reminders = Reminders::new(dir.path(), backend.clone());
        let now = at(2026, 12, 1, 12);
        reminders.deliver(
            &[window(
                "p1",
                "weekly",
                "week",
                50.0,
                "2026-12-01T18:00:00Z",
                false,
                None,
            )],
            || now,
            &|_| {},
        );
        assert_eq!(backend.counts(), (1, 0));
        assert!(reminders.sent().is_empty());
    }

    #[test]
    fn record_write_failure_keeps_dedup_and_retries() {
        let dir = tempfile::tempdir().unwrap();
        let backend = Arc::new(FakeBackend::default());
        let reminders = Reminders::new(dir.path(), backend);
        let record = ReminderRecord {
            provider: "p1".into(),
            window: "weekly".into(),
            resets_at: "2026-12-01T18:00:00Z".into(),
            notified_at_ms: now_ms(),
        };
        fs::set_permissions(dir.path(), fs::Permissions::from_mode(0o500)).unwrap();
        assert_eq!(reminders.record_sent(vec![record.clone()]), Err(Code::Io));
        assert_eq!(reminders.sent().len(), 1);
        fs::set_permissions(dir.path(), fs::Permissions::from_mode(0o700)).unwrap();
        reminders
            .retry_pending()
            .expect("retry after permission restored");
        let reloaded = Reminders::new(dir.path(), Arc::new(FakeBackend::default()));
        assert_eq!(reloaded.sent(), vec![record]);
    }

    #[test]
    fn interleaved_settings_and_records_keep_both_after_reload() {
        let dir = tempfile::tempdir().unwrap();
        let reminders = Arc::new(Reminders::new(dir.path(), Arc::new(FakeBackend::default())));
        let settings = ReminderSettings {
            hours_before: 24,
            ..Default::default()
        };
        let writer = reminders.clone();
        let settings_thread = std::thread::spawn(move || {
            for _ in 0..20 {
                writer.set_settings(settings.clone()).unwrap();
            }
        });
        let recorder = reminders.clone();
        let now = now_ms();
        let records_thread = std::thread::spawn(move || {
            for index in 0..20 {
                recorder
                    .record_sent(vec![ReminderRecord {
                        provider: format!("p{index}"),
                        window: "weekly".into(),
                        resets_at: "2026-12-01T18:00:00Z".into(),
                        notified_at_ms: now,
                    }])
                    .unwrap();
            }
        });
        settings_thread.join().unwrap();
        records_thread.join().unwrap();
        let reloaded = Reminders::new(dir.path(), Arc::new(FakeBackend::default()));
        assert_eq!(reloaded.settings().hours_before, 24);
        assert_eq!(reloaded.sent().len(), 20);
        assert_eq!(
            reloaded
                .sent()
                .iter()
                .map(|record| record.provider.clone())
                .collect::<HashSet<_>>()
                .len(),
            20
        );
    }
}
