//! `guard-ort` is the logits-only ONNX Runtime helper for the AstrLink Guard
//! token classifier.
//!
//! It loads one int8 CPU session by default, or one pinned FP16 static-512
//! CoreML session when `--fp16-coreml` is given, and serves one independent
//! token window per request over a little-endian stdin/stdout protocol. It
//! never sees text, offsets, labels, scores or policy, and it implements no
//! detection semantics. Diagnostics go to stderr only; stdout carries frames
//! only.

mod engine;
mod protocol;

use anyhow::{bail, Context, Result};
use std::ffi::{OsStr, OsString};
use std::io::{self, BufWriter, Write};
use std::path::PathBuf;
use std::process::ExitCode;

struct Args {
    dylib: PathBuf,
    model_dir: PathBuf,
    threads: usize,
    fp16_coreml: bool,
}

fn main() -> ExitCode {
    match run() {
        Ok(()) => ExitCode::SUCCESS,
        Err(_) => {
            // Fixed text only: paths, ids and model details never reach stderr
            // from this program.
            eprintln!("guard-ort: failed");
            ExitCode::FAILURE
        }
    }
}

fn run() -> Result<()> {
    let args = parse_args(std::env::args_os().skip(1))?;
    let mut engine =
        engine::Engine::load(&args.dylib, &args.model_dir, args.threads, args.fp16_coreml)?;

    let stdout = io::stdout();
    let mut output = BufWriter::new(stdout.lock());
    output.write_all(&protocol::encode_frame(
        protocol::KIND_HELLO,
        0,
        &protocol::hello_payload(),
    ))?;
    output.flush()?;

    let stdin = io::stdin();
    let mut input = stdin.lock();
    loop {
        let frame = match protocol::read_frame(&mut input, protocol::REQUEST_LIMIT)? {
            Some(frame) => frame,
            None => return Ok(()),
        };
        let (seq, ids) = match protocol::decode_request(&frame.payload) {
            Ok(request) => request,
            Err(_) => {
                output.write_all(&protocol::encode_error(
                    frame.id,
                    protocol::REFUSAL_BAD_REQUEST,
                ))?;
                output.flush()?;
                continue;
            }
        };
        let logits = engine.infer(&ids)?;
        output.write_all(&protocol::encode_logits(frame.id, seq, &logits)?)?;
        output.flush()?;
    }
}

