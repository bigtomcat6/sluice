//! Opt-in DEBUG-only C4 native acceptance instrumentation.
use std::{
    io::Write,
    os::unix::fs::{MetadataExt, OpenOptionsExt},
    sync::Arc,
};
use tauri::Manager;

pub struct Probe {
    guard: crate::c4_trial::Guard,
    mode: String,
    lock: std::sync::Mutex<()>,
    native_busy: Arc<std::sync::atomic::AtomicBool>,
    native_failed: std::sync::atomic::AtomicBool,
    c5_injected: std::sync::atomic::AtomicBool,
    service_log_reads: std::sync::atomic::AtomicU64,
}

fn allowed(identifier: &str, mode: Option<&str>, guard: bool, other: bool) -> bool {
    identifier == "local.modelrouter.gui.c3-runtime"
        && matches!(mode, Some("workflow" | "stress" | "c5" | "c8"))
        && guard
        && !other
}

fn other() -> bool {
    [
        "GUI_G0_PROBE",
        "VITE_GUI_G0_PROBE",
        "GUI_G1_PROBE",
        "VITE_GUI_G1_PROBE",
        "GUI_G2_PROBE",
        "VITE_GUI_G2_PROBE",
        "GUI_C3_PROBE",
        "VITE_GUI_C3_PROBE",
        "VITE_GUI_C4_ACCEPTANCE",
    ]
    .iter()
    .any(|key| std::env::var_os(key).is_some())
}

pub fn prepare(
    app: &tauri::App,
    guard: Option<&crate::c4_trial::Guard>,
) -> Result<(), &'static str> {
    if std::env::var_os("GUI_C4_ACCEPTANCE").is_none() {
        return Ok(());
    }
    let mode = std::env::var("GUI_C4_ACCEPTANCE").map_err(|_| "probe_disabled")?;
    if !allowed(
        &app.config().identifier,
        Some(&mode),
        guard.is_some(),
        other(),
    ) {
        return Err("probe_disabled");
    }
    let guard = guard.ok_or("probe_disabled")?.clone();
    let root = guard.acceptance_root().map_err(|_| "probe_disabled")?;
    if mode == "c8"
        && (std::env::var("MODELROUTER_AUTOSTART_TEST").as_deref() != Ok("1")
            || std::env::var_os("MODELROUTER_OPENCODE_CONFIG_DIR").map(std::path::PathBuf::from)
                != Some(root.join("opencode-config")))
    {
        return Err("probe_disabled");
    }
    app.manage(Probe {
        guard,
        mode,
        lock: std::sync::Mutex::new(()),
        native_busy: Arc::new(std::sync::atomic::AtomicBool::new(false)),
        native_failed: std::sync::atomic::AtomicBool::new(false),
        c5_injected: std::sync::atomic::AtomicBool::new(false),
        service_log_reads: std::sync::atomic::AtomicU64::new(0),
    });
    app.add_capability(
        r#"{"identifier":"c4-probe","windows":["main"],"permissions":["allow-c4-probe"]}"#,
    )
    .map_err(|_| "probe_disabled")?;
    Ok(())
}

#[derive(Debug, serde::Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum Checkpoint {
    NativeView,
    Ready,
    EightSessions,
    SelectionConfirmed,
    Migration,
    SharedStagger,
    PacketsContinuous,
    PacketObserverStarted,
    PacketObserverFailed,
    TableDrawerFilterTooltip,
    OldEdgeGone,
    TtlFormSaved,
    TtlPrimed,
    CacheExpired,
    Metrics,
    Narrow,
    Wide,
    ReduceMotionNeed,
    Reduced,
    RestoreMotionNeed,
    MotionRestored,
    StressReady,
    StressComplete,
    ProbeComplete,
    Failed,
    C5Ready,
    C5CreateAttributes,
    C5EditAttributes,
    C5LowercaseNative,
    C5NativeInputUnavailable,
    C5NativeDispatchFailed,
    C5NativeUntrusted,
    C5NativeValueMismatch,
    C5NativeBlurMismatch,
    C5LinkCreated,
    C5CredentialsAbsent,
    C5WarningChinese,
    C5NavigationClear,
    C5Replacement,
    C5AutoClear,
    C5Complete,
    C8Ready,
    C8Confirmations,
    C8Opencode,
    C8Autostart,
    C8Layout,
    C8Complete,
}

#[derive(Debug, serde::Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum C8Shot {
    Ready,
    StopConfirm,
    RestartConfirm,
    OpencodePreview,
    OpencodeWritten,
    Autostart,
    Narrow,
    Logs,
    Health,
    Failed,
}

#[derive(Debug, serde::Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum C8Stage {
    ExternalInflight,
    StopInflight,
    RestartInflight,
    TrayStop,
    TrayRestart,
    Opencode,
    Autostart,
    Layout,
    Logs,
}

#[derive(Debug, serde::Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum C8Edge {
    Enter,
    Return,
    Failed,
}

#[derive(Debug, serde::Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum C8LogsSample {
    BeforeRefresh,
    AfterRefresh,
    AfterIdle,
}

fn count_command(counter: &std::sync::atomic::AtomicU64, command: &str, admitted: bool) {
    if admitted && command == "service_logs" {
        counter.fetch_add(1, std::sync::atomic::Ordering::SeqCst);
    }
}

// DEBUG invoke-handler observation only; never inspect arguments or change dispatch.
pub fn observe_command(app: &tauri::AppHandle, command: &str) {
    if command != "service_logs" {
        return;
    }
    let Some(probe) = app.try_state::<Probe>() else {
        return;
    };
    let admitted = probe.mode == "c8"
        && current_guard(
            app,
            &Action::C8Logs {
                sample: C8LogsSample::BeforeRefresh,
            },
        )
        .is_ok();
    count_command(&probe.service_log_reads, command, admitted);
}

#[derive(Debug, serde::Deserialize, serde::Serialize, Clone, Copy)]
#[serde(rename_all = "snake_case")]
pub enum InputField {
    LinkId,
    ModelId,
    ProviderId,
    BaseUrl,
    Upstream,
    Reference,
}
impl InputField {
    fn text(self) -> &'static str {
        match self {
            Self::LinkId => "c5-link",
            Self::ModelId => "c5-model",
            Self::ProviderId => "c5-provider",
            Self::BaseUrl => "http://127.0.0.1:18921/v1",
            Self::Upstream => "c5-upstream",
            Self::Reference => "c5-ref",
        }
    }
}

