//! Serialized ownership of the durable relay, independent of Tokio workers.
use super::view::DrainGateSnapshot;
use super::{DurableRelay, RelayCell};
use std::sync::{Arc, mpsc};
use tokio::sync::{mpsc as tokio_mpsc, oneshot, watch};

type Reply = Box<dyn FnOnce() + Send>;
pub(super) enum WriterCommand {
    Write(Box<dyn FnOnce(&mut DurableRelay) -> Reply + Send>),
    WriteDetached(Box<dyn FnOnce(&mut DurableRelay) + Send>),
    Read(Box<dyn FnOnce(&DurableRelay) + Send>),
    PauseIf {
        predicate: Box<dyn FnOnce(&DurableRelay) -> bool + Send>,
        ack: oneshot::Sender<bool>,
        resume: mpsc::Receiver<()>,
    },
}

#[derive(Debug, Clone, Copy)]
pub struct RelayWriterClosed;
impl std::fmt::Display for RelayWriterClosed {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str("relay writer closed")
    }
}
impl std::error::Error for RelayWriterClosed {}

// Keep Tokio's test clock from advancing while an external writer reply is pending.
async fn await_reply<T>(rx: oneshot::Receiver<T>) -> Result<T, RelayWriterClosed> {
    #[cfg(not(test))]
    {
        rx.await.map_err(|_| RelayWriterClosed)
    }
    #[cfg(test)]
    {
        let mut rx = rx;
        loop {
            match rx.try_recv() {
                Ok(value) => return Ok(value),
                Err(oneshot::error::TryRecvError::Closed) => return Err(RelayWriterClosed),
                Err(oneshot::error::TryRecvError::Empty) => {
                    std::thread::yield_now();
                    tokio::task::yield_now().await;
                }
            }
        }
    }
}

pub struct RelayWriterPause {
    _resume: mpsc::Sender<()>,
}

pub(super) fn spawn(
    mut relay: DurableRelay,
    released: watch::Sender<u64>,
    drain_gate: watch::Sender<Arc<DrainGateSnapshot>>,
) -> (
    tokio_mpsc::UnboundedSender<WriterCommand>,
    std::thread::JoinHandle<()>,
) {
    let (tx, mut rx) = tokio_mpsc::unbounded_channel();
    let thread = std::thread::Builder::new()
        .name("mj-relay-writer".into())
        .spawn(move || {
            while let Some(command) = rx.blocking_recv() {
                match command {
                    WriterCommand::Write(op) => {
                        let reply = op(&mut relay);
                        drain_gate.send_if_modified(|current| relay.refresh_drain_gate(current));
                        released.send_modify(|count| *count = count.wrapping_add(1));
                        reply();
                    }
                    WriterCommand::WriteDetached(op) => {
                        op(&mut relay);
                        drain_gate.send_if_modified(|current| relay.refresh_drain_gate(current));
                        released.send_modify(|count| *count = count.wrapping_add(1));
                    }
                    WriterCommand::Read(op) => op(&relay),
                    WriterCommand::PauseIf {
                        predicate,
                        ack,
                        resume,
                    } => {
                        let pause = predicate(&relay);
                        if ack.send(pause).is_ok() && pause {
                            let _ = resume.recv();
                        }
                    }
                }
            }
        })
        .expect("failed to start relay writer");
    (tx, thread)
}

