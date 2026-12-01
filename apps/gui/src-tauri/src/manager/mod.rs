//! Typed management IPC v1 client seam.
//!
//! This module intentionally only speaks the frozen lifecycle wire format. It
//! never launches, signals or reaps a Core itself; the Go manager owns all
//! process and transaction authority.

use crate::error::Code;
use serde::{Deserialize, Deserializer, Serialize, Serializer};
use std::{fmt, fs::File, io::Read};

pub mod bootstrap;
pub mod client;
pub mod coordination;
#[cfg(test)]
pub(crate) mod coordination_process_tests;
#[cfg(test)]
mod coordination_runtime_tests;
#[cfg(test)]
mod coordination_tests;
pub(crate) mod hash;
pub mod recovery;
#[cfg(test)]
mod stale_manager_tests;
#[cfg(test)]
pub(crate) mod tests;
#[cfg(test)]
pub(crate) use tests as tests_support;

pub use bootstrap::{ManagerPaths, Runtime};
pub use client::ManagerClient;

pub const PROTOCOL_VERSION: u32 = 1;
pub const MAX_FRAME_BYTES: usize = 64 * 1024;

pub const CODE_INVALID_REQUEST: &str = "invalid_request";
pub const CODE_REQUEST_ID_CONFLICT: &str = "request_id_conflict";
pub const CODE_REVISION_CONFLICT: &str = "revision_conflict";
pub const CODE_CORE_IDENTITY_UNVERIFIED: &str = "core_identity_unverified";
pub const CODE_CORE_IDENTITY_MISMATCH: &str = "core_identity_mismatch";
pub const CODE_TRANSACTION_BUSY: &str = "transaction_busy";
pub const CODE_CORE_STOP_NOT_CURRENT: &str = "core_stop_not_current";
pub const CODE_CORE_NOT_OWNED: &str = "core_not_owned";
pub const CODE_CORE_STOP_UNVERIFIED: &str = "core_stop_unverified";
pub const CODE_CORE_FORCE_EARLY: &str = "core_force_early";
pub const CODE_CORE_FORCE_ALREADY_REQUESTED: &str = "core_force_already_requested";
pub const CODE_IO: &str = "io";
pub const CODE_UNSUPPORTED: &str = "unsupported";

// Only the cfg(test) matrix asserts the frozen hello capability name.
#[cfg(test)]
pub const CAPABILITY_IDLE_STOP: &str = "idle_stop";
pub const CAPABILITY_ACTIVATE: &str = "activate";
pub const CAPABILITY_FORCE_STOP: &str = "force_stop";
pub const CAPABILITY_MANAGER_OWNED_CUSTOM_V1: &str = "manager_owned_custom_v1";
pub const CAPABILITY_MANAGER_HANDOFF_CLAIM_V1: &str = "manager_handoff_claim_v1";
pub const CAPABILITY_MANAGER_OPERATION_RESULT_V1: &str = "manager_operation_result_v1";

/// Typed failure across the native compatibility boundary. A manager rejection
/// keeps its complete `ReplyError` (including revision-conflict current status);
/// an uncertain transport keeps the request ID so only that original receipt
/// may be queried, never replayed as a new command.
#[derive(Clone, Debug, PartialEq, Eq, Serialize)]
pub struct ManagerError {
    pub code: Code,
    // The typed context is boxed only to keep the error small in every
    // `Result`; its wire name and JSON shape stay exactly the same.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub current_status: Option<Box<ManagerStatus>>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub request_id: Option<OperationId>,
    /// The exact frozen manager reply when the manager itself rejected the
    /// request. Compatibility commands must not flatten this to a code-only
    /// error: it carries `result:null`, the original request ID and, for a
    /// revision conflict, the typed current status.
    #[serde(rename = "frozen_reply", skip_serializing_if = "Option::is_none")]
    pub frozen_reply: Option<Box<Reply>>,
}

impl ManagerError {
    pub fn new(code: Code) -> Self {
        Self {
            code,
            current_status: None,
            request_id: None,
            frozen_reply: None,
        }
    }

    pub fn uncertain(code: Code, request_id: OperationId) -> Self {
        Self {
            code,
            current_status: None,
            request_id: Some(request_id),
            frozen_reply: None,
        }
    }

    pub fn from_reply(reply: &Reply) -> Self {
        match &reply.error {
            Some(error) => Self {
                code: code_from_manager(&error.code),
                current_status: error.current_status.clone().map(Box::new),
                request_id: Some(reply.id.clone()),
                frozen_reply: Some(Box::new(reply.clone())),
            },
            None => Self::new(Code::Protocol),
        }
    }
}

impl From<Code> for ManagerError {
    fn from(code: Code) -> Self {
        Self::new(code)
    }
}

impl PartialEq<Code> for ManagerError {
    fn eq(&self, other: &Code) -> bool {
        self.code == *other
    }
}

impl std::fmt::Display for ManagerError {
    fn fmt(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(formatter, "{}", self.code)
    }
}

impl std::error::Error for ManagerError {}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Revision {
    value: u64,
    text: String,
}

impl Revision {
    pub fn parse(value: &str) -> Result<Self, Code> {
        if value.is_empty() || value.len() > 1 && value.starts_with('0') {
            return Err(Code::InvalidRequest);
        }
        if !value.bytes().all(|byte| byte.is_ascii_digit()) {
            return Err(Code::InvalidRequest);
        }
        let parsed = value.parse::<u64>().map_err(|_| Code::InvalidRequest)?;
        Ok(Self {
            value: parsed,
            text: value.to_owned(),
        })
    }

    pub fn from_u64(value: u64) -> Self {
        Self {
            value,
            text: value.to_string(),
        }
    }

    pub fn as_u64(&self) -> u64 {
        self.value
    }

    pub fn as_str(&self) -> &str {
        &self.text
    }
}

impl Serialize for Revision {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        serializer.serialize_str(&self.text)
    }
}

impl<'de> Deserialize<'de> for Revision {
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        let text = String::deserialize(deserializer)?;
        Revision::parse(&text).map_err(serde::de::Error::custom)
    }
}

#[derive(Clone, Debug, PartialEq, Eq, PartialOrd, Ord, Hash)]
pub struct OperationId(String);

impl OperationId {
    pub fn parse(value: &str) -> Result<Self, Code> {
        if value.len() != 32
            || !value
                .bytes()
                .all(|byte| byte.is_ascii_digit() || (b'a'..=b'f').contains(&byte))
        {
            return Err(Code::InvalidRequest);
        }
        Ok(Self(value.to_owned()))
    }

    pub fn random() -> Result<Self, Code> {
        let mut raw = [0u8; 16];
        File::open("/dev/urandom")
            .and_then(|mut file| file.read_exact(&mut raw))
            .map_err(|_| Code::Io)?;
        Ok(Self(raw.iter().map(|byte| format!("{byte:02x}")).collect()))
    }

    pub fn as_str(&self) -> &str {
        &self.0
    }
}

impl Serialize for OperationId {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        serializer.serialize_str(&self.0)
    }
}

impl<'de> Deserialize<'de> for OperationId {
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        let text = String::deserialize(deserializer)?;
        OperationId::parse(&text).map_err(serde::de::Error::custom)
    }
}

