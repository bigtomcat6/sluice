//! Strict coordination request/result DTOs shared with the Go lifecycle wire.
//!
//! This module mirrors `internal/lifecycle/coordination.go`. It deliberately
//! reuses the existing frame/duplicate-key decoder and SHA-256 implementation;
//! there is no second protocol or generic execution surface here.

use super::{
    exact_object, required, sha256_hex, Build, Code, Identity, OperationId, Payload, Request,
    Revision, MAX_FRAME_BYTES,
};
use serde::{Serialize, Serializer};
use serde_json::Value;

pub const RESULT_CUSTOM_REGISTERED: &str = "custom_registered";
pub const RESULT_CUSTOM_REGISTRATION_ABANDONED: &str = "custom_registration_abandoned";
pub const RESULT_CUSTOM_REGISTRATION_CANCELLED: &str = "custom_registration_cancelled";
pub const RESULT_HANDOFF_COMPLETED: &str = "manager_handoff_completed";
pub const RESULT_HANDOFF_ABANDONED: &str = "manager_handoff_abandoned";
pub const RESULT_HANDOFF_SPAWN_FAILED: &str = "manager_handoff_spawn_failed";
pub const RESULT_HANDOFF_ENDPOINT_FAILED: &str = "manager_handoff_endpoint_failed";

pub const STATE_ACCEPTED: &str = "accepted";
pub const STATE_CLAIMED: &str = "claimed";
pub const STATE_COMPLETED: &str = "completed";
pub const STATE_FAILED: &str = "failed";

// Mirrors the actual coreruntime StageError vocabulary. The two lifecycle-owned
// interruption tokens are the only additional failed-registration results.
const REGISTRATION_FAILURE_CODES: &[&str] = &[
    "runtime_unsupported",
    "source_invalid",
    "source_changed",
    "signature_invalid",
    "bundle_mismatch",
    "team_mismatch",
    "release_manifest_invalid",
    "app_contract_invalid",
    "code_digest_mismatch",
    "binary_digest_mismatch",
    "runtime_io",
    "runtime_version_exists",
    "candidate_invalid",
    "settings_invalid",
    RESULT_CUSTOM_REGISTRATION_ABANDONED,
    RESULT_CUSTOM_REGISTRATION_CANCELLED,
];

fn registration_failure_code(code: &str) -> bool {
    REGISTRATION_FAILURE_CODES.contains(&code)
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize)]
pub struct RegisterCustomPayload {
    pub snapshot_ref: OperationId,
    pub snapshot_sha256: String,
    pub settings_revision: Revision,
}

impl RegisterCustomPayload {
    pub fn validate(&self, request_id: &OperationId) -> Result<(), Code> {
        if &self.snapshot_ref != request_id || !sha256_hex(&self.snapshot_sha256) {
            return Err(Code::InvalidRequest);
        }
        Ok(())
    }
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize)]
pub struct HandoffManagerV2Payload {
    pub candidate_id: String,
    pub successor_build: Build,
}

impl HandoffManagerV2Payload {
    pub fn validate(&self) -> Result<(), Code> {
        if !super::bounded_text(&self.candidate_id, 256) {
            return Err(Code::InvalidRequest);
        }
        self.successor_build.validate()
    }
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize)]
pub struct OperationResultPayload {
    pub operation_id: OperationId,
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize)]
pub struct CustomOperationBinding {
    pub kind: String,
    pub snapshot_ref: OperationId,
    pub snapshot_sha256: String,
    pub settings_revision: Revision,
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize)]
pub struct HandoffOperationBinding {
    pub kind: String,
    pub candidate_id: String,
    pub successor_build: Build,
    pub manifest_sha256: String,
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub enum CoordinationBinding {
    Custom(CustomOperationBinding),
    Handoff(HandoffOperationBinding),
}

impl CoordinationBinding {
    #[cfg(test)]
    pub fn kind(&self) -> &'static str {
        match self {
            Self::Custom(_) => "custom",
            Self::Handoff(_) => "handoff",
        }
    }

    pub fn validate(&self, method: &str) -> Result<(), Code> {
        match self {
            Self::Custom(binding) => {
                if binding.kind != "custom" || method != super::Method::RegisterCustom.as_str() {
                    return Err(Code::InvalidRequest);
                }
                RegisterCustomPayload {
                    snapshot_ref: binding.snapshot_ref.clone(),
                    snapshot_sha256: binding.snapshot_sha256.clone(),
                    settings_revision: binding.settings_revision.clone(),
                }
                .validate(&binding.snapshot_ref)
            }
            Self::Handoff(binding) => {
                if binding.kind != "handoff"
                    || method != super::Method::HandoffManagerV2.as_str()
                    || !super::bounded_text(&binding.candidate_id, 256)
                    || binding.successor_build.validate().is_err()
                    || !sha256_hex(&binding.manifest_sha256)
                {
                    return Err(Code::InvalidRequest);
                }
                Ok(())
            }
        }
    }
}