impl RelayCell {
    fn submit(&self, command: WriterCommand) -> Result<(), RelayWriterClosed> {
        self.tx
            .as_ref()
            .ok_or(RelayWriterClosed)?
            .send(command)
            .map_err(|_| RelayWriterClosed)
    }
    pub async fn try_write<R: Send + 'static>(
        &self,
        f: impl FnOnce(&mut DurableRelay) -> R + Send + 'static,
    ) -> Result<R, RelayWriterClosed> {
        let (tx, rx) = oneshot::channel();
        self.submit(WriterCommand::Write(Box::new(move |relay| {
            let result = f(relay);
            Box::new(move || {
                let _ = tx.send(result);
            })
        })))?;
        await_reply(rx).await
    }
    pub async fn write<R: Send + 'static>(
        &self,
        f: impl FnOnce(&mut DurableRelay) -> R + Send + 'static,
    ) -> R {
        self.try_write(f).await.expect("relay writer closed")
    }
    pub async fn try_read<R: Send + 'static>(
        &self,
        f: impl FnOnce(&DurableRelay) -> R + Send + 'static,
    ) -> Result<R, RelayWriterClosed> {
        let (tx, rx) = oneshot::channel();
        self.submit(WriterCommand::Read(Box::new(move |relay| {
            let _ = tx.send(f(relay));
        })))?;
        await_reply(rx).await
    }
    pub async fn read<R: Send + 'static>(
        &self,
        f: impl FnOnce(&DurableRelay) -> R + Send + 'static,
    ) -> R {
        self.try_read(f).await.expect("relay writer closed")
    }
    pub async fn pause_if(
        &self,
        predicate: impl FnOnce(&DurableRelay) -> bool + Send + 'static,
    ) -> Option<RelayWriterPause> {
        let (ack, rx) = oneshot::channel();
        let (resume, wait) = mpsc::channel();
        self.submit(WriterCommand::PauseIf {
            predicate: Box::new(predicate),
            ack,
            resume: wait,
        })
        .expect("relay writer closed");
        await_reply(rx)
            .await
            .expect("relay writer closed")
            .then_some(RelayWriterPause { _resume: resume })
    }
    pub fn write_detached(&self, f: impl FnOnce(&mut DurableRelay) + Send + 'static) {
        if self
            .submit(WriterCommand::WriteDetached(Box::new(f)))
            .is_err()
        {
            tracing::error!("relay writer closed during detached write");
        }
    }
    pub fn try_write_blocking<R: Send + 'static>(
        &self,
        f: impl FnOnce(&mut DurableRelay) -> R + Send + 'static,
    ) -> Result<R, RelayWriterClosed> {
        let (tx, rx) = mpsc::sync_channel(1);
        self.submit(WriterCommand::Write(Box::new(move |relay| {
            let result = f(relay);
            Box::new(move || {
                let _ = tx.send(result);
            })
        })))?;
        rx.recv().map_err(|_| RelayWriterClosed)
    }
    pub fn write_blocking<R: Send + 'static>(
        &self,
        f: impl FnOnce(&mut DurableRelay) -> R + Send + 'static,
    ) -> R {
        self.try_write_blocking(f).expect("relay writer closed")
    }
    pub fn try_read_blocking<R: Send + 'static>(
        &self,
        f: impl FnOnce(&DurableRelay) -> R + Send + 'static,
    ) -> Result<R, RelayWriterClosed> {
        let (tx, rx) = mpsc::sync_channel(1);
        self.submit(WriterCommand::Read(Box::new(move |relay| {
            let _ = tx.send(f(relay));
        })))?;
        rx.recv().map_err(|_| RelayWriterClosed)
    }
    pub fn read_blocking<R: Send + 'static>(
        &self,
        f: impl FnOnce(&DurableRelay) -> R + Send + 'static,
    ) -> R {
        self.try_read_blocking(f).expect("relay writer closed")
    }
}
impl Drop for RelayCell {
    fn drop(&mut self) {
        self.tx.take();
        let handle = self
            .writer_thread
            .get_mut()
            .unwrap_or_else(|e| e.into_inner())
            .take();
        if let Some(handle) = handle
            && std::thread::current().id() != handle.thread().id()
            && handle.join().is_err()
        {
            tracing::error!("relay writer panicked");
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::relay::HarnessTurnPolicy;

    fn relay() -> (tempfile::TempDir, Arc<RelayCell>) {
        let dir = tempfile::tempdir().unwrap();
        let relay = DurableRelay::open(dir.path(), "writer-test", "test").unwrap();
        (dir, Arc::new(RelayCell::new(relay)))
    }

    #[tokio::test]
    async fn write_publishes_before_reply_but_read_does_not_release() {
        let (_dir, relay) = relay();
        let mut releases = relay.releases();
        relay.read(|_| ()).await;
        assert!(!releases.has_changed().unwrap());
        relay
            .write(|relay| relay.set_harness_turn_policy(HarnessTurnPolicy::Antigravity))
            .await;
        assert!(releases.has_changed().unwrap());
        releases.borrow_and_update();
        assert_eq!(
            relay.drain_gate().harness_turns,
            HarnessTurnPolicy::Antigravity
        );
    }

    #[tokio::test(flavor = "current_thread")]
    async fn pause_orders_writes_and_false_predicate_does_not_pause() {
        let (_dir, relay) = relay();
        assert!(relay.pause_if(|_| false).await.is_none());
        relay.write(|_| ()).await;
        let pause = relay.pause_if(|_| true).await.unwrap();
        let (tx, mut rx) = oneshot::channel();
        relay.write_detached(move |_| {
            let _ = tx.send(());
        });
        assert!(matches!(
            rx.try_recv(),
            Err(oneshot::error::TryRecvError::Empty)
        ));
        drop(pause);
        rx.await.unwrap();
    }

    #[tokio::test(flavor = "current_thread")]
    async fn blocked_writer_does_not_block_tokio_worker() {
        let (_dir, relay) = relay();
        let (entered, entered_rx) = oneshot::channel();
        let (release, wait) = mpsc::channel();
        relay.write_detached(move |_| {
            let _ = entered.send(());
            wait.recv().unwrap();
        });
        entered_rx.await.unwrap();
        let task = mj_core::runtime::spawn(async { 42 });
        assert_eq!(task.await.unwrap(), 42);
        release.send(()).unwrap();
        relay.read(|_| ()).await;
    }
}
