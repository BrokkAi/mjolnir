// Port of mj-core/src/relay/snapshot/digest.rs.
//
// The relay event digest chain and the validation that checks it.

package core

import (
	"crypto/sha256"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
)

// relayEventDigestPayload is the v1 digest payload: it folds previous_digest
// into the hash (the chain link). Its exact field order and tags are
// load-bearing — changing them would invalidate every stored v1 digest.
type relayEventDigestPayload struct {
	Ordinal        uint64  `json:"ordinal"`
	PreviousDigest string  `json:"previous_digest"`
	RecordedAtMs   int64   `json:"recorded_at_ms"`
	CommandID      *string `json:"command_id,omitempty"`
	Observation    any     `json:"observation"`
}

// relayEventDigestPayloadV2 is identical to v1 but with no previous_digest,
// so the digest depends only on the record's own content.
type relayEventDigestPayloadV2 struct {
	Ordinal      uint64  `json:"ordinal"`
	RecordedAtMs int64   `json:"recorded_at_ms"`
	CommandID    *string `json:"command_id,omitempty"`
	Observation  any     `json:"observation"`
}

// legacyFlaggedObservationSessionOpened is the session_opened encoding
// written by builds 0f070506 through e6ed54ed on 2026-09-15, which
// serialized native_continuity_lost even when false. Records from that
// window carry digests over this shape, so validation accepts it for exactly
// that observation and nothing else.
type legacyFlaggedObservationSessionOpened struct {
	NativeSessionID      string `json:"native_session_id"`
	Resumed              bool   `json:"resumed"`
	NativeContinuityLost bool   `json:"native_continuity_lost"`
}

// MarshalJSONTo writes the adjacently tagged session_opened form.
func (o legacyFlaggedObservationSessionOpened) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain legacyFlaggedObservationSessionOpened
	return relayWriteAdjacent(enc, "type", "data", "session_opened", plain(o))
}

// legacyMailboxCommand is the protocol-33 shape of a mailbox command: one of
// the two fields is set.
type legacyMailboxCommand struct {
	deliverMailboxEvent *legacyMailboxEvent
	mailboxWake         []legacyMailboxEvent
}

// MarshalJSONTo writes the adjacently tagged legacy command.
func (c legacyMailboxCommand) MarshalJSONTo(enc *jsontext.Encoder) error {
	if c.deliverMailboxEvent != nil {
		return relayWriteAdjacent(enc, "type", "data", "deliver_mailbox_event", struct {
			Event legacyMailboxEvent `json:"event"`
		}{*c.deliverMailboxEvent})
	}
	return relayWriteAdjacent(enc, "type", "data", "mailbox_wake", struct {
		Events []legacyMailboxEvent `json:"events"`
	}{c.mailboxWake})
}

// legacyMailboxObservation is the protocol-33 shape of a mailbox-bearing
// observation, built by legacyMailboxObservationFrom.
//
//sumtype:decl
type legacyMailboxObservation interface {
	jsonv2.MarshalerTo
	isLegacyMailboxObservation()
}

type legacyMailboxObservationCommandQueued struct {
	CommandID   string               `json:"command_id"`
	Command     legacyMailboxCommand `json:"command"`
	CreatedAtMs int64                `json:"created_at_ms"`
}

type legacyMailboxObservationMailboxHookLeaseCreated struct {
	Lease legacyMailboxHookLease `json:"lease"`
}

type legacyMailboxObservationMailboxEventsDelivered struct {
	EventKeys       []string             `json:"event_keys"`
	Path            MailboxDeliveryPath  `json:"path"`
	PromptCommandID *string              `json:"prompt_command_id,omitempty"`
	HookEvent       *string              `json:"hook_event,omitempty"`
	Events          []legacyMailboxEvent `json:"events,omitempty"`
	LeaseID         *string              `json:"lease_id,omitempty"`
}

func (legacyMailboxObservationCommandQueued) isLegacyMailboxObservation()           {}
func (legacyMailboxObservationMailboxHookLeaseCreated) isLegacyMailboxObservation() {}
func (legacyMailboxObservationMailboxEventsDelivered) isLegacyMailboxObservation()  {}

// MarshalJSONTo writes the adjacently tagged command_queued form.
func (o legacyMailboxObservationCommandQueued) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain legacyMailboxObservationCommandQueued
	return relayWriteAdjacent(enc, "type", "data", "command_queued", plain(o))
}

// MarshalJSONTo writes the adjacently tagged mailbox_hook_lease_created form.
func (o legacyMailboxObservationMailboxHookLeaseCreated) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain legacyMailboxObservationMailboxHookLeaseCreated
	return relayWriteAdjacent(enc, "type", "data", "mailbox_hook_lease_created", plain(o))
}

