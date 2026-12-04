//! ONNX Runtime sessions for the pinned Guard models.
//!
//! The default session is the CPU-only int8 model: exactly three int64 inputs
//! (`input_ids`, `attention_mask`, `token_type_ids`) and one f32 output
//! (`logits`). A single unpadded window is run with an all-ones mask, type ids
//! zero and sequential positions.
//!
//! With `fp16_coreml` the pinned static-512 FP16 model runs through the CoreML
//! execution provider (`MLProgram`, `CPUAndNeuralEngine`, static input shapes).
//! CPU execution-provider fallback is disabled, so a graph that CoreML cannot
//! take fails the session instead of silently running on CPU. Short windows are
//! padded to 512 with the tokenizer's pad id (1), a real attention mask and zero
//! type ids; only the unpadded, finite rows are returned. Nothing about
//! detection semantics is implemented here.

use anyhow::{bail, Context, Result};
use ort::ep::coreml;
use ort::session::builder::{AutoDevicePolicy, GraphOptimizationLevel};
use ort::session::Session;
use ort::value::{Tensor, TensorElementType, Value, ValueType};
use std::ffi::OsStr;
use std::path::{Path, PathBuf};

pub const DYLIB_NAME: &str = "libonnxruntime.dylib";
pub const MODEL_NAME: &str = "model_int8.onnx";
pub const DATA_NAME: &str = "model_int8.onnx_data";
pub const FP16_MODEL_NAME: &str = "model_fp16_static512.onnx";
pub const MAX_THREADS: usize = 64;

pub const LABEL_COUNT: usize = 21;
pub const MAX_WINDOW: usize = 510 + 2;

/// The FP16 model's fixed sequence length, and the tokenizer's pad id.
/// The pinned `tokenizer.json` added_tokens puts `<pad>` at id 1; the model
/// `config.json`'s `pad_token_id` is not the tokenizer's padding id.
pub const STATIC_SEQ: usize = 512;
pub const PAD_ID: i64 = 1;

pub struct Engine {
    session: Session,
    /// `None` for the unpadded int8 window; `Some(STATIC_SEQ)` for the static
    /// FP16 CoreML graph.
    pad_to: Option<usize>,
}

impl Engine {
    /// Loads the environment from the explicit dylib path, then creates the
    /// one session. Intra-op threads are configurable; inter-op is fixed at
    /// one, execution is sequential, and spinning is disabled where this ONNX
    /// Runtime supports it.
    pub fn load(dylib: &Path, model_dir: &Path, threads: usize, fp16_coreml: bool) -> Result<Self> {
        Self::load_impl(dylib, model_dir, threads, fp16_coreml, false)
    }

