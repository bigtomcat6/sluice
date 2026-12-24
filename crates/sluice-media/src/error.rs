// SPDX-License-Identifier: Apache-2.0
use std::fmt;

/// Why a body could not be read.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Problem {
    /// The body, or a nested value, is not the JSON shape the format defines.
    InvalidJson,
    /// The multipart body or its content type is malformed.
    InvalidMultipart,
    /// A required field is absent, null or empty.
    Missing,
    /// The field has another JSON type than the format defines.
    WrongType,
    /// The type is right but the value cannot be used.
    InvalidValue,
    /// The field appears more than once, so its meaning is ambiguous.
    Repeated,
    /// Two fields that mean the same thing disagree.
    Conflict,
}

/// A read failure. It names the field at fault and never carries a value from
/// the body, so it is safe to log and to show to a client.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct MediaError {
    pub problem: Problem,
    /// The field at fault, or `None` when the whole body is unreadable.
    pub field: Option<&'static str>,
}

impl MediaError {
    pub(crate) const fn body(problem: Problem) -> Self {
        Self {
            problem,
            field: None,
        }
    }

    pub(crate) const fn field(problem: Problem, field: &'static str) -> Self {
        Self {
            problem,
            field: Some(field),
        }
    }
}

impl fmt::Display for MediaError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        let what = match self.problem {
            Problem::InvalidJson => "is not valid JSON",
            Problem::InvalidMultipart => "is not a valid multipart form",
            Problem::Missing => "is required",
            Problem::WrongType => "has the wrong type",
            Problem::InvalidValue => "has an unusable value",
            Problem::Repeated => "appears more than once",
            Problem::Conflict => "disagrees with another field that means the same",
        };
        match self.field {
            Some(field) => write!(f, "field \"{field}\" {what}"),
            None => write!(f, "body {what}"),
        }
    }
}

impl std::error::Error for MediaError {}