impl Serialize for CoordinationBinding {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        match self {
            Self::Custom(value) => value.serialize(serializer),
            Self::Handoff(value) => value.serialize(serializer),
        }
    }
}

// Mirrors the five-field Go lifecycle.FormatSet; there is no reduced map.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, serde::Deserialize)]
#[serde(deny_unknown_fields)]
pub struct FormatSet {
    pub config_toml: String,
    pub router_json: String,
    pub credentials: String,
    pub session_binding: String,
    pub migration_ledger_sha256: String,
}

impl FormatSet {
    pub fn validate(&self) -> Result<(), Code> {
        if [
            &self.config_toml,
            &self.router_json,
            &self.credentials,
            &self.session_binding,
        ]
        .iter()
        .any(|value| !super::format_id(value))
            || !sha256_hex(&self.migration_ledger_sha256)
        {
            return Err(Code::InvalidRequest);
        }
        Ok(())
    }
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize)]
pub struct RegisteredCandidateResult {
    pub candidate_id: String,
    pub build: Build,
    pub formats: FormatSet,
    pub auto_eligible: bool,
}

impl RegisteredCandidateResult {
    pub fn validate(&self) -> Result<(), Code> {
        if !super::bounded_text(&self.candidate_id, 256)
            || self.build.validate().is_err()
            || self.formats.validate().is_err()
            || self.auto_eligible
        {
            return Err(Code::InvalidRequest);
        }
        Ok(())
    }
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct CoordinationResult {
    pub method: String,
    pub request_digest: String,
    pub expected_revision: Revision,
    pub accepted_revision: Revision,
    pub state: String,
    pub completed_revision: Option<Revision>,
    pub result_code: String,
    pub binding: CoordinationBinding,
    pub candidate: Option<RegisteredCandidateResult>,
}

impl CoordinationResult {
    pub fn validate(&self) -> Result<(), Code> {
        let register = self.method == super::Method::RegisterCustom.as_str();
        let handoff = self.method == super::Method::HandoffManagerV2.as_str();
        if !register && !handoff || !sha256_hex(&self.request_digest) {
            return Err(Code::InvalidRequest);
        }
        self.binding.validate(&self.method)?;
        let terminal = match (register, self.state.as_str()) {
            (true, STATE_ACCEPTED) | (false, STATE_ACCEPTED) | (false, STATE_CLAIMED) => false,
            (_, STATE_COMPLETED) | (_, STATE_FAILED) => true,
            _ => return Err(Code::InvalidRequest),
        };
        if terminal != self.completed_revision.is_some() {
            return Err(Code::InvalidRequest);
        }
        if let Some(candidate) = &self.candidate {
            if !register || self.state != STATE_COMPLETED || candidate.validate().is_err() {
                return Err(Code::InvalidRequest);
            }
        }
        match self.state.as_str() {
            STATE_ACCEPTED | STATE_CLAIMED => {
                if !self.result_code.is_empty() || self.candidate.is_some() {
                    return Err(Code::InvalidRequest);
                }
            }
            STATE_COMPLETED => {
                let expected_code = if handoff {
                    RESULT_HANDOFF_COMPLETED
                } else {
                    RESULT_CUSTOM_REGISTERED
                };
                if self.result_code != expected_code || register && self.candidate.is_none() {
                    return Err(Code::InvalidRequest);
                }
            }
            STATE_FAILED => {
                if self.candidate.is_some() {
                    return Err(Code::InvalidRequest);
                }
                if register {
                    if !registration_failure_code(&self.result_code) {
                        return Err(Code::InvalidRequest);
                    }
                    return Ok(());
                }
                if !matches!(
                    self.result_code.as_str(),
                    RESULT_HANDOFF_ABANDONED
                        | RESULT_HANDOFF_SPAWN_FAILED
                        | RESULT_HANDOFF_ENDPOINT_FAILED
                ) {
                    return Err(Code::InvalidRequest);
                }
            }
            _ => return Err(Code::InvalidRequest),
        }
        Ok(())
    }
}

impl Serialize for CoordinationResult {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        self.validate().map_err(serde::ser::Error::custom)?;
        #[derive(Serialize)]
        struct Wire<'a> {
            method: &'a str,
            request_digest: &'a str,
            expected_revision: &'a Revision,
            accepted_revision: &'a Revision,
            state: &'a str,
            completed_revision: &'a Option<Revision>,
            result_code: &'a str,
            binding: &'a CoordinationBinding,
            candidate: &'a Option<RegisteredCandidateResult>,
        }
        Wire {
            method: &self.method,
            request_digest: &self.request_digest,
            expected_revision: &self.expected_revision,
            accepted_revision: &self.accepted_revision,
            state: &self.state,
            completed_revision: &self.completed_revision,
            result_code: &self.result_code,
            binding: &self.binding,
            candidate: &self.candidate,
        }
        .serialize(serializer)
    }
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct OperationResult {
    pub kind: String,
    pub operation_id: OperationId,
    pub record: Option<CoordinationResult>,
}