#[derive(Debug, serde::Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum Metric {
    SummaryHit,
    SummaryTps,
    SummarySessions,
    SummaryInflight,
    BuildHit,
    BuildTps,
    ImplementerHit,
    ImplementerTps,
    TesterHit,
    TesterTps,
    RouteAHit,
    RouteATps,
    RouteBHit,
    RouteBTps,
    PacketElapsedMs,
    PacketTimelineMs,
    PacketSnapshots,
    PacketSeenRequests,
    PacketMaxLifetimeMs,
    PacketNodeDetached,
    PacketNodeDetachedInflight,
    PacketNaturalCompletions,
    PacketRequestUnobserved,
    PacketAnimationMissing,
    PacketAnimationIdentity,
    PacketFreshSeq,
    PacketTimelineAdvanceMs,
    RenderMs,
    FrameCount,
    FrameMaxMs,
    FrameMeanMs,
    DotCount,
    PacketCount,
    RouteCount,
    TableCount,
    C8ExternalPid,
    C8InnerWidth,
    C8InnerHeight,
    C8Dpr,
    C8LightCount,
    C8LabelCount,
    C8HiddenBits,
    C8ColorBits,
    C8Color0,
    C8Color1,
    C8Color2,
    C8ExpectedColor0,
    C8ExpectedColor1,
    C8ExpectedColor2,
    C8EntryTop,
    C8EntryBottom,
    C8ViewportOk,
    C8LabelsOk,
    C8ColorsOk,
    C8BottomOk,
    C8FocusOk,
    C8LogsBeforeRefresh,
    C8LogsAfterRefresh,
    C8LogsAfterIdle,
}
impl Metric {
    fn c8(&self) -> bool {
        matches!(
            self,
            Self::C8ExternalPid
                | Self::C8InnerWidth
                | Self::C8InnerHeight
                | Self::C8Dpr
                | Self::C8LightCount
                | Self::C8LabelCount
                | Self::C8HiddenBits
                | Self::C8ColorBits
                | Self::C8EntryTop
                | Self::C8Color0
                | Self::C8Color1
                | Self::C8Color2
                | Self::C8ExpectedColor0
                | Self::C8ExpectedColor1
                | Self::C8ExpectedColor2
                | Self::C8EntryBottom
                | Self::C8ViewportOk
                | Self::C8LabelsOk
                | Self::C8ColorsOk
                | Self::C8BottomOk
                | Self::C8FocusOk
                | Self::C8LogsBeforeRefresh
                | Self::C8LogsAfterRefresh
                | Self::C8LogsAfterIdle
        )
    }
}

#[derive(Debug, serde::Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum WorkloadStage {
    Pause,
    Prime,
    Continue,
    Resume,
}
impl WorkloadStage {
    fn text(&self) -> &'static str {
        match self {
            Self::Pause => "pause",
            Self::Prime => "prime",
            Self::Continue => "continue",
            Self::Resume => "resume",
        }
    }
}
#[derive(Debug, serde::Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum WorkloadStatus {
    Paused,
    Primed,
    Continued,
    Running,
}
impl WorkloadStatus {
    fn text(&self) -> &'static str {
        match self {
            Self::Paused => "paused",
            Self::Primed => "primed",
            Self::Continued => "continued",
            Self::Running => "running",
        }
    }

    pub(super) fn matches(
        &self,
        guard: &crate::c4_trial::Guard,
        root: &std::path::Path,
    ) -> Result<bool, &'static str> {
        let raw = guard
            .read(&root.join("acceptance.status"), 32)
            .map_err(|_| "io")?;
        let text = std::str::from_utf8(&raw).map_err(|_| "io")?;
        if text == "failed" {
            return Err("workload_failed");
        }
        Ok(text == self.text())
    }
}

#[derive(serde::Deserialize)]
#[serde(tag = "kind", rename_all = "snake_case", deny_unknown_fields)]
pub enum Action {
    C8Logs {
        sample: C8LogsSample,
    },
    C8Trace {
        stage: C8Stage,
        edge: C8Edge,
    },
    C8Capture {
        shot: C8Shot,
    },
    C8Narrow {},
    C8Viewport {
        width: u32,
        height: u32,
        scale: f64,
    },
    C8TrayStop {},
    C8TrayRestart {},
    NativeInput {
        field: InputField,
    },
    Report {
        step: Checkpoint,
        ok: bool,
    },
    Measure {
        metric: Metric,
        value: f64,
        sequence: String,
    },
    SetNarrow {},
    SetWide {},
    Workload {
        stage: WorkloadStage,
    },
    WorkloadStatus {
        stage: WorkloadStatus,
    },
    Quit {},
}
fn finite(n: f64) -> bool {
    n.is_finite() && (0.0..=1_000_000_000_000.0).contains(&n)
}
impl Action {
    fn after_native_failure(&self, failed: bool) -> bool {
        !failed
            || matches!(self, Self::Report { ok: false, .. })
            || matches!(
                self,
                Self::C8Trace {
                    edge: C8Edge::Failed,
                    ..
                }
            )
    }
    fn permitted(&self, mode: &str) -> bool {
        let c8_action = matches!(
            self,
            Self::C8Capture { .. }
                | Self::C8Logs { .. }
                | Self::C8Trace { .. }
                | Self::C8Narrow {}
                | Self::C8Viewport { .. }
                | Self::C8TrayStop {}
                | Self::C8TrayRestart {}
        ) || matches!(
            self,
            Self::Report {
                step: Checkpoint::C8Ready
                    | Checkpoint::C8Confirmations
                    | Checkpoint::C8Opencode
                    | Checkpoint::C8Autostart
                    | Checkpoint::C8Layout
                    | Checkpoint::C8Complete,
                ..
            }
        ) || matches!(self, Self::Measure { metric, .. } if metric.c8());
        if mode == "c8" {
            return c8_action
                || matches!(
                    self,
                    Self::SetWide {}
                        | Self::Report {
                            step: Checkpoint::Failed | Checkpoint::ProbeComplete,
                            ..
                        }
                );
        }
        if c8_action {
            return false;
        }
        let c5_report = matches!(
            self,
            Self::Report {
                step: Checkpoint::C5Ready
                    | Checkpoint::C5CreateAttributes
                    | Checkpoint::C5EditAttributes
                    | Checkpoint::C5LowercaseNative
                    | Checkpoint::C5NativeInputUnavailable
                    | Checkpoint::C5NativeDispatchFailed
                    | Checkpoint::C5NativeUntrusted
                    | Checkpoint::C5NativeValueMismatch
                    | Checkpoint::C5NativeBlurMismatch
                    | Checkpoint::C5LinkCreated
                    | Checkpoint::C5CredentialsAbsent
                    | Checkpoint::C5WarningChinese
                    | Checkpoint::C5NavigationClear
                    | Checkpoint::C5Replacement
                    | Checkpoint::C5AutoClear
                    | Checkpoint::C5Complete,
                ..
            }
        );
        if mode == "c5" {
            c5_report
                || matches!(
                    self,
                    Self::NativeInput { .. }
                        | Self::Report {
                            step: Checkpoint::Failed | Checkpoint::ProbeComplete,
                            ..
                        }
                )
        } else {
            !c5_report && !matches!(self, Self::NativeInput { .. })
        }
    }
    fn valid(&self) -> bool {
        match self {
            Self::Measure {
                value,
                sequence,
                metric,
            } => {
                (finite(*value)
                    || matches!(metric, Metric::C8EntryTop | Metric::C8EntryBottom)
                        && value.is_finite()
                        && (-10000.0..=10000.0).contains(value))
                    && sequence
                        .parse::<u64>()
                        .is_ok_and(|n| sequence == &n.to_string())
            }
            Self::C8Viewport {
                width,
                height,
                scale,
            } => {
                *width > 0
                    && *width <= 10000
                    && *height > 0
                    && *height <= 10000
                    && scale.is_finite()
                    && (0.5..=8.0).contains(scale)
            }
            _ => true,
        }
    }
}
fn report(step: Checkpoint, ok: bool) {
    let at = std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .unwrap_or_default()
        .as_millis();
    eprintln!("C4 step={step:?} ok={ok} at_ms={at}");
}

