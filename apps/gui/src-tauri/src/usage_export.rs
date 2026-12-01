mod csv;
mod sink;

use crate::{
    control::{
        usage::{
            self, Optional, TimeKind, UsageCoverage, UsagePageQuery, UsageQuery, UsageRequestPage,
        },
        ControlClient,
    },
    error::Code,
    opencode_picker::choose_csv_file,
};
use serde::{Deserialize, Serialize};
use std::{
    collections::HashSet,
    fs::File,
    future::Future,
    io::Read,
    path::PathBuf,
    pin::Pin,
    sync::{
        atomic::{AtomicBool, Ordering},
        Arc, Mutex,
    },
    time::{Duration, Instant, SystemTime, UNIX_EPOCH},
};
use tauri::{ipc::Channel, Manager};
use tokio::sync::watch;

const RUN_TIMEOUT: Duration = Duration::from_secs(120);
const PAGE_LIMIT: u16 = 100;

/// Opaque identifiers and temporary names come from the operating system, not
/// from timestamps, paths, query material, or the WebView.
pub(crate) fn random_hex(bytes: usize) -> Result<String, Code> {
    let mut raw = vec![0u8; bytes];
    File::open("/dev/urandom")
        .and_then(|mut file| file.read_exact(&mut raw))
        .map_err(|_| Code::ExportUnavailable)?;
    let mut encoded = String::with_capacity(bytes * 2);
    for byte in raw {
        use std::fmt::Write as _;
        write!(&mut encoded, "{byte:02x}").map_err(|_| Code::Io)?;
    }
    Ok(encoded)
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Deserialize, Serialize)]
#[serde(rename_all = "snake_case")]
pub enum ExportSource {
    List,
    Summary,
}

/// The immutable copy taken by the WebView at export time. This is not a new
/// Core route: it hands the already-observed query identity and read interval
/// to the native pager.
#[derive(Clone, Debug, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
pub struct UsageExportScope {
    pub query: UsageQuery,
    pub query_identity: String,
    pub server_epoch: String,
    pub source: ExportSource,
    pub read_started: String,
    pub read_finished: String,
}

#[derive(Clone, Debug, PartialEq, Eq, Deserialize, Serialize)]
#[serde(tag = "kind", rename_all = "snake_case")]
pub enum ExportStart {
    Started { id: String },
    Cancelled {},
}

#[derive(Clone, Debug, PartialEq, Eq, Deserialize, Serialize)]
#[serde(tag = "kind", rename_all = "snake_case")]
pub enum ExportEvent {
    Reserved { id: String },
    Progress { rows: u64, bytes: u64 },
    Finished { rows: u64, bytes: u64 },
    Cancelled {},
    Error { code: Code },
}

/// Native-only comparison material. It is never serialized, returned to the
/// WebView, logged, or embedded in an error.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ExportIdentity {
    window_label: String,
    core_identity: String,
    server_epoch: String,
    generation: u64,
}

pub(crate) type PickerFuture = Pin<Box<dyn Future<Output = Result<Option<PathBuf>, Code>> + Send>>;

/// Test seam only. Production always uses the fixed `ControlClient::usage_page`
/// adapter; no IPC route or arbitrary transport is exposed.
pub(crate) trait PageSource: Send {
    fn page(
        &mut self,
        query: UsagePageQuery,
        cancel: watch::Receiver<bool>,
    ) -> Pin<Box<dyn Future<Output = Result<UsageRequestPage, Code>> + Send + '_>>;
}

type SourceFactory = Arc<dyn Fn() -> Box<dyn PageSource> + Send + Sync>;

struct ClientPageSource {
    client: ControlClient,
}

impl PageSource for ClientPageSource {
    fn page(
        &mut self,
        query: UsagePageQuery,
        cancel: watch::Receiver<bool>,
    ) -> Pin<Box<dyn Future<Output = Result<UsageRequestPage, Code>> + Send + '_>> {
        Box::pin(self.client.usage_page(query, cancel))
    }
}

struct State {
    revision: u64,
    next_generation: u64,
    active: Option<ExportReservation>,
}

struct ExportReservation {
    id: String,
    identity: ExportIdentity,
    scope: UsageExportScope,
    cancel: watch::Sender<bool>,
    completion: watch::Sender<bool>,
    phase: Phase,
}

enum Phase {
    PendingPicker,
    Running(Option<tauri::async_runtime::JoinHandle<()>>),
}

/// A join handle for exactly the reservation that was cancelled. It never
/// re-cancels or waits for a later reservation.
pub(crate) struct ExportJoin {
    completion: watch::Receiver<bool>,
}

impl ExportJoin {
    pub(crate) async fn wait(mut self) -> Result<(), Code> {
        loop {
            if *self.completion.borrow() {
                return Ok(());
            }
            self.completion.changed().await.map_err(|_| Code::Io)?;
        }
    }
}

#[cfg(test)]
#[derive(Default)]
struct SyncPause {
    entered: tokio::sync::Notify,
    release: tokio::sync::Notify,
}

struct ManagerInner {
    client: ControlClient,
    source_factory: SourceFactory,
    state: Mutex<State>,
    // Serializes the final publication authorization with cancellation and
    // target/epoch invalidation. Slow staging happens outside this lock.
    publication: Mutex<()>,
    changed: watch::Sender<u64>,
    run_timeout: Duration,
    exit_joining: AtomicBool,
    #[cfg(test)]
    sync_pause: Mutex<Option<Arc<SyncPause>>>,
}

#[derive(Clone)]
pub struct UsageExportManager {
    inner: Arc<ManagerInner>,
}

impl UsageExportManager {
    pub fn new(client: ControlClient) -> Self {
        let source_client = client.clone();
        Self {
            inner: Arc::new(ManagerInner {
                client,
                source_factory: Arc::new(move || {
                    Box::new(ClientPageSource {
                        client: source_client.clone(),
                    })
                }),
                state: Mutex::new(State {
                    revision: 0,
                    next_generation: 0,
                    active: None,
                }),
                publication: Mutex::new(()),
                changed: watch::channel(0).0,
                run_timeout: RUN_TIMEOUT,
                exit_joining: AtomicBool::new(false),
                #[cfg(test)]
                sync_pause: Mutex::new(None),
            }),
        }
    }

    #[cfg(test)]
    pub(crate) fn with_test_sources(
        client: ControlClient,
        source_factory: SourceFactory,
        run_timeout: Duration,
    ) -> Self {
        Self {
            inner: Arc::new(ManagerInner {
                client,
                source_factory,
                state: Mutex::new(State {
                    revision: 0,
                    next_generation: 0,
                    active: None,
                }),
                publication: Mutex::new(()),
                changed: watch::channel(0).0,
                run_timeout,
                exit_joining: AtomicBool::new(false),
                #[cfg(test)]
                sync_pause: Mutex::new(None),
            }),
        }
    }

    pub(crate) fn epoch_observer(&self) -> crate::control::IdentityObserver {
        // A weak handle avoids a ControlClient -> observer -> manager ->
        // ControlClient reference cycle; the app-owned manager remains alive
        // for the observation callback.
        let manager = Arc::downgrade(&self.inner);
        Arc::new(move |epoch| {
            if let Some(inner) = manager.upgrade() {
                let manager = UsageExportManager { inner };
                match epoch {
                    Some(epoch) => {
                        let _ = manager.invalidate_epoch(epoch);
                    }
                    None => {
                        let _ = manager.inner.invalidate_target();
                    }
                }
            }
        })
    }

    pub fn has_active(&self) -> bool {
        self.inner
            .state
            .lock()
            .map(|state| state.active.is_some())
            .unwrap_or(true)
    }

    pub(crate) fn begin_exit_join(&self) -> bool {
        self.inner
            .exit_joining
            .compare_exchange(false, true, Ordering::AcqRel, Ordering::Acquire)
            .is_ok()
    }

    pub async fn start(
        &self,
        app: &tauri::AppHandle,
        scope: UsageExportScope,
        channel: Channel<ExportEvent>,
    ) -> Result<ExportStart, Code> {
        let initial = initial_path(app);
        let app = app.clone();
        self.start_with("main", scope, channel, move |cancel| {
            Box::pin(async move { choose_csv_file(&app, initial, cancel).await })
        })
        .await
    }

    pub(crate) async fn start_with<P>(
        &self,
        window_label: &str,
        scope: UsageExportScope,
        channel: Channel<ExportEvent>,
        make_picker: P,
    ) -> Result<ExportStart, Code>
    where
        P: FnOnce(watch::Receiver<bool>) -> PickerFuture,
    {
        validate_scope(&scope)?;
        if window_label != "main" {
            return Err(Code::ExportUnavailable);
        }
        let (id, generation, cancel) = self.reserve(window_label, scope.clone())?;
        if channel
            .send(ExportEvent::Reserved { id: id.clone() })
            .is_err()
        {
            self.finish(&id, generation);
            return Err(Code::ExportUnavailable);
        }
        let picker = make_picker(cancel.clone());
        tokio::pin!(picker);
        let mut picker_cancel = cancel.clone();
        let picked = tokio::select! {
            biased;
            _ = wait_cancelled(&mut picker_cancel) => Err(Code::ExportCancelled),
            result = &mut picker => result,
        };
        match picked {
            Ok(Some(path)) => {
                if !self.matches(&id, generation) || *cancel.borrow() {
                    self.finish(&id, generation);
                    return Ok(ExportStart::Cancelled {});
                }
                if !self.recheck_core_identity(&id, generation)? {
                    self.finish(&id, generation);
                    return Err(Code::ExportUnavailable);
                }
                if !self.start_running(&id, generation, path, cancel, channel) {
                    self.finish(&id, generation);
                    return Ok(ExportStart::Cancelled {});
                }
                Ok(ExportStart::Started { id })
            }
            Ok(None) | Err(Code::ExportCancelled) => {
                self.finish(&id, generation);
                Ok(ExportStart::Cancelled {})
            }
            Err(code) => {
                self.finish(&id, generation);
                Err(code)
            }
        }
    }

    pub(crate) fn cancel(&self, id: &str) -> Result<(), Code> {
        let _gate = self.inner.publication.lock().map_err(|_| Code::Io)?;
        let mut state = self.inner.state.lock().map_err(|_| Code::Io)?;
        let Some(active) = state.active.as_ref() else {
            return Ok(());
        };
        if active.id != id {
            return Err(Code::ExportUnavailable);
        }
        let unobserved = active.cancel.send(true).is_err();
        if unobserved {
            if let Some(active) = state.active.take() {
                active.completion.send_replace(true);
            }
            state.revision = state.revision.wrapping_add(1);
            let revision = state.revision;
            drop(state);
            let _ = self.inner.changed.send(revision);
        }
        Ok(())
    }

