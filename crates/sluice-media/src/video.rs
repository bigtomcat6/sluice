// SPDX-License-Identifier: Apache-2.0
//! OpenRouter video jobs: `POST /videos` submits one, `GET /videos/{id}`
//! reports on it.

use std::borrow::Cow;

use crate::{Fields, MediaError, Micros, Problem, Setting};

/// Names seen for the clip length. They mean the same, so they must agree.
const DURATION_NAMES: [&str; 3] = ["duration", "seconds", "duration_seconds"];

/// What one submitted job asks for.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct VideoRequest<'a> {
    pub model: Cow<'a, str>,
    /// Optional for models that work from an image alone.
    pub prompt: Option<Cow<'a, str>>,
    /// Seconds. `Auto` is the documented `-1`: the length is known only from
    /// the result.
    pub duration: Setting<Micros>,
    pub resolution: Setting<Cow<'a, str>>,
    /// `WIDTHxHEIGHT`, interchangeable with resolution plus aspect ratio.
    pub size: Setting<Cow<'a, str>>,
    pub aspect_ratio: Setting<Cow<'a, str>>,
    pub quality: Setting<Cow<'a, str>>,
    /// `None` leaves it to the model, whose own default may be with sound.
    pub generate_audio: Option<bool>,
    /// `generate`, `edit` or `extend`.
    pub task: Option<Cow<'a, str>>,
    /// Continues a finished job, whose video is an input of this one.
    pub previous_job_id: Option<Cow<'a, str>>,
    pub frame_images: usize,
    pub references: References,
    /// Upscaling models only.
    pub upscale_factor: Option<Micros>,
    /// Upscaling models only.
    pub creativity: Option<u64>,
    /// `provider.options` is sent to the vendor as is. It can override any
    /// setting above, so a caller that charges by those settings must not let
    /// it through unread.
    pub has_provider_options: bool,
}

/// Input references by kind.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
pub struct References {
    pub images: usize,
    pub videos: usize,
    pub audios: usize,
    pub others: usize,
}

impl<'a> VideoRequest<'a> {
    pub fn parse(body: &'a [u8]) -> Result<Self, MediaError> {
        let fields = Fields::parse(body)?;
        Ok(Self {
            model: fields.required_text("model")?,
            prompt: fields.text("prompt")?,
            duration: duration(&fields)?,
            resolution: fields.auto_text("resolution")?,
            size: fields.auto_text("size")?,
            aspect_ratio: fields.auto_text("aspect_ratio")?,
            quality: fields.auto_text("quality")?,
            generate_audio: fields.boolean("generate_audio")?,
            task: fields.text("task")?,
            previous_job_id: fields.text("previous_job_id")?,
            frame_images: fields.array("frame_images")?.map_or(0, |list| list.len()),
            references: references(&fields)?,
            upscale_factor: positive(&fields, "upscale_factor")?,
            creativity: fields.count("creativity")?,
            has_provider_options: match fields.object("provider")? {
                Some(provider) => provider
                    .object("options")?
                    .is_some_and(|options| options.iter().next().is_some()),
                None => false,
            },
        })
    }
}

fn duration(fields: &Fields<'_>) -> Result<Setting<Micros>, MediaError> {
    let mut agreed = Setting::Unset;
    for name in DURATION_NAMES {
        let Some(raw) = fields.raw(name)? else {
            continue;
        };
        // Some clients send the number as a string.
        let text = raw.get();
        let text = text
            .strip_prefix('"')
            .and_then(|text| text.strip_suffix('"'))
            .unwrap_or(text);
        let value = if text == "-1" {
            Setting::Auto
        } else if !text.starts_with(|c: char| c == '-' || c.is_ascii_digit()) {
            return Err(MediaError::field(Problem::WrongType, name));
        } else {
            Micros::parse(text)
                .filter(|seconds| *seconds != Micros::default())
                .map(Setting::Value)
                .ok_or(MediaError::field(Problem::InvalidValue, name))?
        };
        if agreed != Setting::Unset && agreed != value {
            return Err(MediaError::field(Problem::Conflict, name));
        }
        agreed = value;
    }
    Ok(agreed)
}