impl OperationResult {
    pub fn validate(&self) -> Result<(), Code> {
        if self.kind != "operation_result" {
            return Err(Code::InvalidRequest);
        }
        let Some(record) = &self.record else {
            return Ok(());
        };
        record.validate()?;
        if let CoordinationBinding::Custom(binding) = &record.binding {
            if binding.snapshot_ref != self.operation_id {
                return Err(Code::InvalidRequest);
            }
        }
        Ok(())
    }
}

impl Serialize for OperationResult {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        self.validate().map_err(serde::ser::Error::custom)?;
        #[derive(Serialize)]
        struct Wire<'a> {
            kind: &'a str,
            operation_id: &'a OperationId,
            record: &'a Option<CoordinationResult>,
        }
        Wire {
            kind: &self.kind,
            operation_id: &self.operation_id,
            record: &self.record,
        }
        .serialize(serializer)
    }
}

fn text<'a>(object: &'a serde_json::Map<String, Value>, key: &str) -> Result<&'a str, Code> {
    required(object, key)?.as_str().ok_or(Code::InvalidRequest)
}

fn sha_text(object: &serde_json::Map<String, Value>, key: &str) -> Result<String, Code> {
    let value = text(object, key)?;
    if !sha256_hex(value) {
        return Err(Code::InvalidRequest);
    }
    Ok(value.to_owned())
}

fn revision_text(object: &serde_json::Map<String, Value>, key: &str) -> Result<Revision, Code> {
    Revision::parse(text(object, key)?)
}

pub(crate) fn decode_coordination_binding(value: &Value) -> Result<CoordinationBinding, Code> {
    let object = value.as_object().ok_or(Code::InvalidRequest)?;
    let kind = text(object, "kind")?;
    match kind {
        "custom" => {
            exact_object(
                value,
                &[
                    "kind",
                    "snapshot_ref",
                    "snapshot_sha256",
                    "settings_revision",
                ],
                &[],
            )?;
            let binding = CustomOperationBinding {
                kind: kind.to_owned(),
                snapshot_ref: OperationId::parse(text(object, "snapshot_ref")?)?,
                snapshot_sha256: sha_text(object, "snapshot_sha256")?,
                settings_revision: revision_text(object, "settings_revision")?,
            };
            let value = CoordinationBinding::Custom(binding);
            value.validate(super::Method::RegisterCustom.as_str())?;
            Ok(value)
        }
        "handoff" => {
            exact_object(
                value,
                &["kind", "candidate_id", "successor_build", "manifest_sha256"],
                &[],
            )?;
            let candidate_id = text(object, "candidate_id")?;
            if !super::bounded_text(candidate_id, 256) {
                return Err(Code::InvalidRequest);
            }
            let successor_build: Build =
                serde_json::from_value(required(object, "successor_build")?.clone())
                    .map_err(|_| Code::InvalidRequest)?;
            successor_build.validate()?;
            let binding = HandoffOperationBinding {
                kind: kind.to_owned(),
                candidate_id: candidate_id.to_owned(),
                successor_build,
                manifest_sha256: sha_text(object, "manifest_sha256")?,
            };
            let value = CoordinationBinding::Handoff(binding);
            value.validate(super::Method::HandoffManagerV2.as_str())?;
            Ok(value)
        }
        _ => Err(Code::InvalidRequest),
    }
}