fn parse_args<I>(args: I) -> Result<Args>
where
    I: IntoIterator<Item = OsString>,
{
    let mut dylib = None;
    let mut model_dir = None;
    let mut threads = None;
    let mut fp16_coreml = false;
    let mut args = args.into_iter();
    while let Some(arg) = args.next() {
        if arg == OsStr::new("--dylib") {
            if dylib.is_some() {
                bail!("duplicate --dylib");
            }
            dylib = Some(PathBuf::from(args.next().context("missing --dylib value")?));
        } else if arg == OsStr::new("--model-dir") {
            if model_dir.is_some() {
                bail!("duplicate --model-dir");
            }
            model_dir = Some(PathBuf::from(
                args.next().context("missing --model-dir value")?,
            ));
        } else if arg == OsStr::new("--threads") {
            if threads.is_some() {
                bail!("duplicate --threads");
            }
            let value = args.next().context("missing --threads value")?;
            let value = value.to_str().context("--threads is not UTF-8")?;
            threads = Some(
                value
                    .parse::<usize>()
                    .context("--threads is not a number")?,
            );
        } else if arg == OsStr::new("--fp16-coreml") {
            if fp16_coreml {
                bail!("duplicate --fp16-coreml");
            }
            fp16_coreml = true;
        } else {
            bail!("unknown argument");
        }
    }
    let dylib = dylib.context("missing --dylib")?;
    let model_dir = model_dir.context("missing --model-dir")?;
    let threads = threads.context("missing --threads")?;
    if !dylib.is_absolute() || !model_dir.is_absolute() {
        bail!("runtime and model paths must be absolute");
    }
    if dylib.file_name() != Some(OsStr::new(engine::DYLIB_NAME)) {
        bail!("runtime basename must be {}", engine::DYLIB_NAME);
    }
    if threads == 0 || threads > engine::MAX_THREADS {
        bail!("thread count out of range");
    }
    Ok(Args {
        dylib,
        model_dir,
        threads,
        fp16_coreml,
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    fn args(values: &[&str]) -> Vec<OsString> {
        values.iter().map(OsString::from).collect()
    }

    #[test]
    fn parses_the_fixed_argument_set() {
        let parsed = parse_args(args(&[
            "--dylib",
            "/tmp/libonnxruntime.dylib",
            "--model-dir",
            "/tmp/model",
            "--threads",
            "4",
        ]))
        .unwrap();
        assert_eq!(parsed.dylib, PathBuf::from("/tmp/libonnxruntime.dylib"));
        assert_eq!(parsed.model_dir, PathBuf::from("/tmp/model"));
        assert_eq!(parsed.threads, 4);
        assert!(!parsed.fp16_coreml);
    }

    #[test]
    fn parses_the_optional_fp16_coreml_flag() {
        let parsed = parse_args(args(&[
            "--dylib",
            "/tmp/libonnxruntime.dylib",
            "--model-dir",
            "/tmp/fp16-model",
            "--threads",
            "2",
            "--fp16-coreml",
        ]))
        .unwrap();
        assert!(parsed.fp16_coreml);
        assert_eq!(parsed.model_dir, PathBuf::from("/tmp/fp16-model"));
    }

    #[test]
    fn rejects_missing_unknown_duplicate_and_bad_values() {
        let cases: Vec<Vec<&str>> = vec![
            vec![],
            vec!["--dylib", "/tmp/libonnxruntime.dylib"],
            vec![
                "--dylib",
                "/tmp/libonnxruntime.dylib",
                "--model-dir",
                "/tmp/model",
            ],
            vec![
                "--dylib",
                "/tmp/libonnxruntime.dylib",
                "--model-dir",
                "/tmp/model",
                "--threads",
                "1",
                "--extra",
            ],
            vec![
                "--dylib",
                "/tmp/libonnxruntime.dylib",
                "--dylib",
                "/tmp/libonnxruntime.dylib",
                "--model-dir",
                "/tmp/model",
                "--threads",
                "1",
            ],
            vec![
                "--dylib",
                "/tmp/libonnxruntime.dylib",
                "--model-dir",
                "/tmp/model",
                "--threads",
                "1",
                "--fp16-coreml",
                "--fp16-coreml",
            ],
            vec![
                "--dylib",
                "/tmp/libonnxruntime.dylib",
                "--model-dir",
                "/tmp/model",
                "--threads",
                "1",
                "--fp16-coreml",
                "1",
            ],
            vec![
                "--dylib",
                "libonnxruntime.dylib",
                "--model-dir",
                "/tmp/model",
                "--threads",
                "1",
            ],
            vec![
                "--dylib",
                "/tmp/libonnxruntime.dylib",
                "--model-dir",
                "model",
                "--threads",
                "1",
            ],
            vec![
                "--dylib",
                "/tmp/other.dylib",
                "--model-dir",
                "/tmp/model",
                "--threads",
                "1",
            ],
            vec![
                "--dylib",
                "/tmp/libonnxruntime.dylib",
                "--model-dir",
                "/tmp/model",
                "--threads",
                "0",
            ],
            vec![
                "--dylib",
                "/tmp/libonnxruntime.dylib",
                "--model-dir",
                "/tmp/model",
                "--threads",
                "65",
            ],
            vec![
                "--dylib",
                "/tmp/libonnxruntime.dylib",
                "--model-dir",
                "/tmp/model",
                "--threads",
                "many",
            ],
        ];
        for case in cases {
            assert!(parse_args(args(&case)).is_err(), "accepted {case:?}");
        }
    }
}
