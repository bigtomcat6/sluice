// SPDX-License-Identifier: Apache-2.0
//! OpenAI image generation and image edits.
//!
//! A request is read for the settings that decide how much work is asked for,
//! and a reply for what was delivered. Moderation, compression, end-user ids and
//! the like change neither, so they are not read at all. Upper limits such as
//! the largest `n` belong to the service: a higher value is reported as sent.

use std::borrow::Cow;

use serde_json::value::RawValue;

use crate::{Fields, Form, MediaError, Micros, Problem, Setting};

/// What one generation or edit request asks for.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ImageRequest<'a> {
    /// Only a JSON edit may leave this out.
    pub model: Option<Cow<'a, str>>,
    pub prompt: Cow<'a, str>,
    /// `n`. The service makes one image when it is not sent.
    pub count: Option<u64>,
    pub size: Setting<Cow<'a, str>>,
    pub quality: Setting<Cow<'a, str>>,
    pub background: Setting<Cow<'a, str>>,
    pub output_format: Option<Cow<'a, str>>,
    /// Planning effort, independent of `quality`.
    pub complexity: Option<Cow<'a, str>>,
    /// Frames of an animated result. The service picks a number of its own when
    /// GIF output is asked for without one.
    pub frame_count: Option<u64>,
    pub svg: Option<SvgOptions<'a>>,
    pub stream: bool,
    pub partial_images: u64,
    /// Source images sent with an edit.
    pub input_images: usize,
    pub has_mask: bool,
    /// A guide overlay, which is one more image for the model to read.
    pub has_markup: bool,
    /// Edits only.
    pub input_fidelity: Option<Cow<'a, str>>,
    /// Continues a stored edit, whose images are inputs even when this body
    /// carries none.
    pub previous_request_id: Option<Cow<'a, str>>,
}

/// The second model that writes SVG output. Its usage is counted apart.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SvgOptions<'a> {
    pub model: Option<Cow<'a, str>>,
    /// `reasoning.effort` of that model.
    pub effort: Option<Cow<'a, str>>,
}

impl<'a> ImageRequest<'a> {
    /// `POST /images/generations`.
    pub fn generation(body: &'a [u8]) -> Result<Self, MediaError> {
        let fields = Fields::parse(body)?;
        let model = fields.required_text("model")?;
        settings(&fields, Some(model))
    }

    /// `POST /images/edits` with a JSON body, which names its images by URL or
    /// file id.
    pub fn edit_json(body: &'a [u8]) -> Result<Self, MediaError> {
        let fields = Fields::parse(body)?;
        let request = settings(&fields, word(&fields, "model")?)?;
        let previous_request_id = word(&fields, "previous_request_id")?;
        let images = fields.array("images")?.unwrap_or_default();
        if images.is_empty() && previous_request_id.is_none() {
            return Err(MediaError::field(Problem::Missing, "images"));
        }
        for image in &images {
            reference(image, "images")?;
        }
        Ok(Self {
            input_images: images.len(),
            has_mask: optional_reference(&fields, "mask")?,
            has_markup: optional_reference(&fields, "markup")?,
            input_fidelity: word(&fields, "input_fidelity")?,
            previous_request_id,
            ..request
        })
    }

    /// `POST /images/edits` as a multipart form, which carries its images as
    /// files.
    pub fn edit_form(form: &Form<'a>) -> Result<Self, MediaError> {
        let model = form.required_text("model")?;
        let request = settings(form, Some(model.into()))?;
        // Clients send one `image`, repeat it, or use `image[]` or `image[0]`.
        let mut input_images = 0;
        for part in form.parts() {
            if part.name == "image" || part.name.starts_with("image[") {
                if part.data.is_empty() {
                    return Err(MediaError::field(Problem::InvalidValue, "image"));
                }
                input_images += 1;
            }
        }
        if input_images == 0 {
            return Err(MediaError::field(Problem::Missing, "image"));
        }
        Ok(Self {
            input_images,
            has_mask: file(form, "mask")?,
            has_markup: file(form, "markup")?,
            input_fidelity: word(form, "input_fidelity")?,
            ..request
        })
    }
}

/// What a reply, or a stream's final event, says was delivered.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ImageReply<'a> {
    /// Results that really carry an image.
    pub delivered: u64,
    /// May be a dated snapshot of the model that was asked for.
    pub model: Option<Cow<'a, str>>,
    pub size: Option<Cow<'a, str>>,
    pub quality: Option<Cow<'a, str>>,
    pub output_format: Option<Cow<'a, str>>,
    pub background: Option<Cow<'a, str>>,
    pub usage: Option<ImageUsage>,
    /// Usage of the SVG author model, not included in `usage`.
    pub svg_usage: Option<SvgUsage<'a>>,
}

/// Token counters exactly as reported. Nothing is added up or filled in.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
pub struct ImageUsage {
    pub input_tokens: Option<u64>,
    pub input_text_tokens: Option<u64>,
    pub input_image_tokens: Option<u64>,
    pub output_tokens: Option<u64>,
    pub output_text_tokens: Option<u64>,
    pub output_image_tokens: Option<u64>,
    pub total_tokens: Option<u64>,
}