// MarshalJSONTo writes the adjacently tagged mailbox_events_delivered form.
func (o legacyMailboxObservationMailboxEventsDelivered) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain legacyMailboxObservationMailboxEventsDelivered
	return relayWriteAdjacent(enc, "type", "data", "mailbox_events_delivered", plain(o))
}

type legacyMailboxHookLease struct {
	LeaseID     string               `json:"lease_id"`
	Events      []legacyMailboxEvent `json:"events"`
	HookEvent   string               `json:"hook_event"`
	ExpiresAtMs int64                `json:"expires_at_ms"`
}

// legacyMailboxObservationFrom is the legacy form of an observation that
// carries mailbox events; false for any other observation.
func legacyMailboxObservationFrom(observation RelayObservation) (legacyMailboxObservation, bool) {
	legacyEvents := func(events []MailboxEvent) []legacyMailboxEvent {
		legacy := make([]legacyMailboxEvent, 0, len(events))
		for i := range events {
			legacy = append(legacy, events[i].legacyRepresentation())
		}
		return legacy
	}
	switch observation := observation.(type) {
	case RelayObservationCommandQueued:
		var command legacyMailboxCommand
		switch queued := observation.Command.(type) {
		case RelayCommandDeliverMailboxEvent:
			event := queued.Event.legacyRepresentation()
			command.deliverMailboxEvent = &event
		case RelayCommandMailboxWake:
			command.mailboxWake = legacyEvents(queued.Events)
		default:
			return nil, false
		}
		return legacyMailboxObservationCommandQueued{
			CommandID:   observation.CommandID,
			Command:     command,
			CreatedAtMs: observation.CreatedAtMs,
		}, true
	case RelayObservationMailboxHookLeaseCreated:
		return legacyMailboxObservationMailboxHookLeaseCreated{Lease: legacyMailboxHookLease{
			LeaseID:     observation.Lease.LeaseID,
			Events:      legacyEvents(observation.Lease.Events),
			HookEvent:   observation.Lease.HookEvent,
			ExpiresAtMs: observation.Lease.ExpiresAtMs,
		}}, true
	case RelayObservationMailboxEventsDelivered:
		eventKeys := observation.EventKeys
		if eventKeys == nil {
			eventKeys = []string{}
		}
		return legacyMailboxObservationMailboxEventsDelivered{
			EventKeys:       eventKeys,
			Path:            observation.Path,
			PromptCommandID: observation.PromptCommandID,
			HookEvent:       observation.HookEvent,
			Events:          legacyEvents(observation.Events),
			LeaseID:         observation.LeaseID,
		}, true
	default:
		return nil, false
	}
}

func digestOver(domain, encoded []byte) string {
	hash := sha256.New()
	hash.Write(domain)
	hash.Write(encoded)
	return LowerHex(hash.Sum(nil))
}

// RelayStateDigest is a digest of an operational state's serialized form,
// which the worker compares with the one a controller names to tell whether
// that controller already holds this exact state. Only the worker computes
// it, over the same type and serializer each time, so equal states give equal
// digests.
func RelayStateDigest(state *RelayOperationalState) (string, error) {
	encoded, err := relayMarshalJSON(state)
	if err != nil {
		return "", fmt.Errorf("serialize relay operational state: %w", err)
	}
	digest := sha256.Sum256(encoded)
	return LowerHex(digest[:]), nil
}

// RelayEventDigest computes the domain-separated SHA-256 digest for a relay
// event, using the formula that matches the record's format. The digest field
// itself is excluded; for v2 so is previous_digest.
func RelayEventDigest(event *RelayEvent) (string, error) {
	return relayEventDigestOver(event, event.Observation)
}

func relayEventDigestOver(event *RelayEvent, observation any) (string, error) {
	switch event.Format {
	case RelayEventFormatV1:
		if err := ValidateRelayDigest(event.PreviousDigest, "previous event digest"); err != nil {
			return "", err
		}
		encoded, err := relayMarshalJSON(relayEventDigestPayload{
			Ordinal:        event.Ordinal,
			PreviousDigest: event.PreviousDigest,
			RecordedAtMs:   event.RecordedAtMs,
			CommandID:      event.CommandID,
			Observation:    observation,
		})
		if err != nil {
			return "", fmt.Errorf("serialize relay event digest payload: %w", err)
		}
		return digestOver(RelayEventDigestDomain, encoded), nil
	case RelayEventFormatV2:
		if event.PreviousDigest != "" {
			return "", fmt.Errorf("v2 relay event %d must not carry a previous_digest", event.Ordinal)
		}
		encoded, err := relayMarshalJSON(relayEventDigestPayloadV2{
			Ordinal:      event.Ordinal,
			RecordedAtMs: event.RecordedAtMs,
			CommandID:    event.CommandID,
			Observation:  observation,
		})
		if err != nil {
			return "", fmt.Errorf("serialize relay event digest payload: %w", err)
		}
		return digestOver(RelayEventDigestDomainV2, encoded), nil
	}
	return "", fmt.Errorf("unknown relay event format %d at event %d", event.Format, event.Ordinal)
}

