use super::{DurableRelay, HarnessTurnPolicy};
use mj_core::mailbox::MailboxDeliveryMode;
use std::sync::Arc;

#[derive(Clone, Debug, PartialEq, Eq)]
pub(crate) struct DrainGateSnapshot {
    pub(super) harness_turns: HarnessTurnPolicy,
    native_session_id: Option<String>,
    mailbox_delivery_mode: Option<MailboxDeliveryMode>,
    checkpoint_cut_or_closing: bool,
    pub(crate) quiesced: bool,
    pub(crate) has_active_lease: bool,
    acp_steers_wake_pending: bool,
    reserve_codex_parent: bool,
    has_pending_any: bool,
    has_pending_non_parent: bool,
    has_post_tool_batch_steer: bool,
}

impl DurableRelay {
    fn drain_gate_flags(&self) -> (bool, bool, bool, bool, bool, bool, bool) {
        debug_assert!(!self.close_pending() || self.sealed_by_close());
        let mut has_pending_any = false;
        let mut has_pending_non_parent = false;
        let mut has_waking_unleased = false;
        for event in self.unleased_pending_mailbox_events() {
            has_pending_any = true;
            if !event.is_parent_message() {
                has_pending_non_parent = true;
            }
            if event.wake {
                has_waking_unleased = true;
            }
            if has_pending_non_parent && has_waking_unleased {
                break;
            }
        }
        (
            self.has_live_checkpoint_cut() || self.sealed_by_close(),
            self.active_hook_lease.is_some() || self.snapshot.mailbox_hook_lease.is_some(),
            has_waking_unleased && self.acp_can_steer_mailbox_wake(),
            self.codex_parent_steering(),
            has_pending_any,
            has_pending_non_parent,
            self.pending_hook_steering("PostToolBatch").is_some(),
        )
    }

    pub(super) fn drain_gate_snapshot(&self) -> DrainGateSnapshot {
        let (
            checkpoint_cut_or_closing,
            has_active_lease,
            acp_steers_wake_pending,
            reserve_codex_parent,
            has_pending_any,
            has_pending_non_parent,
            has_post_tool_batch_steer,
        ) = self.drain_gate_flags();
        DrainGateSnapshot {
            harness_turns: self.harness_turns,
            native_session_id: self.snapshot.native_session_id.clone(),
            mailbox_delivery_mode: self.mailbox_delivery_mode,
            checkpoint_cut_or_closing,
            quiesced: self.is_quiesced(),
            has_active_lease,
            acp_steers_wake_pending,
            reserve_codex_parent,
            has_pending_any,
            has_pending_non_parent,
            has_post_tool_batch_steer,
        }
    }

    /// Compare in place without allocating when no drain-gate input changed.
    pub(super) fn refresh_drain_gate(&self, current: &mut Arc<DrainGateSnapshot>) -> bool {
        let (
            checkpoint_cut_or_closing,
            has_active_lease,
            acp_steers_wake_pending,
            reserve_codex_parent,
            has_pending_any,
            has_pending_non_parent,
            has_post_tool_batch_steer,
        ) = self.drain_gate_flags();
        if current.harness_turns == self.harness_turns
            && current.native_session_id.as_deref() == self.snapshot.native_session_id.as_deref()
            && current.mailbox_delivery_mode == self.mailbox_delivery_mode
            && current.checkpoint_cut_or_closing == checkpoint_cut_or_closing
            && current.quiesced == self.is_quiesced()
            && current.has_active_lease == has_active_lease
            && current.acp_steers_wake_pending == acp_steers_wake_pending
            && current.reserve_codex_parent == reserve_codex_parent
            && current.has_pending_any == has_pending_any
            && current.has_pending_non_parent == has_pending_non_parent
            && current.has_post_tool_batch_steer == has_post_tool_batch_steer
        {
            return false;
        }
        *current = Arc::new(DrainGateSnapshot {
            harness_turns: self.harness_turns,
            native_session_id: self.snapshot.native_session_id.clone(),
            mailbox_delivery_mode: self.mailbox_delivery_mode,
            checkpoint_cut_or_closing,
            quiesced: self.is_quiesced(),
            has_active_lease,
            acp_steers_wake_pending,
            reserve_codex_parent,
            has_pending_any,
            has_pending_non_parent,
            has_post_tool_batch_steer,
        });
        true
    }
}