impl fmt::Display for OperationId {
    fn fmt(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
        formatter.write_str(&self.0)
    }
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Identity {
    pub pid: u32,
    pub started_at: i64,
}

impl Identity {
    pub fn validate(&self) -> Result<(), Code> {
        if self.pid == 0 || self.started_at <= 0 {
            return Err(Code::InvalidRequest);
        }
        Ok(())
    }
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Build {
    pub version: String,
    pub commit: String,
    pub code_sha256: String,
    pub binary_sha256: String,
    pub build_id: String,
}

impl Build {
    pub fn validate(&self) -> Result<(), Code> {
        if !bounded_text(&self.version, 128)
            || !sha256_hex(&self.code_sha256)
            || !sha256_hex(&self.binary_sha256)
        {
            return Err(Code::InvalidRequest);
        }
        if self.build_id.starts_with("custom-") {
            if self.build_id != format!("custom-{}", self.binary_sha256)
                || (!self.commit.is_empty() && !commit_hex(&self.commit))
            {
                return Err(Code::InvalidRequest);
            }
            return Ok(());
        }
        if !commit_hex(&self.commit)
            || self.build_id != format!("{}-{}", self.commit, self.binary_sha256)
        {
            return Err(Code::InvalidRequest);
        }
        Ok(())
    }

