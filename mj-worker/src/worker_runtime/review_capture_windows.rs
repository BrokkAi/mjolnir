use crate::relay::{RelayCell, RelayResponseBody};
use anyhow::Result;
use std::{path::PathBuf, sync::Arc};

pub(super) struct ReviewCapture {
    pub session_id: String,
    pub cwd: PathBuf,
    pub additional_directories: Vec<PathBuf>,
    pub primary_relay: Arc<RelayCell>,
    pub operation: tokio::sync::Mutex<()>,
}
impl ReviewCapture {
    pub async fn handle(
        self: &Arc<Self>,
        _: mj_core::relay::ReviewerRequest,
    ) -> Result<RelayResponseBody> {
        let _ = (
            &self.session_id,
            &self.cwd,
            &self.additional_directories,
            &self.primary_relay,
            &self.operation,
        );
        anyhow::bail!("review capture is not yet supported on Windows workers")
    }
}