#[tauri::command]
pub async fn c4_probe(app: tauri::AppHandle, action: Action) -> Result<bool, &'static str> {
    if let Some(probe) = app.try_state::<Probe>() {
        if !action.after_native_failure(
            probe
                .native_failed
                .load(std::sync::atomic::Ordering::SeqCst),
        ) {
            return Err("native_trial_aborted");
        }
    }
    if let Action::C8Viewport {
        width,
        height,
        scale,
    } = action
    {
        current_guard(&app, &action)?;
        let window = app.get_webview_window("main").ok_or("io")?;
        let (tx, rx) = tokio::sync::oneshot::channel();
        let handle = app.clone();
        window.with_webview(move |native| {
            let result = current_guard(&handle, &Action::C8Viewport { width, height, scale }).map(|_| unsafe {
                // Own live WKWebView on main; with an overlay titlebar it fills the window,
                // so its bounds (not safeAreaRect) are the page viewport.
                use objc2::{msg_send, runtime::AnyObject};
                use objc2_foundation::NSRect;
                let view = native.inner().cast::<AnyObject>();
                let ns: *mut AnyObject = msg_send![view, window];
                let frame: NSRect = msg_send![ns, frame];
                let content: NSRect = msg_send![ns, contentRectForFrameRect: frame];
                let layout: NSRect = msg_send![ns, contentLayoutRect];
                let bounds: NSRect = msg_send![view, bounds];
                let safe: NSRect = msg_send![view, safeAreaRect];
                let native_scale: f64 = msg_send![ns, backingScaleFactor];
                eprintln!("C8 geometry frame_w={} frame_h={} content_w={} content_h={} wk_w={} wk_h={} safe_w={} safe_h={} layout_w={} layout_h={} scale={} outer_px_w={} outer_px_h={} client_px_w={} client_px_h={}",
                    frame.size.width,frame.size.height,content.size.width,content.size.height,
                    bounds.size.width,bounds.size.height,safe.size.width,safe.size.height,
                    layout.size.width,layout.size.height,native_scale,
                    frame.size.width*native_scale,frame.size.height*native_scale,
                    bounds.size.width*native_scale,bounds.size.height*native_scale);
                frame.size.width == 640.0 && frame.size.height == 600.0 && native_scale == scale
                    && f64::from(width) == bounds.size.width
                    && f64::from(height) == bounds.size.height
            });
            let _ = tx.send(result);
        }).map_err(|_| "io")?;
        return tokio::time::timeout(std::time::Duration::from_secs(2), rx)
            .await
            .map_err(|_| "geometry_timeout")?
            .map_err(|_| "geometry_channel")?;
    }
    // Native dispatch must not block the main thread or hold a mutex across await.
    if let Action::NativeInput { field } = action {
        let busy = {
            let probe = app.try_state::<Probe>().ok_or("probe_disabled")?;
            let _lock = probe.lock.lock().map_err(|_| "io")?;
            current_guard(&app, &action)?;
            probe.native_busy.clone()
        };
        let result = guarded_native_input(&app, field, busy).await;
        if result.is_err() {
            abort_native_trial(&app, true);
        }
        return result.map(|()| true);
    }
    if matches!(action, Action::C8TrayStop {} | Action::C8TrayRestart {}) {
        {
            let probe = app.try_state::<Probe>().ok_or("probe_disabled")?;
            let _lock = probe.lock.lock().map_err(|_| "io")?;
            current_guard(&app, &action)?;
        }
        let item = if matches!(action, Action::C8TrayRestart {}) {
            crate::g2_probe::Item::Restart
        } else {
            crate::g2_probe::Item::Stop
        };
        let handle = app.clone();
        // No Probe mutex across a native dispatch/await, and no blocking receive
        // on Tokio's IPC worker. c8_menu bounds its owned main-thread request.
        let result = tokio::task::spawn_blocking(move || {
            current_guard(&handle, &action)?;
            crate::g2_probe::c8_menu(&handle, item)
        })
        .await
        .map_err(|_| "menu_worker")
        .and_then(|r| r);
        if result.is_err() {
            app.state::<Probe>()
                .native_failed
                .store(true, std::sync::atomic::Ordering::SeqCst);
            report(Checkpoint::Failed, false);
        }
        return result.map(|()| true);
    }
    let probe = app.try_state::<Probe>().ok_or("probe_disabled")?;
    let _lock = probe.lock.lock().map_err(|_| "io")?;
    current_guard(&app, &action)?;
    let mode = std::env::var("GUI_C4_ACCEPTANCE").map_err(|_| "probe_disabled")?;
    let root = probe
        .guard
        .acceptance_root()
        .map_err(|_| "probe_disabled")?;
    match action {
        Action::C8Logs { sample } => {
            let (metric, expected) = match sample {
                C8LogsSample::BeforeRefresh => (Metric::C8LogsBeforeRefresh, 0),
                C8LogsSample::AfterRefresh => (Metric::C8LogsAfterRefresh, 1),
                C8LogsSample::AfterIdle => (Metric::C8LogsAfterIdle, 1),
            };
            let count = probe
                .service_log_reads
                .load(std::sync::atomic::Ordering::SeqCst);
            let at = std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .map_err(|_| "io")?
                .as_millis();
            eprintln!("C4 metric={metric:?} value={count} sequence=0 at_ms={at}");
            return Ok(count == expected);
        }
        Action::C8Trace { stage, edge } => {
            eprintln!("C8 stage={stage:?} edge={edge:?}");
        }
        Action::C8Capture { shot } => {
            let window = app.get_webview_window("main").ok_or("io")?;
            let id = window.ns_window().map_err(|_| "io")?;
            // The pointer comes only from this guarded trial's own main NSWindow.
            let number: isize =
                unsafe { objc2::msg_send![id.cast::<objc2::runtime::AnyObject>(), windowNumber] };
            let path = root.join("logs").join(format!("c8-{shot:?}.png"));
            // Reserve one private, non-linked leaf; never overwrite an unrelated capture.
            std::fs::OpenOptions::new()
                .write(true)
                .create_new(true)
                .mode(0o600)
                .custom_flags(libc::O_NOFOLLOW)
                .open(&path)
                .map_err(|_| "io")?;
            let status = std::process::Command::new("/usr/sbin/screencapture")
                .args(["-x", "-o", "-l", &number.to_string()])
                .arg(&path)
                .status()
                .map_err(|_| "capture_unavailable")?;
            if !status.success()
                || probe
                    .guard
                    .read(&path, 8 * 1024 * 1024)
                    .map_err(|_| "capture_unavailable")?
                    .len()
                    < 100
            {
                // No reserved leaf may later read as a retained screenshot.
                let _ = std::fs::remove_file(&path);
                return Err("capture_unavailable");
            }
        }
        Action::C8Narrow {} => {
            app.get_webview_window("main")
                .ok_or("io")?
                .set_size(tauri::LogicalSize::new(640, 600))
                .map_err(|_| "io")?;
        }
        Action::C8Viewport { .. } => unreachable!(),
        Action::C8TrayStop {} | Action::C8TrayRestart {} | Action::NativeInput { .. } => {
            unreachable!()
        }
        Action::Report { step, ok } => {
            report(step, ok);
            if mode == "c5" && !ok {
                abort_native_trial(&app, false);
            }
        }
        Action::Measure {
            metric,
            value,
            sequence,
        } => {
            let at = std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .map_err(|_| "io")?
                .as_millis();
            eprintln!("C4 metric={metric:?} value={value} sequence={sequence} at_ms={at}");
        }
        Action::SetNarrow {} | Action::SetWide {} => {
            let size = if matches!(action, Action::SetNarrow {}) {
                (700, 700)
            } else {
                (1100, 800)
            };
            app.get_webview_window("main")
                .ok_or("io")?
                .set_size(tauri::LogicalSize::new(size.0, size.1))
                .map_err(|_| "io")?;
        }
        Action::Workload { stage } => {
            if mode != "workflow" {
                return Err("probe_disabled");
            }
            let path = root.join("acceptance.command");
            let meta = crate::paths::open_private(&path)
                .map_err(|_| "io")?
                .metadata()
                .map_err(|_| "io")?;
            if meta.nlink() != 1 {
                return Err("io");
            }
            let temp = root.join("acceptance.command.next");
            let mut file = std::fs::OpenOptions::new()
                .write(true)
                .create_new(true)
                .mode(0o600)
                .custom_flags(libc::O_NOFOLLOW)
                .open(&temp)
                .map_err(|_| "io")?;
            file.write_all(stage.text().as_bytes())
                .and_then(|_| file.sync_all())
                .map_err(|_| "io")?;
            std::fs::rename(temp, path).map_err(|_| "io")?;
        }
        Action::WorkloadStatus { stage } => {
            if mode != "workflow" {
                return Err("probe_disabled");
            }
            return stage.matches(&probe.guard, root);
        }
        Action::Quit {} => {
            let state = app
                .state::<Arc<crate::core::CoreManager>>()
                .state()
                .map_err(|_| "io")?;
            if !matches!(state.kind.as_str(), "none" | "exited") {
                return Err("core_owned");
            }
            crate::core::request_exit(&app);
        }
    }
    Ok(true)
}

