//! Serialize runtime-event admission with a worker's quiescence decision.
use crate::acp::RuntimeEvent;
use std::sync::{Arc, Mutex};
use tokio::sync::{Notify, mpsc};

#[cfg(unix)]
#[derive(Default)]
pub(crate) struct QuiesceMutationState {
    pub(crate) in_flight: usize,
    pub(crate) quiesced: bool,
}

#[cfg(unix)]
#[derive(Default)]
pub(crate) struct QuiesceMutationGate {
    pub(crate) state: Mutex<QuiesceMutationState>,
    pub(crate) changed: Notify,
}

#[cfg(unix)]
pub(crate) struct QuiesceMutationGuard(Arc<QuiesceMutationGate>);

#[cfg(unix)]
impl QuiesceMutationGate {
    pub(crate) fn try_enter(self: &Arc<Self>) -> Option<Arc<QuiesceMutationGuard>> {
        let mut state = self
            .state
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        if state.quiesced {
            return None;
        }
        state.in_flight += 1;
        Some(Arc::new(QuiesceMutationGuard(self.clone())))
    }
}

#[cfg(unix)]
impl Drop for QuiesceMutationGuard {
    fn drop(&mut self) {
        let mut state = self
            .0
            .state
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        state.in_flight -= 1;
        if state.in_flight == 0 {
            self.0.changed.notify_waiters();
        }
    }
}

#[derive(Default)]
pub(crate) struct RuntimeEventState {
    pub(crate) queued: usize,
    pub(crate) draining: bool,
    pub(crate) quiesced: bool,
}
#[derive(Default)]
pub(crate) struct RuntimeEventGate {
    pub(crate) state: Mutex<RuntimeEventState>,
    pub(crate) changed: Notify,
}
#[cfg(unix)]
pub(crate) struct RuntimeEventDrainGuard(Arc<RuntimeEventGate>);
#[cfg(unix)]
impl RuntimeEventDrainGuard {
    pub(crate) fn new(gate: Arc<RuntimeEventGate>) -> Self {
        Self(gate)
    }