    pub fn official(&self) -> bool {
        commit_hex(&self.commit)
            && self.build_id == format!("{}-{}", self.commit, self.binary_sha256)
    }
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct ManagerIpc {
    pub major: u32,
    pub minor: u32,
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct HelloResult {
    pub kind: String,
    pub manager_build: Build,
    pub manager_ipc: ManagerIpc,
    pub capabilities: Vec<String>,
}

impl HelloResult {
    pub fn supports(&self, capability: &str) -> bool {
        self.capabilities.iter().any(|value| value == capability)
    }

    pub fn validate(&self) -> Result<(), Code> {
        if self.kind != "hello"
            || self.manager_build.validate().is_err()
            || self.manager_ipc.major == 0
            || !self.capabilities.iter().all(|value| format_id(value))
        {
            return Err(Code::InvalidRequest);
        }
        Ok(())
    }
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct StatusReply {
    pub kind: String,
    pub status: ManagerStatus,
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct CommandAccepted {
    pub kind: String,
    pub operation_id: OperationId,
    pub accepted_revision: Revision,
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub enum ReplyResult {
    Hello(HelloResult),
    Status(StatusReply),
    Accepted(CommandAccepted),
    OperationResult(coordination::OperationResult),
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct ReplyError {
    pub code: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub current_status: Option<ManagerStatus>,
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Reply {
    pub v: u32,
    pub id: OperationId,
    pub result: Option<ReplyResult>,
    pub error: Option<ReplyError>,
}

impl Reply {
    pub fn success(id: OperationId, result: ReplyResult) -> Self {
        Self {
            v: PROTOCOL_VERSION,
            id,
            result: Some(result),
            error: None,
        }
    }

    #[cfg(test)]
    pub fn failure(id: OperationId, error: ReplyError) -> Self {
        Self {
            v: PROTOCOL_VERSION,
            id,
            result: None,
            error: Some(error),
        }
    }

    #[cfg(test)]
    pub fn to_bytes(&self) -> Result<Vec<u8>, Code> {
        let mut object = serde_json::Map::new();
        object.insert("v".into(), serde_json::json!(PROTOCOL_VERSION));
        object.insert("id".into(), serde_json::json!(self.id));
        object.insert(
            "result".into(),
            match &self.result {
                Some(result) => result_to_value(result)?,
                None => serde_json::Value::Null,
            },
        );
        object.insert(
            "error".into(),
            match &self.error {
                Some(error) => serde_json::to_value(error).map_err(|_| Code::Protocol)?,
                None => serde_json::Value::Null,
            },
        );
        let encoded =
            serde_json::to_vec(&serde_json::Value::Object(object)).map_err(|_| Code::Protocol)?;
        if encoded.len() > MAX_FRAME_BYTES {
            return Err(Code::TooLarge);
        }
        Ok(encoded)
    }
}

impl Serialize for ReplyResult {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        match result_to_value(self) {
            Ok(value) => value.serialize(serializer),
            Err(_) => Err(serde::ser::Error::custom("invalid reply result")),
        }
    }
}

impl Serialize for Reply {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        let mut object = serde_json::Map::new();
        object.insert("v".into(), serde_json::json!(PROTOCOL_VERSION));
        object.insert("id".into(), serde_json::json!(self.id));
        object.insert(
            "result".into(),
            match &self.result {
                Some(result) => result_to_value(result).map_err(serde::ser::Error::custom)?,
                None => serde_json::Value::Null,
            },
        );
        object.insert(
            "error".into(),
            match &self.error {
                Some(error) => serde_json::to_value(error).map_err(serde::ser::Error::custom)?,
                None => serde_json::Value::Null,
            },
        );
        serde_json::Value::Object(object).serialize(serializer)
    }
}

fn result_to_value(result: &ReplyResult) -> Result<serde_json::Value, Code> {
    match result {
        ReplyResult::Hello(value) => serde_json::to_value(value).map_err(|_| Code::Protocol),
        ReplyResult::Status(value) => serde_json::to_value(value).map_err(|_| Code::Protocol),
        ReplyResult::Accepted(value) => serde_json::to_value(value).map_err(|_| Code::Protocol),
        ReplyResult::OperationResult(value) => {
            serde_json::to_value(value).map_err(|_| Code::Protocol)
        }
    }
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct LaunchTarget {
    pub config_path: String,
    pub state_dir: String,
    pub source: String,
    pub candidate_id: String,
}

impl LaunchTarget {
    pub fn validate(&self) -> Result<(), Code> {
        if !bounded_text(&self.config_path, 4096)
            || !bounded_text(&self.state_dir, 4096)
            || !bounded_text(&self.source, 256)
            || !bounded_text(&self.candidate_id, 256)
            || !std::path::Path::new(&self.config_path).is_absolute()
            || !std::path::Path::new(&self.state_dir).is_absolute()
        {
            return Err(Code::InvalidRequest);
        }
        Ok(())
    }
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct CoreStatus {
    pub state: String,
    pub identity: Option<Identity>,
    pub build: Option<Build>,
}

impl CoreStatus {
    pub fn validate(&self) -> Result<(), Code> {
        match self.state.as_str() {
            "absent" => {
                if self.identity.is_some() || self.build.is_some() {
                    return Err(Code::InvalidRequest);
                }
            }
            "verified" => {
                if self.identity.as_ref().is_none_or(Identity::validate_err)
                    || self
                        .build
                        .as_ref()
                        .is_none_or(|build| build.validate().is_err())
                {
                    return Err(Code::InvalidRequest);
                }
            }
            "unverified" => {
                if self.build.is_some()
                    || self
                        .identity
                        .as_ref()
                        .is_some_and(|value| value.validate().is_err())
                {
                    return Err(Code::InvalidRequest);
                }
            }
            _ => return Err(Code::InvalidRequest),
        }
        Ok(())
    }

    /// A verified live Core is the only state that may suppress an explicit
    /// start. `unverified` is either uncertainty or a configured-but-stopped
    /// target and must be arbitrated by the manager, never treated as running.
    pub fn running(&self) -> bool {
        self.state == "verified"
    }

    pub fn protected_uncertainty(&self) -> bool {
        self.state == "unverified" && self.identity.is_some()
    }
}

trait IdentityExt {
    fn validate_err(&self) -> bool;
}
impl IdentityExt for Identity {
    fn validate_err(&self) -> bool {
        self.validate().is_err()
    }
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct CandidateStatus {
    pub candidate_id: String,
    pub build: Build,
    pub source_build_id: String,
    pub state: String,
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct JobStatus {
    pub operation_id: OperationId,
    pub kind: String,
    pub state: String,
    pub result_code: Option<String>,
}

impl JobStatus {
    pub fn terminal(&self) -> bool {
        matches!(
            self.state.as_str(),
            "completed" | "failed" | "restored" | "cancelled"
        )
    }

    pub fn validate(&self) -> Result<(), Code> {
        if !format_id(&self.kind)
            || !matches!(
                self.state.as_str(),
                "waiting_idle"
                    | "stop_requested"
                    | "starting"
                    | "verifying"
                    | "completed"
                    | "failed"
                    | "restoring"
                    | "restored"
                    | "cancelled"
            )
            || self
                .result_code
                .as_deref()
                .is_some_and(|code| !format_id(code))
        {
            return Err(Code::InvalidRequest);
        }
        Ok(())
    }
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct CommandReceipt {
    pub id: OperationId,
    pub request_digest: String,
    pub accepted_revision: Revision,
    pub state: String,
    pub result_code: String,
}

impl CommandReceipt {
    pub fn terminal(&self) -> bool {
        matches!(self.state.as_str(), "completed" | "failed")
    }

    pub fn validate(&self) -> Result<(), Code> {
        if !sha256_hex(&self.request_digest)
            || !matches!(self.state.as_str(), "accepted" | "completed" | "failed")
            || (!self.result_code.is_empty() && !format_id(&self.result_code))
        {
            return Err(Code::InvalidRequest);
        }
        Ok(())
    }
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct AutoPolicy {
    pub enabled: bool,
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct ForceAvailability {
    pub kind: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub code: String,
}

impl ForceAvailability {
    pub fn validate(&self) -> Result<(), Code> {
        match self.kind.as_str() {
            "eligible" if self.code.is_empty() => Ok(()),
            "blocked" if blocked_force_code(&self.code) => Ok(()),
            _ => Err(Code::InvalidRequest),
        }
    }
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct ManualStopStatus {
    pub operation_id: OperationId,
    pub core: Identity,
    pub stop_elapsed_ms: Option<u64>,
    pub force: ForceAvailability,
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct ManagerStatus {
    pub revision: Revision,
    pub manager_build: Build,
    pub core: CoreStatus,
    pub launch_target: Option<LaunchTarget>,
    pub candidate: Option<CandidateStatus>,
    pub job: Option<JobStatus>,
    pub recent_commands: Vec<CommandReceipt>,
    pub auto_policy: AutoPolicy,
    pub skipped_candidates: Vec<String>,
    pub manual_stop: Option<ManualStopStatus>,
}

impl ManagerStatus {
    pub fn validate(&self) -> Result<(), Code> {
        self.manager_build.validate()?;
        self.core.validate()?;
        if let Some(target) = &self.launch_target {
            target.validate()?;
        }
        if let Some(candidate) = &self.candidate {
            if !bounded_text(&candidate.candidate_id, 256)
                || candidate.build.validate().is_err()
                || !bounded_text(&candidate.source_build_id, 256)
                || !matches!(candidate.state.as_str(), "prepared" | "verified" | "stale")
            {
                return Err(Code::InvalidRequest);
            }
        }
        if let Some(job) = &self.job {
            job.validate()?;
        }
        if self.recent_commands.len() > 32
            || self
                .recent_commands
                .iter()
                .any(|value| value.validate().is_err())
            || self.skipped_candidates.len() > 256
            || !self
                .skipped_candidates
                .iter()
                .all(|value| bounded_text(value, 256))
        {
            return Err(Code::InvalidRequest);
        }
        if let Some(manual) = &self.manual_stop {
            manual.core.validate()?;
            manual.force.validate()?;
        }
        Ok(())
    }

    pub fn receipt(&self, id: &OperationId) -> Option<&CommandReceipt> {
        self.recent_commands.iter().find(|value| &value.id == id)
    }

    pub fn active_transaction(&self) -> bool {
        self.manual_stop.is_some() || self.job.as_ref().is_some_and(|job| !job.terminal())
    }

    pub fn protected_running(&self) -> bool {
        self.core.running() || self.core.protected_uncertainty() || self.manual_stop.is_some()
    }

    /// True when the manager still reports the exact instance this GUI
    /// confirmed. A replacement identity is never retargeted by a later status.
    pub fn identity_matches(&self, pid: u32, started_at: u64) -> bool {
        self.core.identity.as_ref().is_some_and(|identity| {
            identity.pid == pid
                && i64::try_from(started_at).is_ok_and(|value| identity.started_at == value)
        })
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Method {
    Hello,
    Status,
    PrepareCandidate,
    Start,
    Stop,
    ForceStop,
    RestartNow,
    ScheduleIdleRestart,
    CancelIdleRestart,
    SetAutoPolicy,
    HandoffManager,
    RegisterCustom,
    HandoffManagerV2,
    OperationResult,
    ConfigureTarget,
    RunTool,
}

impl Method {
    pub fn as_str(self) -> &'static str {
        match self {
            Self::Hello => "hello",
            Self::Status => "status",
            Self::PrepareCandidate => "prepare_candidate",
            Self::Start => "start",
            Self::Stop => "stop",
            Self::ForceStop => "force_stop",
            Self::RestartNow => "restart_now",
            Self::ScheduleIdleRestart => "schedule_idle_restart",
            Self::CancelIdleRestart => "cancel_idle_restart",
            Self::SetAutoPolicy => "set_auto_policy",
            Self::HandoffManager => "handoff_manager",
            Self::RegisterCustom => "register_custom",
            Self::HandoffManagerV2 => "handoff_manager_v2",
            Self::OperationResult => "operation_result",
            Self::ConfigureTarget => "configure_target",
            Self::RunTool => "run_tool",
        }
    }

    #[cfg(test)]
    fn parse(value: &str) -> Result<Self, Code> {
        Ok(match value {
            "hello" => Self::Hello,
            "status" => Self::Status,
            "prepare_candidate" => Self::PrepareCandidate,
            "start" => Self::Start,
            "stop" => Self::Stop,
            "force_stop" => Self::ForceStop,
            "restart_now" => Self::RestartNow,
            "schedule_idle_restart" => Self::ScheduleIdleRestart,
            "cancel_idle_restart" => Self::CancelIdleRestart,
            "set_auto_policy" => Self::SetAutoPolicy,
            "handoff_manager" => Self::HandoffManager,
            "register_custom" => Self::RegisterCustom,
            "handoff_manager_v2" => Self::HandoffManagerV2,
            "operation_result" => Self::OperationResult,
            "configure_target" => Self::ConfigureTarget,
            "run_tool" => Self::RunTool,
            _ => return Err(Code::InvalidRequest),
        })
    }
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub enum Payload {
    Hello,
    Status,
    PrepareCandidate {
        source_app: String,
    },
    Start {
        candidate_id: String,
    },
    Stop {
        confirmed_inflight: bool,
    },
    ForceStop {
        stop_operation_id: OperationId,
    },
    RestartNow {
        candidate_id: String,
        confirmed_inflight: bool,
    },
    ScheduleIdleRestart {
        candidate_id: String,
        replace_operation_id: Option<OperationId>,
    },
    CancelIdleRestart {
        operation_id: OperationId,
    },
    SetAutoPolicy {
        enabled: bool,
    },
    HandoffManager {
        candidate_id: String,
    },
    RegisterCustom(coordination::RegisterCustomPayload),
    HandoffManagerV2(coordination::HandoffManagerV2Payload),
    OperationResult(coordination::OperationResultPayload),
    ConfigureTarget {
        config_path: String,
        state_dir: String,
        source: String,
        candidate_id: String,
    },
    RunTool {
        kind: String,
        candidate_id: String,
    },
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Request {
    pub v: u32,
    pub id: OperationId,
    pub method: Method,
    pub expected_revision: Option<Revision>,
    pub expected_core: Option<Identity>,
    pub payload: Payload,
}

impl Request {
    fn new(
        id: OperationId,
        method: Method,
        expected_revision: Option<Revision>,
        expected_core: Option<Identity>,
        payload: Payload,
    ) -> Self {
        Self {
            v: PROTOCOL_VERSION,
            id,
            method,
            expected_revision,
            expected_core,
            payload,
        }
    }

    pub fn hello(id: OperationId) -> Self {
        Self::new(id, Method::Hello, None, None, Payload::Hello)
    }

    pub fn status(id: OperationId) -> Self {
        Self::new(id, Method::Status, None, None, Payload::Status)
    }

    pub fn prepare_candidate(id: OperationId, revision: Revision, source_app: String) -> Self {
        Self::new(
            id,
            Method::PrepareCandidate,
            Some(revision),
            None,
            Payload::PrepareCandidate { source_app },
        )
    }

    pub fn start(id: OperationId, revision: Revision, candidate_id: String) -> Self {
        Self::new(
            id,
            Method::Start,
            Some(revision),
            None,
            Payload::Start { candidate_id },
        )
    }

    pub fn stop(
        id: OperationId,
        revision: Revision,
        core: Identity,
        confirmed_inflight: bool,
    ) -> Self {
        Self::new(
            id,
            Method::Stop,
            Some(revision),
            Some(core),
            Payload::Stop { confirmed_inflight },
        )
    }

    pub fn force_stop(id: OperationId, target: ForceStopTarget) -> Result<Self, Code> {
        target.validate()?;
        if id == target.stop_operation_id {
            return Err(Code::InvalidRequest);
        }
        Ok(Self::new(
            id,
            Method::ForceStop,
            Some(target.expected_revision),
            Some(target.expected_core),
            Payload::ForceStop {
                stop_operation_id: target.stop_operation_id,
            },
        ))
    }

    pub fn restart_now(
        id: OperationId,
        revision: Revision,
        core: Identity,
        candidate_id: String,
        confirmed_inflight: bool,
    ) -> Self {
        Self::new(
            id,
            Method::RestartNow,
            Some(revision),
            Some(core),
            Payload::RestartNow {
                candidate_id,
                confirmed_inflight,
            },
        )
    }

    pub fn schedule_idle_restart(
        id: OperationId,
        revision: Revision,
        core: Identity,
        candidate_id: String,
        replace_operation_id: Option<OperationId>,
    ) -> Self {
        Self::new(
            id,
            Method::ScheduleIdleRestart,
            Some(revision),
            Some(core),
            Payload::ScheduleIdleRestart {
                candidate_id,
                replace_operation_id,
            },
        )
    }

    pub fn cancel_idle_restart(
        id: OperationId,
        revision: Revision,
        operation_id: OperationId,
    ) -> Self {
        Self::new(
            id,
            Method::CancelIdleRestart,
            Some(revision),
            None,
            Payload::CancelIdleRestart { operation_id },
        )
    }

    pub fn set_auto_policy(id: OperationId, revision: Revision, enabled: bool) -> Self {
        Self::new(
            id,
            Method::SetAutoPolicy,
            Some(revision),
            None,
            Payload::SetAutoPolicy { enabled },
        )
    }

    pub fn handoff_manager(id: OperationId, revision: Revision, candidate_id: String) -> Self {
        Self::new(
            id,
            Method::HandoffManager,
            Some(revision),
            None,
            Payload::HandoffManager { candidate_id },
        )
    }

    pub fn register_custom(
        id: OperationId,
        revision: Revision,
        payload: coordination::RegisterCustomPayload,
    ) -> Result<Self, Code> {
        payload.validate(&id)?;
        Ok(Self::new(
            id,
            Method::RegisterCustom,
            Some(revision),
            None,
            Payload::RegisterCustom(payload),
        ))
    }

    pub fn handoff_manager_v2(
        id: OperationId,
        revision: Revision,
        payload: coordination::HandoffManagerV2Payload,
    ) -> Result<Self, Code> {
        payload.validate()?;
        Ok(Self::new(
            id,
            Method::HandoffManagerV2,
            Some(revision),
            None,
            Payload::HandoffManagerV2(payload),
        ))
    }

    pub fn operation_result(id: OperationId, operation_id: OperationId) -> Self {
        Self::new(
            id,
            Method::OperationResult,
            None,
            None,
            Payload::OperationResult(coordination::OperationResultPayload { operation_id }),
        )
    }

    pub fn coordination_digest(&self) -> Result<String, Code> {
        let bytes = coordination::canonical_request_bytes(self)?;
        hash::sha256_reader(bytes.as_slice()).map_err(|_| Code::Io)
    }

    pub fn configure_target(
        id: OperationId,
        revision: Revision,
        target: LaunchTarget,
    ) -> Result<Self, Code> {
        Self::configure_target_with_core(id, revision, target, None)
    }

    /// A configure request that transfers an externally verified launch target
    /// binds the instance identity the GUI captured from its live snapshot. The
    /// manager arbitrates that identity against the external instance and the
    /// proposed config/state at commit time.
    pub fn configure_target_with_core(
        id: OperationId,
        revision: Revision,
        target: LaunchTarget,
        expected_core: Option<Identity>,
    ) -> Result<Self, Code> {
        target.validate()?;
        if let Some(identity) = &expected_core {
            identity.validate()?;
        }
        Ok(Self::new(
            id,
            Method::ConfigureTarget,
            Some(revision),
            expected_core,
            Payload::ConfigureTarget {
                config_path: target.config_path,
                state_dir: target.state_dir,
                source: target.source,
                candidate_id: target.candidate_id,
            },
        ))
    }

    pub fn run_tool(
        id: OperationId,
        revision: Revision,
        kind: String,
        candidate_id: String,
    ) -> Result<Self, Code> {
        if !matches!(kind.as_str(), "init" | "migrate") || !bounded_text(&candidate_id, 256) {
            return Err(Code::InvalidRequest);
        }
        Ok(Self::new(
            id,
            Method::RunTool,
            Some(revision),
            None,
            Payload::RunTool { kind, candidate_id },
        ))
    }

    pub fn to_bytes(&self) -> Result<Vec<u8>, Code> {
        let mut object = serde_json::Map::new();
        object.insert("v".into(), serde_json::json!(PROTOCOL_VERSION));
        object.insert("id".into(), serde_json::json!(self.id));
        object.insert("method".into(), serde_json::json!(self.method.as_str()));
        if let Some(revision) = &self.expected_revision {
            object.insert("expected_revision".into(), serde_json::json!(revision));
        }
        if let Some(core) = &self.expected_core {
            object.insert("expected_core".into(), serde_json::json!(core));
        }
        object.insert("payload".into(), payload_to_value(&self.payload)?);
        let encoded =
            serde_json::to_vec(&serde_json::Value::Object(object)).map_err(|_| Code::Protocol)?;
        if encoded.len() > MAX_FRAME_BYTES {
            return Err(Code::TooLarge);
        }
        Ok(encoded)
    }
}

fn payload_to_value(payload: &Payload) -> Result<serde_json::Value, Code> {
    let value = match payload {
        Payload::Hello | Payload::Status => serde_json::json!({}),
        Payload::PrepareCandidate { source_app } => serde_json::json!({"source_app": source_app}),
        Payload::Start { candidate_id } => serde_json::json!({"candidate_id": candidate_id}),
        Payload::Stop { confirmed_inflight } => {
            serde_json::json!({"confirmed_inflight": confirmed_inflight})
        }
        Payload::ForceStop { stop_operation_id } => {
            serde_json::json!({"stop_operation_id": stop_operation_id})
        }
        Payload::RestartNow {
            candidate_id,
            confirmed_inflight,
        } => serde_json::json!({
            "candidate_id": candidate_id,
            "confirmed_inflight": confirmed_inflight
        }),
        Payload::ScheduleIdleRestart {
            candidate_id,
            replace_operation_id,
        } => {
            let mut object = serde_json::Map::new();
            object.insert("candidate_id".into(), serde_json::json!(candidate_id));
            if let Some(replace) = replace_operation_id {
                object.insert("replace_operation_id".into(), serde_json::json!(replace));
            }
            serde_json::Value::Object(object)
        }
        Payload::CancelIdleRestart { operation_id } => {
            serde_json::json!({"operation_id": operation_id})
        }
        Payload::SetAutoPolicy { enabled } => serde_json::json!({"enabled": enabled}),
        Payload::HandoffManager { candidate_id } => {
            serde_json::json!({"candidate_id": candidate_id})
        }
        Payload::RegisterCustom(payload) => {
            serde_json::to_value(payload).map_err(|_| Code::Protocol)?
        }
        Payload::HandoffManagerV2(payload) => {
            serde_json::to_value(payload).map_err(|_| Code::Protocol)?
        }
        Payload::OperationResult(payload) => {
            serde_json::to_value(payload).map_err(|_| Code::Protocol)?
        }
        Payload::ConfigureTarget {
            config_path,
            state_dir,
            source,
            candidate_id,
        } => serde_json::json!({
            "config_path": config_path,
            "state_dir": state_dir,
            "source": source,
            "candidate_id": candidate_id
        }),
        Payload::RunTool { kind, candidate_id } => {
            serde_json::json!({"kind": kind, "candidate_id": candidate_id})
        }
    };
    Ok(value)
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct ForceStopTarget {
    pub expected_revision: Revision,
    pub expected_core: Identity,
    pub stop_operation_id: OperationId,
}

impl ForceStopTarget {
    #[cfg(test)]
    pub fn new(
        expected_revision: Revision,
        expected_core: Identity,
        stop_operation_id: OperationId,
    ) -> Result<Self, Code> {
        let value = Self {
            expected_revision,
            expected_core,
            stop_operation_id,
        };
        value.validate()?;
        Ok(value)
    }

    pub fn validate(&self) -> Result<(), Code> {
        self.expected_core.validate()
    }
}

#[cfg(test)]
pub fn decode_request(raw: &[u8]) -> Result<Request, Code> {
    let value: serde_json::Value = decode_frame(raw)?;
    let object = exact_object(
        &value,
        &["v", "id", "method", "payload"],
        &["expected_revision", "expected_core"],
    )?;
    if required(object, "v")?.as_u64() != Some(PROTOCOL_VERSION as u64) {
        return Err(Code::InvalidRequest);
    }
    let id = OperationId::parse(
        required(object, "id")?
            .as_str()
            .ok_or(Code::InvalidRequest)?,
    )?;
    let method = Method::parse(
        required(object, "method")?
            .as_str()
            .ok_or(Code::InvalidRequest)?,
    )?;
    let expected_revision = match object.get("expected_revision") {
        None => None,
        Some(serde_json::Value::Null) => return Err(Code::InvalidRequest),
        Some(value) => Some(Revision::parse(
            value.as_str().ok_or(Code::InvalidRequest)?,
        )?),
    };
    let expected_core = match object.get("expected_core") {
        None => None,
        Some(serde_json::Value::Null) => return Err(Code::InvalidRequest),
        Some(value) => {
            Some(serde_json::from_value(value.clone()).map_err(|_| Code::InvalidRequest)?)
        }
    };
    if method == Method::OperationResult {
        if expected_revision.is_some() {
            return Err(Code::InvalidRequest);
        }
    } else if !matches!(method, Method::Hello | Method::Status) && expected_revision.is_none() {
        return Err(Code::InvalidRequest);
    }
    let payload_value = required(object, "payload")?;
    let payload = match method {
        Method::Hello => {
            exact_object(payload_value, &[], &[])?;
            Payload::Hello
        }
        Method::Status => {
            exact_object(payload_value, &[], &[])?;
            Payload::Status
        }
        Method::PrepareCandidate => {
            let map = exact_object(payload_value, &["source_app"], &[])?;
            Payload::PrepareCandidate {
                source_app: bounded_string(required(map, "source_app")?, 4096)?,
            }
        }
        Method::Start => {
            let map = exact_object(payload_value, &["candidate_id"], &[])?;
            Payload::Start {
                candidate_id: bounded_string(required(map, "candidate_id")?, 256)?,
            }
        }
        Method::Stop => {
            let map = exact_object(payload_value, &["confirmed_inflight"], &[])?;
            Payload::Stop {
                confirmed_inflight: required(map, "confirmed_inflight")?
                    .as_bool()
                    .ok_or(Code::InvalidRequest)?,
            }
        }
        Method::ForceStop => {
            let map = exact_object(payload_value, &["stop_operation_id"], &[])?;
            let stop = OperationId::parse(
                required(map, "stop_operation_id")?
                    .as_str()
                    .ok_or(Code::InvalidRequest)?,
            )?;
            if expected_core.is_none() || stop == id {
                return Err(Code::InvalidRequest);
            }
            Payload::ForceStop {
                stop_operation_id: stop,
            }
        }
        Method::RestartNow => {
            let map = exact_object(payload_value, &["candidate_id", "confirmed_inflight"], &[])?;
            Payload::RestartNow {
                candidate_id: bounded_string(required(map, "candidate_id")?, 256)?,
                confirmed_inflight: required(map, "confirmed_inflight")?
                    .as_bool()
                    .ok_or(Code::InvalidRequest)?,
            }
        }
        Method::ScheduleIdleRestart => {
            let map = exact_object(payload_value, &["candidate_id"], &["replace_operation_id"])?;
            let replace = match map.get("replace_operation_id") {
                None | Some(serde_json::Value::Null) => None,
                Some(value) => Some(OperationId::parse(
                    value.as_str().ok_or(Code::InvalidRequest)?,
                )?),
            };
            Payload::ScheduleIdleRestart {
                candidate_id: bounded_string(required(map, "candidate_id")?, 256)?,
                replace_operation_id: replace,
            }
        }
        Method::CancelIdleRestart => {
            let map = exact_object(payload_value, &["operation_id"], &[])?;
            Payload::CancelIdleRestart {
                operation_id: OperationId::parse(
                    required(map, "operation_id")?
                        .as_str()
                        .ok_or(Code::InvalidRequest)?,
                )?,
            }
        }
        Method::SetAutoPolicy => {
            let map = exact_object(payload_value, &["enabled"], &[])?;
            Payload::SetAutoPolicy {
                enabled: required(map, "enabled")?
                    .as_bool()
                    .ok_or(Code::InvalidRequest)?,
            }
        }
        Method::HandoffManager => {
            let map = exact_object(payload_value, &["candidate_id"], &[])?;
            Payload::HandoffManager {
                candidate_id: bounded_string(required(map, "candidate_id")?, 256)?,
            }
        }
        Method::RegisterCustom => {
            let map = exact_object(
                payload_value,
                &["snapshot_ref", "snapshot_sha256", "settings_revision"],
                &[],
            )?;
            let payload = coordination::RegisterCustomPayload {
                snapshot_ref: OperationId::parse(
                    required(map, "snapshot_ref")?
                        .as_str()
                        .ok_or(Code::InvalidRequest)?,
                )?,
                snapshot_sha256: sha256_string(required(map, "snapshot_sha256")?)?,
                settings_revision: Revision::parse(
                    required(map, "settings_revision")?
                        .as_str()
                        .ok_or(Code::InvalidRequest)?,
                )?,
            };
            payload.validate(&id)?;
            Payload::RegisterCustom(payload)
        }
        Method::HandoffManagerV2 => {
            let map = exact_object(payload_value, &["candidate_id", "successor_build"], &[])?;
            let candidate_id = bounded_string(required(map, "candidate_id")?, 256)?;
            let successor_build: Build =
                serde_json::from_value(required(map, "successor_build")?.clone())
                    .map_err(|_| Code::InvalidRequest)?;
            successor_build.validate()?;
            Payload::HandoffManagerV2(coordination::HandoffManagerV2Payload {
                candidate_id,
                successor_build,
            })
        }
        Method::OperationResult => {
            let map = exact_object(payload_value, &["operation_id"], &[])?;
            Payload::OperationResult(coordination::OperationResultPayload {
                operation_id: OperationId::parse(
                    required(map, "operation_id")?
                        .as_str()
                        .ok_or(Code::InvalidRequest)?,
                )?,
            })
        }
        Method::ConfigureTarget => {
            let map = exact_object(
                payload_value,
                &["config_path", "state_dir", "source", "candidate_id"],
                &[],
            )?;
            let target = LaunchTarget {
                config_path: bounded_string(required(map, "config_path")?, 4096)?,
                state_dir: bounded_string(required(map, "state_dir")?, 4096)?,
                source: bounded_string(required(map, "source")?, 256)?,
                candidate_id: bounded_string(required(map, "candidate_id")?, 256)?,
            };
            target.validate()?;
            Payload::ConfigureTarget {
                config_path: target.config_path,
                state_dir: target.state_dir,
                source: target.source,
                candidate_id: target.candidate_id,
            }
        }
        Method::RunTool => {
            let map = exact_object(payload_value, &["kind", "candidate_id"], &[])?;
            let kind = bounded_string(required(map, "kind")?, 16)?;
            if !matches!(kind.as_str(), "init" | "migrate") {
                return Err(Code::InvalidRequest);
            }
            Payload::RunTool {
                kind,
                candidate_id: bounded_string(required(map, "candidate_id")?, 256)?,
            }
        }
    };
    match &payload {
        Payload::RegisterCustom(payload) => {
            if expected_core.is_some() || payload.validate(&id).is_err() {
                return Err(Code::InvalidRequest);
            }
        }
        Payload::HandoffManagerV2(payload) => {
            if expected_core.is_some() || payload.validate().is_err() {
                return Err(Code::InvalidRequest);
            }
        }
        Payload::OperationResult(_) if expected_core.is_some() => {
            return Err(Code::InvalidRequest);
        }
        _ => {}
    }
    Ok(Request {
        v: PROTOCOL_VERSION,
        id,
        method,
        expected_revision,
        expected_core,
        payload,
    })
}

pub fn decode_reply(raw: &[u8]) -> Result<Reply, Code> {
    let value: serde_json::Value = decode_frame(raw)?;
    let object = exact_object(&value, &["v", "id", "result", "error"], &[])?;
    if required(object, "v")?.as_u64() != Some(PROTOCOL_VERSION as u64) {
        return Err(Code::InvalidRequest);
    }
    let id = OperationId::parse(
        required(object, "id")?
            .as_str()
            .ok_or(Code::InvalidRequest)?,
    )?;
    let result = decode_result_value(required(object, "result")?)?;
    let error = decode_error_value(required(object, "error")?)?;
    if result.is_some() == error.is_some() {
        return Err(Code::InvalidRequest);
    }
    Ok(Reply {
        v: PROTOCOL_VERSION,
        id,
        result,
        error,
    })
}

fn decode_result_value(value: &serde_json::Value) -> Result<Option<ReplyResult>, Code> {
    if value.is_null() {
        return Ok(None);
    }
    let object = value.as_object().ok_or(Code::InvalidRequest)?;
    let kind = required(object, "kind")?
        .as_str()
        .ok_or(Code::InvalidRequest)?;
    let result = match kind {
        "hello" => {
            exact_object(
                value,
                &["kind", "manager_build", "manager_ipc", "capabilities"],
                &[],
            )?;
            let hello: HelloResult =
                serde_json::from_value(value.clone()).map_err(|_| Code::InvalidRequest)?;
            hello.validate()?;
            ReplyResult::Hello(hello)
        }
        "status" => {
            exact_object(value, &["kind", "status"], &[])?;
            let reply: StatusReply =
                serde_json::from_value(value.clone()).map_err(|_| Code::InvalidRequest)?;
            if reply.kind != "status" {
                return Err(Code::InvalidRequest);
            }
            reply.status.validate()?;
            ReplyResult::Status(reply)
        }
        "accepted" => {
            exact_object(value, &["kind", "operation_id", "accepted_revision"], &[])?;
            let accepted: CommandAccepted =
                serde_json::from_value(value.clone()).map_err(|_| Code::InvalidRequest)?;
            if accepted.kind != "accepted" {
                return Err(Code::InvalidRequest);
            }
            ReplyResult::Accepted(accepted)
        }
        "operation_result" => {
            ReplyResult::OperationResult(coordination::decode_operation_result(value)?)
        }
        _ => return Err(Code::InvalidRequest),
    };
    Ok(Some(result))
}

fn decode_error_value(value: &serde_json::Value) -> Result<Option<ReplyError>, Code> {
    if value.is_null() {
        return Ok(None);
    }
    let object = exact_object(value, &["code"], &["current_status"])?;
    let code = required(object, "code")?
        .as_str()
        .ok_or(Code::InvalidRequest)?;
    if !known_error_code(code) {
        return Err(Code::InvalidRequest);
    }
    let current = object.get("current_status");
    let current_status = match (code, current) {
        (CODE_REVISION_CONFLICT, Some(value)) if !value.is_null() => {
            let status: ManagerStatus =
                serde_json::from_value(value.clone()).map_err(|_| Code::InvalidRequest)?;
            status.validate()?;
            Some(status)
        }
        (CODE_REVISION_CONFLICT, _) => return Err(Code::InvalidRequest),
        (_, Some(_)) => return Err(Code::InvalidRequest),
        _ => None,
    };
    Ok(Some(ReplyError {
        code: code.to_owned(),
        current_status,
    }))
}

pub(crate) fn decode_frame(raw: &[u8]) -> Result<serde_json::Value, Code> {
    if raw.is_empty() || raw.len() > MAX_FRAME_BYTES {
        return Err(Code::InvalidRequest);
    }
    std::str::from_utf8(raw).map_err(|_| Code::InvalidRequest)?;
    if !no_duplicate_keys(raw) {
        return Err(Code::InvalidRequest);
    }
    let value: serde_json::Value = serde_json::from_slice(raw).map_err(|_| Code::InvalidRequest)?;
    if !value.is_object() {
        return Err(Code::InvalidRequest);
    }
    Ok(value)
}

pub(crate) fn exact_object<'a>(
    value: &'a serde_json::Value,
    required_keys: &[&str],
    optional_keys: &[&str],
) -> Result<&'a serde_json::Map<String, serde_json::Value>, Code> {
    let object = value.as_object().ok_or(Code::InvalidRequest)?;
    for key in object.keys() {
        if !required_keys.contains(&key.as_str()) && !optional_keys.contains(&key.as_str()) {
            return Err(Code::InvalidRequest);
        }
    }
    for key in required_keys {
        if !object.contains_key(*key) {
            return Err(Code::InvalidRequest);
        }
    }
    Ok(object)
}

pub(crate) fn required<'a>(
    object: &'a serde_json::Map<String, serde_json::Value>,
    key: &str,
) -> Result<&'a serde_json::Value, Code> {
    object.get(key).ok_or(Code::InvalidRequest)
}

#[cfg(test)]
fn bounded_string(value: &serde_json::Value, max: usize) -> Result<String, Code> {
    let text = value.as_str().ok_or(Code::InvalidRequest)?;
    if !bounded_text(text, max) {
        return Err(Code::InvalidRequest);
    }
    Ok(text.to_owned())
}

#[cfg(test)]
fn sha256_string(value: &serde_json::Value) -> Result<String, Code> {
    let text = value.as_str().ok_or(Code::InvalidRequest)?;
    if !sha256_hex(text) {
        return Err(Code::InvalidRequest);
    }
    Ok(text.to_owned())
}

pub fn known_error_code(value: &str) -> bool {
    matches!(
        value,
        CODE_INVALID_REQUEST
            | CODE_REQUEST_ID_CONFLICT
            | CODE_REVISION_CONFLICT
            | CODE_CORE_IDENTITY_UNVERIFIED
            | CODE_CORE_IDENTITY_MISMATCH
            | CODE_TRANSACTION_BUSY
            | CODE_CORE_STOP_NOT_CURRENT
            | CODE_CORE_NOT_OWNED
            | CODE_CORE_STOP_UNVERIFIED
            | CODE_CORE_FORCE_EARLY
            | CODE_CORE_FORCE_ALREADY_REQUESTED
            | CODE_IO
            | CODE_UNSUPPORTED
    )
}

pub fn blocked_force_code(value: &str) -> bool {
    matches!(
        value,
        CODE_CORE_NOT_OWNED
            | CODE_CORE_STOP_UNVERIFIED
            | CODE_CORE_FORCE_EARLY
            | CODE_CORE_FORCE_ALREADY_REQUESTED
            | CODE_CORE_IDENTITY_UNVERIFIED
            | CODE_CORE_IDENTITY_MISMATCH
            | CODE_TRANSACTION_BUSY
            | CODE_IO
    )
}

pub fn code_from_manager(value: &str) -> Code {
    match value {
        "runtime_unsupported" => Code::RuntimeUnsupported,
        "source_invalid" => Code::SourceInvalid,
        "source_changed" => Code::SourceChanged,
        "signature_invalid" => Code::SignatureInvalid,
        "bundle_mismatch" => Code::BundleMismatch,
        "team_mismatch" => Code::TeamMismatch,
        "release_manifest_invalid" => Code::ReleaseManifestInvalid,
        "app_contract_invalid" => Code::AppContractInvalid,
        "code_digest_mismatch" => Code::ExecutableDigestMismatch,
        "binary_digest_mismatch" => Code::BinaryDigestMismatch,
        "runtime_io" => Code::RuntimeIo,
        "runtime_version_exists" => Code::RuntimeVersionExists,
        "candidate_invalid" => Code::CandidateInvalid,
        "settings_invalid" => Code::SettingsInvalid,
        CODE_INVALID_REQUEST => Code::InvalidRequest,
        CODE_REQUEST_ID_CONFLICT => Code::RequestIdConflict,
        CODE_REVISION_CONFLICT => Code::RevisionConflict,
        CODE_CORE_IDENTITY_UNVERIFIED => Code::CoreIdentityUnverified,
        CODE_CORE_IDENTITY_MISMATCH => Code::CoreIdentityMismatch,
        CODE_TRANSACTION_BUSY => Code::TransactionBusy,
        CODE_CORE_STOP_NOT_CURRENT => Code::CoreStopNotCurrent,
        CODE_CORE_NOT_OWNED => Code::CoreNotOwned,
        CODE_CORE_STOP_UNVERIFIED => Code::CoreStopUnverified,
        CODE_CORE_FORCE_EARLY => Code::CoreForceEarly,
        CODE_CORE_FORCE_ALREADY_REQUESTED => Code::CoreForceAlreadyRequested,
        CODE_IO => Code::Io,
        CODE_UNSUPPORTED => Code::Unsupported,
        _ => Code::Protocol,
    }
}

pub fn bounded_text(value: &str, max: usize) -> bool {
    !value.is_empty()
        && value.len() <= max
        && !value
            .chars()
            .any(|character| character.is_control() || character == '\u{7f}')
}

pub fn format_id(value: &str) -> bool {
    !value.is_empty()
        && value.len() <= 128
        && value.bytes().all(|byte| {
            byte.is_ascii_lowercase()
                || byte.is_ascii_digit()
                || matches!(byte, b'.' | b'_' | b'+' | b'-')
        })
}

pub fn sha256_hex(value: &str) -> bool {
    value.len() == 64
        && value
            .bytes()
            .all(|byte| byte.is_ascii_digit() || (b'a'..=b'f').contains(&byte))
}

pub fn commit_hex(value: &str) -> bool {
    value.len() == 40
        && value
            .bytes()
            .all(|byte| byte.is_ascii_digit() || (b'a'..=b'f').contains(&byte))
}

pub fn code_token(value: &str) -> bool {
    !value.is_empty()
        && value.len() <= 256
        && value
            .bytes()
            .all(|byte| byte.is_ascii_alphanumeric() || matches!(byte, b'.' | b'_' | b'-'))
}

/// Manager process facts that are safe to expose to the renderer.
#[derive(Clone, Debug, Serialize, PartialEq, Eq)]
pub struct ManagerSnapshot {
    pub native_seam: NativeSeam,
    pub connected: bool,
    pub status: Option<ManagerStatus>,
    pub core: crate::core::CoreState,
    pub code: Option<Code>,
}

/// Sanitized compatibility facts. Private paths, digests and token never cross
/// this native observation boundary.
#[derive(Clone, Debug, Serialize, PartialEq, Eq)]
pub struct ContractProof {
    pub kind: String,
    pub identity: Identity,
    pub build: ContractBuild,
    pub control_contract: crate::services::ControlContract,
}

#[derive(Clone, Debug, Serialize, PartialEq, Eq)]
pub struct ContractBuild {
    pub version: String,
    pub commit: String,
}

#[derive(Clone, Debug, Serialize, PartialEq, Eq)]
pub struct NativeSeam {
    pub version: u32,
    pub epoch: String,
    pub sequence: String,
    pub compatibility: Option<ContractProof>,
}

/// One explicit typed action from the GUI. There is deliberately no generic
/// command, signal, PID or executable-path variant.
#[derive(Clone, Debug, Deserialize)]
#[serde(tag = "action", rename_all = "snake_case", deny_unknown_fields)]
pub enum ManagerAction {
    PrepareCandidate {
        expected_revision: Revision,
        source_app: String,
    },
    Start {
        expected_revision: Revision,
        candidate_id: String,
    },
    Stop {
        expected_revision: Revision,
        expected_core: Identity,
        confirmed_inflight: bool,
    },
    ForceStop {
        target: ForceStopTarget,
    },
    RestartNow {
        expected_revision: Revision,
        expected_core: Identity,
        candidate_id: String,
        confirmed_inflight: bool,
    },
    ScheduleIdleRestart {
        expected_revision: Revision,
        #[serde(default)]
        expected_core: Option<Identity>,
        candidate_id: String,
        replace_operation_id: Option<OperationId>,
    },
    CancelIdleRestart {
        expected_revision: Revision,
        operation_id: OperationId,
    },
    SetAutoPolicy {
        expected_revision: Revision,
        enabled: bool,
    },
    ConfigureTarget {
        expected_revision: Revision,
        config_path: String,
        state_dir: String,
        source: String,
        candidate_id: String,
    },
    RunTool {
        expected_revision: Revision,
        kind: String,
        candidate_id: String,
    },
    HandoffManager {
        expected_revision: Revision,
        candidate_id: String,
    },
}

/// The existing legacy action or an exact renderer-owned operation envelope.
/// Both variants reject unknown fields, so malformed envelopes cannot fall
/// through to an ID-generating legacy action.
#[derive(Clone, Debug, Deserialize)]
#[serde(untagged, deny_unknown_fields)]
pub enum ManagerActionInput {
    Identified {
        request_id: OperationId,
        command: ManagerAction,
    },
    Legacy(ManagerAction),
}

impl ManagerActionInput {
    pub(crate) fn execute(self, core: &crate::core::CoreManager) -> Result<Reply, ManagerError> {
        match self {
            Self::Identified {
                request_id,
                command,
            } => core.manager_action_with_id(command, request_id),
            Self::Legacy(action) => core.manager_action(action),
        }
    }
}

impl ManagerAction {
    /// Validate captured schedule authority before recovery, not after it.
    pub fn validate_preflight(&self) -> Result<(), Code> {
        if let Self::ScheduleIdleRestart { expected_core, .. } = self {
            expected_core
                .as_ref()
                .ok_or(Code::InvalidRequest)?
                .validate()?;
        }
        Ok(())
    }

    pub fn into_request(self, id: OperationId) -> Result<Request, Code> {
        self.validate_preflight()?;
        let request = match self {
            Self::PrepareCandidate {
                expected_revision,
                source_app,
            } => Request::prepare_candidate(id, expected_revision, source_app),
            Self::Start {
                expected_revision,
                candidate_id,
            } => Request::start(id, expected_revision, candidate_id),
            Self::Stop {
                expected_revision,
                expected_core,
                confirmed_inflight,
            } => Request::stop(id, expected_revision, expected_core, confirmed_inflight),
            Self::ForceStop { target } => Request::force_stop(id, target)?,
            Self::RestartNow {
                expected_revision,
                expected_core,
                candidate_id,
                confirmed_inflight,
            } => Request::restart_now(
                id,
                expected_revision,
                expected_core,
                candidate_id,
                confirmed_inflight,
            ),
            Self::ScheduleIdleRestart {
                expected_revision,
                expected_core,
                candidate_id,
                replace_operation_id,
            } => Request::schedule_idle_restart(
                id,
                expected_revision,
                expected_core.ok_or(Code::InvalidRequest)?,
                candidate_id,
                replace_operation_id,
            ),
            Self::CancelIdleRestart {
                expected_revision,
                operation_id,
            } => Request::cancel_idle_restart(id, expected_revision, operation_id),
            Self::SetAutoPolicy {
                expected_revision,
                enabled,
            } => Request::set_auto_policy(id, expected_revision, enabled),
            Self::ConfigureTarget {
                expected_revision,
                config_path,
                state_dir,
                source,
                candidate_id,
            } => Request::configure_target(
                id,
                expected_revision,
                LaunchTarget {
                    config_path,
                    state_dir,
                    source,
                    candidate_id,
                },
            )?,
            Self::RunTool {
                expected_revision,
                kind,
                candidate_id,
            } => Request::run_tool(id, expected_revision, kind, candidate_id)?,
            Self::HandoffManager {
                expected_revision,
                candidate_id,
            } => Request::handoff_manager(id, expected_revision, candidate_id),
        };
        Ok(request)
    }
}

#[tauri::command]
pub async fn manager_status(app: tauri::AppHandle) -> Result<ManagerSnapshot, Code> {
    use tauri::Manager;
    // Scheduling, admission, local files, both IPC reads and HTTP share D.
    let deadline = std::time::Instant::now() + std::time::Duration::from_secs(3);
    let core = app
        .state::<std::sync::Arc<crate::core::CoreManager>>()
        .inner()
        .clone();
    let settings = app
        .state::<std::sync::Arc<crate::settings::SettingsStore>>()
        .inner()
        .clone();
    Ok(core.proof_snapshot(settings, deadline).await)
}

#[tauri::command]
pub async fn manager_action(
    action: ManagerActionInput,
    app: tauri::AppHandle,
) -> Result<Reply, ManagerError> {
    use tauri::Manager;
    tauri::async_runtime::spawn_blocking(move || {
        action.execute(&app.state::<std::sync::Arc<crate::core::CoreManager>>())
    })
    .await
    .map_err(|_| ManagerError::from(Code::Io))?
}

pub(crate) fn no_duplicate_keys(raw: &[u8]) -> bool {
    let mut index = 0;
    scan_json_value(raw, &mut index, 0).is_some() && {
        skip_ws(raw, &mut index);
        index == raw.len()
    }
}

fn skip_ws(raw: &[u8], index: &mut usize) -> bool {
    while *index < raw.len() && matches!(raw[*index], b' ' | b'\n' | b'\r' | b'\t') {
        *index += 1;
    }
    true
}

fn scan_string_end(raw: &[u8], index: &mut usize) -> Option<usize> {
    if raw.get(*index) != Some(&b'"') {
        return None;
    }
    *index += 1;
    let start = *index;
    while *index < raw.len() {
        match raw[*index] {
            b'"' => {
                let end = *index;
                *index += 1;
                return Some(end);
            }
            b'\\' => {
                *index += 1;
                if *index >= raw.len() {
                    return None;
                }
                *index += 1;
            }
            byte if byte < 0x20 => return None,
            _ => *index += 1,
        }
    }
    let _ = start;
    None
}

const MAX_JSON_DEPTH: usize = 32;

fn scan_json_value(raw: &[u8], index: &mut usize, depth: usize) -> Option<()> {
    if depth > MAX_JSON_DEPTH {
        return None;
    }
    skip_ws(raw, index);
    match *raw.get(*index)? {
        b'{' => {
            *index += 1;
            skip_ws(raw, index);
            let mut keys = std::collections::HashSet::new();
            if raw.get(*index) == Some(&b'}') {
                *index += 1;
                return Some(());
            }
            loop {
                skip_ws(raw, index);
                let start = *index;
                let end = scan_string_end(raw, index)?;
                let key: String = serde_json::from_slice(&raw[start..=end]).ok()?;
                if !keys.insert(key) {
                    return None;
                }
                skip_ws(raw, index);
                if raw.get(*index) != Some(&b':') {
                    return None;
                }
                *index += 1;
                scan_json_value(raw, index, depth + 1)?;
                skip_ws(raw, index);
                match raw.get(*index)? {
                    b',' => *index += 1,
                    b'}' => {
                        *index += 1;
                        return Some(());
                    }
                    _ => return None,
                }
            }
        }
        b'[' => {
            *index += 1;
            skip_ws(raw, index);
            if raw.get(*index) == Some(&b']') {
                *index += 1;
                return Some(());
            }
            loop {
                scan_json_value(raw, index, depth + 1)?;
                skip_ws(raw, index);
                match raw.get(*index)? {
                    b',' => *index += 1,
                    b']' => {
                        *index += 1;
                        return Some(());
                    }
                    _ => return None,
                }
            }
        }
        b'"' => {
            scan_string_end(raw, index)?;
            Some(())
        }
        b't' => {
            if raw.get(*index..*index + 4)? == b"true" {
                *index += 4;
                Some(())
            } else {
                None
            }
        }
        b'f' => {
            if raw.get(*index..*index + 5)? == b"false" {
                *index += 5;
                Some(())
            } else {
                None
            }
        }
        b'n' => {
            if raw.get(*index..*index + 4)? == b"null" {
                *index += 4;
                Some(())
            } else {
                None
            }
        }
        _ => {
            let start = *index;
            while *index < raw.len()
                && !matches!(
                    raw[*index],
                    b',' | b']' | b'}' | b' ' | b'\n' | b'\r' | b'\t'
                )
            {
                *index += 1;
            }
            if *index == start {
                None
            } else {
                Some(())
            }
        }
    }
}