fn current_guard(app: &tauri::AppHandle, action: &Action) -> Result<(), &'static str> {
    let probe = app.try_state::<Probe>().ok_or("probe_disabled")?;
    let mode = std::env::var("GUI_C4_ACCEPTANCE").map_err(|_| "probe_disabled")?;
    if !allowed(
        &app.config().identifier,
        Some(&mode),
        mode == probe.mode,
        other(),
    ) || !action.valid()
        || !action.permitted(&mode)
    {
        return Err("probe_disabled");
    }
    probe
        .guard
        .acceptance_root()
        .map_err(|_| "probe_disabled")?;
    let settings = app
        .state::<Arc<crate::settings::SettingsStore>>()
        .get()
        .map_err(|_| "probe_disabled")?;
    probe
        .guard
        .settings(&settings)
        .map_err(|_| "probe_disabled")?;
    Ok(())
}

// Only fixed synthetic characters. No desktop event posting, capture, arbitrary key or modifier API.
fn key_code(byte: u8) -> Option<u16> {
    Some(match byte {
        b'a' => 0,
        b'c' => 8,
        b'd' => 2,
        b'e' => 14,
        b'f' => 3,
        b'h' => 4,
        b'i' => 34,
        b'k' => 40,
        b'l' => 37,
        b'm' => 46,
        b'n' => 45,
        b'o' => 31,
        b'p' => 35,
        b'r' => 15,
        b's' => 1,
        b't' => 17,
        b'u' => 32,
        b'v' => 9,
        b'0' => 29,
        b'1' => 18,
        b'2' => 19,
        b'5' => 23,
        b'7' => 26,
        b'8' => 28,
        b'9' => 25,
        b'-' => 27,
        b'.' => 47,
        b'/' => 44,
        b':' => 41,
        _ => return None,
    })
}

// The pointers are identity receipts only; they are never dereferenced off the AppKit thread.
#[derive(Clone, Copy, PartialEq, Eq)]
struct NativeDestination(usize, usize, usize);

unsafe fn native_destination(
    view: &objc2_web_kit::WKWebView,
) -> Result<NativeDestination, &'static str> {
    use objc2::{msg_send, runtime::AnyObject};
    if msg_send![view, isLoading] {
        return Err("native_document_loading");
    }
    // NSWindow/NSView selectors verified against the installed AppKit bindings; only borrowed objects.
    let window: *mut AnyObject = msg_send![view, window];
    if window.is_null() || !msg_send![window, isKeyWindow] {
        return Err("native_not_key_window");
    }
    let responder: *mut AnyObject = msg_send![window, firstResponder];
    if responder.is_null() {
        return Err("native_not_webview_responder");
    }
    let is_view: bool = msg_send![responder, isKindOfClass: objc2::class!(NSView)];
    if !is_view || !msg_send![responder, isDescendantOf: view] {
        return Err("native_not_webview_responder");
    }
    Ok(NativeDestination(
        view as *const _ as usize,
        window as usize,
        responder as usize,
    ))
}