    pub(crate) fn gate(&self) -> &RuntimeEventGate {
        &self.0
    }
}
#[cfg(unix)]
impl Drop for RuntimeEventDrainGuard {
    fn drop(&mut self) {
        let mut state = self
            .0
            .state
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        if state.draining {
            state.draining = false;
            self.0.changed.notify_waiters();
        }
    }
}
#[derive(Clone)]
pub struct RuntimeEventSender {
    tx: mpsc::Sender<RuntimeEvent>,
    gate: Option<Arc<RuntimeEventGate>>,
}
#[cfg(unix)]
pub(crate) struct RuntimeEventReceiver {
    rx: mpsc::Receiver<RuntimeEvent>,
    pub(crate) gate: Option<Arc<RuntimeEventGate>>,
}
pub struct RuntimeEventPermit<'a> {
    permit: Option<mpsc::Permit<'a, RuntimeEvent>>,
    gate: Option<Arc<RuntimeEventGate>>,
}
#[cfg(unix)]
pub(crate) fn channel(capacity: usize) -> (RuntimeEventSender, RuntimeEventReceiver) {
    let (tx, rx) = mpsc::channel(capacity);
    let gate = Arc::new(RuntimeEventGate::default());
    (
        RuntimeEventSender {
            tx,
            gate: Some(gate.clone()),
        },
        RuntimeEventReceiver {
            rx,
            gate: Some(gate),
        },
    )
}
impl From<mpsc::Sender<RuntimeEvent>> for RuntimeEventSender {
    fn from(tx: mpsc::Sender<RuntimeEvent>) -> Self {
        Self { tx, gate: None }
    }
}
#[cfg(unix)]
impl From<mpsc::Receiver<RuntimeEvent>> for RuntimeEventReceiver {
    fn from(rx: mpsc::Receiver<RuntimeEvent>) -> Self {
        Self { rx, gate: None }
    }
}
impl RuntimeEventSender {
    pub async fn reserve(&self) -> Result<RuntimeEventPermit<'_>, mpsc::error::SendError<()>> {
        let Some(gate) = &self.gate else {
            let permit = self.tx.reserve().await?;
            return Ok(RuntimeEventPermit {
                permit: Some(permit),
                gate: None,
            });
        };
        loop {
            let changed = gate.changed.notified();
            tokio::pin!(changed);
            changed.as_mut().enable();
            let paused = {
                let state = gate
                    .state
                    .lock()
                    .unwrap_or_else(std::sync::PoisonError::into_inner);
                if state.quiesced {
                    return Err(mpsc::error::SendError(()));
                }
                state.draining
            };
            if paused {
                tokio::select! {
                    () = changed => continue,
                    () = self.tx.closed() => return Err(mpsc::error::SendError(())),
                }
            }
            let permit = self.tx.reserve().await?;
            let paused = {
                let mut state = gate
                    .state
                    .lock()
                    .unwrap_or_else(std::sync::PoisonError::into_inner);
                if state.quiesced {
                    return Err(mpsc::error::SendError(()));
                }
                if state.draining {
                    true
                } else {
                    state.queued += 1;
                    false
                }
            };
            if paused {
                drop(permit);
                continue;
            }
            return Ok(RuntimeEventPermit {
                permit: Some(permit),
                gate: Some(gate.clone()),
            });
        }
    }
    // Match Tokio's channel API, including returning the unsent event.
    #[allow(clippy::result_large_err)]
    pub async fn send(
        &self,
        event: RuntimeEvent,
    ) -> Result<(), mpsc::error::SendError<RuntimeEvent>> {
        let permit = match self.reserve().await {
            Ok(permit) => permit,
            Err(_) => return Err(mpsc::error::SendError(event)),
        };
        permit.send(event);
        Ok(())
    }
    // Match Tokio's channel API, including returning the unsent event.
    #[allow(clippy::result_large_err)]
    pub fn try_send(
        &self,
        event: RuntimeEvent,
    ) -> Result<(), mpsc::error::TrySendError<RuntimeEvent>> {
        let permit = match self.tx.try_reserve() {
            Ok(permit) => permit,
            Err(mpsc::error::TrySendError::Full(())) => {
                return Err(mpsc::error::TrySendError::Full(event));
            }
            Err(mpsc::error::TrySendError::Closed(())) => {
                return Err(mpsc::error::TrySendError::Closed(event));
            }
        };
        if let Some(gate) = &self.gate {
            let mut state = gate
                .state
                .lock()
                .unwrap_or_else(std::sync::PoisonError::into_inner);
            if state.quiesced {
                return Err(mpsc::error::TrySendError::Closed(event));
            }
            if state.draining {
                return Err(mpsc::error::TrySendError::Full(event));
            }
            state.queued += 1;
            permit.send(event);
        } else {
            permit.send(event);
        }
        Ok(())
    }
}
impl RuntimeEventPermit<'_> {
    pub fn send(mut self, event: RuntimeEvent) {
        self.permit
            .take()
            .expect("reserved event permit")
            .send(event);
        self.gate = None;
    }
}
impl Drop for RuntimeEventPermit<'_> {
    fn drop(&mut self) {
        if let Some(gate) = &self.gate {
            let mut state = gate
                .state
                .lock()
                .unwrap_or_else(std::sync::PoisonError::into_inner);
            state.queued -= 1;
            gate.changed.notify_waiters();
        }
    }
}
#[cfg(unix)]
impl RuntimeEventReceiver {
    pub(crate) async fn recv(&mut self) -> Option<RuntimeEvent> {
        self.rx.recv().await
    }
    pub(crate) fn try_recv(&mut self) -> Result<RuntimeEvent, mpsc::error::TryRecvError> {
        self.rx.try_recv()
    }
    pub(crate) fn len(&self) -> usize {
        self.rx.len()
    }
    pub(crate) fn applied(&self) {
        if let Some(gate) = &self.gate {
            let mut state = gate
                .state
                .lock()
                .unwrap_or_else(std::sync::PoisonError::into_inner);
            state.queued -= 1;
            gate.changed.notify_waiters();
        }
    }
}

#[cfg(unix)]
impl std::ops::Deref for RuntimeEventReceiver {
    type Target = mpsc::Receiver<RuntimeEvent>;
    fn deref(&self) -> &Self::Target {
        &self.rx
    }
}

#[cfg(all(test, unix))]
mod tests {
    use super::*;

    #[tokio::test]
    async fn quiescence_waiting_on_an_unsent_permit_is_woken_when_it_is_dropped() {
        let (sender, receiver) = channel(1);
        let permit = sender.reserve().await.unwrap();
        let gate = receiver.gate.as_ref().unwrap();
        let changed = gate.changed.notified();
        tokio::pin!(changed);
        changed.as_mut().enable();
        assert_eq!(gate.state.lock().unwrap().queued, 1);
        drop(permit);
        tokio::time::timeout(std::time::Duration::from_secs(1), changed)
            .await
            .unwrap();
        assert_eq!(gate.state.lock().unwrap().queued, 0);
    }
}

#[cfg(unix)]
#[derive(Default)]
pub(crate) struct QuiesceShutdown {
    state: Mutex<QuiesceShutdownState>,
    changed: Notify,
}