    /// As [`Engine::load`], with CoreML diagnostic logging available to the
    /// local verification test. Production callers pass `diagnostics = false`.
    fn load_impl(
        dylib: &Path,
        model_dir: &Path,
        threads: usize,
        fp16_coreml: bool,
        diagnostics: bool,
    ) -> Result<Self> {
        if !dylib.is_absolute() || !model_dir.is_absolute() {
            bail!("absolute runtime and model paths are required");
        }
        if dylib.file_name() != Some(OsStr::new(DYLIB_NAME)) {
            bail!("runtime basename must be {DYLIB_NAME}");
        }
        if threads == 0 || threads > MAX_THREADS {
            bail!("thread count out of range");
        }
        let (model_path, data_path) = if fp16_coreml {
            (fp16_model_path(model_dir), None)
        } else {
            let (model, data) = model_paths(model_dir);
            (model, Some(data))
        };
        if !model_path.is_file() || data_path.is_some_and(|data| !data.is_file()) {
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
        // PreferCPU keeps ONNX Runtime from registering an implicit EP; only
        // the explicitly requested CoreML EP is added below.
        builder = builder_step!(builder.with_auto_device(AutoDevicePolicy::PreferCPU));
        builder = builder_step!(builder.with_optimization_level(GraphOptimizationLevel::All));
        builder = builder_step!(builder.with_intra_threads(threads));
        builder = builder_step!(builder.with_inter_threads(1));
        builder = builder_step!(builder.with_parallel_execution(false));
        builder = builder_step!(builder.with_intra_op_spinning(false));
        builder = builder_step!(builder.with_inter_op_spinning(false));
        if fp16_coreml {
            // CoreML options must go through the provider-device API so the EP
            // receives them as provider options rather than session config.
            let coreml_devices: Vec<_> = environment
                .devices()
                .filter(|device| device.ep().is_ok_and(|ep| ep == "CoreMLExecutionProvider"))
                .collect();
            if coreml_devices.is_empty() {
                bail!("CoreML execution provider is unavailable");
            }
            if diagnostics {
                for device in &coreml_devices {
                    eprintln!(
                        "guard-ort coreml device: ep={:?} type={:?}",
                        device.ep(),
                        device.hardware_device().ty()
                    );
                }
            }
            let mut options = vec![
                (
                    "CoreMLExecutionProvider.ModelFormat".to_string(),
                    coreml::ModelFormat::MLProgram.to_string(),
                ),
                (
                    "CoreMLExecutionProvider.MLComputeUnits".to_string(),
                    coreml::ComputeUnits::CPUAndNeuralEngine.to_string(),
                ),
                (
                    "CoreMLExecutionProvider.RequireStaticInputShapes".to_string(),
                    "1".to_string(),
                ),
            ];
            if diagnostics {
                options.push((
                    "CoreMLExecutionProvider.ProfileComputePlan".to_string(),
                    "1".to_string(),
                ));
                // Diagnostics only: keep the compiled package so the local
                // verifier can inspect placement after the session drops.
                options.push((
                    "CoreMLExecutionProvider.ModelCacheDirectory".to_string(),
                    diagnostic_cache_dir().to_string_lossy().into_owned(),
                ));
            }
            builder = builder_step!(builder.with_devices(coreml_devices, Some(&options)));
            // No node may silently fall back to the CPU EP.
            builder = builder_step!(builder.with_disable_cpu_fallback());
        }
        let log_level = if diagnostics {
            ort::logging::LogLevel::Verbose
        } else {
            ort::logging::LogLevel::Warning
        };
        builder = builder_step!(builder.with_log_level(log_level));
        if diagnostics {
            builder = builder_step!(builder.with_log_verbosity(4));
        }
        let session = builder
            .commit_from_file(&model_path)
            .with_context(|| "load Guard model")?;
        validate_io(&session, fp16_coreml)?;
        Ok(Self {
            session,
            pad_to: fp16_coreml.then_some(STATIC_SEQ),
        })
    }

    /// Runs one [1, seq] window and returns the row-major f32 logits
    /// [1, seq, 21]. The caller has already bounded the ids. The FP16 CoreML
    /// graph is padded to its static length internally and the padding rows are
    /// discarded before returning.
    pub fn infer(&mut self, ids: &[u32]) -> Result<Vec<f32>> {
        let prepared = prepare_inputs(ids, self.pad_to)?;
        let inputs: Vec<(String, ort::session::SessionInputValue)> = vec![
            (
                "input_ids".to_string(),
                int_tensor(prepared.padded_seq, prepared.input_ids)?.into(),
            ),
            (
                "attention_mask".to_string(),
                int_tensor(prepared.padded_seq, prepared.attention_mask)?.into(),
            ),
            (
                "token_type_ids".to_string(),
                int_tensor(prepared.padded_seq, prepared.token_type_ids)?.into(),
            ),
        ];
        let outputs = self.session.run(inputs)?;
        let output = outputs
            .get("logits")
            .context("session returned no logits output")?;
        let (shape, data) = output.try_extract_tensor::<f32>()?;
        let dims: Option<Vec<usize>> = shape.iter().map(|&dim| usize::try_from(dim).ok()).collect();
        let Some(dims) = dims else {
            bail!("logits shape has a negative dimension");
        };
        let expected = [1usize, prepared.padded_seq, LABEL_COUNT];
        if dims != expected {
            bail!(
                "logits shape is not [1, {}, {LABEL_COUNT}]",
                prepared.padded_seq
            );
        }
        trim_logits(data, prepared.padded_seq, prepared.seq)
    }
}

/// One prepared window: the padded int64 tensors and the real (unpadded) length.
struct PreparedInputs {
    seq: usize,
    padded_seq: usize,
    input_ids: Vec<i64>,
    attention_mask: Vec<i64>,
    token_type_ids: Vec<i64>,
}

/// Builds the three int64 tensors. `pad_to` is `None` for the int8 model and
/// `Some(STATIC_SEQ)` for the FP16 CoreML model; padding uses the tokenizer's
/// pad id with a real attention mask followed by zeros and zero type ids.
fn prepare_inputs(ids: &[u32], pad_to: Option<usize>) -> Result<PreparedInputs> {
    if ids.is_empty() || ids.len() > MAX_WINDOW {
        bail!("window size out of range");
    }
    let seq = ids.len();
    let padded_seq = pad_to.unwrap_or(seq);
    if padded_seq < seq || padded_seq > MAX_WINDOW {
        bail!("window does not fit the padded shape");
    }
    let mut input_ids: Vec<i64> = ids.iter().map(|&id| i64::from(id)).collect();
    input_ids.resize(padded_seq, PAD_ID);
    let mut attention_mask = vec![0i64; padded_seq];
    attention_mask[..seq].fill(1i64);
    let token_type_ids = vec![0i64; padded_seq];
    Ok(PreparedInputs {
        seq,
        padded_seq,
        input_ids,
        attention_mask,
        token_type_ids,
    })
}

/// Keeps only the real rows of a [1, padded_seq, LABEL_COUNT] output and
/// requires them to be finite. Padding rows are not part of the wire reply.
fn trim_logits(data: &[f32], padded_seq: usize, seq: usize) -> Result<Vec<f32>> {
    if seq == 0 || seq > padded_seq || padded_seq > MAX_WINDOW {
        bail!("logits shape is out of range");
    }
    if data.len() != padded_seq * LABEL_COUNT {
        bail!("logits length does not match its shape");
    }
    let rows = &data[..seq * LABEL_COUNT];
    if !rows.iter().all(|value| value.is_finite()) {
        bail!("logits contain a non-finite value");
    }
    Ok(rows.to_vec())
}

fn int_tensor(seq: usize, values: Vec<i64>) -> Result<Value> {
    Ok(Tensor::from_array(([1usize, seq], values))?.into_dyn())
}

/// Exact tensor type and shape check used for the static FP16 graph.
fn is_exact_tensor(dtype: &ValueType, ty: TensorElementType, shape: &[i64]) -> bool {
    matches!(
        dtype,
        ValueType::Tensor {
            ty: actual_ty,
            shape: actual_shape,
            ..
        } if *actual_ty == ty && &actual_shape[..] == shape
    )
}

fn validate_io(session: &Session, fp16_coreml: bool) -> Result<()> {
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
        let valid = if fp16_coreml {
            is_exact_tensor(
                input.dtype(),
                TensorElementType::Int64,
                &[1, STATIC_SEQ as i64],
            )
        } else {
            matches!(
                input.dtype(),
                ValueType::Tensor {
                    ty: TensorElementType::Int64,
                    ..
                }
            )
        };
        if !valid {
            bail!("model input is not the expected int64 tensor");
        }
    }
    if fp16_coreml && session.outputs().len() != 1 {
        bail!("model does not have exactly one output");
    }
    let output = session
        .outputs()
        .iter()
        .find(|outlet| outlet.name() == "logits")
        .context("model has no logits output")?;
    let valid = if fp16_coreml {
        is_exact_tensor(
            output.dtype(),
            TensorElementType::Float32,
            &[1, STATIC_SEQ as i64, LABEL_COUNT as i64],
        )
    } else {
        matches!(
            output.dtype(),
            ValueType::Tensor {
                ty: TensorElementType::Float32,
                ..
            }
        )
    };
    if !valid {
        bail!("model logits output is not the expected f32 tensor");
    }
    Ok(())
}