#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct SvgUsage<'a> {
    pub model: Option<Cow<'a, str>>,
    pub input_tokens: Option<u64>,
    pub output_tokens: Option<u64>,
    pub reasoning_tokens: Option<u64>,
    pub total_tokens: Option<u64>,
}

impl<'a> ImageReply<'a> {
    /// The body of a reply that was not streamed.
    pub fn parse(body: &'a [u8]) -> Result<Self, MediaError> {
        let fields = Fields::parse(body)?;
        let mut delivered = 0;
        for item in fields.array("data")?.unwrap_or_default() {
            // An item that is not an object carries nothing.
            if let Ok(item) = Fields::parse(item.get().as_bytes()) {
                delivered += u64::from(carries_image(&item).map_err(at("data"))?);
            }
        }
        Self::read(&fields, delivered)
    }

    /// The data of an `image_generation.completed` or `image_edit.completed`
    /// stream event. Any other event is refused, so that a partial image is
    /// never counted as a result.
    pub fn completed_event(data: &'a [u8]) -> Result<Self, MediaError> {
        let fields = Fields::parse(data)?;
        let kind = fields.required_text("type")?;
        if !matches!(
            kind.as_ref(),
            "image_generation.completed" | "image_edit.completed"
        ) {
            return Err(MediaError::field(Problem::InvalidValue, "type"));
        }
        let delivered = u64::from(carries_image(&fields)?);
        Self::read(&fields, delivered)
    }

    fn read(fields: &Fields<'a>, delivered: u64) -> Result<Self, MediaError> {
        Ok(Self {
            delivered,
            model: fields.text("model")?,
            size: fields.text("size")?,
            quality: fields.text("quality")?,
            output_format: fields.text("output_format")?,
            background: fields.text("background")?,
            usage: fields.object("usage")?.as_ref().map(usage).transpose()?,
            svg_usage: fields
                .object("svg_usage")?
                .as_ref()
                .map(svg_usage)
                .transpose()?,
        })
    }
}

/// Usage without a single known counter was sent but cannot be read, which the
/// caller must not confuse with no usage.
const UNREADABLE_USAGE: MediaError = MediaError::field(Problem::InvalidValue, "usage");

fn usage(usage: &Fields<'_>) -> Result<ImageUsage, MediaError> {
    let input = usage
        .object("input_tokens_details")
        .map_err(at("usage.input_tokens_details"))?;
    let output = usage
        .object("output_tokens_details")
        .map_err(at("usage.output_tokens_details"))?;
    let detail = |details: &Option<Fields<'_>>, name, path| match details {
        Some(details) => details.count(name).map_err(at(path)),
        None => Ok(None),
    };
    let read = ImageUsage {
        input_tokens: usage
            .count("input_tokens")
            .map_err(at("usage.input_tokens"))?,
        input_text_tokens: detail(
            &input,
            "text_tokens",
            "usage.input_tokens_details.text_tokens",
        )?,
        input_image_tokens: detail(
            &input,
            "image_tokens",
            "usage.input_tokens_details.image_tokens",
        )?,
        output_tokens: usage
            .count("output_tokens")
            .map_err(at("usage.output_tokens"))?,
        output_text_tokens: detail(
            &output,
            "text_tokens",
            "usage.output_tokens_details.text_tokens",
        )?,
        output_image_tokens: detail(
            &output,
            "image_tokens",
            "usage.output_tokens_details.image_tokens",
        )?,
        total_tokens: usage
            .count("total_tokens")
            .map_err(at("usage.total_tokens"))?,
    };
    if read == ImageUsage::default() {
        return Err(UNREADABLE_USAGE);
    }
    Ok(read)
}

fn svg_usage<'a>(usage: &Fields<'a>) -> Result<SvgUsage<'a>, MediaError> {
    Ok(SvgUsage {
        model: usage.text("model").map_err(at("svg_usage.model"))?,
        input_tokens: usage
            .count("input_tokens")
            .map_err(at("svg_usage.input_tokens"))?,
        output_tokens: usage
            .count("output_tokens")
            .map_err(at("svg_usage.output_tokens"))?,
        reasoning_tokens: usage
            .count("reasoning_tokens")
            .map_err(at("svg_usage.reasoning_tokens"))?,
        total_tokens: usage
            .count("total_tokens")
            .map_err(at("svg_usage.total_tokens"))?,
    })
}

