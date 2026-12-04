use super::{DurableRelay, HarnessTurnPolicy};
use mj_core::mailbox::MailboxDeliveryMode;

#[derive(Clone, Debug, PartialEq, Eq)]
pub(crate) struct DrainGateSnapshot {
    pub(super) harness_turns: HarnessTurnPolicy,
    native_session_id: Option<String>,
    mailbox_delivery_mode: Option<MailboxDeliveryMode>,
    checkpoint_cut_or_closing: bool,
    has_active_lease: bool,
    acp_steers_wake_pending: bool,
    reserve_codex_parent: bool,
    has_pending_any: bool,
    has_pending_non_parent: bool,
    has_post_tool_use_steer: bool,
    has_post_tool_batch_steer: bool,
}

impl DurableRelay {
    pub(super) fn drain_gate_snapshot(&self) -> DrainGateSnapshot {
        DrainGateSnapshot {
            harness_turns: self.harness_turns,
            native_session_id: self.snapshot.native_session_id.clone(),
            mailbox_delivery_mode: self.mailbox_delivery_mode,
            checkpoint_cut_or_closing: self.has_live_checkpoint_cut()
                || self.close_pending()
                || matches!(
                    self.snapshot.execution,
                    super::RelayExecutionState::Closing | super::RelayExecutionState::Closed
                ),
            has_active_lease: self.active_hook_lease.is_some()
                || self.snapshot.mailbox_hook_lease.is_some(),
            acp_steers_wake_pending: self.acp_can_steer_mailbox_wake()
                && self.unleased_pending_mailbox_events().any(|e| e.wake),
            reserve_codex_parent: self.codex_parent_steering(),
            has_pending_any: self.unleased_pending_mailbox_events().next().is_some(),
            has_pending_non_parent: self.pending_mailbox_partition(Some(false)).next().is_some(),
            has_post_tool_use_steer: self.pending_hook_steering("PostToolUse").is_some(),
            has_post_tool_batch_steer: self.pending_hook_steering("PostToolBatch").is_some(),
        }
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
        (if gate.reserve_codex_parent {
            gate.has_pending_non_parent
        } else {
            gate.has_pending_any
        }) || gate.has_post_tool_use_steer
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
            has_active_lease: false,
            acp_steers_wake_pending: false,
            reserve_codex_parent: false,
            has_pending_any: false,
            has_pending_non_parent: false,
            has_post_tool_use_steer: false,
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
        gate.has_post_tool_use_steer = true;
        assert!(drain_needs_lock(&gate, "PostToolUse", None));
        gate.has_post_tool_batch_steer = true;
        assert!(drain_needs_lock(&gate, "PostToolBatch", None));
    }
    #[test]
    fn drain_gate_guard_publishes_only_changes() {
        use std::sync::Arc;
        let temp = tempfile::tempdir().unwrap();
        let relay = super::super::RelayCell::new(
            DurableRelay::open(temp.path(), "018f9dd2-a3b4-7c8d-9000-123456789abc", "test")
                .unwrap(),
        );
        let before = relay.drain_gate();
        drop(relay.lock().unwrap());
        assert!(Arc::ptr_eq(&before, &relay.drain_gate()));
        relay
            .lock()
            .unwrap()
            .set_harness_turn_policy(HarnessTurnPolicy::Antigravity);
        assert!(!Arc::ptr_eq(&before, &relay.drain_gate()));
        assert!(drain_needs_lock(&relay.drain_gate(), "PostToolBatch", None));
    }
}