fn decode_registered_candidate(value: &Value) -> Result<RegisteredCandidateResult, Code> {
    let object = value.as_object().ok_or(Code::InvalidRequest)?;
    exact_object(
        value,
        &["candidate_id", "build", "formats", "auto_eligible"],
        &[],
    )?;
    let candidate_id = text(object, "candidate_id")?;
    if !super::bounded_text(candidate_id, 256) {
        return Err(Code::InvalidRequest);
    }
    let build: Build = serde_json::from_value(required(object, "build")?.clone())
        .map_err(|_| Code::InvalidRequest)?;
    build.validate()?;
    let formats: FormatSet = serde_json::from_value(required(object, "formats")?.clone())
        .map_err(|_| Code::InvalidRequest)?;
    formats.validate()?;
    let auto_eligible = required(object, "auto_eligible")?
        .as_bool()
        .ok_or(Code::InvalidRequest)?;
    let candidate = RegisteredCandidateResult {
        candidate_id: candidate_id.to_owned(),
        build,
        formats,
        auto_eligible,
    };
    candidate.validate()?;
    Ok(candidate)
}

fn decode_coordination_result(value: &Value) -> Result<CoordinationResult, Code> {
    let object = value.as_object().ok_or(Code::InvalidRequest)?;
    exact_object(
        value,
        &[
            "method",
            "request_digest",
            "expected_revision",
            "accepted_revision",
            "state",
            "completed_revision",
            "result_code",
            "binding",
            "candidate",
        ],
        &[],
    )?;
    let mut result = CoordinationResult {
        method: text(object, "method")?.to_owned(),
        request_digest: sha_text(object, "request_digest")?,
        expected_revision: revision_text(object, "expected_revision")?,
        accepted_revision: revision_text(object, "accepted_revision")?,
        state: text(object, "state")?.to_owned(),
        completed_revision: None,
        result_code: text(object, "result_code")?.to_owned(),
        binding: decode_coordination_binding(required(object, "binding")?)?,
        candidate: None,
    };
    let completed = required(object, "completed_revision")?;
    if !completed.is_null() {
        result.completed_revision = Some(Revision::parse(
            completed.as_str().ok_or(Code::InvalidRequest)?,
        )?);
    }
    let candidate = required(object, "candidate")?;
    if !candidate.is_null() {
        result.candidate = Some(decode_registered_candidate(candidate)?);
    }
    result.validate()?;
    Ok(result)
}

pub(crate) fn decode_operation_result(value: &Value) -> Result<OperationResult, Code> {
    exact_object(value, &["kind", "operation_id", "record"], &[])?;
    let object = value.as_object().ok_or(Code::InvalidRequest)?;
    if text(object, "kind")? != "operation_result" {
        return Err(Code::InvalidRequest);
    }
    let mut result = OperationResult {
        kind: "operation_result".to_owned(),
        operation_id: OperationId::parse(text(object, "operation_id")?)?,
        record: None,
    };
    let record = required(object, "record")?;
    if !record.is_null() {
        result.record = Some(decode_coordination_result(record)?);
    }
    result.validate()?;
    Ok(result)
}

fn push_field(parts: &mut Vec<String>, key: &str, value: String) {
    parts.push(format!("\"{}\":{}", key, value));
}

pub(crate) fn go_json_string(value: &str) -> String {
    let mut out = String::with_capacity(value.len() + 2);
    out.push('"');
    for character in value.chars() {
        match character {
            '"' => out.push_str("\\\""),
            '\\' => out.push_str("\\\\"),
            '\n' => out.push_str("\\n"),
            '\r' => out.push_str("\\r"),
            '\t' => out.push_str("\\t"),
            '<' => out.push_str("\\u003c"),
            '>' => out.push_str("\\u003e"),
            '&' => out.push_str("\\u0026"),
            '\u{2028}' => out.push_str("\\u2028"),
            '\u{2029}' => out.push_str("\\u2029"),
            value if (value as u32) < 0x20 => {
                out.push_str(&format!("\\u{:04x}", value as u32));
            }
            value => out.push(value),
        }
    }
    out.push('"');
    out
}

fn build_json(build: &Build) -> String {
    format!(
        "{{{}}}",
        [
            format!("\"version\":{}", go_json_string(&build.version)),
            format!("\"commit\":{}", go_json_string(&build.commit)),
            format!("\"code_sha256\":{}", go_json_string(&build.code_sha256)),
            format!("\"binary_sha256\":{}", go_json_string(&build.binary_sha256)),
            format!("\"build_id\":{}", go_json_string(&build.build_id)),
        ]
        .join(",")
    )
}