fn positive(fields: &Fields<'_>, name: &'static str) -> Result<Option<Micros>, MediaError> {
    match fields.decimal(name)? {
        Some(value) if value == Micros::default() => {
            Err(MediaError::field(Problem::InvalidValue, name))
        }
        value => Ok(value),
    }
}

fn references(fields: &Fields<'_>) -> Result<References, MediaError> {
    const NAME: &str = "input_references";
    let mut found = References::default();
    for item in fields.array(NAME)?.unwrap_or_default() {
        let kind = Fields::parse(item.get().as_bytes())
            .and_then(|item| item.required_text("type"))
            .map_err(|_| MediaError::field(Problem::InvalidValue, NAME))?;
        *match kind.as_ref() {
            "image_url" => &mut found.images,
            "video_url" => &mut found.videos,
            "audio_url" | "input_audio" => &mut found.audios,
            _ => &mut found.others,
        } += 1;
    }
    Ok(found)
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum JobStatus<'a> {
    Pending,
    InProgress,
    Completed,
    Failed,
    Cancelled,
    Expired,
    /// A status this crate does not know. It is not evidence that the job ended.
    Other(Cow<'a, str>),
}

impl JobStatus<'_> {
    /// True when the job can no longer change.
    pub fn is_final(&self) -> bool {
        matches!(
            self,
            Self::Completed | Self::Failed | Self::Cancelled | Self::Expired
        )
    }
}

/// The state of one job, from the submit reply or a later query.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct VideoJob<'a> {
    pub id: Cow<'a, str>,
    pub status: JobStatus<'a>,
    /// Percent, from 0 to 100. Many vendors never report it.
    pub progress: Option<Micros>,
    /// Videos that can be downloaded.
    pub outputs: usize,
    /// Unix seconds after which the outputs are gone.
    pub expires_at: Option<u64>,
    pub error: Option<Cow<'a, str>>,
    /// What the service charged, in its own currency unit. `None` until it says.
    pub cost: Option<Micros>,
}

impl<'a> VideoJob<'a> {
    pub fn parse(body: &'a [u8]) -> Result<Self, MediaError> {
        let fields = Fields::parse(body)?;
        let status = fields.required_text("status")?;
        let status = match status.as_ref() {
            "pending" => JobStatus::Pending,
            "in_progress" => JobStatus::InProgress,
            "completed" => JobStatus::Completed,
            "failed" => JobStatus::Failed,
            "cancelled" => JobStatus::Cancelled,
            "expired" => JobStatus::Expired,
            _ => JobStatus::Other(status),
        };
        // The same outputs appear under two names, one of them optional.
        let mut outputs = 0;
        for name in ["unsigned_urls", "urls"] {
            outputs = outputs.max(fields.array(name)?.map_or(0, |list| list.len()));
        }
        Ok(Self {
            id: fields.required_text("id")?,
            status,
            progress: fields.decimal("progress")?,
            outputs,
            expires_at: fields.count("expires_at")?,
            error: error_text(&fields)?,
            cost: match fields.object("usage")? {
                Some(usage) => usage.decimal("cost")?,
                None => None,
            },
        })
    }
}