/// The pinned int8 model's relative location inside the caller-supplied model
/// directory. Kept public so packaging and tests can name the same files.
pub fn model_paths(model_dir: &Path) -> (PathBuf, PathBuf) {
    (model_dir.join(MODEL_NAME), model_dir.join(DATA_NAME))
}

/// The pinned static-512 FP16 model's relative location inside the model
/// directory the caller passes with `--fp16-coreml`.
pub fn fp16_model_path(model_dir: &Path) -> PathBuf {
    model_dir.join(FP16_MODEL_NAME)
}

/// Scratch location for the diagnostic-only CoreML model cache.
fn diagnostic_cache_dir() -> PathBuf {
    std::env::temp_dir().join(format!("guard-ort-coreml-cache-{}", std::process::id()))
}

#[cfg(test)]
mod tests {
    use super::*;
    use ort::value::{Shape, SymbolicDimensions};

    #[test]
    fn fp16_model_path_is_fixed() {
        assert_eq!(
            fp16_model_path(Path::new("/tmp/model")),
            Path::new("/tmp/model/model_fp16_static512.onnx")
        );
    }

    #[test]
    fn fp16_padding_uses_pad_id_one_real_mask_and_zero_types() {
        assert_eq!(PAD_ID, 1);
        let prepared = prepare_inputs(&[0, 5, 6, 2], Some(STATIC_SEQ)).unwrap();
        assert_eq!(prepared.seq, 4);
        assert_eq!(prepared.padded_seq, STATIC_SEQ);
        assert_eq!(&prepared.input_ids[..4], &[0, 5, 6, 2]);
        assert!(prepared.input_ids[4..].iter().all(|&id| id == PAD_ID));
        assert_eq!(&prepared.attention_mask[..4], &[1, 1, 1, 1]);
        assert!(prepared.attention_mask[4..].iter().all(|&mask| mask == 0));
        assert!(prepared.token_type_ids.iter().all(|&types| types == 0));
        assert_eq!(prepared.input_ids.len(), STATIC_SEQ);
        assert_eq!(prepared.attention_mask.len(), STATIC_SEQ);
        assert_eq!(prepared.token_type_ids.len(), STATIC_SEQ);
    }