/// The two encodings of a request share their field names, so one reader serves
/// both and they cannot drift apart.
trait Source<'a> {
    fn string(&self, name: &'static str) -> Result<Option<Cow<'a, str>>, MediaError>;
    fn integer(&self, name: &'static str) -> Result<Option<u64>, MediaError>;
    fn flag(&self, name: &'static str) -> Result<Option<bool>, MediaError>;
    fn svg(&self) -> Result<Option<SvgOptions<'a>>, MediaError>;
}

impl<'a> Source<'a> for Fields<'a> {
    fn string(&self, name: &'static str) -> Result<Option<Cow<'a, str>>, MediaError> {
        self.text(name)
    }

    fn integer(&self, name: &'static str) -> Result<Option<u64>, MediaError> {
        self.count(name)
    }

    fn flag(&self, name: &'static str) -> Result<Option<bool>, MediaError> {
        self.boolean(name)
    }

    fn svg(&self) -> Result<Option<SvgOptions<'a>>, MediaError> {
        let Some(svg) = self.object("svg")? else {
            return Ok(None);
        };
        let effort = match svg.object("reasoning").map_err(at("svg.reasoning"))? {
            Some(reasoning) => word(&reasoning, "effort").map_err(at("svg.reasoning.effort"))?,
            None => None,
        };
        Ok(Some(SvgOptions {
            model: word(&svg, "model").map_err(at("svg.model"))?,
            effort,
        }))
    }
}

impl<'a> Source<'a> for Form<'a> {
    fn string(&self, name: &'static str) -> Result<Option<Cow<'a, str>>, MediaError> {
        Ok(self.text(name)?.map(Cow::Borrowed))
    }

    fn integer(&self, name: &'static str) -> Result<Option<u64>, MediaError> {
        self.text(name)?
            .map(|text| {
                Micros::parse(text)
                    .and_then(Micros::whole)
                    .ok_or(MediaError::field(Problem::InvalidValue, name))
            })
            .transpose()
    }

    fn flag(&self, name: &'static str) -> Result<Option<bool>, MediaError> {
        self.text(name)?
            .map(|text| {
                text.parse()
                    .map_err(|_| MediaError::field(Problem::InvalidValue, name))
            })
            .transpose()
    }

    fn svg(&self) -> Result<Option<SvgOptions<'a>>, MediaError> {
        // A form spells nesting with brackets. A whole object sent in one part
        // would otherwise pass unread.
        for name in ["svg", "svg[reasoning]"] {
            if self.all(name).next().is_some() {
                return Err(MediaError::field(Problem::WrongType, name));
            }
        }
        let model = word(self, "svg[model]")?;
        let effort = word(self, "svg[reasoning][effort]")?;
        Ok((model.is_some() || effort.is_some()).then_some(SvgOptions { model, effort }))
    }
}

/// Everything both request formats spell the same way.
fn settings<'a>(
    source: &impl Source<'a>,
    model: Option<Cow<'a, str>>,
) -> Result<ImageRequest<'a>, MediaError> {
    Ok(ImageRequest {
        model,
        prompt: source
            .string("prompt")?
            .filter(|text| !text.is_empty())
            .ok_or(MediaError::field(Problem::Missing, "prompt"))?,
        count: positive(source, "n")?,
        size: choice(source, "size")?,
        quality: choice(source, "quality")?,
        background: choice(source, "background")?,
        output_format: word(source, "output_format")?,
        complexity: word(source, "complexity")?,
        frame_count: positive(source, "frame_count")?,
        svg: source.svg()?,
        stream: source.flag("stream")?.unwrap_or(false),
        partial_images: source.integer("partial_images")?.unwrap_or(0),
        input_images: 0,
        has_mask: false,
        has_markup: false,
        input_fidelity: None,
        previous_request_id: None,
    })
}

/// An optional string that has to say something when it is sent.
fn word<'a>(
    source: &impl Source<'a>,
    name: &'static str,
) -> Result<Option<Cow<'a, str>>, MediaError> {
    match source.string(name)? {
        Some(text) if text.is_empty() => Err(MediaError::field(Problem::InvalidValue, name)),
        text => Ok(text),
    }
}

/// A string where `"auto"` leaves the choice to the model.
fn choice<'a>(
    source: &impl Source<'a>,
    name: &'static str,
) -> Result<Setting<Cow<'a, str>>, MediaError> {
    Ok(match word(source, name)? {
        None => Setting::Unset,
        Some(text) if text == "auto" => Setting::Auto,
        Some(text) => Setting::Value(text),
    })
}

/// A number of things to make, where zero can only be a mistake.
fn positive<'a>(source: &impl Source<'a>, name: &'static str) -> Result<Option<u64>, MediaError> {
    match source.integer(name)? {
        Some(0) => Err(MediaError::field(Problem::InvalidValue, name)),
        count => Ok(count),
    }
}

/// Whether a file was uploaded under `name`.
fn file(form: &Form<'_>, name: &'static str) -> Result<bool, MediaError> {
    match form.one(name)? {
        Some(part) if part.data.is_empty() => Err(MediaError::field(Problem::InvalidValue, name)),
        part => Ok(part.is_some()),
    }
}

/// Check one JSON image reference: exactly one of a URL or a file id. The value
/// is judged in place because a data URL is the whole image.
fn reference(raw: &RawValue, field: &'static str) -> Result<(), MediaError> {
    let target = Fields::parse(raw.get().as_bytes())
        .map_err(|_| MediaError::field(Problem::WrongType, field))?;
    let url = target.raw("image_url").map_err(at(field))?;
    let id = target.raw("file_id").map_err(at(field))?;
    let problem = match (url, id) {
        (Some(value), None) | (None, Some(value)) => {
            if filled(value) {
                return Ok(());
            } else if value.get().starts_with('"') {
                Problem::InvalidValue
            } else {
                Problem::WrongType
            }
        }
        (None, None) => Problem::Missing,
        (Some(_), Some(_)) => Problem::Conflict,
    };
    Err(MediaError::field(problem, field))
}

fn optional_reference(fields: &Fields<'_>, name: &'static str) -> Result<bool, MediaError> {
    let raw = fields.raw(name)?;
    if let Some(raw) = raw {
        reference(raw, name)?;
    }
    Ok(raw.is_some())
}