/// The documented form is a string. An object with a `message` is read too, so
/// a failed job is never reported without its reason.
fn error_text<'a>(fields: &Fields<'a>) -> Result<Option<Cow<'a, str>>, MediaError> {
    match fields.raw("error")? {
        Some(raw) if raw.get().starts_with('{') => match fields.object("error")? {
            Some(error) => error.text("message"),
            None => Ok(None),
        },
        _ => fields.text("error"),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn request(members: &str) -> String {
        format!(r#"{{"model":"video-model","prompt":"a cat"{members}}}"#)
    }

    fn duration_of(members: &str) -> Result<Setting<Micros>, MediaError> {
        VideoRequest::parse(request(members).as_bytes()).map(|request| request.duration)
    }

    fn seconds(value: u64) -> Setting<Micros> {
        Setting::Value(Micros::from_whole(value).unwrap())
    }

    #[test]
    fn an_unset_setting_is_not_a_default_value() {
        let body = request("");
        let read = VideoRequest::parse(body.as_bytes()).unwrap();
        assert_eq!(read.duration, Setting::Unset);
        assert_eq!(read.resolution, Setting::Unset);
        assert_eq!(read.generate_audio, None);
        assert_eq!(read.references, References::default());
        assert!(!read.has_provider_options);
    }

    #[test]
    fn every_setting_that_changes_the_work_is_read() {
        let body = request(
            r#","duration":8,"resolution":"4K","size":"auto","aspect_ratio":"16:9","quality":"high","generate_audio":false,"task":"extend","previous_job_id":"gen-vid-1","upscale_factor":1.5,"creativity":3,"frame_images":[{"type":"image_url","image_url":{"url":"https://a.example/1.png"},"frame_type":"first_frame"}],"input_references":[{"type":"image_url"},{"type":"video_url"},{"type":"audio_url"},{"type":"video_url"},{"type":"depth_map"}],"seed":7,"future":{"x":1}"#,
        );
        let read = VideoRequest::parse(body.as_bytes()).unwrap();
        assert_eq!(read.duration, seconds(8));
        assert_eq!(read.resolution, Setting::Value("4K".into()));
        assert_eq!(read.size, Setting::Auto);
        assert_eq!(read.quality, Setting::Value("high".into()));
        assert_eq!(read.generate_audio, Some(false));
        assert_eq!(read.task.as_deref(), Some("extend"));
        assert_eq!(read.previous_job_id.as_deref(), Some("gen-vid-1"));
        assert_eq!(read.upscale_factor, Some(Micros::from_micros(1_500_000)));
        assert_eq!(read.creativity, Some(3));
        assert_eq!(read.frame_images, 1);
        assert_eq!(
            read.references,
            References {
                images: 1,
                videos: 2,
                audios: 1,
                others: 1
            }
        );
    }

    #[test]
    fn duration_has_one_meaning_under_three_names() {
        for (members, want) in [
            (r#","duration":5"#, seconds(5)),
            (r#","duration":"5""#, seconds(5)),
            (r#","seconds":"12""#, seconds(12)),
            (r#","duration_seconds":30"#, seconds(30)),
            (r#","duration":5,"seconds":"5""#, seconds(5)),
            (r#","duration":-1"#, Setting::Auto),
            (r#","duration":null,"seconds":4"#, seconds(4)),
            (
                r#","duration":2.5"#,
                Setting::Value(Micros::from_micros(2_500_000)),
            ),
        ] {
            assert_eq!(duration_of(members), Ok(want), "{members}");
        }
        for (members, problem, field) in [
            (r#","duration":0"#, Problem::InvalidValue, "duration"),
            (r#","duration":-2"#, Problem::InvalidValue, "duration"),
            (r#","duration":"five""#, Problem::WrongType, "duration"),
            (r#","duration":"""#, Problem::WrongType, "duration"),
            (r#","duration":true"#, Problem::WrongType, "duration"),
            (r#","duration":[5]"#, Problem::WrongType, "duration"),
            (
                r#","duration":5,"duration":50"#,
                Problem::Repeated,
                "duration",
            ),
            (
                r#","duration":5,"seconds":50"#,
                Problem::Conflict,
                "seconds",
            ),
            (
                r#","duration":-1,"duration_seconds":5"#,
                Problem::Conflict,
                "duration_seconds",
            ),
        ] {
            assert_eq!(
                duration_of(members),
                Err(MediaError::field(problem, field)),
                "{members}"
            );
        }
    }

    #[test]
    fn settings_hidden_in_provider_options_are_announced() {
        for (members, want) in [
            (
                r#","provider":{"options":{"p":{"parameters":{"duration":60}}}}"#,
                true,
            ),
            (r#","provider":{"options":{}}"#, false),
            (r#","provider":{"options":null,"order":["p"]}"#, false),
            (r#","provider":null"#, false),
        ] {
            let body = request(members);
            let read = VideoRequest::parse(body.as_bytes()).unwrap();
            assert_eq!(read.has_provider_options, want, "{members}");
        }
    }

    #[test]
    fn a_malformed_setting_is_named() {
        for (members, field) in [
            (r#","resolution":1080"#, "resolution"),
            (r#","generate_audio":"true""#, "generate_audio"),
            (r#","upscale_factor":0"#, "upscale_factor"),
            (r#","input_references":["x"]"#, "input_references"),
            (r#","input_references":[{}]"#, "input_references"),
            (r#","frame_images":{}"#, "frame_images"),
        ] {
            let body = request(members);
            let error = VideoRequest::parse(body.as_bytes()).unwrap_err();
            assert_eq!(error.field, Some(field), "{members}");
        }
        assert_eq!(
            VideoRequest::parse(br#"{"prompt":"x"}"#),
            Err(MediaError::field(Problem::Missing, "model"))
        );
    }

    const DONE: &str = r#"{"id":"gen-vid-1","polling_url":"https://a.example/1","status":"completed","unsigned_urls":["https://a.example/1/content"],"urls":["https://a.example/s"],"expires_at":1800000000,"usage":{"cost":0.5,"is_byok":false}}"#;

    #[test]
    fn a_finished_job_reports_its_outputs_once() {
        let job = VideoJob::parse(DONE.as_bytes()).unwrap();
        assert_eq!(job.status, JobStatus::Completed);
        assert!(job.status.is_final());
        assert_eq!(job.outputs, 1);
        assert_eq!(job.expires_at, Some(1_800_000_000));
        assert_eq!(job.cost, Some(Micros::from_micros(500_000)));
        assert_eq!(job.error, None);
    }

    #[test]
    fn only_documented_final_states_end_a_job() {
        for (status, is_final) in [
            ("pending", false),
            ("in_progress", false),
            ("completed", true),
            ("failed", true),
            ("cancelled", true),
            ("expired", true),
            ("archiving", false),
        ] {
            let body = format!(r#"{{"id":"j","status":"{status}","usage":{{"cost":null}}}}"#);
            let job = VideoJob::parse(body.as_bytes()).unwrap();
            assert_eq!(job.status.is_final(), is_final, "{status}");
            assert_eq!(job.cost, None);
        }
    }

    #[test]
    fn a_failure_keeps_its_reason_in_either_form() {
        for error in [
            r#""content refused""#,
            r#"{"code":"moderation","message":"content refused"}"#,
        ] {
            let body = format!(r#"{{"id":"j","status":"failed","error":{error}}}"#);
            let job = VideoJob::parse(body.as_bytes()).unwrap();
            assert_eq!(job.error.as_deref(), Some("content refused"));
        }
    }

    #[test]
    fn a_job_without_an_identity_or_state_is_an_error() {
        for (body, field) in [
            (r#"{"status":"pending"}"#, "id"),
            (r#"{"id":"j"}"#, "status"),
            (r#"{"id":7,"status":"pending"}"#, "id"),
        ] {
            assert_eq!(
                VideoJob::parse(body.as_bytes()).unwrap_err().field,
                Some(field)
            );
        }
    }

    #[test]
    fn damaged_bodies_never_panic_and_truncated_ones_never_pass() {
        let body = request(
            r#","duration":"5","seconds":5.0,"provider":{"options":{"a":1}},"input_references":[{"type":"video_url"}]"#,
        );
        for body in [body.as_str(), DONE] {
            crate::damage::every(body.as_bytes(), |bytes, cut| {
                let request = VideoRequest::parse(bytes);
                let job = VideoJob::parse(bytes);
                assert!(cut == 0 || (request.is_err() && job.is_err()));
            });
        }
    }
}