#[cfg(unix)]
#[derive(Default)]
struct QuiesceShutdownState {
    closed: bool,
    pending_replies: usize,
    accepted: Option<mj_core::worker_suspend::SuspendRequest>,
}

#[cfg(unix)]
pub(crate) struct QuiesceReplyGuard(Arc<QuiesceShutdown>);

#[cfg(unix)]
impl Drop for QuiesceReplyGuard {
    fn drop(&mut self) {
        let mut state = self
            .0
            .state
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        state.pending_replies -= 1;
        if state.pending_replies == 0 {
            self.0.changed.notify_waiters();
        }
    }
}

#[cfg(unix)]
impl QuiesceShutdown {
    pub(crate) fn try_begin_reply(self: &Arc<Self>) -> Option<QuiesceReplyGuard> {
        let mut state = self
            .state
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        if state.closed {
            return None;
        }
        state.pending_replies += 1;
        Some(QuiesceReplyGuard(self.clone()))
    }
    pub(crate) fn close(&self) {
        self.state
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner)
            .closed = true;
        self.changed.notify_waiters();
    }
    pub(crate) async fn close_and_wait(&self) -> Option<mj_core::worker_suspend::SuspendRequest> {
        self.close();
        loop {
            let changed = self.changed.notified();
            tokio::pin!(changed);
            changed.as_mut().enable();
            {
                let state = self
                    .state
                    .lock()
                    .unwrap_or_else(std::sync::PoisonError::into_inner);
                if state.pending_replies == 0 {
                    return state.accepted.clone();
                }
            }
            changed.await;
        }
    }
    pub(crate) fn record_accepted(&self, request: mj_core::worker_suspend::SuspendRequest) {
        self.state
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner)
            .accepted
            .get_or_insert(request);
        self.changed.notify_waiters();
    }
    pub(crate) fn accepted_request(&self) -> Option<mj_core::worker_suspend::SuspendRequest> {
        self.state
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner)
            .accepted
            .clone()
    }
    pub(crate) fn owns_request(&self, request: &mj_core::worker_suspend::SuspendRequest) -> bool {
        self.accepted_request().is_some_and(|accepted| {
            accepted.operation == request.operation && accepted.worker == request.worker
        })
    }
    pub(crate) async fn wait_until_replies_delivered(&self) {
        loop {
            let changed = self.changed.notified();
            tokio::pin!(changed);
            changed.as_mut().enable();
            if self
                .state
                .lock()
                .unwrap_or_else(std::sync::PoisonError::into_inner)
                .pending_replies
                == 0
            {
                return;
            }
            changed.await;
        }
    }
    pub(crate) async fn wait_for_accepted(&self) -> mj_core::worker_suspend::SuspendRequest {
        loop {
            let changed = self.changed.notified();
            tokio::pin!(changed);
            changed.as_mut().enable();
            {
                let state = self
                    .state
                    .lock()
                    .unwrap_or_else(std::sync::PoisonError::into_inner);
                if state.pending_replies == 0
                    && let Some(request) = &state.accepted
                {
                    return request.clone();
                }
            }
            changed.await;
        }
    }
}

#[cfg(all(test, unix))]
mod quiesce_shutdown_tests {
    use super::*;
    use mj_core::worker_suspend::{SuspendRequest, WorkerIdentity};
    use std::time::Duration;

    #[tokio::test]
    async fn quiescence_close_waits_for_admitted_reply_and_seals_admission() {
        let shutdown = Arc::new(QuiesceShutdown::default());
        let guard = shutdown.try_begin_reply().unwrap();
        let owner = shutdown.clone();
        let mut closing = mj_core::runtime::spawn(async move { owner.close_and_wait().await });
        assert!(
            tokio::time::timeout(Duration::from_millis(50), &mut closing)
                .await
                .is_err()
        );
        assert!(shutdown.try_begin_reply().is_none());
        let request = SuspendRequest {
            operation: "op".into(),
            worker: WorkerIdentity { pid: 42, start: 1 },
            checkout: "/checkout".into(),
            child_sessions: vec!["child".into()],
        };
        shutdown.record_accepted(request.clone());
        assert!(!closing.is_finished());
        drop(guard);
        let accepted = closing.await.unwrap().unwrap();
        assert_eq!(accepted.operation, request.operation);
        assert_eq!(accepted.worker, request.worker);
        assert_eq!(accepted.checkout, request.checkout);
        assert_eq!(accepted.child_sessions, request.child_sessions);
        assert!(shutdown.try_begin_reply().is_none());
    }
}