fn payload_json(payload: &Payload) -> Result<String, Code> {
    let object = match payload {
        Payload::Hello | Payload::Status => "{}".to_owned(),
        Payload::PrepareCandidate { source_app } => format!(
            "{{{}}}",
            [format!("\"source_app\":{}", go_json_string(source_app))].join(",")
        ),
        Payload::Start { candidate_id } => format!(
            "{{{}}}",
            [format!("\"candidate_id\":{}", go_json_string(candidate_id))].join(",")
        ),
        Payload::Stop { confirmed_inflight } => format!(
            "{{{}}}",
            [format!("\"confirmed_inflight\":{confirmed_inflight}")].join(",")
        ),
        Payload::ForceStop { stop_operation_id } => format!(
            "{{{}}}",
            [format!(
                "\"stop_operation_id\":{}",
                go_json_string(stop_operation_id.as_str())
            )]
            .join(",")
        ),
        Payload::RestartNow {
            candidate_id,
            confirmed_inflight,
        } => format!(
            "{{{}}}",
            [
                format!("\"candidate_id\":{}", go_json_string(candidate_id)),
                format!("\"confirmed_inflight\":{confirmed_inflight}"),
            ]
            .join(",")
        ),
        Payload::ScheduleIdleRestart {
            candidate_id,
            replace_operation_id,
        } => {
            let mut parts = vec![format!("\"candidate_id\":{}", go_json_string(candidate_id))];
            if let Some(replace) = replace_operation_id {
                push_field(
                    &mut parts,
                    "replace_operation_id",
                    go_json_string(replace.as_str()),
                );
            }
            format!("{{{}}}", parts.join(","))
        }
        Payload::CancelIdleRestart { operation_id } => format!(
            "{{{}}}",
            [format!(
                "\"operation_id\":{}",
                go_json_string(operation_id.as_str())
            )]
            .join(",")
        ),
        Payload::SetAutoPolicy { enabled } => {
            format!("{{{}}}", [format!("\"enabled\":{enabled}")].join(","))
        }
        Payload::HandoffManager { candidate_id } => format!(
            "{{{}}}",
            [format!("\"candidate_id\":{}", go_json_string(candidate_id))].join(",")
        ),
        Payload::RegisterCustom(payload) => format!(
            "{{{}}}",
            [
                format!(
                    "\"snapshot_ref\":{}",
                    go_json_string(payload.snapshot_ref.as_str())
                ),
                format!(
                    "\"snapshot_sha256\":{}",
                    go_json_string(&payload.snapshot_sha256)
                ),
                format!(
                    "\"settings_revision\":{}",
                    go_json_string(payload.settings_revision.as_str())
                ),
            ]
            .join(",")
        ),
        Payload::HandoffManagerV2(payload) => format!(
            "{{{}}}",
            [
                format!("\"candidate_id\":{}", go_json_string(&payload.candidate_id)),
                format!(
                    "\"successor_build\":{}",
                    build_json(&payload.successor_build)
                ),
            ]
            .join(",")
        ),
        Payload::OperationResult(payload) => format!(
            "{{{}}}",
            [format!(
                "\"operation_id\":{}",
                go_json_string(payload.operation_id.as_str())
            )]
            .join(",")
        ),
        Payload::ConfigureTarget {
            config_path,
            state_dir,
            source,
            candidate_id,
        } => format!(
            "{{{}}}",
            [
                format!("\"config_path\":{}", go_json_string(config_path)),
                format!("\"state_dir\":{}", go_json_string(state_dir)),
                format!("\"source\":{}", go_json_string(source)),
                format!("\"candidate_id\":{}", go_json_string(candidate_id)),
            ]
            .join(",")
        ),
        Payload::RunTool { kind, candidate_id } => format!(
            "{{{}}}",
            [
                format!("\"kind\":{}", go_json_string(kind)),
                format!("\"candidate_id\":{}", go_json_string(candidate_id)),
            ]
            .join(",")
        ),
    };
    Ok(object)
}

pub(crate) fn canonical_request_bytes(request: &Request) -> Result<Vec<u8>, Code> {
    let mut fields = vec![
        format!("\"v\":{}", request.v),
        format!("\"id\":{}", go_json_string(request.id.as_str())),
        format!("\"method\":{}", go_json_string(request.method.as_str())),
    ];
    if let Some(revision) = &request.expected_revision {
        push_field(
            &mut fields,
            "expected_revision",
            go_json_string(revision.as_str()),
        );
    }
    if let Some(identity) = &request.expected_core {
        push_field(&mut fields, "expected_core", identity_json(identity));
    }
    push_field(&mut fields, "payload", payload_json(&request.payload)?);
    let encoded = format!("{{{}}}", fields.join(","));
    if encoded.len() > MAX_FRAME_BYTES {
        return Err(Code::TooLarge);
    }
    Ok(encoded.into_bytes())
}

fn identity_json(identity: &Identity) -> String {
    format!(
        "{{{}}}",
        [
            format!("\"pid\":{}", identity.pid),
            format!("\"started_at\":{}", identity.started_at),
        ]
        .join(",")
    )
}
