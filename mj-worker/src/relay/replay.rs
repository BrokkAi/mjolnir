use super::*;

pub(crate) struct RawRelayAttach {
    request_id: String,
    protocol_version: u32,
    state: RelayOperationalState,
    page: db::RawRelayOutboxPage,
    after_ordinal: u64,
    after_digest: String,
    known_state_digest: Option<String>,
}

impl RawRelayAttach {
    pub(super) fn finish_payload(self) -> Result<RelayResponsePayload> {
        let page = self.page.decode(self.after_ordinal, &self.after_digest)?;
        let digest = relay_state_digest(&self.state)?;
        if self.known_state_digest.as_deref() == Some(digest.as_str()) {
            return Ok(RelayResponsePayload::AttachedWithKnownState {
                events: page.events,
                through_ordinal: page.through_ordinal,
                through_digest: page.through_digest,
            });
        }
        ensure_serialized_budget(
            &self.state,
            RELAY_STATE_BYTE_BUDGET,
            "relay operational state",
        )?;
        Ok(RelayResponsePayload::Attached {
            state: self.state,
            events: page.events,
            through_ordinal: page.through_ordinal,
            through_digest: page.through_digest,
            state_digest: Some(digest),
        })
    }

    #[cfg_attr(not(unix), allow(dead_code))]
    pub(crate) fn finish(self) -> Result<RelayResponseEnvelope> {
        let request_id = self.request_id.clone();
        let protocol_version = self.protocol_version;
        let payload = self.finish_payload()?;
        Ok(RelayResponseEnvelope {
            request_id,
            protocol_version,
            body: RelayResponseBody::Ok { payload },
        })
    }
}

impl DurableRelay {
    pub(crate) fn desynchronized_after_unreadable_outbox(
        &self,
        after_ordinal: u64,
        after_digest: &str,
        recover_after: u64,
        message: String,
    ) -> Result<RelayProtocolError> {
        let (earliest_available, earliest_digest) = self.db.recovery_cursor_after(recover_after)?;
        Ok(relay_protocol_error(
            RelayErrorCode::Desynchronized,
            message,
            false,
            Some(RelayErrorDetail::Desynchronized {
                requested_after: after_ordinal,
                requested_digest: after_digest.to_owned(),
                earliest_available,
                earliest_digest,
                latest: self.snapshot.latest_ordinal,
                latest_digest: self.snapshot.latest_digest.clone(),
            }),
        ))
    }

    pub(super) fn prepare_raw_attach(
        &self,
        request_id: String,
        protocol_version: u32,
        after_ordinal: u64,
        after_digest: &str,
        known_state_digest: Option<&str>,
        preparation: Option<HarnessPreparation>,
    ) -> Result<RawRelayAttach> {
        let page = self.db.read_raw_outbox_page_for(
            after_ordinal,
            after_digest,
            self.snapshot.retained_through(),
            self.snapshot.retained_digest(),
            RELAY_REPLAY_BYTE_BUDGET,
        )?;
        let mut state = self.operational_state();
        state.harness_preparation = preparation;
        Ok(RawRelayAttach {
            request_id,
            protocol_version,
            state,
            page,
            after_ordinal,
            after_digest: after_digest.to_owned(),
            known_state_digest: known_state_digest.map(str::to_owned),
        })
    }

    #[cfg_attr(not(unix), allow(dead_code))]
    pub(crate) fn take_raw_attach(
        &self,
        envelope: &RelayRequestEnvelope,
        preparation: Option<HarnessPreparation>,
    ) -> Result<Option<RawRelayAttach>> {
        let RelayRequest::Attach {
            after_ordinal,
            after_digest,
            known_state_digest,
        } = &envelope.request
        else {
            return Ok(None);
        };
        if self.envelope_rejection(envelope).is_some()
            || self
                .validate_db_cursor(*after_ordinal, after_digest)
                .is_err()
        {
            return Ok(None);
        }
        self.prepare_raw_attach(
            envelope.request_id.clone(),
            envelope.protocol_version,
            *after_ordinal,
            after_digest,
            known_state_digest.as_deref(),
            preparation,
        )
        .map(Some)
    }
}
