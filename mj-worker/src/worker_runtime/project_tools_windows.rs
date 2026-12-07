use crate::relay::RelayCell;
use anyhow::Result;
use std::{
    collections::BTreeMap,
    path::{Path, PathBuf},
    sync::Arc,
};

pub(super) struct Install;
pub(super) struct BackgroundInstall;
pub(super) fn take_roots(
    environment: &mut BTreeMap<String, String>,
) -> Result<Option<Vec<PathBuf>>> {
    environment.remove(mj_core::worker_launch::SESSION_PROJECT_TOOLS_ROOTS);
    Ok(None)
}
pub(super) fn apply_environment(
    _: &mut BTreeMap<String, String>,
    _: &[PathBuf],
    _: Option<&Path>,
) -> Result<()> {
    Ok(())
}
impl BackgroundInstall {
    pub(super) fn spawn(_: Install, _: PathBuf, _: Arc<RelayCell>) -> Self {
        Self
    }
    pub(super) async fn stop(&mut self) {}
}