    #[test]
    fn int8_inputs_stay_unpadded() {
        let prepared = prepare_inputs(&[0, 5, 6, 2], None).unwrap();
        assert_eq!(prepared.padded_seq, 4);
        assert_eq!(prepared.input_ids, vec![0, 5, 6, 2]);
        assert_eq!(prepared.attention_mask, vec![1, 1, 1, 1]);
        assert_eq!(prepared.token_type_ids, vec![0, 0, 0, 0]);
    }

    #[test]
    fn input_preparation_rejects_empty_and_overlong_windows() {
        assert!(prepare_inputs(&[], None).is_err());
        assert!(prepare_inputs(&[], Some(STATIC_SEQ)).is_err());
        assert!(prepare_inputs(&vec![0; MAX_WINDOW + 1], None).is_err());
        assert!(prepare_inputs(&vec![0; MAX_WINDOW], None).is_ok());
        assert!(prepare_inputs(&vec![0; STATIC_SEQ], Some(STATIC_SEQ - 1)).is_err());
    }

    #[test]
    fn fp16_returns_only_unpadded_finite_logits() {
        let mut padded = vec![0.25f32; STATIC_SEQ * LABEL_COUNT];
        padded[STATIC_SEQ * LABEL_COUNT - 1] = f32::NAN;
        let trimmed = trim_logits(&padded, STATIC_SEQ, 4).unwrap();
        assert_eq!(trimmed.len(), 4 * LABEL_COUNT);
        assert!(trimmed.iter().all(|&value| value == 0.25));
        padded[0] = f32::NAN;
        assert!(trim_logits(&padded, STATIC_SEQ, 4).is_err());
        assert!(trim_logits(&[0.0; 3], STATIC_SEQ, 4).is_err());
        assert!(trim_logits(&[], STATIC_SEQ, 0).is_err());
        assert!(trim_logits(&[], 0, 1).is_err());
    }

