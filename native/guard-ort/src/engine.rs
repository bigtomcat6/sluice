//! CPU-only ONNX Runtime session for the pinned Guard int8 model.
//!
//! The model has exactly three int64 inputs (`input_ids`, `attention_mask`,
//! `token_type_ids`) and one f32 output (`logits`). A single unpadded window is
//! run with an all-ones mask, type ids zero and sequential positions. Nothing
//! about detection semantics is implemented here.

use anyhow::{bail, Context, Result};
use ort::session::builder::{AutoDevicePolicy, GraphOptimizationLevel};
use ort::session::Session;
use ort::value::{Tensor, TensorElementType, Value, ValueType};
use std::ffi::OsStr;
use std::path::{Path, PathBuf};

pub const DYLIB_NAME: &str = "libonnxruntime.dylib";
pub const MODEL_NAME: &str = "model_int8.onnx";
pub const DATA_NAME: &str = "model_int8.onnx_data";
pub const MAX_THREADS: usize = 64;

pub const LABEL_COUNT: usize = 21;
pub const MAX_WINDOW: usize = 510 + 2;

pub struct Engine {
    session: Session,
}

impl Engine {
    /// Loads the environment from the explicit dylib path, then creates the
    /// one CPU-only session. Intra-op threads are configurable; inter-op is
    /// fixed at one, execution is sequential, and spinning is disabled where
    /// this ONNX Runtime supports it.
    pub fn load(dylib: &Path, model_dir: &Path, threads: usize) -> Result<Self> {
        if !dylib.is_absolute() || !model_dir.is_absolute() {
            bail!("absolute runtime and model paths are required");
        }
        if dylib.file_name() != Some(OsStr::new(DYLIB_NAME)) {
            bail!("runtime basename must be {DYLIB_NAME}");
        }
        if threads == 0 || threads > MAX_THREADS {
            bail!("thread count out of range");
        }
        let (model_path, data_path) = model_paths(model_dir);
        if !model_path.is_file() || !data_path.is_file() {
            bail!("model files are missing");
        }

        let environment = ort::init_from(dylib)
            .with_context(|| "load ONNX Runtime")?
            .with_name("guard-ort")
            .with_telemetry(false)
            .build()
            .with_context(|| "create ONNX Runtime environment")?;
        let mut builder = Session::builder(&environment)?;
        // Builder methods carry a non-Send error type; convert each step
        // immediately so the function stays an ordinary anyhow boundary.
        macro_rules! builder_step {
            ($expr:expr) => {
                $expr.map_err(|error| anyhow::anyhow!("{error}"))?
            };
        }
        builder = builder_step!(builder.with_auto_device(AutoDevicePolicy::PreferCPU));
        builder = builder_step!(builder.with_optimization_level(GraphOptimizationLevel::All));
        builder = builder_step!(builder.with_intra_threads(threads));
        builder = builder_step!(builder.with_inter_threads(1));
        builder = builder_step!(builder.with_parallel_execution(false));
        builder = builder_step!(builder.with_intra_op_spinning(false));
        builder = builder_step!(builder.with_inter_op_spinning(false));
        builder = builder_step!(builder.with_log_level(ort::logging::LogLevel::Warning));
        let session = builder
            .commit_from_file(&model_path)
            .with_context(|| "load Guard model")?;
        validate_io(&session)?;
        Ok(Self { session })
    }

    /// Runs one [1, seq] window and returns the row-major f32 logits
    /// [1, seq, 21]. The caller has already bounded the ids.
    pub fn infer(&mut self, ids: &[u32]) -> Result<Vec<f32>> {
        if ids.is_empty() || ids.len() > MAX_WINDOW {
            bail!("window size out of range");
        }
        let seq = ids.len();
        let input_ids: Vec<i64> = ids.iter().map(|&id| i64::from(id)).collect();
        let attention_mask = vec![1i64; seq];
        let token_type_ids = vec![0i64; seq];
        let inputs: Vec<(String, ort::session::SessionInputValue)> = vec![
            ("input_ids".to_string(), int_tensor(seq, input_ids)?.into()),
            (
                "attention_mask".to_string(),
                int_tensor(seq, attention_mask)?.into(),
            ),
            (
                "token_type_ids".to_string(),
                int_tensor(seq, token_type_ids)?.into(),
            ),
        ];
        let outputs = self.session.run(inputs)?;
        let output = outputs
            .get("logits")
            .context("session returned no logits output")?;
        let (shape, data) = output.try_extract_tensor::<f32>()?;
        let dims: Vec<usize> = shape.iter().map(|&dim| dim as usize).collect();
        if dims != [1, seq, LABEL_COUNT] {
            bail!("logits shape is not [1, {seq}, {LABEL_COUNT}]");
        }
        if data.len() != seq * LABEL_COUNT {
            bail!("logits length does not match its shape");
        }
        if !data.iter().all(|value| value.is_finite()) {
            bail!("logits contain a non-finite value");
        }
        Ok(data.to_vec())
    }
}