unsafe fn native_event(
    view: &objc2_web_kit::WKWebView,
    destination: NativeDestination,
    byte: u8,
    down: bool,
) -> Result<(), &'static str> {
    use objc2::{msg_send, runtime::AnyObject};
    use objc2_app_kit::{NSEvent, NSEventModifierFlags, NSEventType};
    use objc2_foundation::{NSPoint, NSString};
    if native_destination(view)? != destination {
        return Err("native_responder_changed");
    }
    let window = destination.1 as *mut AnyObject;
    let number: isize = msg_send![window, windowNumber];
    let code = key_code(byte).ok_or("native_character")?;
    let chars = NSString::from_str(&(byte as char).to_string());
    let flags = if byte == b':' {
        NSEventModifierFlags::Shift
    } else {
        NSEventModifierFlags::empty()
    };
    let kind = if down {
        NSEventType::KeyDown
    } else {
        NSEventType::KeyUp
    };
    let event = NSEvent::keyEventWithType_location_modifierFlags_timestamp_windowNumber_context_characters_charactersIgnoringModifiers_isARepeat_keyCode(
        kind, NSPoint::new(0.0, 0.0), flags, 0.0, number, None, &chars, &chars, false, code
    ).ok_or("native_event_unavailable")?;
    let _: () = msg_send![window, sendEvent: &*event];
    Ok(())
}

async fn dom_guard(
    window: &tauri::WebviewWindow,
    phase: &'static str,
    field: InputField,
    token: u64,
    index: usize,
) -> Result<bool, &'static str> {
    let script = format!(
        "({})({phase:?},{},{token:?},{index})",
        include_str!("../../src/dev/c5-native-guard.js"),
        serde_json::to_string(&field).map_err(|_| "io")?
    );
    let (tx, rx) = tokio::sync::oneshot::channel();
    let tx = std::sync::Mutex::new(Some(tx));
    window
        .eval_with_callback(script, move |value| {
            if let Ok(mut tx) = tx.lock() {
                if let Some(tx) = tx.take() {
                    let _ = tx.send(value == "true");
                }
            }
        })
        .map_err(|_| "native_destination")?;
    tokio::time::timeout(std::time::Duration::from_secs(1), rx)
        .await
        .map_err(|_| "native_dispatch_timeout")?
        .map_err(|_| "io")
}

fn abort_native_trial(app: &tauri::AppHandle, dispatch_failed: bool) {
    if let Some(probe) = app.try_state::<Probe>() {
        if probe
            .native_failed
            .swap(true, std::sync::atomic::Ordering::SeqCst)
        {
            return;
        }
    }
    if dispatch_failed {
        report(Checkpoint::C5NativeDispatchFailed, false);
        report(Checkpoint::C5NativeInputUnavailable, false);
    }
    report(Checkpoint::Failed, false);
    // Destroy only this Guard-admitted trial's own main WebView. Requesting
    // teardown is not a key-queue-drain receipt; the tester must observe closure.
    let requested = app
        .get_webview_window("main")
        .is_some_and(|window| window.destroy().is_ok());
    eprintln!("C5 teardown_required=true teardown_requested={requested}");
}

struct NativeFlight<F: FnOnce()> {
    active: Arc<std::sync::atomic::AtomicBool>,
    busy: Arc<std::sync::atomic::AtomicBool>,
    abort: Option<F>,
}
impl<F: FnOnce()> Drop for NativeFlight<F> {
    fn drop(&mut self) {
        self.active
            .store(false, std::sync::atomic::Ordering::SeqCst);
        if let Some(abort) = self.abort.take() {
            abort();
        }
        self.busy.store(false, std::sync::atomic::Ordering::SeqCst);
    }
}

async fn guarded_native_input(
    app: &tauri::AppHandle,
    field: InputField,
    busy: Arc<std::sync::atomic::AtomicBool>,
) -> Result<(), &'static str> {
    use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
    // Offline protocol gates verified; actual WK proof remains tester-pending.
    // This is not absolute fresh-document confinement or native queue drainage.
    const OFFLINE_TEXT_EFFECT_GATES_VERIFIED: bool = true;
    if !OFFLINE_TEXT_EFFECT_GATES_VERIFIED {
        return Err("native_destination_unavailable");
    }
    static NEXT: AtomicU64 = AtomicU64::new(1);
    if busy
        .compare_exchange(false, true, Ordering::SeqCst, Ordering::SeqCst)
        .is_err()
    {
        return Err("native_busy");
    }
    let active = Arc::new(AtomicBool::new(true));
    let mut flight = NativeFlight {
        active: active.clone(),
        busy,
        abort: Some(|| abort_native_trial(app, true)),
    };
    let window = app.get_webview_window("main").ok_or("io")?;
    let token = NEXT.fetch_add(1, Ordering::SeqCst);
    let result = tokio::time::timeout(
        std::time::Duration::from_secs(5),
        deliver_text(
            field,
            |phase, index| dom_guard(&window, phase, field, token, index),
            |byte, down, destination| {
                let active = active.clone();
                let window = window.clone();
                async move {
                    let (tx, rx) = tokio::sync::oneshot::channel();
                    let handle = app.clone();
                    let active = active.clone();
                    window
                        .with_webview(move |native| {
                            let result = (|| {
                                if !active.load(Ordering::SeqCst) {
                                    return Err("native_dispatch_timeout");
                                }
                                current_guard(&handle, &Action::NativeInput { field })?;
                                if handle.state::<Probe>().native_failed.load(Ordering::SeqCst) {
                                    return Err("native_trial_aborted");
                                }
                                // SAFETY: only Tauri's own live main WKWebView, on AppKit's thread.
                                unsafe {
                                    let view = &*native.inner().cast::<objc2_web_kit::WKWebView>();
                                    let pinned = match destination {
                                        Some(pinned) => pinned,
                                        None => native_destination(view)?,
                                    };
                                    native_event(view, pinned, byte, down)?;
                                    Ok(pinned)
                                }
                            })();
                            let _ = tx.send(result);
                        })
                        .map_err(|_| "io")?;
                    rx.await.map_err(|_| "io")?
                }
            },
        ),
    )
    .await
    .unwrap_or(Err("native_dispatch_timeout"));
    active.store(false, Ordering::SeqCst);
    let cleanup = dom_guard(
        &window,
        if result.is_ok() { "end" } else { "cancel" },
        field,
        token,
        0,
    )
    .await;
    let result = result.and(cleanup.and_then(|ok| {
        if ok {
            Ok(())
        } else {
            Err("native_destination")
        }
    }));
    // Only accounted success disarms teardown. Errors/drops latch failure before
    // releasing the single-flight lease, never via unconditional JS cleanup.
    if result.is_ok() {
        flight.abort = None;
    }
    result
}