// ValidateRelayEvent verifies an event against the exact previously applied
// event cursor. This is the shared validation contract for both the relay
// journal and controller projections.
//
// Every event is validated by its own recomputed digest (self-contained)
// plus ordinal contiguity. For v1 records the in-record previous_digest link
// to the cursor is also enforced; v2 records carry no link — their
// continuity to the cursor is proven by the digest anchor at the cursor
// ordinal (validate_cursor) and by the page/frontier endpoint, not by an
// in-record back-reference. This keeps a corrupt record from invalidating
// its successors.
func ValidateRelayEvent(previousOrdinal uint64, previousDigest string, event *RelayEvent) error {
	if err := ValidateRelayEventLink(previousOrdinal, previousDigest, event); err != nil {
		return err
	}
	return ValidateRelayEventSelf(event)
}

// ValidateRelayEventLink checks an event's place in the chain after a
// trusted cursor: ordinal continuity and, for v1, the back-link. It does
// not check the event's own digest (ValidateRelayEventSelf does), so a
// reader can tell an event that fails only its own digest from one that
// is also out of place.
func ValidateRelayEventLink(previousOrdinal uint64, previousDigest string, event *RelayEvent) error {
	if err := ValidateRelayDigest(previousDigest, "previous cursor digest"); err != nil {
		return err
	}
	if previousOrdinal == ^uint64(0) {
		return errors.New("relay event ordinal exhausted")
	}
	expectedOrdinal := previousOrdinal + 1
	if event.Ordinal != expectedOrdinal {
		return fmt.Errorf("relay event gap: expected %d, found %d", expectedOrdinal, event.Ordinal)
	}
	if event.Format == RelayEventFormatV1 && event.PreviousDigest != previousDigest {
		return fmt.Errorf("relay event %d previous digest does not match cursor", event.Ordinal)
	}
	return nil
}

// ValidateRelayEventSelf verifies a record purely against itself: its digest
// field is well-formed and recomputes to the same value. This is the
// corruption check for a single record, independent of any neighbour — the
// unit of trust that lets a corrupt record be isolated instead of poisoning
// the events around it. It does not check ordinal continuity or (for v1) the
// chain link; those are the caller's job where a trusted cursor is available.
func ValidateRelayEventSelf(event *RelayEvent) error {
	if err := ValidateRelayDigest(event.Digest, "event digest"); err != nil {
		return err
	}
	expectedDigest, err := RelayEventDigest(event)
	if err != nil {
		return err
	}
	if event.Digest == expectedDigest {
		return nil
	}
	if observation := event.readObservationJSON(); observation != nil {
		// The writer hashed the bytes it stored; a decoded value need not
		// encode back to them (see RelayEvent.observationJSON).
		read, err := relayEventDigestOver(event, observation)
		if err != nil {
			return err
		}
		if event.Digest == read {
			return nil
		}
	}
	if opened, ok := event.Observation.(RelayObservationSessionOpened); ok && !opened.NativeContinuityLost && opened.ReplacedUnusedNativeSessionID == nil {
		legacy, err := relayEventDigestOver(event, legacyFlaggedObservationSessionOpened{
			NativeSessionID: opened.NativeSessionID,
			Resumed:         opened.Resumed,
		})
		if err != nil {
			return err
		}
		if event.Digest == legacy {
			return nil
		}
	}
	if observation, ok := legacyMailboxObservationFrom(event.Observation); ok {
		legacy, err := relayEventDigestOver(event, observation)
		if err != nil {
			return err
		}
		if event.Digest == legacy {
			return nil
		}
	}
	return &RelayEventDigestMismatch{Ordinal: event.Ordinal}
}

// RelayEventDigestMismatch is ValidateRelayEventSelf's error for a
// structurally valid event of a supported format whose digest matches none
// of its encodings: the record's bytes are damaged. Every other failure (a
// malformed digest, an unsupported format, a v2 event carrying
// previous_digest) is a different error, so a reader can tell damage it may
// step past from a record it cannot interpret.
type RelayEventDigestMismatch struct{ Ordinal uint64 }

func (e *RelayEventDigestMismatch) Error() string {
	return fmt.Sprintf("relay event %d digest is invalid", e.Ordinal)
}

func ValidateRelayDigest(digest, name string) error {
	valid := len(digest) == 64
	for i := 0; valid && i < len(digest); i++ {
		b := digest[i]
		valid = b >= '0' && b <= '9' || b >= 'a' && b <= 'f'
	}
	if !valid {
		return fmt.Errorf("%s must be 64 lowercase hexadecimal characters", name)
	}
	return nil
}
