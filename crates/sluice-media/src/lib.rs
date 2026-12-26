// SPDX-License-Identifier: Apache-2.0
//! Readers for the public media wire formats: OpenAI images, speech and
//! transcriptions, and OpenRouter video jobs.
//!
//! The crate reads only what a gateway must know before and after a call: which
//! model is asked, every setting that changes how much work is requested, and
//! what the reply says was delivered. It owns no HTTP client, configuration,
//! model list or price.
//!
//! Three rules hold everywhere:
//!
//! - A field this crate does not know is kept and never rejected. The caller
//!   still holds the original bytes and can forward them unchanged.
//! - A field that changes the amount of work is never guessed. A wrong type, a
//!   repeated key or an unreadable value is an error naming that field.
//! - "Not sent", "let the model choose" and a concrete value stay distinct, and
//!   a reply without usage reads as "no usage", never as zero.
#![forbid(unsafe_code)]

#[cfg(test)]
mod damage;
pub mod embedding;
mod error;
mod fields;
pub mod image;
mod multipart;
mod number;
pub mod speech;
pub mod transcription;
pub mod video;

pub use error::{MediaError, Problem};
pub use fields::{Fields, Setting};
pub use multipart::{Form, Part};
pub use number::Micros;