    #[test]
    fn exact_tensor_types_carry_static_shapes() {
        const SEQ: i64 = STATIC_SEQ as i64;
        let tensor = |ty, shape: [i64; 2]| ValueType::Tensor {
            ty,
            shape: Shape::new(shape),
            dimension_symbols: SymbolicDimensions::empty(2),
        };
        assert!(is_exact_tensor(
            &tensor(TensorElementType::Int64, [1, SEQ]),
            TensorElementType::Int64,
            &[1, SEQ]
        ));
        assert!(!is_exact_tensor(
            &tensor(TensorElementType::Int64, [-1, -1]),
            TensorElementType::Int64,
            &[1, SEQ]
        ));
        assert!(!is_exact_tensor(
            &tensor(TensorElementType::Float32, [1, SEQ]),
            TensorElementType::Int64,
            &[1, SEQ]
        ));
    }

    #[test]
    #[ignore = "requires GUARD_ORT_TEST_DYLIB and GUARD_ORT_TEST_FP16_DIR"]
    fn fp16_coreml_warm_inference_is_finite() {
        let dylib = match std::env::var_os("GUARD_ORT_TEST_DYLIB") {
            Some(value) => PathBuf::from(value),
            None => return,
        };
        let model_dir = match std::env::var_os("GUARD_ORT_TEST_FP16_DIR") {
            Some(value) => PathBuf::from(value),
            None => return,
        };
        let mut engine = Engine::load_impl(&dylib, &model_dir, 2, true, true).unwrap();
        let ids: Vec<u32> = std::iter::once(0)
            .chain(std::iter::repeat_n(100, 30))
            .chain(std::iter::once(2))
            .collect();
        let cold = engine.infer(&ids).unwrap();
        let started = std::time::Instant::now();
        let warm = engine.infer(&ids).unwrap();
        let warm_ms = started.elapsed().as_secs_f64() * 1000.0;
        assert_eq!(cold.len(), ids.len() * LABEL_COUNT);
        assert_eq!(warm.len(), ids.len() * LABEL_COUNT);
        assert!(warm.iter().all(|value| value.is_finite()));
        eprintln!(
            "guard-ort fp16 coreml: seq={} values={} warm_ms={warm_ms:.3} cache={}",
            ids.len(),
            warm.len(),
            diagnostic_cache_dir().display()
        );
        drop(engine);
        let _ = std::fs::remove_dir_all(diagnostic_cache_dir());
    }

    #[test]
    fn rejects_wrong_runtime_basename() {
        assert!(Engine::load(
            Path::new("/tmp/onnxruntime.dylib"),
            Path::new("/tmp/model"),
            1,
            false
        )
        .is_err());
        assert!(Engine::load(
            Path::new("libonnxruntime.dylib"),
            Path::new("/tmp/model"),
            1,
            false
        )
        .is_err());
    }

    #[test]
    fn rejects_thread_bounds_and_relative_paths() {
        assert!(Engine::load(
            Path::new("/tmp/libonnxruntime.dylib"),
            Path::new("/tmp/model"),
            0,
            false
        )
        .is_err());
        assert!(Engine::load(
            Path::new("/tmp/libonnxruntime.dylib"),
            Path::new("/tmp/model"),
            MAX_THREADS + 1,
            false
        )
        .is_err());
        assert!(Engine::load(
            Path::new("/tmp/libonnxruntime.dylib"),
            Path::new("model"),
            1,
            false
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
        let result = Engine::load(&root.join(DYLIB_NAME), &model_dir, 1, false);
        let _ = std::fs::remove_dir_all(&root);
        assert!(result.is_err());
    }

    #[test]
    fn missing_fp16_model_is_an_error_not_a_panic() {
        let unique = format!(
            "guard-ort-fp16-test-{}-{}",
            std::process::id(),
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .map(|value| value.as_nanos())
                .unwrap_or(0)
        );
        let root = std::env::temp_dir().join(unique);
        let model_dir = root.join("model");
        std::fs::create_dir_all(&model_dir).unwrap();
        let result = Engine::load(&root.join(DYLIB_NAME), &model_dir, 1, true);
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
