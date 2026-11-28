//! Local Wolf Defender Jev Guardian inference and ONNX Runtime preparation.

#[cfg(test)]
mj_core::enable_test_fixtures_on_startup!();

#[cfg(test)]
pub(crate) use mj_targets::signing_key;

pub mod guardian_classifier;
pub(crate) mod onnx_runtime;