pub(crate) fn drain_needs_lock(
    gate: &DrainGateSnapshot,
    hook_event: &str,
    conversation_id: Option<&str>,
) -> bool {
    if !matches!(hook_event, "PostToolUse" | "PostToolBatch")
        || gate.harness_turns == HarnessTurnPolicy::Antigravity
    {
        return true;
    }
    if gate.checkpoint_cut_or_closing {
        return false;
    }
    if let (Some(incoming), Some(expected)) = (
        conversation_id.filter(|id| !id.is_empty()),
        gate.native_session_id.as_deref(),
    ) && incoming != expected
    {
        return false;
    }
    if gate.acp_steers_wake_pending
        || (hook_event == "PostToolUse"
            && gate.mailbox_delivery_mode != Some(MailboxDeliveryMode::ToolBoundary))
    {
        return false;
    }
    if gate.has_active_lease {
        return true;
    }
    if hook_event == "PostToolUse" {
        if gate.reserve_codex_parent {
            gate.has_pending_non_parent
        } else {
            gate.has_pending_any
        }
    } else {
        gate.has_pending_any || gate.has_post_tool_batch_steer
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    fn empty() -> DrainGateSnapshot {
        DrainGateSnapshot {
            harness_turns: HarnessTurnPolicy::CodexAdapter,
            native_session_id: Some("native".into()),
            mailbox_delivery_mode: Some(MailboxDeliveryMode::ToolBoundary),
            checkpoint_cut_or_closing: false,
            quiesced: false,
            has_active_lease: false,
            acp_steers_wake_pending: false,
            reserve_codex_parent: false,
            has_pending_any: false,
            has_pending_non_parent: false,
            has_post_tool_batch_steer: false,
        }
    }
    #[test]
    fn drain_gate_decides_hook_eligibility() {
        let mut gate = empty();
        assert!(!drain_needs_lock(&gate, "PostToolUse", None));
        assert!(drain_needs_lock(&gate, "invalid", None));
        gate.harness_turns = HarnessTurnPolicy::Antigravity;
        assert!(drain_needs_lock(&gate, "PostToolBatch", Some("other")));
        gate.harness_turns = HarnessTurnPolicy::CodexAdapter;
        gate.has_active_lease = true;
        assert!(drain_needs_lock(&gate, "PostToolUse", None));
        assert!(!drain_needs_lock(&gate, "PostToolUse", Some("other")));
        gate.acp_steers_wake_pending = true;
        assert!(!drain_needs_lock(&gate, "PostToolBatch", None));
        gate.acp_steers_wake_pending = false;
        gate.mailbox_delivery_mode = None;
        assert!(!drain_needs_lock(&gate, "PostToolUse", None));
        gate.mailbox_delivery_mode = Some(MailboxDeliveryMode::ToolBoundary);
        gate.has_active_lease = false;
        gate.has_pending_any = true;
        gate.reserve_codex_parent = true;
        assert!(!drain_needs_lock(&gate, "PostToolUse", None));
        assert!(drain_needs_lock(&gate, "PostToolBatch", None));
        gate.has_pending_non_parent = true;
        assert!(drain_needs_lock(&gate, "PostToolUse", None));
        gate.has_pending_any = false;
        gate.has_pending_non_parent = false;
        gate.has_post_tool_batch_steer = true;
        assert!(!drain_needs_lock(&gate, "PostToolUse", None));
        assert!(drain_needs_lock(&gate, "PostToolBatch", None));
    }
    #[test]
    fn drain_gate_guard_publishes_only_changes() {
        use agent_client_protocol::v1::schema::{ContentBlock, ContentChunk, SessionUpdate};
        use std::sync::Arc;
        let temp = tempfile::tempdir().unwrap();
        let relay = super::super::RelayCell::new(
            DurableRelay::open(temp.path(), "018f9dd2-a3b4-7c8d-9000-123456789abc", "test")
                .unwrap(),
        );
        let before = relay.drain_gate();
        relay.read_blocking(|_| ());
        assert!(Arc::ptr_eq(&before, &relay.drain_gate()));
        {
            relay.write_blocking(|guard| {
                guard
                    .record_observation(mj_core::relay::RelayObservation::SessionUpdate {
                        update: Box::new(SessionUpdate::AgentMessageChunk(ContentChunk::new(
                            ContentBlock::from("buffered"),
                        ))),
                    })
                    .unwrap()
            });
        }
        assert!(Arc::ptr_eq(&before, &relay.drain_gate()));
        relay.write_blocking(|relay| relay.set_harness_turn_policy(HarnessTurnPolicy::Antigravity));
        assert!(!Arc::ptr_eq(&before, &relay.drain_gate()));
        assert!(drain_needs_lock(&relay.drain_gate(), "PostToolBatch", None));
        #[cfg(unix)]
        {
            let unquiesced = relay.drain_gate();
            assert!(!unquiesced.quiesced);
            relay.write_blocking(|relay| relay.set_quiesced_operation(Some("suspend".into())));
            assert!(relay.drain_gate().quiesced);
            assert!(!Arc::ptr_eq(&unquiesced, &relay.drain_gate()));
        }
    }
    #[test]
    fn spoiling_a_live_checkpoint_cut_publishes_the_drain_gate() {
        use crate::relay::test_support::ready_checkpoint;
        use mj_core::mailbox::{MailboxEvent, MailboxEventBody};
        use mj_core::relay::RelayCommand;
        let temp = tempfile::tempdir().unwrap();
        let mut inner =
            DurableRelay::open(temp.path(), "018f9dd2-a3b4-7c8d-9000-123456789abc", "test")
                .unwrap();
        inner.set_mailbox_delivery_mode(MailboxDeliveryMode::ToolBoundary);
        inner
            .submit_command(
                "mailbox-deliver-1",
                RelayCommand::DeliverMailboxEvent {
                    event: MailboxEvent {
                        key: "k1".into(),
                        source: "peer".into(),
                        wake: false,
                        created_at_ms: 1,
                        body: MailboxEventBody::PlainText {
                            text: "hello".into(),
                        },
                    },
                },
            )
            .unwrap()
            .unwrap();
        ready_checkpoint(&mut inner, "barrier-1");
        let relay = super::super::RelayCell::new(inner);
        assert!(
            !drain_needs_lock(&relay.drain_gate(), "PostToolUse", None),
            "ready checkpoint cut suppresses tool-boundary drain"
        );
        relay.write_blocking(|relay| relay.spoil_checkpoint_cut().unwrap());
        assert!(
            drain_needs_lock(&relay.drain_gate(), "PostToolUse", None),
            "spoiling the ready cut must refresh the published drain gate immediately"
        );
    }
}