// Platform-independent ordering; the callbacks are the DOM and AppKit boundaries.
async fn deliver_text<G, GF, E, EF>(
    field: InputField,
    mut guard: G,
    mut event: E,
) -> Result<(), &'static str>
where
    G: FnMut(&'static str, usize) -> GF,
    GF: std::future::Future<Output = Result<bool, &'static str>>,
    E: FnMut(u8, bool, Option<NativeDestination>) -> EF,
    EF: std::future::Future<Output = Result<NativeDestination, &'static str>>,
{
    if !guard("begin", 0).await? {
        return Err("native_destination");
    }
    let mut destination = None;
    for (index, byte) in field.text().bytes().enumerate() {
        if !guard("arm", index).await? {
            return Err("native_destination");
        }
        for down in [true, false] {
            if !guard("check", index).await? {
                return Err("native_destination");
            }
            destination = Some(event(byte, down, destination).await?);
        }
        // One character maximum in flight. sendEvent returning is not delivery.
        loop {
            if !guard("check", index).await? {
                return Err("native_destination");
            }
            if guard("ack", index).await? {
                break;
            }
            tokio::time::sleep(std::time::Duration::from_millis(10)).await;
        }
    }
    if guard("settled", 0).await? {
        Ok(())
    } else {
        Err("native_missing_ack")
    }
}

fn claim_injection(mode: &str, claimed: &std::sync::atomic::AtomicBool) -> bool {
    !matches!(mode, "c5" | "c8") || !claimed.swap(true, std::sync::atomic::Ordering::SeqCst)
}

pub fn inject(window: &tauri::WebviewWindow) {
    let Some(probe) = window.try_state::<Probe>() else {
        return;
    };
    if probe
        .native_failed
        .load(std::sync::atomic::Ordering::SeqCst)
    {
        report(Checkpoint::Failed, false);
        return;
    }
    if !allowed(
        &window.app_handle().config().identifier,
        Some(&probe.mode),
        true,
        other(),
    ) || probe.guard.acceptance_root().is_err()
    {
        report(Checkpoint::Failed, false);
        return;
    }
    // A fresh global must not prepare a new baseline for an old in-flight action.
    // This prevents probe replay; it is not a document-start delivery guard.
    if !claim_injection(&probe.mode, &probe.c5_injected) {
        abort_native_trial(window.app_handle(), false);
        return;
    }
    if window
        .with_webview(|native| {
            // SAFETY: Tauri supplies the live WKWebView on its main thread.
            let _view = unsafe { &*native.inner().cast::<objc2_web_kit::WKWebView>() };
            report(Checkpoint::NativeView, true);
        })
        .is_err()
        || window
            .eval(format!(
                "({})({:?}, {})",
                if probe.mode == "c8" {
                    include_str!("../../src/dev/c8-probe.js")
                } else if probe.mode == "c5" {
                    include_str!("../../src/dev/c5-probe.js")
                } else {
                    include_str!("../../src/dev/c4-probe.js")
                },
                probe.mode,
                if probe.mode == "c5" {
                    include_str!("../../src/dev/c5-native-guard.js")
                } else {
                    "undefined"
                }
            ))
            .is_err()
    {
        report(Checkpoint::Failed, false);
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn c8_logs_counts_only_admitted_service_dispatch_never_its_own_query() {
        use std::sync::atomic::{AtomicU64, Ordering::SeqCst};
        let count = AtomicU64::new(0);
        count_command(&count, "service_logs", false);
        count_command(&count, "c4_probe", true);
        count_command(&count, "service_health", true);
        assert_eq!(count.load(SeqCst), 0);
        count_command(&count, "service_logs", true);
        assert_eq!(count.load(SeqCst), 1);
        count_command(&count, "c4_probe", true);
        assert_eq!(count.load(SeqCst), 1);
        count_command(&count, "service_logs", true);
        assert_eq!(
            count.load(SeqCst),
            2,
            "never clamp extra calls to expected counts"
        );
        for sample in ["before_refresh", "after_refresh", "after_idle"] {
            let action: Action =
                serde_json::from_str(&format!(r#"{{"kind":"c8_logs","sample":"{sample}"}}"#))
                    .unwrap();
            assert!(action.valid() && action.permitted("c8"));
            for mode in ["workflow", "stress", "c5"] {
                assert!(!action.permitted(mode));
            }
        }
        for raw in [
            r#"{"kind":"c8_logs","sample":"reset"}"#,
            r#"{"kind":"c8_logs","sample":"after_refresh","count":1}"#,
            r#"{"kind":"c8_logs","sample":"after_refresh","command":"service_logs"}"#,
        ] {
            assert!(serde_json::from_str::<Action>(raw).is_err());
        }
    }

    #[test]
    fn c8_geometry_and_numeric_diagnostics_are_closed_and_bounded() {
        for raw in [
            r#"{"kind":"c8_viewport","width":640,"height":600,"scale":2}"#,
            r#"{"kind":"measure","metric":"c8_entry_top","value":-4,"sequence":"0"}"#,
        ] {
            let action = serde_json::from_str::<Action>(raw).unwrap();
            assert!(action.valid() && action.permitted("c8"));
            assert!(!action.permitted("c5") && !action.permitted("workflow"));
        }
        for raw in [
            r#"{"kind":"c8_viewport","width":640,"height":600,"scale":2,"path":"secret"}"#,
            r#"{"kind":"measure","metric":"arbitrary","value":1,"sequence":"0"}"#,
        ] {
            assert!(serde_json::from_str::<Action>(raw).is_err());
        }
        for raw in [
            r#"{"kind":"c8_viewport","width":0,"height":568,"scale":2}"#,
            r#"{"kind":"c8_viewport","width":640,"height":600,"scale":0}"#,
        ] {
            assert!(!serde_json::from_str::<Action>(raw).unwrap().valid());
        }
    }

    #[test]
    fn c8_is_closed_and_cannot_dispatch_c5_input_workload_or_quit() {
        assert!(allowed(
            "local.modelrouter.gui.c3-runtime",
            Some("c8"),
            true,
            false
        ));
        for raw in [
            r#"{"kind":"native_input","field":"link_id"}"#,
            r#"{"kind":"workload","stage":"pause"}"#,
            r#"{"kind":"quit"}"#,
            r#"{"kind":"report","step":"c5_complete","ok":true}"#,
        ] {
            assert!(!serde_json::from_str::<Action>(raw).unwrap().permitted("c8"));
        }
        for step in [
            "c8_ready",
            "c8_confirmations",
            "c8_opencode",
            "c8_autostart",
            "c8_layout",
            "c8_complete",
        ] {
            let raw = format!(r#"{{"kind":"report","step":"{step}","ok":true}}"#);
            let action = serde_json::from_str::<Action>(&raw).unwrap();
            assert!(action.permitted("c8"));
            for mode in ["workflow", "stress", "c5"] {
                assert!(!action.permitted(mode));
            }
        }
        assert!(serde_json::from_str::<Action>(
            r#"{"kind":"c8_capture","shot":"ready","path":"/arbitrary"}"#
        )
        .is_err());
        let trace = serde_json::from_str::<Action>(
            r#"{"kind":"c8_trace","stage":"tray_stop","edge":"failed"}"#,
        )
        .unwrap();
        assert!(trace.permitted("c8") && trace.after_native_failure(true));
        for mode in ["c5", "workflow", "stress"] {
            assert!(!trace.permitted(mode));
        }
        for raw in [
            r#"{"kind":"c8_trace","stage":"arbitrary","edge":"enter"}"#,
            r#"{"kind":"c8_trace","stage":"tray_stop","edge":"arbitrary"}"#,
            r#"{"kind":"c8_trace","stage":"tray_stop","edge":"enter","text":"secret"}"#,
        ] {
            assert!(serde_json::from_str::<Action>(raw).is_err());
        }
    }

    #[test]
    fn fresh_document_cannot_reinject_c5_and_prepare_a_baseline_for_an_old_action() {
        let injected = std::sync::atomic::AtomicBool::new(false);
        assert!(claim_injection("c5", &injected));
        assert!(!claim_injection("c5", &injected));
        assert!(!claim_injection("c5", &injected));
        for mode in ["workflow", "stress"] {
            assert!(claim_injection(mode, &injected));
            assert!(claim_injection(mode, &injected));
        }
    }

    #[test]
    fn failed_native_trial_allows_failure_receipts_only_never_retry_or_pass() {
        for raw in [
            r#"{"kind":"native_input","field":"link_id"}"#,
            r#"{"kind":"report","step":"c5_complete","ok":true}"#,
            r#"{"kind":"report","step":"probe_complete","ok":true}"#,
            r#"{"kind":"report","step":"c5_lowercase_native","ok":true}"#,
        ] {
            let action = serde_json::from_str::<Action>(raw).unwrap();
            assert!(action.after_native_failure(false));
            assert!(!action.after_native_failure(true));
        }
        let failure =
            serde_json::from_str::<Action>(r#"{"kind":"report","step":"failed","ok":false}"#)
                .unwrap();
        assert!(failure.after_native_failure(true));
    }

    #[test]
    fn dropped_native_future_cancels_pending_closures_and_aborts_before_releasing_flight() {
        use std::sync::atomic::{AtomicBool, Ordering::SeqCst};
        let active = Arc::new(AtomicBool::new(true));
        let busy = Arc::new(AtomicBool::new(true));
        let failed = AtomicBool::new(false);
        let flight = NativeFlight {
            active: active.clone(),
            busy: busy.clone(),
            abort: Some(|| {
                assert!(!active.load(SeqCst));
                assert!(busy.load(SeqCst));
                failed.store(true, SeqCst);
            }),
        };
        drop(flight);
        assert!(failed.load(SeqCst));
        assert!(!busy.load(SeqCst));
        // A fully accounted successful return disarms only the abort callback.
        active.store(true, SeqCst);
        busy.store(true, SeqCst);
        let mut flight = NativeFlight {
            active: active.clone(),
            busy: busy.clone(),
            abort: Some(|| panic!("successful text effects must not abort")),
        };
        flight.abort = None;
        drop(flight);
        assert!(!active.load(SeqCst));
        assert!(!busy.load(SeqCst));
    }

    #[tokio::test]
    async fn focus_or_document_loss_while_waiting_for_ack_stops_before_next_character() {
        let sent = std::sync::atomic::AtomicUsize::new(0);
        let result = deliver_text(
            InputField::LinkId,
            |phase, _| {
                std::future::ready(Ok(
                    phase != "check" || sent.load(std::sync::atomic::Ordering::SeqCst) < 2
                ))
            },
            |_, _, pinned| {
                sent.fetch_add(1, std::sync::atomic::Ordering::SeqCst);
                std::future::ready(Ok(pinned.unwrap_or(NativeDestination(1, 2, 3))))
            },
        )
        .await;
        assert_eq!(result, Err("native_destination"));
        assert_eq!(sent.load(std::sync::atomic::Ordering::SeqCst), 2);
    }

    #[tokio::test]
    async fn text_work_waits_for_each_effect_ack_not_native_send_return() {
        let acked = std::sync::atomic::AtomicUsize::new(0);
        let sent = std::sync::atomic::AtomicUsize::new(0);
        let waiting = std::sync::atomic::AtomicBool::new(false);
        let result = deliver_text(
            InputField::LinkId,
            |phase, index| {
                use std::sync::atomic::Ordering::SeqCst;
                let ok = if phase == "ack" {
                    if waiting.swap(false, SeqCst) {
                        acked.fetch_add(1, SeqCst);
                        true
                    } else {
                        waiting.store(true, SeqCst);
                        false
                    }
                } else if phase == "arm" {
                    index == acked.load(SeqCst)
                } else if phase == "settled" {
                    acked.load(SeqCst) == 7
                } else {
                    true
                };
                std::future::ready(Ok(ok))
            },
            |_, down, pinned| {
                use std::sync::atomic::Ordering::SeqCst;
                if down {
                    assert_eq!(
                        sent.fetch_add(1, SeqCst),
                        acked.load(SeqCst),
                        "a second text event escaped before the first effect ack"
                    );
                }
                std::future::ready(Ok(pinned.unwrap_or(NativeDestination(1, 2, 3))))
            },
        )
        .await;
        assert_eq!(result, Ok(()));
        assert_eq!(acked.load(std::sync::atomic::Ordering::SeqCst), 7);
    }

    #[tokio::test]
    async fn missing_ack_times_out_with_at_most_one_text_event_outstanding() {
        let sent = std::sync::atomic::AtomicUsize::new(0);
        let result = tokio::time::timeout(
            std::time::Duration::from_millis(40),
            deliver_text(
                InputField::LinkId,
                |phase, _| std::future::ready(Ok(!matches!(phase, "ack" | "settled"))),
                |_, down, _| {
                    if down {
                        sent.fetch_add(1, std::sync::atomic::Ordering::SeqCst);
                    }
                    std::future::ready(Ok(NativeDestination(1, 2, 3)))
                },
            ),
        )
        .await;
        assert!(result.is_err());
        assert_eq!(sent.load(std::sync::atomic::Ordering::SeqCst), 1);
    }

    #[tokio::test]
    async fn native_error_stops_without_more_text_or_settlement() {
        let sent = std::sync::atomic::AtomicUsize::new(0);
        let result = deliver_text(
            InputField::LinkId,
            |phase, _| {
                assert_ne!(phase, "settled");
                std::future::ready(Ok(true))
            },
            |_, _, _| {
                sent.fetch_add(1, std::sync::atomic::Ordering::SeqCst);
                std::future::ready(Err("native_responder_changed"))
            },
        )
        .await;
        assert_eq!(result, Err("native_responder_changed"));
        assert_eq!(sent.load(std::sync::atomic::Ordering::SeqCst), 1);
    }

    #[test]
    fn gate_requires_exact_mode_identifier_guard_and_no_other_probe() {
        for mode in ["workflow", "stress", "c5"] {
            assert!(allowed(
                "local.modelrouter.gui.c3-runtime",
                Some(mode),
                true,
                false
            ));
            assert!(!allowed(
                "local.modelrouter.gui.c3-runtime",
                Some(mode),
                false,
                false
            ));
            assert!(!allowed(
                "local.modelrouter.gui.c3-runtime",
                Some(mode),
                true,
                true
            ));
            assert!(!allowed("local.modelrouter.gui", Some(mode), true, false));
        }
        for mode in [None, Some(""), Some("1"), Some("workflow "), Some("exec")] {
            assert!(!allowed(
                "local.modelrouter.gui.c3-runtime",
                mode,
                true,
                false
            ));
        }
    }

    #[test]
    fn c5_native_input_accepts_only_six_closed_fields_without_text_or_keys() {
        for field in [
            "link_id",
            "model_id",
            "provider_id",
            "base_url",
            "upstream",
            "reference",
        ] {
            let raw = format!(r#"{{"kind":"native_input","field":"{field}"}}"#);
            assert!(serde_json::from_str::<Action>(&raw).is_ok(), "{field}");
        }
        for raw in [
            r#"{"kind":"native_input","field":"password"}"#,
            r#"{"kind":"native_input","field":"link_id","text":"arbitrary"}"#,
            r#"{"kind":"native_input","field":"link_id","key":0}"#,
            r#"{"kind":"native_input","field":"link_id","modifiers":1}"#,
            r#"{"kind":"native_input","field":"link_id","selector":"input"}"#,
        ] {
            assert!(serde_json::from_str::<Action>(raw).is_err());
        }
    }

    #[test]
    fn c5_actions_cannot_reach_workload_window_quit_or_c4_reporting() {
        for raw in [
            r#"{"kind":"workload","stage":"pause"}"#,
            r#"{"kind":"workload_status","stage":"running"}"#,
            r#"{"kind":"set_narrow"}"#,
            r#"{"kind":"set_wide"}"#,
            r#"{"kind":"quit"}"#,
            r#"{"kind":"report","step":"eight_sessions","ok":true}"#,
            r#"{"kind":"measure","metric":"summary_hit","value":1,"sequence":"1"}"#,
        ] {
            assert!(!serde_json::from_str::<Action>(raw).unwrap().permitted("c5"));
        }
        for raw in [
            r#"{"kind":"native_input","field":"link_id"}"#,
            r#"{"kind":"report","step":"c5_ready","ok":true}"#,
            r#"{"kind":"report","step":"c5_complete","ok":true}"#,
        ] {
            let action = serde_json::from_str::<Action>(raw).unwrap();
            assert!(action.permitted("c5"));
            for mode in ["workflow", "stress"] {
                assert!(!action.permitted(mode));
            }
        }
        for (field, expected) in [
            (InputField::LinkId, "c5-link"),
            (InputField::ModelId, "c5-model"),
            (InputField::ProviderId, "c5-provider"),
            (InputField::BaseUrl, "http://127.0.0.1:18921/v1"),
            (InputField::Upstream, "c5-upstream"),
            (InputField::Reference, "c5-ref"),
        ] {
            assert_eq!(field.text(), expected);
            assert!(field.text().bytes().all(|b| key_code(b).is_some()));
            assert!(
                field.text().is_ascii() && !field.text().bytes().any(|b| b.is_ascii_uppercase())
            );
        }
    }

    #[test]
    fn actions_and_numeric_reports_are_closed() {
        for step in ["packet_observer_started", "packet_observer_failed"] {
            let raw = format!(r#"{{"kind":"report","step":"{step}","ok":false}}"#);
            assert!(serde_json::from_str::<Action>(&raw).unwrap().valid());
        }
        for metric in [
            "packet_seen_requests",
            "packet_max_lifetime_ms",
            "packet_node_detached",
            "packet_node_detached_inflight",
            "packet_natural_completions",
            "packet_request_unobserved",
            "packet_animation_missing",
            "packet_animation_identity",
            "packet_fresh_seq",
            "packet_timeline_advance_ms",
        ] {
            let raw =
                format!(r#"{{"kind":"measure","metric":"{metric}","value":1,"sequence":"2"}}"#);
            assert!(serde_json::from_str::<Action>(&raw).unwrap().valid());
        }
        for raw in [
            r#"{"kind":"report","step":"ready","ok":true}"#,
            r#"{"kind":"set_narrow"}"#,
            r#"{"kind":"set_wide"}"#,
            r#"{"kind":"workload","stage":"pause"}"#,
            r#"{"kind":"workload_status","stage":"primed"}"#,
            r#"{"kind":"quit"}"#,
            r#"{"kind":"measure","metric":"summary_hit","value":80,"sequence":"18446744073709551615"}"#,
        ] {
            let action: Action = serde_json::from_str(raw).unwrap();
            assert!(action.valid());
        }
        for raw in [
            r#"{"kind":"set_narrow","width":700}"#,
            r#"{"kind":"quit","path":"/bin/sh"}"#,
            r#"{"kind":"eval","script":"x"}"#,
            r#"{"kind":"report","step":"ready","ok":true,"text":"secret"}"#,
            r#"{"kind":"report","step":"anything","ok":true}"#,
            r#"{"kind":"workload","stage":"kill"}"#,
            r#"{"kind":"measure","metric":"secret","value":1,"sequence":"1"}"#,
            r#"{"kind":"measure","metric":"packet_seen_requests","value":1,"sequence":"2","request":"secret"}"#,
            r#"{"kind":"report","step":"packet_observer_failed","ok":false,"error":"secret"}"#,
        ] {
            assert!(serde_json::from_str::<Action>(raw).is_err());
        }
        for (value, sequence) in [
            ("-1", "1"),
            ("1000000000001", "1"),
            ("1", "1e3"),
            ("1", ""),
            ("1", "18446744073709551616"),
            ("1", "01"),
        ] {
            let raw = format!(
                r#"{{"kind":"measure","metric":"frame_max_ms","value":{value},"sequence":"{sequence}"}}"#
            );
            assert!(!serde_json::from_str::<Action>(&raw).unwrap().valid());
        }
        assert!(!finite(f64::NAN));
        assert!(!finite(f64::INFINITY));
    }
}