    #[cfg(test)]
    pub fn cancel_all(&self) -> Result<(), Code> {
        self.cancel_all_captured().map(|_| ())
    }

    /// Cancels the reservation active at this instant and returns a join
    /// handle for exactly that generation. Later reservations are neither
    /// cancelled nor awaited by this handle.
    pub(crate) fn cancel_all_captured(&self) -> Result<Option<ExportJoin>, Code> {
        let _gate = self.inner.publication.lock().map_err(|_| Code::Io)?;
        let mut state = self.inner.state.lock().map_err(|_| Code::Io)?;
        let Some(active) = state.active.as_ref() else {
            return Ok(None);
        };
        let completion = active.completion.subscribe();
        let mut revision = None;
        if active.cancel.send(true).is_err() {
            // The start command can be dropped without running its
            // cancellation branch. With no receiver left there is no task to
            // join, so release only this reservation.
            if let Some(active) = state.active.take() {
                active.completion.send_replace(true);
            }
            state.revision = state.revision.wrapping_add(1);
            revision = Some(state.revision);
        }
        drop(state);
        if let Some(revision) = revision {
            let _ = self.inner.changed.send(revision);
        }
        Ok(Some(ExportJoin { completion }))
    }

    #[cfg(test)]
    pub async fn join_cancelled(&self) -> Result<(), Code> {
        match self.cancel_all_captured()? {
            Some(join) => join.wait().await,
            None => Ok(()),
        }
    }

    pub(crate) fn invalidate_identity(&self, current: ExportIdentity) -> Result<(), Code> {
        self.inner.invalidate_identity(current)
    }

    fn invalidate_epoch(&self, epoch: &str) -> Result<(), Code> {
        let Some(identity) = self.inner.active_identity()? else {
            return Ok(());
        };
        match self
            .inner
            .capture_identity(&identity.window_label, epoch, identity.generation)
        {
            Ok(current) => self.invalidate_identity(current),
            Err(code) => {
                // An unreadable identity cannot authorize cancelling a later
                // reservation; only this observed generation is invalidated.
                self.inner.cancel_generation(identity.generation);
                Err(code)
            }
        }
    }

    fn reserve(
        &self,
        window_label: &str,
        scope: UsageExportScope,
    ) -> Result<(String, u64, watch::Receiver<bool>), Code> {
        // Serialize authority capture + reservation insertion with cancellation
        // and target invalidation. A transition notification that lands after
        // the capture but before the insertion waits here and cancels the
        // reservation instead of missing it.
        let _gate = self.inner.publication.lock().map_err(|_| Code::Io)?;
        let mut state = self.inner.state.lock().map_err(|_| Code::Io)?;
        if state.active.is_some() {
            return Err(Code::ExportBusy);
        }
        let generation = state
            .next_generation
            .checked_add(1)
            .ok_or(Code::ExportUnavailable)?;
        state.next_generation = generation;
        let identity =
            self.inner
                .capture_identity(window_label, &scope.server_epoch, generation)?;
        let id = random_hex(16)?;
        let (cancel, receiver) = watch::channel(false);
        let (completion, _) = watch::channel(false);
        state.active = Some(ExportReservation {
            id: id.clone(),
            identity,
            scope,
            cancel,
            completion,
            phase: Phase::PendingPicker,
        });
        state.revision = state.revision.wrapping_add(1);
        self.inner.exit_joining.store(false, Ordering::Release);
        let revision = state.revision;
        drop(state);
        let _ = self.inner.changed.send(revision);
        Ok((id, generation, receiver))
    }

    fn start_running(
        &self,
        id: &str,
        generation: u64,
        path: PathBuf,
        cancel: watch::Receiver<bool>,
        channel: Channel<ExportEvent>,
    ) -> bool {
        let (scope, identity, cancel_rx) = {
            let Ok(mut state) = self.inner.state.lock() else {
                return false;
            };
            let Some(active) = state.active.as_mut() else {
                return false;
            };
            if active.id != id
                || active.identity.generation != generation
                || !matches!(active.phase, Phase::PendingPicker)
            {
                return false;
            }
            if *active.cancel.borrow() {
                return false;
            }
            active.phase = Phase::Running(None);
            (active.scope.clone(), active.identity.clone(), cancel)
        };
        let inner = self.inner.clone();
        let task_id = id.to_owned();
        let task = tauri::async_runtime::spawn(async move {
            inner
                .run_export(ExportJob {
                    id: task_id,
                    generation,
                    identity,
                    scope,
                    path,
                    cancel: cancel_rx,
                    channel,
                })
                .await;
        });
        if let Ok(mut state) = self.inner.state.lock() {
            if let Some(active) = state.active.as_mut() {
                if active.id == id
                    && active.identity.generation == generation
                    && matches!(active.phase, Phase::Running(None))
                {
                    active.phase = Phase::Running(Some(task));
                    state.revision = state.revision.wrapping_add(1);
                    let revision = state.revision;
                    drop(state);
                    let _ = self.inner.changed.send(revision);
                    return true;
                }
            }
        }
        true
    }

    fn recheck_core_identity(&self, id: &str, generation: u64) -> Result<bool, Code> {
        let identity = {
            let state = self.inner.state.lock().map_err(|_| Code::Io)?;
            let Some(active) = state.active.as_ref() else {
                return Ok(false);
            };
            if active.id != id || active.identity.generation != generation {
                return Ok(false);
            }
            active.identity.clone()
        };
        self.inner
            .capture_identity(
                &identity.window_label,
                &identity.server_epoch,
                identity.generation,
            )
            .map(|current| current.core_identity == identity.core_identity)
            .or(Ok(false))
    }

    fn matches(&self, id: &str, generation: u64) -> bool {
        self.inner.state.lock().is_ok_and(|state| {
            state
                .active
                .as_ref()
                .is_some_and(|active| active.id == id && active.identity.generation == generation)
        })
    }

    fn finish(&self, id: &str, generation: u64) {
        let revision = {
            let Ok(mut state) = self.inner.state.lock() else {
                return;
            };
            let matches = state
                .active
                .as_ref()
                .is_some_and(|active| active.id == id && active.identity.generation == generation);
            if !matches {
                return;
            }
            if let Some(active) = state.active.take() {
                active.completion.send_replace(true);
            }
            state.revision = state.revision.wrapping_add(1);
            state.revision
        };
        let _ = self.inner.changed.send(revision);
    }
}

impl ManagerInner {
    fn capture_identity(
        &self,
        window_label: &str,
        server_epoch: &str,
        generation: u64,
    ) -> Result<ExportIdentity, Code> {
        // The WebView supplies a scope snapshot, not authority. The native
        // authority record binds a verified snapshot epoch to the exact target
        // revision it observed; a stale epoch or a target change cannot be
        // combined with another target's paths.
        let authority = self.client.authority_for_epoch(server_epoch)?;
        Ok(ExportIdentity {
            window_label: window_label.to_owned(),
            core_identity: authority.core_identity(),
            server_epoch: server_epoch.to_owned(),
            generation,
        })
    }

    fn identity_matches(&self, identity: &ExportIdentity) -> Result<bool, Code> {
        Ok(self
            .capture_identity(
                &identity.window_label,
                &identity.server_epoch,
                identity.generation,
            )?
            .core_identity
            == identity.core_identity)
    }

    fn active_identity(&self) -> Result<Option<ExportIdentity>, Code> {
        Ok(self
            .state
            .lock()
            .map_err(|_| Code::Io)?
            .active
            .as_ref()
            .map(|active| active.identity.clone()))
    }

    fn cancel_generation(&self, generation: u64) {
        let Ok(_gate) = self.publication.lock() else {
            return;
        };
        let Ok(state) = self.state.lock() else {
            return;
        };
        if let Some(active) = &state.active {
            if active.identity.generation == generation {
                let _ = active.cancel.send(true);
            }
        }
    }

    fn invalidate_target(&self) -> Result<(), Code> {
        let _gate = self.publication.lock().map_err(|_| Code::Io)?;
        let state = self.state.lock().map_err(|_| Code::Io)?;
        if let Some(active) = &state.active {
            let _ = active.cancel.send(true);
        }
        Ok(())
    }

    fn invalidate_identity(&self, current: ExportIdentity) -> Result<(), Code> {
        let _gate = self.publication.lock().map_err(|_| Code::Io)?;
        let state = self.state.lock().map_err(|_| Code::Io)?;
        if let Some(active) = &state.active {
            // A delayed observation from an older reservation must never
            // cancel a newer one; only a current-or-newer snapshot may
            // invalidate the active generation.
            if active.identity.generation <= current.generation
                && (active.identity.window_label != current.window_label
                    || active.identity.core_identity != current.core_identity
                    || active.identity.server_epoch != current.server_epoch)
            {
                let _ = active.cancel.send(true);
            }
        }
        Ok(())
    }

    async fn run_export(self: &Arc<Self>, job: ExportJob) {
        let id = job.id.clone();
        let generation = job.generation;
        let cancel_state = job.cancel.clone();
        let channel = job.channel.clone();
        let outcome = self.export_file(job).await;
        match outcome {
            Ok(()) => {}
            Err(Code::ExportCancelled) => {
                let _ = channel.send(ExportEvent::Cancelled {});
            }
            Err(_) if *cancel_state.borrow() => {
                // The shared native page transport maps a cancelled HTTP wait
                // to Timeout; the manager's watch is authoritative for export
                // cancellation and must not surface a misleading error.
                let _ = channel.send(ExportEvent::Cancelled {});
            }
            Err(code) => {
                let _ = channel.send(ExportEvent::Error {
                    code: safe_error(code),
                });
            }
        }
        let revision = {
            let Ok(mut state) = self.state.lock() else {
                return;
            };
            let matches = state
                .active
                .as_ref()
                .is_some_and(|active| active.id == id && active.identity.generation == generation);
            if matches {
                if let Some(active) = state.active.take() {
                    active.completion.send_replace(true);
                }
                state.revision = state.revision.wrapping_add(1);
            }
            state.revision
        };
        let _ = self.changed.send(revision);
    }