fn int_tensor(seq: usize, values: Vec<i64>) -> Result<Value> {
    Ok(Tensor::from_array(([1usize, seq], values))?.into_dyn())
}

fn validate_io(session: &Session) -> Result<()> {
    let inputs: Vec<&str> = session
        .inputs()
        .iter()
        .map(|outlet| outlet.name())
        .collect();
    if inputs.len() != 3 {
        bail!("model does not have exactly three inputs");
    }
    for required in ["input_ids", "attention_mask", "token_type_ids"] {
        if !inputs.contains(&required) {
            bail!("model is missing {required}");
        }
    }
    for input in session.inputs() {
        match input.dtype() {
            ValueType::Tensor {
                ty: TensorElementType::Int64,
                ..
            } => {}
            _ => bail!("model input is not int64"),
        }
    }
    let output = session
        .outputs()
        .iter()
        .find(|outlet| outlet.name() == "logits")
        .context("model has no logits output")?;
    match output.dtype() {
        ValueType::Tensor {
            ty: TensorElementType::Float32,
            ..
        } => {}
        _ => bail!("model logits output is not f32"),
    }
    Ok(())
}

/// The pinned model's relative location inside the caller-supplied model
/// directory. Kept public so packaging and tests can name the same files.
pub fn model_paths(model_dir: &Path) -> (PathBuf, PathBuf) {
    (model_dir.join(MODEL_NAME), model_dir.join(DATA_NAME))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn rejects_wrong_runtime_basename() {
        assert!(Engine::load(
            Path::new("/tmp/onnxruntime.dylib"),
            Path::new("/tmp/model"),
            1
        )
        .is_err());
        assert!(Engine::load(
            Path::new("libonnxruntime.dylib"),
            Path::new("/tmp/model"),
            1
        )
        .is_err());
    }

    #[test]
    fn rejects_thread_bounds_and_relative_paths() {
        assert!(Engine::load(
            Path::new("/tmp/libonnxruntime.dylib"),
            Path::new("/tmp/model"),
            0
        )
        .is_err());
        assert!(Engine::load(
            Path::new("/tmp/libonnxruntime.dylib"),
            Path::new("/tmp/model"),
            MAX_THREADS + 1
        )
        .is_err());
        assert!(Engine::load(
            Path::new("/tmp/libonnxruntime.dylib"),
            Path::new("model"),
            1
        )
        .is_err());
    }

    #[test]
    fn missing_runtime_is_an_error_not_a_panic() {
        let unique = format!(
            "guard-ort-test-{}-{}",
            std::process::id(),
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .map(|value| value.as_nanos())
                .unwrap_or(0)
        );
        let root = std::env::temp_dir().join(unique);
        let model_dir = root.join("model");
        std::fs::create_dir_all(&model_dir).unwrap();
        std::fs::write(model_dir.join(MODEL_NAME), b"").unwrap();
        std::fs::write(model_dir.join(DATA_NAME), b"").unwrap();
        let result = Engine::load(&root.join(DYLIB_NAME), &model_dir, 1);
        let _ = std::fs::remove_dir_all(&root);
        assert!(result.is_err());
    }

    #[test]
    fn model_paths_are_fixed() {
        let (model, data) = model_paths(Path::new("/tmp/model"));
        assert_eq!(model, Path::new("/tmp/model/model_int8.onnx"));
        assert_eq!(data, Path::new("/tmp/model/model_int8.onnx_data"));
    }
}