/// Whether one result holds an image, without decoding or copying it.
fn carries_image(result: &Fields<'_>) -> Result<bool, MediaError> {
    Ok(result.raw("b64_json")?.is_some_and(filled) || result.raw("url")?.is_some_and(filled))
}

/// A non-empty JSON string, judged from its raw text.
fn filled(raw: &RawValue) -> bool {
    raw.get().len() > 2 && raw.get().starts_with('"')
}

/// Report a nested failure under the name the client would recognise.
fn at(field: &'static str) -> impl Fn(MediaError) -> MediaError {
    move |error| MediaError::field(error.problem, field)
}

#[cfg(test)]
mod tests {
    use super::*;

    const MULTIPART: &str = "multipart/form-data; boundary=XyZ-boundary";
    /// Bytes that look like the start of a delimiter without being one.
    const PIXELS: &[u8] = b"\x89PNG\r\n\x1a\n\0\r\n--\r\n--XyZ-bound\xff\r\n";

    /// Name, file name and content of one form part.
    type Sent<'a> = (&'a str, Option<&'a str>, &'a [u8]);

    fn text<'a>(name: &'a str, value: &'a str) -> Sent<'a> {
        (name, None, value.as_bytes())
    }

    fn upload(name: &str) -> Sent<'_> {
        (name, Some("a.png"), PIXELS)
    }

    fn form_body(parts: &[Sent<'_>]) -> Vec<u8> {
        let mut body = Vec::new();
        for (name, filename, data) in parts {
            let mut head =
                format!("--XyZ-boundary\r\nContent-Disposition: form-data; name=\"{name}\"");
            if let Some(filename) = filename {
                head += &format!("; filename=\"{filename}\"\r\nContent-Type: image/png");
            }
            body.extend_from_slice(head.as_bytes());
            body.extend_from_slice(b"\r\n\r\n");
            body.extend_from_slice(data);
            body.extend_from_slice(b"\r\n");
        }
        body.extend_from_slice(b"--XyZ-boundary--\r\n");
        body
    }

    /// The error for an otherwise valid edit form with `extra` parts.
    fn form_error(extra: &[Sent<'_>]) -> MediaError {
        let mut parts = vec![
            text("model", "image-model"),
            text("prompt", "p"),
            upload("image"),
        ];
        parts.extend_from_slice(extra);
        let body = form_body(&parts);
        ImageRequest::edit_form(&Form::parse(MULTIPART, &body).unwrap()).unwrap_err()
    }

    /// A valid generation request with more members.
    fn with(members: &str) -> String {
        format!(r#"{{"model":"image-model","prompt":"a sea otter",{members}}}"#)
    }

    fn generation_error(members: &str) -> MediaError {
        ImageRequest::generation(with(members).as_bytes()).unwrap_err()
    }

    fn error(problem: Problem, field: &'static str) -> MediaError {
        MediaError::field(problem, field)
    }

    #[test]
    fn a_minimal_generation_request_asks_for_nothing_extra() {
        let body = br#"{"model":"image-model","prompt":"a sea otter"}"#;
        assert_eq!(
            ImageRequest::generation(body).unwrap(),
            ImageRequest {
                model: Some("image-model".into()),
                prompt: "a sea otter".into(),
                count: None,
                size: Setting::Unset,
                quality: Setting::Unset,
                background: Setting::Unset,
                output_format: None,
                complexity: None,
                frame_count: None,
                svg: None,
                stream: false,
                partial_images: 0,
                input_images: 0,
                has_mask: false,
                has_markup: false,
                input_fidelity: None,
                previous_request_id: None,
            }
        );
    }

    #[test]
    fn model_and_prompt_are_required_for_a_generation() {
        for (body, field) in [
            (r#"{"prompt":"p"}"#, "model"),
            (r#"{"model":null,"prompt":"p"}"#, "model"),
            (r#"{"model":"","prompt":"p"}"#, "model"),
            (r#"{"model":"image-model"}"#, "prompt"),
            (r#"{"model":"image-model","prompt":""}"#, "prompt"),
        ] {
            assert_eq!(
                ImageRequest::generation(body.as_bytes()),
                Err(error(Problem::Missing, field)),
                "{body}"
            );
        }
        assert_eq!(
            ImageRequest::generation(b"[]"),
            Err(MediaError::body(Problem::InvalidJson))
        );
    }

    #[test]
    fn unsent_auto_and_a_named_value_stay_apart() {
        let unset = with(r#""size":null,"background":null"#);
        let unset = ImageRequest::generation(unset.as_bytes()).unwrap();
        assert_eq!(
            (unset.size, unset.quality, unset.background),
            (Setting::Unset, Setting::Unset, Setting::Unset)
        );

        let auto = with(r#""size":"auto","quality":"auto","background":"auto""#);
        let auto = ImageRequest::generation(auto.as_bytes()).unwrap();
        assert_eq!(
            (auto.size, auto.quality, auto.background),
            (Setting::Auto, Setting::Auto, Setting::Auto)
        );

        let named = with(
            r#""size":"1536x864","quality":"a-new-level","background":"opaque","output_format":"avif""#,
        );
        let named = ImageRequest::generation(named.as_bytes()).unwrap();
        assert_eq!(named.size, Setting::Value("1536x864".into()));
        assert_eq!(named.quality, Setting::Value("a-new-level".into()));
        assert_eq!(named.background, Setting::Value("opaque".into()));
        assert_eq!(named.output_format.as_deref(), Some("avif"));

        assert_eq!(
            generation_error(r#""size":1024"#),
            error(Problem::WrongType, "size")
        );
        assert_eq!(
            generation_error(r#""quality":"""#),
            error(Problem::InvalidValue, "quality")
        );
        assert_eq!(
            generation_error(r#""quality":"low","quality":"max""#),
            error(Problem::Repeated, "quality")
        );
    }

    #[test]
    fn the_image_count_is_never_guessed() {
        for (members, count) in [
            (r#""n":null"#, None),
            (r#""n":1"#, Some(1)),
            (r#""n":10"#, Some(10)),
            // The limit is the service's to enforce; hiding it would undercount.
            (r#""n":11"#, Some(11)),
        ] {
            let body = with(members);
            let request = ImageRequest::generation(body.as_bytes()).unwrap();
            assert_eq!(request.count, count, "{members}");
        }
        for (members, problem) in [
            (r#""n":0"#, Problem::InvalidValue),
            (r#""n":-1"#, Problem::InvalidValue),
            (r#""n":1.5"#, Problem::InvalidValue),
            (r#""n":"2""#, Problem::WrongType),
            (r#""n":1,"n":10"#, Problem::Repeated),
        ] {
            assert_eq!(generation_error(members), error(problem, "n"), "{members}");
        }
    }

    #[test]
    fn streaming_and_partial_images_are_reported() {
        let body = with(r#""stream":true,"partial_images":3"#);
        let request = ImageRequest::generation(body.as_bytes()).unwrap();
        assert!(request.stream);
        assert_eq!(request.partial_images, 3);
        assert_eq!(
            generation_error(r#""stream":"true""#),
            error(Problem::WrongType, "stream")
        );
        assert_eq!(
            generation_error(r#""partial_images":"2""#),
            error(Problem::WrongType, "partial_images")
        );
    }

    #[test]
    fn svg_and_animation_options_are_reported() {
        let body = with(
            r#""output_format":"svg","complexity":"high","svg":{"model":"text-model","reasoning":{"effort":"max"}}"#,
        );
        let request = ImageRequest::generation(body.as_bytes()).unwrap();
        assert_eq!(request.complexity.as_deref(), Some("high"));
        assert_eq!(
            request.svg,
            Some(SvgOptions {
                model: Some("text-model".into()),
                effort: Some("max".into()),
            })
        );

        // Model selection may be off, and then the object is empty or absent.
        let body = with(r#""output_format":"svg","svg":{"reasoning":null}"#);
        let request = ImageRequest::generation(body.as_bytes()).unwrap();
        assert_eq!(
            request.svg,
            Some(SvgOptions {
                model: None,
                effort: None,
            })
        );

        let body = with(r#""output_format":"gif","frame_count":16,"frame_duration_ms":40"#);
        let request = ImageRequest::generation(body.as_bytes()).unwrap();
        assert_eq!(request.frame_count, Some(16));

        for (members, problem, field) in [
            (r#""svg":"x""#, Problem::WrongType, "svg"),
            (r#""svg":{"model":1}"#, Problem::WrongType, "svg.model"),
            (r#""svg":{"model":""}"#, Problem::InvalidValue, "svg.model"),
            (
                r#""svg":{"reasoning":"high"}"#,
                Problem::WrongType,
                "svg.reasoning",
            ),
            (
                r#""svg":{"reasoning":{"effort":"low","effort":"max"}}"#,
                Problem::Repeated,
                "svg.reasoning.effort",
            ),
            (r#""frame_count":0"#, Problem::InvalidValue, "frame_count"),
            (r#""frame_count":"9""#, Problem::WrongType, "frame_count"),
            (r#""complexity":3"#, Problem::WrongType, "complexity"),
        ] {
            assert_eq!(
                generation_error(members),
                error(problem, field),
                "{members}"
            );
        }
    }

    #[test]
    fn fields_that_do_not_change_the_work_cannot_fail_a_request() {
        let body = with(
            r#""user":5,"user":6,"moderation":{},"output_compression":"x","style":1,"future":[{}]"#,
        );
        assert!(ImageRequest::generation(body.as_bytes()).is_ok());
    }

    #[test]
    fn an_edit_form_counts_its_files_and_reads_text_values() {
        let body = form_body(&[
            text("model", "image-model"),
            upload("image[]"),
            upload("image[]"),
            upload("image[]"),
            upload("mask"),
            text("prompt", "add a hat"),
            text("n", "2"),
            text("size", "auto"),
            text("quality", "high"),
            text("stream", "true"),
            text("partial_images", "1"),
            text("input_fidelity", "high"),
            text("user", "someone"),
        ]);
        let form = Form::parse(MULTIPART, &body).unwrap();
        let request = ImageRequest::edit_form(&form).unwrap();
        assert_eq!(request.model.as_deref(), Some("image-model"));
        assert_eq!(request.prompt, "add a hat");
        assert_eq!(request.input_images, 3);
        assert!(request.has_mask);
        assert!(!request.has_markup);
        assert_eq!(request.count, Some(2));
        assert_eq!(request.size, Setting::Auto);
        assert_eq!(request.quality, Setting::Value("high".into()));
        assert_eq!(request.background, Setting::Unset);
        assert!(request.stream);
        assert_eq!(request.partial_images, 1);
        assert_eq!(request.input_fidelity.as_deref(), Some("high"));
        assert_eq!(form.all("image[]").next().unwrap().data, PIXELS);
    }

    #[test]
    fn an_edit_form_may_use_the_plain_image_name_once_or_repeated() {
        for (images, expected) in [
            (vec![upload("image")], 1),
            (vec![upload("image"), upload("image")], 2),
        ] {
            let mut parts = vec![text("model", "image-model"), text("prompt", "p")];
            parts.extend(images);
            parts.push(upload("markup"));
            let body = form_body(&parts);
            let form = Form::parse(MULTIPART, &body).unwrap();
            let request = ImageRequest::edit_form(&form).unwrap();
            assert_eq!(request.input_images, expected);
            assert!(request.has_markup);
            assert!(!request.has_mask);
        }
    }

    #[test]
    fn an_edit_form_needs_a_model_a_prompt_and_an_image() {
        for (parts, field) in [
            (vec![text("prompt", "p"), upload("image")], "model"),
            (
                vec![text("model", "image-model"), upload("image")],
                "prompt",
            ),
            (
                vec![
                    text("model", "image-model"),
                    text("prompt", "p"),
                    upload("mask"),
                ],
                "image",
            ),
        ] {
            let body = form_body(&parts);
            let form = Form::parse(MULTIPART, &body).unwrap();
            assert_eq!(
                ImageRequest::edit_form(&form),
                Err(error(Problem::Missing, field))
            );
        }
    }

    #[test]
    fn unusable_form_values_are_named() {
        for (name, value) in [
            ("n", "0"),
            ("n", "-1"),
            ("n", "1.5"),
            ("n", "two"),
            ("n", ""),
            ("partial_images", "x"),
            ("frame_count", "0"),
            ("stream", "TRUE"),
            ("stream", "1"),
            ("size", ""),
        ] {
            assert_eq!(
                form_error(&[text(name, value)]),
                error(Problem::InvalidValue, name),
                "{name}={value}"
            );
        }
        assert_eq!(
            form_error(&[text("n", "1"), text("n", "2")]),
            error(Problem::Repeated, "n")
        );
        assert_eq!(
            form_error(&[upload("mask"), upload("mask")]),
            error(Problem::Repeated, "mask")
        );
        assert_eq!(
            form_error(&[("image[]", Some("empty.png"), b"")]),
            error(Problem::InvalidValue, "image")
        );
        assert_eq!(
            form_error(&[("mask", Some("empty.png"), b"")]),
            error(Problem::InvalidValue, "mask")
        );
        assert_eq!(
            form_error(&[("quality", None, b"\xff")]),
            error(Problem::WrongType, "quality")
        );
    }

    #[test]
    fn an_edit_form_spells_svg_options_with_brackets() {
        let body = form_body(&[
            text("model", "image-model"),
            text("prompt", "p"),
            upload("image"),
            text("output_format", "svg"),
            text("svg[model]", "text-model"),
            text("svg[reasoning][effort]", "low"),
        ]);
        let form = Form::parse(MULTIPART, &body).unwrap();
        assert_eq!(
            ImageRequest::edit_form(&form).unwrap().svg,
            Some(SvgOptions {
                model: Some("text-model".into()),
                effort: Some("low".into()),
            })
        );
        for name in ["svg", "svg[reasoning]"] {
            assert_eq!(
                form_error(&[text(name, r#"{"effort":"max"}"#)]),
                error(Problem::WrongType, name)
            );
        }
    }

    #[test]
    fn a_json_edit_counts_url_and_file_references() {
        let body = br#"{
            "prompt": "add a hat",
            "images": [
                {"image_url": "https://example.com/a.png"},
                {"image_url": "data:image\/png;base64,AAAA"},
                {"file_id": "file-abc123", "future": 1}
            ],
            "mask": {"file_id": "file-mask"},
            "input_fidelity": "low",
            "n": 4
        }"#;
        let request = ImageRequest::edit_json(body).unwrap();
        assert_eq!(request.model, None);
        assert_eq!(request.input_images, 3);
        assert!(request.has_mask);
        assert!(!request.has_markup);
        assert_eq!(request.input_fidelity.as_deref(), Some("low"));
        assert_eq!(request.count, Some(4));
    }

    #[test]
    fn a_stored_edit_can_be_continued_without_images() {
        let body = br#"{"model":"image-model","prompt":"p","previous_request_id":"req_1","markup":{"image_url":"https://example.com/m.png"}}"#;
        let request = ImageRequest::edit_json(body).unwrap();
        assert_eq!(request.model.as_deref(), Some("image-model"));
        assert_eq!(request.previous_request_id.as_deref(), Some("req_1"));
        assert_eq!(request.input_images, 0);
        assert!(request.has_markup);
    }

    #[test]
    fn unusable_references_are_named() {
        for (members, problem, field) in [
            (r#""n":1"#, Problem::Missing, "images"),
            (r#""images":[]"#, Problem::Missing, "images"),
            (r#""images":{}"#, Problem::WrongType, "images"),
            (r#""images":["file-1"]"#, Problem::WrongType, "images"),
            (r#""images":[null]"#, Problem::WrongType, "images"),
            (r#""images":[{}]"#, Problem::Missing, "images"),
            (
                r#""images":[{"file_id":"f","image_url":"u"}]"#,
                Problem::Conflict,
                "images",
            ),
            (
                r#""images":[{"file_id":""}]"#,
                Problem::InvalidValue,
                "images",
            ),
            (
                r#""images":[{"image_url":5}]"#,
                Problem::WrongType,
                "images",
            ),
            (
                r#""images":[{"file_id":"a","file_id":"b"}]"#,
                Problem::Repeated,
                "images",
            ),
            (
                r#""images":[{"file_id":"f"}],"mask":{}"#,
                Problem::Missing,
                "mask",
            ),
            (
                r#""images":[{"file_id":"f"}],"markup":"m""#,
                Problem::WrongType,
                "markup",
            ),
            (
                r#""previous_request_id":"""#,
                Problem::InvalidValue,
                "previous_request_id",
            ),
        ] {
            let body = format!(r#"{{"prompt":"p",{members}}}"#);
            assert_eq!(
                ImageRequest::edit_json(body.as_bytes()),
                Err(error(problem, field)),
                "{members}"
            );
        }
        assert_eq!(
            ImageRequest::edit_json(br#"{"images":[{"file_id":"f"}]}"#),
            Err(error(Problem::Missing, "prompt"))
        );
    }

    const REPLY: &[u8] = br#"{
        "created": 1,
        "model": "image-model-2026-09-08",
        "data": [
            {"b64_json": "iVBOR\/w0=", "encrypted_edit_state": "s"},
            {"url": "https://example.com/a.png", "revised_prompt": "r", "future": true}
        ],
        "size": "1024x1024",
        "quality": "high",
        "output_format": "png",
        "background": "opaque",
        "usage": {
            "input_tokens": 12,
            "input_tokens_details": {"text_tokens": 10, "image_tokens": 2, "future": 1},
            "output_tokens": 300,
            "output_tokens_details": {"image_tokens": 290, "text_tokens": 10},
            "total_tokens": 312,
            "future_counter": "x"
        },
        "future": {}
    }"#;

    #[test]
    fn a_reply_reports_its_results_settings_and_usage() {
        assert_eq!(
            ImageReply::parse(REPLY).unwrap(),
            ImageReply {
                delivered: 2,
                model: Some("image-model-2026-09-08".into()),
                size: Some("1024x1024".into()),
                quality: Some("high".into()),
                output_format: Some("png".into()),
                background: Some("opaque".into()),
                usage: Some(ImageUsage {
                    input_tokens: Some(12),
                    input_text_tokens: Some(10),
                    input_image_tokens: Some(2),
                    output_tokens: Some(300),
                    output_text_tokens: Some(10),
                    output_image_tokens: Some(290),
                    total_tokens: Some(312),
                }),
                svg_usage: None,
            }
        );
    }

    #[test]
    fn missing_usage_is_no_usage_and_missing_counters_are_not_zero() {
        for body in [r#"{"data":[]}"#, r#"{"data":[],"usage":null}"#] {
            assert_eq!(ImageReply::parse(body.as_bytes()).unwrap().usage, None);
        }
        let reply = ImageReply::parse(br#"{"usage":{"output_tokens":7}}"#).unwrap();
        assert_eq!(
            reply.usage,
            Some(ImageUsage {
                output_tokens: Some(7),
                ..ImageUsage::default()
            })
        );
    }

    #[test]
    fn only_items_that_carry_an_image_are_delivered() {
        for (data, delivered) in [
            ("[]", 0),
            ("null", 0),
            (
                r#"[{},{"revised_prompt":"r"},{"encrypted_edit_state":"s"}]"#,
                0,
            ),
            (r#"[{"b64_json":""},{"url":null},{"url":7},null,1,"x"]"#, 0),
            (r#"[{"b64_json":null,"url":"u"},{}]"#, 1),
        ] {
            let body = format!(r#"{{"data":{data}}}"#);
            let reply = ImageReply::parse(body.as_bytes()).unwrap();
            assert_eq!(reply.delivered, delivered, "{data}");
        }
        // An error body delivers nothing.
        let reply = ImageReply::parse(br#"{"error":{"message":"m"}}"#).unwrap();
        assert_eq!((reply.delivered, reply.usage), (0, None));
    }

    #[test]
    fn svg_usage_is_kept_apart() {
        let body = br#"{"data":[{"b64_json":"PHN2Zz4="}],"output_format":"svg","svg_usage":{"model":"text-model","input_tokens":1,"output_tokens":2,"reasoning_tokens":3,"total_tokens":4}}"#;
        let reply = ImageReply::parse(body).unwrap();
        assert_eq!(reply.usage, None);
        assert_eq!(
            reply.svg_usage,
            Some(SvgUsage {
                model: Some("text-model".into()),
                input_tokens: Some(1),
                output_tokens: Some(2),
                reasoning_tokens: Some(3),
                total_tokens: Some(4),
            })
        );
    }

    #[test]
    fn unreadable_reply_values_are_named() {
        for (members, problem, field) in [
            (r#""data":{}"#, Problem::WrongType, "data"),
            (r#""data":[],"data":[]"#, Problem::Repeated, "data"),
            (
                r#""data":[{"url":"a","url":"b"}]"#,
                Problem::Repeated,
                "data",
            ),
            (r#""size":1"#, Problem::WrongType, "size"),
            (r#""usage":[]"#, Problem::WrongType, "usage"),
            (
                r#""usage":{"input_tokens":"1"}"#,
                Problem::WrongType,
                "usage.input_tokens",
            ),
            (
                r#""usage":{"output_tokens":1.5}"#,
                Problem::InvalidValue,
                "usage.output_tokens",
            ),
            (
                r#""usage":{"total_tokens":-1}"#,
                Problem::InvalidValue,
                "usage.total_tokens",
            ),
            (
                r#""usage":{"input_tokens_details":1}"#,
                Problem::WrongType,
                "usage.input_tokens_details",
            ),
            (
                r#""usage":{"output_tokens_details":{"image_tokens":true}}"#,
                Problem::WrongType,
                "usage.output_tokens_details.image_tokens",
            ),
            (
                r#""usage":{"input_tokens_details":{"text_tokens":1,"text_tokens":2}}"#,
                Problem::Repeated,
                "usage.input_tokens_details.text_tokens",
            ),
            (
                r#""svg_usage":{"reasoning_tokens":"3"}"#,
                Problem::WrongType,
                "svg_usage.reasoning_tokens",
            ),
        ] {
            let body = format!("{{{members}}}");
            assert_eq!(
                ImageReply::parse(body.as_bytes()),
                Err(error(problem, field)),
                "{members}"
            );
        }
    }

    const COMPLETED: &[u8] = br#"{"type":"image_generation.completed","b64_json":"AAAA","created_at":1,"size":"1024x1536","quality":"low","background":"auto","output_format":"webp","usage":{"total_tokens":9,"input_tokens":4,"output_tokens":5,"input_tokens_details":{"text_tokens":4,"image_tokens":0}}}"#;

    #[test]
    fn a_completed_event_delivers_one_image_with_its_usage() {
        let reply = ImageReply::completed_event(COMPLETED).unwrap();
        assert_eq!(reply.delivered, 1);
        assert_eq!(reply.size.as_deref(), Some("1024x1536"));
        assert_eq!(reply.output_format.as_deref(), Some("webp"));
        assert_eq!(
            reply.usage,
            Some(ImageUsage {
                input_tokens: Some(4),
                input_text_tokens: Some(4),
                input_image_tokens: Some(0),
                output_tokens: Some(5),
                total_tokens: Some(9),
                ..ImageUsage::default()
            })
        );

        let edit =
            ImageReply::completed_event(br#"{"type":"image_edit.completed","b64_json":"AA=="}"#);
        assert_eq!(edit.unwrap().delivered, 1);
        let empty = ImageReply::completed_event(br#"{"type":"image_edit.completed"}"#);
        assert_eq!(empty.unwrap().delivered, 0);
    }

    #[test]
    fn usage_without_any_counter_is_not_usage_of_zero() {
        for body in [
            r#"{"data":[],"usage":{}}"#,
            r#"{"data":[],"usage":{"images":2}}"#,
        ] {
            assert_eq!(
                ImageReply::parse(body.as_bytes()),
                Err(error(Problem::InvalidValue, "usage")),
                "{body}"
            );
        }
    }

    #[test]
    fn every_bracketed_image_part_is_counted() {
        let body = form_body(&[
            text("model", "image-model"),
            text("prompt", "p"),
            upload("image"),
            upload("image[]"),
            upload("image[0]"),
            upload("image[1]"),
        ]);
        let form = Form::parse(MULTIPART, &body).unwrap();
        assert_eq!(ImageRequest::edit_form(&form).unwrap().input_images, 4);
    }

    #[test]
    fn a_partial_image_event_is_not_a_result() {
        assert_eq!(
            ImageReply::completed_event(
                br#"{"type":"image_generation.partial_image","b64_json":"AAAA"}"#
            ),
            Err(error(Problem::InvalidValue, "type"))
        );
        assert_eq!(
            ImageReply::completed_event(br#"{"b64_json":"AAAA"}"#),
            Err(error(Problem::Missing, "type"))
        );
    }

    #[test]
    fn no_input_makes_a_reader_panic() {
        let generation = with(
            r#""n":2,"size":"auto","stream":true,"svg":{"model":"m","reasoning":{"effort":"low"}}"#,
        );
        let edit = br#"{"prompt":"p","images":[{"image_url":"data:,A"},{"file_id":"f"}],"mask":{"file_id":"m"}}"#;
        let form = form_body(&[
            text("model", "image-model"),
            text("prompt", "p"),
            text("n", "2"),
            text("stream", "false"),
            upload("image[]"),
            upload("mask"),
        ]);
        let read_all = |bytes: &[u8]| {
            let _ = ImageRequest::generation(bytes);
            let _ = ImageRequest::edit_json(bytes);
            let _ = ImageReply::parse(bytes);
            let _ = ImageReply::completed_event(bytes);
            if let Ok(form) = Form::parse(MULTIPART, bytes) {
                let _ = ImageRequest::edit_form(&form);
            }
        };
        for sample in [generation.as_bytes(), edit, &form, REPLY, COMPLETED] {
            crate::damage::every(sample, |bytes, _| read_all(bytes));
        }
    }
}