    async fn export_file(self: &Arc<Self>, job: ExportJob) -> Result<(), Code> {
        let ExportJob {
            id,
            generation,
            identity,
            scope,
            path,
            cancel,
            channel,
        } = job;
        let deadline = Instant::now() + self.run_timeout;
        let mut source = (self.source_factory)();
        let sink = tauri::async_runtime::spawn_blocking(move || sink::ExportSink::create(&path))
            .await
            .map_err(|_| Code::Io)??;
        let mut writer_state = WriteState {
            writer: csv::CsvWriter::new(sink),
            ids: HashSet::new(),
            rows: 0,
        };
        let mut cursor: Option<String> = None;
        let mut seen_cursors: HashSet<String> = HashSet::new();
        let mut first_page = true;
        let mut last_finished;
        loop {
            check_cancel(&cancel)?;
            if !self.identity_matches(&identity)? {
                return Err(Code::ExportUnavailable);
            }
            let remaining = deadline
                .checked_duration_since(Instant::now())
                .ok_or(Code::ExportLimit)?;
            let query = UsagePageQuery {
                query: scope.query.clone(),
                limit: Optional(Some(PAGE_LIMIT)),
                cursor: Optional(cursor.clone()),
            };
            let page =
                match tokio::time::timeout(remaining, source.page(query, cancel.clone())).await {
                    Ok(result) => result?,
                    Err(_) => return Err(Code::ExportLimit),
                };
            check_cancel(&cancel)?;
            let meta = page.meta();
            if meta.server_epoch != scope.server_epoch
                || meta.query_identity != scope.query_identity
                || !self.identity_matches(&identity)?
            {
                return Err(Code::ExportUnavailable);
            }
            validate_detail_bounds(&scope, &meta.coverage)?;
            last_finished = meta.read_finished.clone();
            let items = page.items;
            let next = page.next_cursor.0;
            let write_cancel = cancel.clone();
            let first = first_page;
            first_page = false;
            let (state, result) = tauri::async_runtime::spawn_blocking(move || {
                let mut state = writer_state;
                if first {
                    if let Err(code) = state.writer.metadata(&meta) {
                        return (state, Err(code));
                    }
                }
                for row in items {
                    if *write_cancel.borrow() {
                        return (state, Err(Code::ExportCancelled));
                    }
                    if Instant::now() >= deadline {
                        return (state, Err(Code::ExportLimit));
                    }
                    if state.rows >= csv::MAX_ROWS {
                        return (state, Err(Code::ExportLimit));
                    }
                    if !state.ids.insert(row.request.request_id.clone()) {
                        return (state, Err(Code::ExportCursorInvalid));
                    }
                    if let Err(code) = state.writer.request(&row) {
                        return (state, Err(code));
                    }
                    state.rows = match state.rows.checked_add(1) {
                        Some(rows) => rows,
                        None => return (state, Err(Code::ExportLimit)),
                    };
                }
                (state, Ok(()))
            })
            .await
            .map_err(|_| Code::Io)?;
            writer_state = state;
            result?;
            let _ = channel.send(ExportEvent::Progress {
                rows: writer_state.rows,
                bytes: writer_state.writer.bytes(),
            });
            match next {
                None => break,
                Some(next) => {
                    if seen_cursors.len() >= csv::MAX_ROWS as usize {
                        return Err(Code::ExportLimit);
                    }
                    if !seen_cursors.insert(next.clone()) {
                        return Err(Code::ExportCursorInvalid);
                    }
                    cursor = Some(next);
                }
            }
        }
        check_cancel(&cancel)?;
        if Instant::now() >= deadline {
            return Err(Code::ExportLimit);
        }
        let write_cancel = cancel.clone();
        let ended = last_finished;
        let (state, result) = tauri::async_runtime::spawn_blocking(move || {
            if *write_cancel.borrow() {
                return (writer_state, Err(Code::ExportCancelled));
            }
            if Instant::now() >= deadline {
                return (writer_state, Err(Code::ExportLimit));
            }
            let rows = writer_state.rows;
            let result = writer_state.writer.finish(&ended, rows);
            (writer_state, result)
        })
        .await
        .map_err(|_| Code::Io)?;
        writer_state = state;
        result?;
        let rows = writer_state.rows;
        let bytes = writer_state.writer.bytes();
        let mut sink = writer_state.writer.into_inner();
        // Slow durability/staging is deliberately outside the publication
        // authorization lock. Cancellation may land while it runs.
        let sink = tauri::async_runtime::spawn_blocking(move || sink.sync().map(|()| sink))
            .await
            .map_err(|_| Code::Io)??;
        #[cfg(test)]
        self.pause_after_sync().await;
        let inner = self.clone();
        let task_id = id.to_owned();
        let publish_identity = identity.clone();
        let publish_cancel = cancel.clone();
        tauri::async_runtime::spawn_blocking(move || {
            inner.authorize_and_publish(
                &task_id,
                generation,
                &publish_identity,
                deadline,
                &publish_cancel,
                sink,
            )
        })
        .await
        .map_err(|_| Code::Io)??;
        // A failed event must not turn a successfully published file into a
        // cancelled or deleted one. It also must not fabricate GUI success.
        let _ = channel.send(ExportEvent::Finished { rows, bytes });
        Ok(())
    }

    /// Final publication boundary: cancellation, deadline, the current native
    /// reservation and the observed native Core identity are revalidated while
    /// holding the same gate that cancellation/invalidation must acquire. A
    /// cancellation that wins before this point drops the sink and its owned
    /// temp; one that arrives after the link loses to a completed publication.
    fn authorize_and_publish(
        &self,
        id: &str,
        generation: u64,
        identity: &ExportIdentity,
        deadline: Instant,
        cancel: &watch::Receiver<bool>,
        sink: sink::ExportSink,
    ) -> Result<(), Code> {
        let _gate = self.publication.lock().map_err(|_| Code::Io)?;
        check_cancel(cancel)?;
        if Instant::now() >= deadline {
            return Err(Code::ExportLimit);
        }
        let current = self.state.lock().map_err(|_| Code::Io)?;
        let Some(active) = current.active.as_ref() else {
            return Err(Code::ExportCancelled);
        };
        if active.id != id
            || active.identity.generation != generation
            || !matches!(active.phase, Phase::Running(_))
        {
            return Err(Code::ExportCancelled);
        }
        drop(current);
        if !self.identity_matches(identity)? {
            return Err(Code::ExportUnavailable);
        }
        if Instant::now() >= deadline {
            return Err(Code::ExportLimit);
        }
        sink.publish_synced()
    }

    #[cfg(test)]
    async fn pause_after_sync(&self) {
        let pause = self.sync_pause.lock().ok().and_then(|pause| pause.clone());
        if let Some(pause) = pause {
            pause.entered.notify_one();
            pause.release.notified().await;
        }
    }
}

struct ExportJob {
    id: String,
    generation: u64,
    identity: ExportIdentity,
    scope: UsageExportScope,
    path: PathBuf,
    cancel: watch::Receiver<bool>,
    channel: Channel<ExportEvent>,
}

struct WriteState {
    writer: csv::CsvWriter<sink::ExportSink>,
    ids: HashSet<String>,
    rows: u64,
}

fn check_cancel(cancel: &watch::Receiver<bool>) -> Result<(), Code> {
    if *cancel.borrow() {
        Err(Code::ExportCancelled)
    } else {
        Ok(())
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

fn validate_scope(scope: &UsageExportScope) -> Result<(), Code> {
    if scope.query.time.kind != TimeKind::Custom {
        return Err(Code::SettingsInvalid);
    }
    let raw = serde_json::to_string(&scope.query).map_err(|_| Code::SettingsInvalid)?;
    usage::parse_query(&raw)?;
    let from = scope
        .query
        .time
        .from
        .0
        .as_deref()
        .and_then(usage::parse_rfc3339_ms)
        .ok_or(Code::SettingsInvalid)?;
    let to = scope
        .query
        .time
        .to
        .0
        .as_deref()
        .and_then(usage::parse_rfc3339_ms)
        .ok_or(Code::SettingsInvalid)?;
    let span = to.checked_sub(from).ok_or(Code::SettingsInvalid)?;
    if span <= 0 || span > 14 * 24 * 60 * 60 * 1_000 {
        return Err(Code::SettingsInvalid);
    }
    if !valid_hex(&scope.query_identity, 64)
        || !valid_text(&scope.server_epoch, 64)
        || !valid_text(&scope.read_started, 64)
        || !valid_text(&scope.read_finished, 64)
    {
        return Err(Code::SettingsInvalid);
    }
    Ok(())
}

/// Detail export never silently clips a wider query. Each page must confirm
/// that the frozen scope is fully inside the effective detail interval.
fn validate_detail_bounds(scope: &UsageExportScope, coverage: &UsageCoverage) -> Result<(), Code> {
    let from = scope
        .query
        .time
        .from
        .0
        .as_deref()
        .and_then(usage::parse_rfc3339_ms)
        .ok_or(Code::ExportUnavailable)?;
    let to = scope
        .query
        .time
        .to
        .0
        .as_deref()
        .and_then(usage::parse_rfc3339_ms)
        .ok_or(Code::ExportUnavailable)?;
    if from < coverage.detail_from_ms.0 || to > coverage.detail_to_ms.0 {
        return Err(Code::ExportUnavailable);
    }
    Ok(())
}

fn valid_hex(value: &str, length: usize) -> bool {
    value.len() == length
        && value
            .bytes()
            .all(|byte| byte.is_ascii_digit() || (b'a'..=b'f').contains(&byte))
}

fn valid_text(value: &str, maximum: usize) -> bool {
    (1..=maximum).contains(&value.len()) && !value.chars().any(char::is_control)
}

fn safe_error(code: Code) -> Code {
    match code {
        Code::TokenInvalid
        | Code::Timeout
        | Code::Io
        | Code::ExportBusy
        | Code::ExportCancelled
        | Code::ExportLimit
        | Code::ExportCursorInvalid
        | Code::ExportTargetExists
        | Code::ExportTargetChanged
        | Code::ExportUnavailable => code,
        Code::SettingsInvalid => Code::ExportCursorInvalid,
        _ => Code::ExportUnavailable,
    }
}

fn initial_path(app: &tauri::AppHandle) -> PathBuf {
    let stamp = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .unwrap_or_default()
        .as_secs();
    let name = format!("usage-{stamp}.csv");
    app.path()
        .download_dir()
        .or_else(|_| app.path().home_dir())
        .map(|directory| directory.join(&name))
        .unwrap_or_else(|_| PathBuf::from(name))
}

#[tauri::command]
pub async fn usage_export_start(
    app: tauri::AppHandle,
    scope: UsageExportScope,
    channel: Channel<ExportEvent>,
    state: tauri::State<'_, UsageExportManager>,
) -> Result<ExportStart, Code> {
    state.start(&app, scope, channel).await
}

#[tauri::command]
pub fn usage_export_cancel(
    id: String,
    state: tauri::State<'_, UsageExportManager>,
) -> Result<(), Code> {
    state.cancel(&id)
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::{
        control::usage::{
            CoverageCompleteness, EvidenceSource, Nullable, RequestStatus, RequestUsage,
            RoutingRequest, SafeInt, TurnKind, UsageAvailability, UsageCoverage, UsageMetrics,
            UsageRequestPage, UsageRequestRow, UsageUnitView, Weighted,
        },
        settings::{RouterSource, Settings, SettingsStore},
    };
    use std::{
        fs,
        os::unix::fs::{MetadataExt, PermissionsExt},
        path::{Path, PathBuf},
        sync::{
            atomic::{AtomicUsize, Ordering},
            Mutex,
        },
        time::Duration,
    };
    use tauri::ipc::Channel;
    use tokio::{
        sync::{mpsc::UnboundedReceiver, oneshot},
        task::JoinHandle,
    };

    const EPOCH: &str = "epoch-a";
    fn identity() -> String {
        "a".repeat(64)
    }

    fn query() -> UsageQuery {
        serde_json::from_value(serde_json::json!({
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
        }))
        .unwrap()
    }

    fn export_scope(epoch: &str) -> UsageExportScope {
        UsageExportScope {
            query: query(),
            query_identity: identity(),
            server_epoch: epoch.into(),
            source: ExportSource::Summary,
            read_started: "2026-11-01T06:00:00Z".into(),
            read_finished: "2026-11-01T06:00:00.001Z".into(),
        }
    }

    fn verified_snapshot(paths: &crate::paths::CorePaths, epoch: &str) -> serde_json::Value {
        serde_json::json!({
            "core": {"pid": 4242, "started_at": 1},
            "settings": {
                "config_path": paths.config.to_str().unwrap(),
                "control_addr": paths.control_addr().unwrap(),
                "data_addr": "127.0.0.1:19001"
            },
            "server_epoch": epoch
        })
    }

    fn verify_snapshot(fixture: &Fixture, epoch: &str) {
        let paths = fixture.store.core_paths().unwrap();
        fixture
            .client
            .record_verified_snapshot(&paths, &verified_snapshot(&paths, epoch))
            .unwrap();
    }

    fn coverage() -> UsageCoverage {
        UsageCoverage {
            detail_retention_hours: 72,
            terminal_cap: Nullable(None),
            history_retention_days: 400,
            live: true,
            completeness: CoverageCompleteness::Unknown,
            evidence: "no_coverage_ledger".into(),
            detail_from_ms: SafeInt(1_793_509_200_000),
            detail_to_ms: SafeInt(1_793_512_800_000),
        }
    }

    fn metric() -> crate::control::usage::UsageMetric {
        crate::control::usage::UsageMetric {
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

    fn row(number: u64) -> UsageRequestRow {
        UsageRequestRow {
            request: RoutingRequest {
                first_text_at_ms: None,
                answer_generation_ms: None,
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
                decision: crate::control::usage::DecisionKind::NewSession,
                selection_generation: "1".into(),
                upstream_status: Nullable(Some(SafeInt(200))),
                request_id: format!("{number:032x}"),
                session_hash: format!("{number:064x}"),
                upstream_model: "upstream-model".into(),
                started_at: "2026-11-01T05:00:00Z".into(),
                dispatch_at: Nullable(Some("2026-11-01T05:00:00.001Z".into())),
                finished_at: Nullable(Some("2026-11-01T05:00:01Z".into())),
                first_byte_at: Nullable(Some("2026-11-01T05:00:00.100Z".into())),
                duration_ms: Nullable(Some(SafeInt(1_000))),
                ttft_ms: Nullable(Some(SafeInt(100))),
                status: RequestStatus::Completed,
                error_code: Nullable(None),
                commit_state: crate::control::usage::CommitState::No,
                usage: RequestUsage {
                    reasoning_tokens: None,
                    prompt_tokens: Nullable(Some(SafeInt(10))),
                    cached_tokens: Nullable(None),
                    output_tokens: Nullable(Some(SafeInt(2))),
                    state: Nullable(Some("complete".into())),
                },
            },
            matching_units: vec![UsageUnitView {
                number: Nullable(Some(SafeInt(1))),
                provider: Nullable(Some("provider".into())),
                model: Nullable(Some("m".into())),
                upstream_model: Nullable(Some("upstream-model".into())),
                dispatch_started: Nullable(Some(true)),
                evidence_source: EvidenceSource::Observed,
            }],
            metrics: metrics(),
            logical_elapsed_ms: Nullable(Some(SafeInt(1_000))),
            logical_elapsed_availability: UsageAvailability::Available,
        }
    }

    fn fixture_page(index: usize, epoch: &str, identity: &str) -> UsageRequestPage {
        let items = (0..100)
            .map(|offset| row((index * 100 + offset + 1) as u64))
            .collect();
        UsageRequestPage {
            server_epoch: epoch.into(),
            query_identity: identity.into(),
            resolved_from: "2026-11-01T05:00:00Z".into(),
            resolved_to: "2026-11-01T06:00:00Z".into(),
            timezone: "America/New_York".into(),
            read_started: "2026-11-01T06:00:00Z".into(),
            read_finished: "2026-11-01T06:00:00.001Z".into(),
            resolved_query: query(),
            coverage: coverage(),
            items,
            next_cursor: Nullable(None),
        }
    }

    #[derive(Clone)]
    enum FakeMode {
        Normal,
        LoopCursor,
        DuplicateRequest,
        EpochChange,
        IdentityChange,
        NarrowCoverage,
        Slow(Duration),
    }

    struct FakeShared {
        pages: usize,
        mode: FakeMode,
        epoch: String,
        identity: String,
        calls: Arc<AtomicUsize>,
    }

    struct FakeSource {
        shared: Arc<FakeShared>,
    }

    impl PageSource for FakeSource {
        fn page(
            &mut self,
            query: UsagePageQuery,
            cancel: watch::Receiver<bool>,
        ) -> Pin<Box<dyn Future<Output = Result<UsageRequestPage, Code>> + Send + '_>> {
            let index = query
                .cursor
                .0
                .as_deref()
                .and_then(|cursor| cursor.parse().ok())
                .unwrap_or(0);
            self.shared.calls.fetch_add(1, Ordering::SeqCst);
            let shared = self.shared.clone();
            Box::pin(async move {
                let mut cancel = cancel;
                if let FakeMode::Slow(delay) = shared.mode.clone() {
                    let wait = wait_cancelled(&mut cancel);
                    tokio::pin!(wait);
                    tokio::select! {
                        _ = tokio::time::sleep(delay) => {}
                        _ = &mut wait => return Err(Code::Timeout),
                    }
                }
                let mut page = fixture_page(index, &shared.epoch, &shared.identity);
                page.next_cursor = if matches!(shared.mode, FakeMode::LoopCursor) && index == 1 {
                    Nullable(Some("1".into()))
                } else if index + 1 < shared.pages {
                    Nullable(Some((index + 1).to_string()))
                } else {
                    Nullable(None)
                };
                if matches!(shared.mode, FakeMode::DuplicateRequest) && index == 1 {
                    page.items[0].request.request_id = format!("{:032x}", 1);
                }
                if matches!(shared.mode, FakeMode::EpochChange) && index == 1 {
                    page.server_epoch = "epoch-b".into();
                }
                if matches!(shared.mode, FakeMode::IdentityChange) && index == 1 {
                    page.query_identity = "b".repeat(64);
                }
                if matches!(shared.mode, FakeMode::NarrowCoverage) {
                    page.coverage.detail_from_ms = SafeInt(1_793_512_800_000);
                    page.coverage.detail_to_ms = SafeInt(1_793_516_400_000);
                }
                if *cancel.borrow() {
                    return Err(Code::ExportCancelled);
                }
                Ok(page)
            })
        }
    }

    struct Fixture {
        _home: tempfile::TempDir,
        store: Arc<SettingsStore>,
        client: ControlClient,
        manager: UsageExportManager,
        out: tempfile::TempDir,
        calls: Arc<AtomicUsize>,
    }

    fn fixture(mode: FakeMode, pages: usize, run_timeout: Duration) -> Fixture {
        let home = tempfile::tempdir().unwrap();
        let state = home.path().join("state");
        fs::create_dir(&state).unwrap();
        let config = home.path().join("config.toml");
        fs::write(
            &config,
            "schema_version=4\n[server]\ncontrol_addr='127.0.0.1:19002'",
        )
        .unwrap();
        let token = state.join("control-token");
        fs::write(&token, "A".repeat(43)).unwrap();
        fs::set_permissions(&token, fs::Permissions::from_mode(0o600)).unwrap();
        let store = Arc::new(SettingsStore::new(
            home.path().into(),
            home.path().join("gui"),
            Arc::new(crate::core::CoreManager::new(home.path().join("logs"))),
        ));
        let settings = Settings {
            auto_start_core: false,
            router_source: RouterSource::Custom,
            router_path: String::new(),
            config_path: Some(config.to_str().unwrap().into()),
            state_dir: Some(state.to_str().unwrap().into()),
        };
        store.set(settings).unwrap();
        let client = ControlClient::new(store.clone()).unwrap();
        let calls = Arc::new(AtomicUsize::new(0));
        let shared = Arc::new(FakeShared {
            pages,
            mode,
            epoch: EPOCH.into(),
            identity: identity(),
            calls: calls.clone(),
        });
        let manager = UsageExportManager::with_test_sources(
            client.clone(),
            Arc::new(move || {
                Box::new(FakeSource {
                    shared: shared.clone(),
                })
            }),
            run_timeout,
        );
        client.set_identity_observer(manager.epoch_observer());
        store.set_identity_transition_observer(client.identity_transition_observer());
        let fixture = Fixture {
            _home: home,
            store,
            client,
            manager,
            out: tempfile::tempdir().unwrap(),
            calls,
        };
        // Establish native authority through the same verified-snapshot path as
        // production; the fixture never initializes the epoch directly.
        verify_snapshot(&fixture, EPOCH);
        fixture
    }

    fn out_path(fixture: &Fixture, name: &str) -> PathBuf {
        fixture.out.path().canonicalize().unwrap().join(name)
    }

    fn event_channel(fail_after: usize) -> (Channel<ExportEvent>, UnboundedReceiver<ExportEvent>) {
        let (tx, rx) = tokio::sync::mpsc::unbounded_channel();
        let count = Arc::new(AtomicUsize::new(0));
        let channel = Channel::new(move |body| {
            let index = count.fetch_add(1, Ordering::SeqCst);
            if index + 1 >= fail_after {
                return Err(tauri::Error::Io(std::io::Error::other(
                    "closed test channel",
                )));
            }
            let event = body
                .deserialize()
                .map_err(|_| tauri::Error::Io(std::io::Error::other("bad event")))?;
            tx.send(event)
                .map_err(|_| tauri::Error::Io(std::io::Error::other("closed test channel")))
        });
        (channel, rx)
    }

    async fn wait_counter(counter: &AtomicUsize, expected: usize) {
        tokio::time::timeout(Duration::from_secs(5), async {
            while counter.load(Ordering::SeqCst) < expected {
                tokio::time::sleep(Duration::from_millis(5)).await;
            }
        })
        .await
        .unwrap();
    }

    fn pending_start(
        manager: &UsageExportManager,
        scope: UsageExportScope,
        channel: Channel<ExportEvent>,
        open: Arc<AtomicUsize>,
    ) -> (
        JoinHandle<Result<ExportStart, Code>>,
        Arc<Mutex<Option<oneshot::Sender<Result<Option<PathBuf>, Code>>>>>,
    ) {
        let (tx, rx) = oneshot::channel();
        let sender = Arc::new(Mutex::new(Some(tx)));
        let manager = manager.clone();
        let task = tokio::spawn(async move {
            manager
                .start_with("main", scope, channel, move |_cancel| {
                    open.fetch_add(1, Ordering::SeqCst);
                    Box::pin(async move { rx.await.map_err(|_| Code::ExportCancelled)? })
                })
                .await
        });
        (task, sender)
    }

    fn complete(
        sender: &Arc<Mutex<Option<oneshot::Sender<Result<Option<PathBuf>, Code>>>>>,
        result: Result<Option<PathBuf>, Code>,
    ) -> bool {
        let sender = sender.lock().unwrap().take();
        sender.is_some_and(|sender| sender.send(result).is_ok())
    }

    fn immediate(
        manager: &UsageExportManager,
        scope: UsageExportScope,
        channel: Channel<ExportEvent>,
        target: PathBuf,
    ) -> JoinHandle<Result<ExportStart, Code>> {
        let manager = manager.clone();
        tokio::spawn(async move {
            manager
                .start_with("main", scope, channel, move |_| {
                    Box::pin(async move { Ok(Some(target)) })
                })
                .await
        })
    }

    async fn wait_idle(manager: &UsageExportManager) {
        tokio::time::timeout(Duration::from_secs(180), async {
            let mut changed = manager.inner.changed.subscribe();
            loop {
                if !manager.has_active() {
                    break;
                }
                changed.changed().await.unwrap();
            }
        })
        .await
        .unwrap();
    }

    async fn next_event(rx: &mut UnboundedReceiver<ExportEvent>) -> ExportEvent {
        tokio::time::timeout(Duration::from_secs(5), async {
            rx.recv().await.expect("export event channel closed")
        })
        .await
        .unwrap()
    }

    async fn terminal(rx: &mut UnboundedReceiver<ExportEvent>) -> ExportEvent {
        tokio::time::timeout(Duration::from_secs(180), async {
            loop {
                if let Some(event) = rx.recv().await {
                    if matches!(
                        event,
                        ExportEvent::Finished { .. }
                            | ExportEvent::Error { .. }
                            | ExportEvent::Cancelled {}
                    ) {
                        return event;
                    }
                }
            }
        })
        .await
        .unwrap()
    }

    fn temp_entries(directory: &Path) -> Vec<PathBuf> {
        fs::read_dir(directory)
            .unwrap()
            .map(|entry| entry.unwrap().path())
            .filter(|path| {
                path.file_name()
                    .is_some_and(|name| name.to_string_lossy().starts_with(".sluice-export-"))
            })
            .collect()
    }

    async fn wait_for_temp(directory: &Path) {
        tokio::time::timeout(Duration::from_secs(5), async {
            while temp_entries(directory).is_empty() {
                tokio::time::sleep(Duration::from_millis(5)).await;
            }
        })
        .await
        .unwrap();
    }

    #[tokio::test(flavor = "multi_thread", worker_threads = 2)]
    async fn usage_export_pending_reservation_and_late_picker() {
        let fixture = fixture(FakeMode::Normal, 2, RUN_TIMEOUT);
        let manager = fixture.manager.clone();
        let open = Arc::new(AtomicUsize::new(0));
        let target = out_path(&fixture, "pending.csv");
        let (channel1, mut rx1) = event_channel(usize::MAX);
        let (task1, sender1) = pending_start(&manager, export_scope(EPOCH), channel1, open.clone());
        wait_counter(&open, 1).await;
        let mut stale_identity = manager.inner.active_identity().unwrap().unwrap();
        stale_identity.server_epoch = "epoch-old".into();
        match next_event(&mut rx1).await {
            ExportEvent::Reserved { id } => {
                assert_eq!(id.len(), 32);
                assert!(id
                    .bytes()
                    .all(|byte| byte.is_ascii_hexdigit() && !byte.is_ascii_uppercase()));
            }
            other => panic!("expected reserved, got {other:?}"),
        }

        let (channel2, _rx2) = event_channel(usize::MAX);
        assert_eq!(
            manager
                .start_with("main", export_scope(EPOCH), channel2, |_| {
                    Box::pin(async { Ok(None) })
                })
                .await
                .err(),
            Some(Code::ExportBusy)
        );
        assert_eq!(open.load(Ordering::SeqCst), 1);

        assert_eq!(
            manager.cancel(&"b".repeat(32)),
            Err(Code::ExportUnavailable)
        );
        assert!(manager.has_active());

        manager.cancel_all().unwrap();
        let cancelled = tokio::time::timeout(Duration::from_secs(5), task1)
            .await
            .unwrap()
            .unwrap()
            .unwrap();
        assert_eq!(cancelled, ExportStart::Cancelled {});
        manager.join_cancelled().await.unwrap();
        assert_eq!(fixture.calls.load(Ordering::SeqCst), 0);
        assert!(!target.exists());
        // A failed reserved event revokes the reservation before any panel can open.
        let (failed_reserved, _failed_rx) = event_channel(1);
        let mut panel_opened = false;
        assert_eq!(
            manager
                .start_with("main", export_scope(EPOCH), failed_reserved, |_| {
                    panel_opened = true;
                    Box::pin(async { Ok(None) })
                })
                .await
                .err(),
            Some(Code::ExportUnavailable)
        );
        assert!(!panel_opened);
        assert!(!manager.has_active());

        let (channel3, mut rx3) = event_channel(usize::MAX);
        let (task3, sender3) = pending_start(&manager, export_scope(EPOCH), channel3, open.clone());
        wait_counter(&open, 2).await;
        manager.invalidate_identity(stale_identity).unwrap();
        assert!(!complete(&sender1, Ok(Some(target.clone()))));
        assert!(manager.has_active());
        assert!(complete(&sender3, Ok(Some(target.clone()))));
        assert!(!complete(&sender3, Ok(Some(target.clone()))));
        let started = tokio::time::timeout(Duration::from_secs(5), task3)
            .await
            .unwrap()
            .unwrap()
            .unwrap();
        let ExportStart::Started { id } = started else {
            panic!("pending picker did not start");
        };
        assert_eq!(id.len(), 32);
        assert!(id
            .bytes()
            .all(|byte| byte.is_ascii_hexdigit() && !byte.is_ascii_uppercase()));
        wait_idle(&manager).await;
        let finished = terminal(&mut rx3).await;
        assert!(matches!(finished, ExportEvent::Finished { rows: 200, .. }));
        assert_eq!(fixture.calls.load(Ordering::SeqCst), 2);
        assert!(fs::read(&target).unwrap().starts_with(&[0xef, 0xbb, 0xbf]));

        // A normal summary time refresh keeps the same epoch, so a pending
        // export is not invalidated by it.
        let same_target = out_path(&fixture, "same-epoch.csv");
        let (channel4, mut rx4) = event_channel(usize::MAX);
        let (task4, sender4) = pending_start(&manager, export_scope(EPOCH), channel4, open.clone());
        wait_counter(&open, 3).await;
        verify_snapshot(&fixture, EPOCH);
        assert!(complete(&sender4, Ok(Some(same_target.clone()))));
        assert!(matches!(
            tokio::time::timeout(Duration::from_secs(5), task4)
                .await
                .unwrap()
                .unwrap()
                .unwrap(),
            ExportStart::Started { .. }
        ));
        wait_idle(&manager).await;
        assert!(matches!(
            terminal(&mut rx4).await,
            ExportEvent::Finished { rows: 200, .. }
        ));
        assert!(same_target.exists());

        // An epoch change or native Core identity change invalidates pending
        // reservations before a late picker callback can start anything.
        let late_target = out_path(&fixture, "late.csv");
        let (channel5, _rx5) = event_channel(usize::MAX);
        let (task5, sender5) = pending_start(&manager, export_scope(EPOCH), channel5, open.clone());
        wait_counter(&open, 4).await;
        verify_snapshot(&fixture, "epoch-b");
        assert_eq!(
            tokio::time::timeout(Duration::from_secs(5), task5)
                .await
                .unwrap()
                .unwrap()
                .unwrap(),
            ExportStart::Cancelled {}
        );
        assert!(!complete(&sender5, Ok(Some(late_target.clone()))));
        // Re-observing the original epoch makes a fresh reservation possible;
        // the next transition comes from the real settings path.
        verify_snapshot(&fixture, EPOCH);

        let mut changed = fixture.store.get().unwrap();
        let state2 = fixture._home.path().join("state-2");
        fs::create_dir(&state2).unwrap();
        let token2 = state2.join("control-token");
        fs::write(&token2, "A".repeat(43)).unwrap();
        fs::set_permissions(&token2, fs::Permissions::from_mode(0o600)).unwrap();
        changed.state_dir = Some(state2.to_str().unwrap().into());
        let (channel6, _rx6) = event_channel(usize::MAX);
        let (task6, sender6) = pending_start(&manager, export_scope(EPOCH), channel6, open.clone());
        wait_counter(&open, 5).await;
        fixture.store.set(changed).unwrap();
        assert_eq!(
            tokio::time::timeout(Duration::from_secs(5), task6)
                .await
                .unwrap()
                .unwrap()
                .unwrap(),
            ExportStart::Cancelled {}
        );
        assert!(!complete(&sender6, Ok(Some(late_target.clone()))));
        manager.join_cancelled().await.unwrap();
        assert!(!late_target.exists());
        assert_eq!(fixture.calls.load(Ordering::SeqCst), 4);
    }

    #[tokio::test(flavor = "multi_thread", worker_threads = 2)]
    async fn usage_export_cancel_cleans_owned_temp() {
        let fixture = fixture(FakeMode::Slow(Duration::from_secs(2)), 2, RUN_TIMEOUT);
        let manager = fixture.manager.clone();
        let target = out_path(&fixture, "running.csv");
        let (channel, mut rx) = event_channel(usize::MAX);
        let task = immediate(&manager, export_scope(EPOCH), channel, target.clone());
        let ExportStart::Started { id } = tokio::time::timeout(Duration::from_secs(5), task)
            .await
            .unwrap()
            .unwrap()
            .unwrap()
        else {
            panic!("running export did not start");
        };
        wait_counter(&fixture.calls, 1).await;
        wait_for_temp(fixture.out.path()).await;
        assert_eq!(
            manager.cancel(&"b".repeat(32)),
            Err(Code::ExportUnavailable)
        );
        manager.cancel(&id).unwrap();
        manager.cancel(&id).unwrap();
        manager.join_cancelled().await.unwrap();
        assert_eq!(terminal(&mut rx).await, ExportEvent::Cancelled {});
        assert!(temp_entries(fixture.out.path()).is_empty());
        assert!(!target.exists());
        let mut events = Vec::new();
        while let Ok(event) = rx.try_recv() {
            events.push(event);
        }
        assert!(!events
            .iter()
            .any(|event| matches!(event, ExportEvent::Finished { .. })));

        // Hidden window, page reload and normal exit all invoke the same
        // manager cancellation; none may start a page or publish a file.
        let open = Arc::new(AtomicUsize::new(0));
        let calls_before = fixture.calls.load(Ordering::SeqCst);
        for (index, _entry) in ["hidden", "reload", "exit"].into_iter().enumerate() {
            let late_target = out_path(&fixture, &format!("pending-{index}.csv"));
            let (channel, _rx) = event_channel(usize::MAX);
            let (task, sender) =
                pending_start(&manager, export_scope(EPOCH), channel, open.clone());
            wait_counter(&open, index + 1).await;
            manager.cancel_all().unwrap();
            assert_eq!(
                tokio::time::timeout(Duration::from_secs(5), task)
                    .await
                    .unwrap()
                    .unwrap()
                    .unwrap(),
                ExportStart::Cancelled {}
            );
            assert!(!complete(&sender, Ok(Some(late_target.clone()))));
            manager.join_cancelled().await.unwrap();
            assert!(!late_target.exists());
        }
        assert_eq!(fixture.calls.load(Ordering::SeqCst), calls_before);
        assert!(temp_entries(fixture.out.path()).is_empty());
    }

    #[tokio::test(flavor = "multi_thread", worker_threads = 2)]
    async fn usage_export_limits_and_cursor_failure() {
        let loop_fixture = fixture(FakeMode::LoopCursor, 3, RUN_TIMEOUT);
        let target = out_path(&loop_fixture, "loop.csv");
        let (channel, mut rx) = event_channel(usize::MAX);
        let task = immediate(
            &loop_fixture.manager,
            export_scope(EPOCH),
            channel,
            target.clone(),
        );
        assert!(matches!(
            tokio::time::timeout(Duration::from_secs(5), task)
                .await
                .unwrap()
                .unwrap()
                .unwrap(),
            ExportStart::Started { .. }
        ));
        wait_idle(&loop_fixture.manager).await;
        assert_eq!(
            terminal(&mut rx).await,
            ExportEvent::Error {
                code: Code::ExportCursorInvalid
            }
        );
        assert!(!target.exists());
        assert!(temp_entries(loop_fixture.out.path()).is_empty());

        let duplicate = fixture(FakeMode::DuplicateRequest, 2, RUN_TIMEOUT);
        let target = out_path(&duplicate, "duplicate.csv");
        let (channel, mut rx) = event_channel(usize::MAX);
        let task = immediate(
            &duplicate.manager,
            export_scope(EPOCH),
            channel,
            target.clone(),
        );
        tokio::time::timeout(Duration::from_secs(5), task)
            .await
            .unwrap()
            .unwrap()
            .unwrap();
        wait_idle(&duplicate.manager).await;
        assert_eq!(
            terminal(&mut rx).await,
            ExportEvent::Error {
                code: Code::ExportCursorInvalid
            }
        );
        assert!(!target.exists());

        let timeout = fixture(
            FakeMode::Slow(Duration::from_millis(200)),
            1,
            Duration::from_millis(50),
        );
        let target = out_path(&timeout, "timeout.csv");
        let (channel, mut rx) = event_channel(usize::MAX);
        let task = immediate(
            &timeout.manager,
            export_scope(EPOCH),
            channel,
            target.clone(),
        );
        tokio::time::timeout(Duration::from_secs(5), task)
            .await
            .unwrap()
            .unwrap()
            .unwrap();
        wait_idle(&timeout.manager).await;
        assert_eq!(
            terminal(&mut rx).await,
            ExportEvent::Error {
                code: Code::ExportLimit
            }
        );
        assert!(!target.exists());
        assert!(temp_entries(timeout.out.path()).is_empty());

        let allowed = fixture(FakeMode::Normal, 1_000, RUN_TIMEOUT);
        let target = out_path(&allowed, "allowed.csv");
        let (channel, mut rx) = event_channel(usize::MAX);
        let task = immediate(
            &allowed.manager,
            export_scope(EPOCH),
            channel,
            target.clone(),
        );
        tokio::time::timeout(Duration::from_secs(5), task)
            .await
            .unwrap()
            .unwrap()
            .unwrap();
        wait_idle(&allowed.manager).await;
        match terminal(&mut rx).await {
            ExportEvent::Finished { rows, bytes } => {
                assert_eq!(rows, 100_000);
                let file = fs::read(&target).unwrap();
                assert_eq!(bytes, file.len() as u64);
                assert!(file.starts_with(&[0xef, 0xbb, 0xbf]));
            }
            other => panic!("expected finished, got {other:?}"),
        }

        let too_many = fixture(FakeMode::Normal, 1_001, RUN_TIMEOUT);
        let target = out_path(&too_many, "too-many.csv");
        let (channel, mut rx) = event_channel(usize::MAX);
        let task = immediate(
            &too_many.manager,
            export_scope(EPOCH),
            channel,
            target.clone(),
        );
        tokio::time::timeout(Duration::from_secs(5), task)
            .await
            .unwrap()
            .unwrap()
            .unwrap();
        wait_idle(&too_many.manager).await;
        assert_eq!(
            terminal(&mut rx).await,
            ExportEvent::Error {
                code: Code::ExportLimit
            }
        );
        assert!(!target.exists());
        assert!(temp_entries(too_many.out.path()).is_empty());
    }

    #[tokio::test(flavor = "multi_thread", worker_threads = 2)]
    async fn usage_export_running_identity_and_epoch_change_invalidates() {
        for mode in [FakeMode::EpochChange, FakeMode::IdentityChange] {
            let fixture = fixture(mode, 2, RUN_TIMEOUT);
            let target = out_path(&fixture, "changed-page.csv");
            let (channel, mut rx) = event_channel(usize::MAX);
            let task = immediate(
                &fixture.manager,
                export_scope(EPOCH),
                channel,
                target.clone(),
            );
            tokio::time::timeout(Duration::from_secs(5), task)
                .await
                .unwrap()
                .unwrap()
                .unwrap();
            wait_idle(&fixture.manager).await;
            assert_eq!(
                terminal(&mut rx).await,
                ExportEvent::Error {
                    code: Code::ExportUnavailable
                }
            );
            assert!(!target.exists());
            assert!(temp_entries(fixture.out.path()).is_empty());
        }

        let first = fixture(FakeMode::Normal, 1, RUN_TIMEOUT);
        verify_snapshot(&first, "epoch-other");
        let target = out_path(&first, "first-epoch.csv");
        let (channel, mut rx) = event_channel(usize::MAX);
        let task = immediate(
            &first.manager,
            export_scope("epoch-other"),
            channel,
            target.clone(),
        );
        tokio::time::timeout(Duration::from_secs(5), task)
            .await
            .unwrap()
            .unwrap()
            .unwrap();
        wait_idle(&first.manager).await;
        assert_eq!(
            terminal(&mut rx).await,
            ExportEvent::Error {
                code: Code::ExportUnavailable
            }
        );
        assert!(!target.exists());

        let fixture = fixture(FakeMode::Slow(Duration::from_millis(300)), 2, RUN_TIMEOUT);
        let manager = fixture.manager.clone();
        let target = out_path(&fixture, "native-change.csv");
        let (channel, mut rx) = event_channel(usize::MAX);
        let task = immediate(&manager, export_scope(EPOCH), channel, target.clone());
        tokio::time::timeout(Duration::from_secs(5), task)
            .await
            .unwrap()
            .unwrap()
            .unwrap();
        wait_counter(&fixture.calls, 1).await;
        wait_for_temp(fixture.out.path()).await;
        let mut settings = fixture.store.get().unwrap();
        let state = fixture._home.path().join("state-running");
        fs::create_dir(&state).unwrap();
        let token = state.join("control-token");
        fs::write(&token, "A".repeat(43)).unwrap();
        fs::set_permissions(&token, fs::Permissions::from_mode(0o600)).unwrap();
        settings.state_dir = Some(state.to_str().unwrap().into());
        fixture.store.set(settings).unwrap();
        wait_idle(&manager).await;
        assert_eq!(terminal(&mut rx).await, ExportEvent::Cancelled {});
        assert!(!target.exists());
        assert!(temp_entries(fixture.out.path()).is_empty());
    }

    #[tokio::test(flavor = "multi_thread", worker_threads = 2)]
    async fn usage_export_rejects_scope_outside_detail_bounds() {
        let narrow = fixture(FakeMode::NarrowCoverage, 1, RUN_TIMEOUT);
        let target = out_path(&narrow, "outside-detail.csv");
        let (channel, mut rx) = event_channel(usize::MAX);
        let task = immediate(
            &narrow.manager,
            export_scope(EPOCH),
            channel,
            target.clone(),
        );
        tokio::time::timeout(Duration::from_secs(5), task)
            .await
            .unwrap()
            .unwrap()
            .unwrap();
        wait_idle(&narrow.manager).await;
        assert_eq!(
            terminal(&mut rx).await,
            ExportEvent::Error {
                code: Code::ExportUnavailable
            }
        );
        assert!(!target.exists());
        assert!(temp_entries(narrow.out.path()).is_empty());

        // A scope longer than the existing 14x24h query bound is rejected
        // before any picker or page read.
        let fixture = fixture(FakeMode::Normal, 1, RUN_TIMEOUT);
        let mut scope = export_scope(EPOCH);
        scope.query.time.to = Optional(Some("2026-11-16T05:00:00Z".into()));
        let calls = fixture.calls.load(Ordering::SeqCst);
        assert_eq!(
            fixture
                .manager
                .start_with("main", scope, event_channel(usize::MAX).0, |_| {
                    Box::pin(async { Ok(None) })
                })
                .await
                .err(),
            Some(Code::SettingsInvalid)
        );
        assert_eq!(fixture.calls.load(Ordering::SeqCst), calls);
        assert!(!fixture.manager.has_active());
    }

    #[tokio::test(flavor = "multi_thread", worker_threads = 2)]
    async fn usage_export_over_500_live_pages() {
        let fixture = fixture(FakeMode::Normal, 7, RUN_TIMEOUT);
        let target = out_path(&fixture, "seven-pages.csv");
        let (channel, mut rx) = event_channel(usize::MAX);
        let task = immediate(
            &fixture.manager,
            export_scope(EPOCH),
            channel,
            target.clone(),
        );
        tokio::time::timeout(Duration::from_secs(5), task)
            .await
            .unwrap()
            .unwrap()
            .unwrap();
        wait_idle(&fixture.manager).await;
        let (rows, bytes) = match terminal(&mut rx).await {
            ExportEvent::Finished { rows, bytes } => (rows, bytes),
            other => panic!("expected finished, got {other:?}"),
        };
        assert_eq!(rows, 700);
        let file = fs::read(&target).unwrap();
        assert_eq!(bytes, file.len() as u64);
        assert!(file.starts_with(&[0xef, 0xbb, 0xbf]));
        assert_eq!(fs::metadata(&target).unwrap().mode() & 0o777, 0o600);
        let text = String::from_utf8(file).unwrap();
        assert_eq!(
            text.lines()
                .filter(|line| line.starts_with("request,"))
                .count(),
            700
        );

        let calls = fixture.calls.load(Ordering::SeqCst);
        let (channel, mut rx) = event_channel(usize::MAX);
        let task = immediate(
            &fixture.manager,
            export_scope(EPOCH),
            channel,
            target.clone(),
        );
        tokio::time::timeout(Duration::from_secs(5), task)
            .await
            .unwrap()
            .unwrap()
            .unwrap();
        wait_idle(&fixture.manager).await;
        assert_eq!(
            terminal(&mut rx).await,
            ExportEvent::Error {
                code: Code::ExportTargetExists
            }
        );
        assert_eq!(fixture.calls.load(Ordering::SeqCst), calls);
        assert!(fs::read(&target).unwrap().starts_with(&[0xef, 0xbb, 0xbf]));
    }

    #[tokio::test(flavor = "multi_thread", worker_threads = 2)]
    async fn usage_export_publish_rechecks_after_sync() {
        // Cancellation after the slow sync but before the no-replace link must
        // not create a target or leak the owned temporary file.
        let fixture_cancel = fixture(FakeMode::Normal, 1, RUN_TIMEOUT);
        let manager = fixture_cancel.manager.clone();
        let pause = Arc::new(SyncPause::default());
        *manager.inner.sync_pause.lock().unwrap() = Some(pause.clone());
        let target = out_path(&fixture_cancel, "paused-cancel.csv");
        let (channel, mut rx) = event_channel(usize::MAX);
        let task = immediate(&manager, export_scope(EPOCH), channel, target.clone());
        let ExportStart::Started { id } = tokio::time::timeout(Duration::from_secs(5), task)
            .await
            .unwrap()
            .unwrap()
            .unwrap()
        else {
            panic!("running export did not start");
        };
        tokio::time::timeout(Duration::from_secs(5), pause.entered.notified())
            .await
            .unwrap();
        manager.cancel(&id).unwrap();
        pause.release.notify_one();
        wait_idle(&manager).await;
        assert_eq!(terminal(&mut rx).await, ExportEvent::Cancelled {});
        assert!(!target.exists());
        assert!(temp_entries(fixture_cancel.out.path()).is_empty());

        // Timeout after sync is likewise checked before publication.
        let fixture_timeout = fixture(FakeMode::Normal, 1, Duration::from_millis(300));
        let manager = fixture_timeout.manager.clone();
        let pause = Arc::new(SyncPause::default());
        *manager.inner.sync_pause.lock().unwrap() = Some(pause.clone());
        let target = out_path(&fixture_timeout, "paused-timeout.csv");
        let (channel, mut rx) = event_channel(usize::MAX);
        let task = immediate(&manager, export_scope(EPOCH), channel, target.clone());
        tokio::time::timeout(Duration::from_secs(5), task)
            .await
            .unwrap()
            .unwrap()
            .unwrap();
        tokio::time::timeout(Duration::from_secs(5), pause.entered.notified())
            .await
            .unwrap();
        tokio::time::sleep(Duration::from_millis(400)).await;
        pause.release.notify_one();
        wait_idle(&manager).await;
        assert_eq!(
            terminal(&mut rx).await,
            ExportEvent::Error {
                code: Code::ExportLimit
            }
        );
        assert!(!target.exists());
        assert!(temp_entries(fixture_timeout.out.path()).is_empty());

        // An epoch observation after sync invalidates the reservation.
        let fixture_epoch = fixture(FakeMode::Normal, 1, RUN_TIMEOUT);
        let manager = fixture_epoch.manager.clone();
        let pause = Arc::new(SyncPause::default());
        *manager.inner.sync_pause.lock().unwrap() = Some(pause.clone());
        let target = out_path(&fixture_epoch, "paused-epoch.csv");
        let (channel, mut rx) = event_channel(usize::MAX);
        let task = immediate(&manager, export_scope(EPOCH), channel, target.clone());
        tokio::time::timeout(Duration::from_secs(5), task)
            .await
            .unwrap()
            .unwrap()
            .unwrap();
        tokio::time::timeout(Duration::from_secs(5), pause.entered.notified())
            .await
            .unwrap();
        verify_snapshot(&fixture_epoch, "epoch-b");
        pause.release.notify_one();
        wait_idle(&manager).await;
        assert_eq!(terminal(&mut rx).await, ExportEvent::Cancelled {});
        assert!(!target.exists());
        assert!(temp_entries(fixture_epoch.out.path()).is_empty());

        // A native settings target transition after sync must cancel the same
        // generation before publication; no manual test invalidation is used.
        let fixture_settings = fixture(FakeMode::Normal, 1, RUN_TIMEOUT);
        let manager = fixture_settings.manager.clone();
        let pause = Arc::new(SyncPause::default());
        *manager.inner.sync_pause.lock().unwrap() = Some(pause.clone());
        let target = out_path(&fixture_settings, "paused-settings.csv");
        let (channel, mut rx) = event_channel(usize::MAX);
        let task = immediate(&manager, export_scope(EPOCH), channel, target.clone());
        tokio::time::timeout(Duration::from_secs(5), task)
            .await
            .unwrap()
            .unwrap()
            .unwrap();
        tokio::time::timeout(Duration::from_secs(5), pause.entered.notified())
            .await
            .unwrap();
        let mut settings = fixture_settings.store.get().unwrap();
        settings.state_dir = Some(
            fixture_settings
                ._home
                .path()
                .join("paused-state")
                .to_str()
                .unwrap()
                .into(),
        );
        fixture_settings.store.set(settings).unwrap();
        pause.release.notify_one();
        wait_idle(&manager).await;
        assert_eq!(terminal(&mut rx).await, ExportEvent::Cancelled {});
        assert!(!target.exists());
        assert!(temp_entries(fixture_settings.out.path()).is_empty());
    }

    #[tokio::test(flavor = "multi_thread", worker_threads = 2)]
    async fn usage_export_join_only_waits_cancelled_generation() {
        let fixture = fixture(FakeMode::Slow(Duration::from_millis(100)), 1, RUN_TIMEOUT);
        let manager = fixture.manager.clone();
        let old_target = out_path(&fixture, "old.csv");
        let (channel, mut rx) = event_channel(usize::MAX);
        let task = immediate(&manager, export_scope(EPOCH), channel, old_target.clone());
        tokio::time::timeout(Duration::from_secs(5), task)
            .await
            .unwrap()
            .unwrap()
            .unwrap();
        wait_counter(&fixture.calls, 1).await;
        let join = manager.cancel_all_captured().unwrap().unwrap();
        wait_idle(&manager).await;
        assert_eq!(terminal(&mut rx).await, ExportEvent::Cancelled {});
        assert!(!old_target.exists());

        let open = Arc::new(AtomicUsize::new(0));
        let new_target = out_path(&fixture, "new.csv");
        let (channel, mut rx) = event_channel(usize::MAX);
        let (task, sender) = pending_start(&manager, export_scope(EPOCH), channel, open.clone());
        wait_counter(&open, 1).await;
        assert!(manager.has_active());
        tokio::time::timeout(Duration::from_secs(5), join.wait())
            .await
            .unwrap()
            .unwrap();
        // Waiting for the older cancelled generation must not cancel or wait
        // for the later reservation.
        assert!(manager.has_active());
        assert!(complete(&sender, Ok(Some(new_target.clone()))));
        assert!(matches!(
            tokio::time::timeout(Duration::from_secs(5), task)
                .await
                .unwrap()
                .unwrap()
                .unwrap(),
            ExportStart::Started { .. }
        ));
        wait_idle(&manager).await;
        assert!(matches!(
            terminal(&mut rx).await,
            ExportEvent::Finished { rows: 100, .. }
        ));
        assert!(new_target.exists());
    }

    #[tokio::test(flavor = "multi_thread", worker_threads = 2)]
    async fn usage_export_scope_epoch_uses_native_observation_and_settings_transition() {
        let fixture = fixture(FakeMode::Normal, 1, RUN_TIMEOUT);
        let manager = fixture.manager.clone();
        let open = Arc::new(AtomicUsize::new(0));
        let target = out_path(&fixture, "epoch-supplied.csv");

        // The supplied scope epoch cannot initialize native authority: the
        // native observation is EPOCH, so a stale supplied E1 is rejected
        // before a reservation, picker or file.
        let mut stale_scope = export_scope(EPOCH);
        stale_scope.server_epoch = "epoch-old".into();
        let (channel, mut rx) = event_channel(usize::MAX);
        let open_for_picker = open.clone();
        let target_for_picker = target.clone();
        assert_eq!(
            manager
                .start_with("main", stale_scope, channel, move |_| {
                    open_for_picker.fetch_add(1, Ordering::SeqCst);
                    Box::pin(async move { Ok(Some(target_for_picker)) })
                })
                .await
                .err(),
            Some(Code::ExportUnavailable)
        );
        assert!(rx.try_recv().is_err());
        assert_eq!(open.load(Ordering::SeqCst), 0);
        assert!(!manager.has_active());
        assert_eq!(fixture.calls.load(Ordering::SeqCst), 0);
        assert!(!target.exists());
        assert!(temp_entries(fixture.out.path()).is_empty());

        // The real SettingsStore transition hook cancels a pending picker and
        // clears the trusted epoch; it does not rely on a test-only call.
        let (channel, _rx) = event_channel(usize::MAX);
        let (task, sender) = pending_start(&manager, export_scope(EPOCH), channel, open.clone());
        wait_counter(&open, 1).await;
        let mut settings = fixture.store.get().unwrap();
        settings.state_dir = Some(
            fixture
                ._home
                .path()
                .join("transition-state")
                .to_str()
                .unwrap()
                .into(),
        );
        fixture.store.set(settings).unwrap();
        assert_eq!(
            tokio::time::timeout(Duration::from_secs(5), task)
                .await
                .unwrap()
                .unwrap()
                .unwrap(),
            ExportStart::Cancelled {}
        );
        assert!(!complete(&sender, Ok(Some(target.clone()))));
        assert!(!target.exists());
        assert!(temp_entries(fixture.out.path()).is_empty());

        // A fresh matching native observation can resume the export.
        let (channel, mut rx) = event_channel(usize::MAX);
        let open_for_resume = open.clone();
        let target_for_resume = target.clone();
        assert_eq!(
            manager
                .start_with("main", export_scope(EPOCH), channel, move |_| {
                    open_for_resume.fetch_add(1, Ordering::SeqCst);
                    Box::pin(async move { Ok(Some(target_for_resume)) })
                })
                .await
                .err(),
            Some(Code::ExportUnavailable)
        );
        assert_eq!(open.load(Ordering::SeqCst), 1);
        assert!(rx.try_recv().is_err());
        assert!(!target.exists());

        verify_snapshot(&fixture, EPOCH);
        let (channel, mut rx) = event_channel(usize::MAX);
        let open_for_success = open.clone();
        let target_for_success = target.clone();
        assert!(matches!(
            manager
                .start_with("main", export_scope(EPOCH), channel, move |_| {
                    open_for_success.fetch_add(1, Ordering::SeqCst);
                    Box::pin(async move { Ok(Some(target_for_success)) })
                })
                .await
                .unwrap(),
            ExportStart::Started { .. }
        ));
        wait_idle(&manager).await;
        assert!(matches!(
            terminal(&mut rx).await,
            ExportEvent::Finished { rows: 100, .. }
        ));
        assert!(target.exists());
    }

    #[tokio::test(flavor = "multi_thread", worker_threads = 2)]
    async fn usage_export_stale_snapshot_cannot_restore_target_authority() {
        let fixture = fixture(FakeMode::Normal, 1, RUN_TIMEOUT);
        let original = fixture.store.core_paths().unwrap();
        let snapshot = verified_snapshot(&original, EPOCH);
        let pause = Arc::new(crate::control::SnapshotPause::default());
        fixture.client.set_snapshot_pause(Some(pause.clone()));

        // A production snapshot observation for target A verifies/adopts the
        // native target, then pauses before committing its epoch authority.
        let client = fixture.client.clone();
        let paused_paths = original.clone();
        let observation =
            std::thread::spawn(move || client.record_verified_snapshot(&paused_paths, &snapshot));
        pause.wait_entered();

        // Switch A -> B -> A while the old verified response is in that window.
        fixture
            .store
            .adopt(
                original.config.clone(),
                fixture._home.path().join("stale-state-b"),
            )
            .unwrap();
        fixture
            .store
            .adopt(original.config.clone(), original.state.clone())
            .unwrap();

        pause.release();
        observation.join().unwrap().unwrap();
        fixture.client.set_snapshot_pause(None);
        assert_eq!(
            fixture.client.authority_for_epoch(EPOCH).err(),
            Some(Code::ExportUnavailable)
        );

        // The delayed old response must not restore authority, reserve a
        // picker, read a page, or create a temporary/export file.
        let open = Arc::new(AtomicUsize::new(0));
        let target = out_path(&fixture, "stale-snapshot.csv");
        let (channel, mut rx) = event_channel(usize::MAX);
        let open_for_picker = open.clone();
        let target_for_picker = target.clone();
        assert_eq!(
            fixture
                .manager
                .start_with("main", export_scope(EPOCH), channel, move |_| {
                    open_for_picker.fetch_add(1, Ordering::SeqCst);
                    Box::pin(async move { Ok(Some(target_for_picker)) })
                })
                .await
                .err(),
            Some(Code::ExportUnavailable)
        );
        assert!(rx.try_recv().is_err());
        assert_eq!(open.load(Ordering::SeqCst), 0);
        assert_eq!(fixture.calls.load(Ordering::SeqCst), 0);
        assert!(!target.exists());
        assert!(temp_entries(fixture.out.path()).is_empty());
        assert!(!fixture.manager.has_active());

        // A fresh matching snapshot observation establishes coherent authority
        // and lets the same scope export.
        verify_snapshot(&fixture, EPOCH);
        let (channel, mut rx) = event_channel(usize::MAX);
        let open_for_success = open.clone();
        let target_for_success = target.clone();
        assert!(matches!(
            fixture
                .manager
                .start_with("main", export_scope(EPOCH), channel, move |_| {
                    open_for_success.fetch_add(1, Ordering::SeqCst);
                    Box::pin(async move { Ok(Some(target_for_success)) })
                })
                .await
                .unwrap(),
            ExportStart::Started { .. }
        ));
        wait_idle(&fixture.manager).await;
        assert!(matches!(
            terminal(&mut rx).await,
            ExportEvent::Finished { rows: 100, .. }
        ));
        assert!(target.exists());
    }

    #[tokio::test(flavor = "multi_thread", worker_threads = 2)]
    async fn usage_export_publish_survives_finished_channel_failure() {
        let fixture = fixture(FakeMode::Normal, 1, RUN_TIMEOUT);
        let target = out_path(&fixture, "published.csv");
        let (channel, mut rx) = event_channel(3);
        let task = immediate(
            &fixture.manager,
            export_scope(EPOCH),
            channel,
            target.clone(),
        );
        tokio::time::timeout(Duration::from_secs(5), task)
            .await
            .unwrap()
            .unwrap()
            .unwrap();
        wait_idle(&fixture.manager).await;
        assert!(target.exists());
        assert!(fs::read(&target).unwrap().starts_with(&[0xef, 0xbb, 0xbf]));
        let mut events = Vec::new();
        while let Ok(event) = rx.try_recv() {
            events.push(event);
        }
        assert!(!events
            .iter()
            .any(|event| matches!(event, ExportEvent::Finished { .. })));
    }

    #[test]
    fn usage_export_wire_shapes_match_the_ledger() {
        assert_eq!(
            serde_json::to_value(ExportStart::Started { id: "a".repeat(32) }).unwrap(),
            serde_json::json!({"kind": "started", "id": "a".repeat(32)})
        );
        assert_eq!(
            serde_json::to_value(ExportStart::Cancelled {}).unwrap(),
            serde_json::json!({"kind": "cancelled"})
        );
        assert_eq!(
            serde_json::to_value(ExportEvent::Reserved { id: "a".repeat(32) }).unwrap(),
            serde_json::json!({"kind": "reserved", "id": "a".repeat(32)})
        );
        assert_eq!(
            serde_json::to_value(ExportEvent::Progress { rows: 1, bytes: 2 }).unwrap(),
            serde_json::json!({"kind": "progress", "rows": 1, "bytes": 2})
        );
        assert_eq!(
            serde_json::to_value(ExportEvent::Finished { rows: 1, bytes: 2 }).unwrap(),
            serde_json::json!({"kind": "finished", "rows": 1, "bytes": 2})
        );
        assert_eq!(
            serde_json::to_value(ExportEvent::Cancelled {}).unwrap(),
            serde_json::json!({"kind": "cancelled"})
        );
        assert_eq!(
            serde_json::to_value(ExportEvent::Error {
                code: Code::ExportLimit
            })
            .unwrap(),
            serde_json::json!({"kind": "error", "code": "export_limit"})
        );
    }

    #[test]
    fn usage_export_scope_requires_custom_identity() {
        let mut scope = export_scope(EPOCH);
        assert!(validate_scope(&scope).is_ok());
        scope.query.time.kind = TimeKind::Today;
        assert_eq!(validate_scope(&scope), Err(Code::SettingsInvalid));
        let mut scope = export_scope(EPOCH);
        scope.query_identity = "A".repeat(64);
        assert_eq!(validate_scope(&scope), Err(Code::SettingsInvalid));
        let mut scope = export_scope(EPOCH);
        scope.server_epoch = "bad\nepoch".into();
        assert_eq!(validate_scope(&scope), Err(Code::SettingsInvalid));
        let mut scope = export_scope(EPOCH);
        scope.read_started.clear();
        assert_eq!(validate_scope(&scope), Err(Code::SettingsInvalid));
    }
}
