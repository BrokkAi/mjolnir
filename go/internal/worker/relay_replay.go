// Port of mj-worker/src/relay/replay.rs.
//
// An attach whose page is read off the relay's writer: the writer reads the
// raw rows of the outbox page, and decoding, chain validation and the state
// digest run off it.

package worker

import (
	"errors"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// rawRelayAttach is an attach whose raw outbox rows were read on the writer;
// finish decodes and validates them off it.
type rawRelayAttach struct {
	requestID        string
	protocolVersion  uint32
	state            core.RelayOperationalState
	page             relayRawOutboxPage
	afterOrdinal     uint64
	afterDigest      string
	knownStateDigest *string
	// assembling is the relay's replayPageAssembly.
	assembling func()
}

func (a *rawRelayAttach) finishPayload() (core.RelayResponsePayload, error) {
	if a.assembling != nil {
		a.assembling()
	}
	page, err := a.page.decode(a.afterOrdinal, a.afterDigest)
	if err != nil {
		// One self-invalid event mid-page: serve the readable prefix
		// before it as a normal page, and let the next attach (whose
		// first event is the damaged one) refuse and name it.
		var corrupt *unreadableRelayOutbox
		if !errors.As(err, &corrupt) || !corrupt.skipsSelfInvalidEvent() || len(page.events) == 0 {
			return nil, err
		}
	}
	digest, err := core.RelayStateDigest(&a.state)
	if err != nil {
		return nil, err
	}
	if a.knownStateDigest != nil && *a.knownStateDigest == digest {
		workerTimeMs := core.EpochMillis()
		return core.RelayResponsePayloadAttachedWithKnownState{
			Events:         page.events,
			ThroughOrdinal: page.throughOrdinal,
			ThroughDigest:  page.throughDigest,
			WorkerTimeMs:   &workerTimeMs,
		}, nil
	}
	if err := core.EnsureSerializedBudget(a.state, core.RelayStateByteBudget, "relay operational state"); err != nil {
		return nil, err
	}
	workerTimeMs := core.EpochMillis()
	return core.RelayResponsePayloadAttached{
		State:          a.state,
		Events:         page.events,
		ThroughOrdinal: page.throughOrdinal,
		ThroughDigest:  page.throughDigest,
		StateDigest:    &digest,
		WorkerTimeMs:   &workerTimeMs,
	}, nil
}

// finish is blocking: it decodes and validates the page. Callers must run it
// off the writer and any event loop.
func (a *rawRelayAttach) finish() (core.RelayResponseEnvelope, error) {
	requestID := a.requestID
	protocolVersion := a.protocolVersion
	payload, err := a.finishPayload()
	if err != nil {
		return core.RelayResponseEnvelope{}, err
	}
	return core.RelayResponseEnvelope{
		RequestID:       requestID,
		ProtocolVersion: protocolVersion,
		Body:            core.RelayResponseBodyOk{Payload: payload},
	}, nil
}

// desynchronizedAfterUnreadableOutbox is the refusal an attach gets when the
// outbox cannot be read past its cursor. For one self-invalid event the
// cursor named is that event itself, by its ordinal and stored row digest:
// the daemon tombstones exactly that event and resumes after it (its
// successors link to the stored digest, and validateCursor accepts it).
// Other damage keeps the recovery cursor past the unreadable run, without
// the unreadable_history flag; the frontier-digest-mismatch case lands
// there too, naming the snapshot frontier, which attaching after accepts.
func (r *DurableRelay) desynchronizedAfterUnreadableOutbox(afterOrdinal uint64, afterDigest string, corrupt *unreadableRelayOutbox) (core.RelayProtocolError, error) {
	earliestAvailable, earliestDigest := corrupt.unreadableOrdinal, corrupt.unreadableDigest
	if !corrupt.skipsSelfInvalidEvent() {
		var err error
		earliestAvailable, earliestDigest, err = r.db.recoveryCursorAfter(corrupt.recoverAfter)
		if err != nil {
			return core.RelayProtocolError{}, err
		}
	}
	return core.NewRelayProtocolError(
		core.RelayErrorCodeDesynchronized,
		corrupt.detail,
		false,
		core.RelayErrorDetailDesynchronized{
			RequestedAfter:    afterOrdinal,
			RequestedDigest:   afterDigest,
			EarliestAvailable: earliestAvailable,
			EarliestDigest:    earliestDigest,
			Latest:            r.snapshot.LatestOrdinal,
			LatestDigest:      r.snapshot.LatestDigest,
			// Only a named self-invalid event may be tombstoned; a
			// recovery cursor is ordinary desynchronization, which the
			// daemon answers with reload or repair.
			UnreadableHistory: corrupt.skipsSelfInvalidEvent(),
		},
	), nil
}

func (r *DurableRelay) prepareRawAttach(requestID string, protocolVersion uint32, afterOrdinal uint64, afterDigest string, knownStateDigest *string, preparation core.HarnessPreparation) (*rawRelayAttach, error) {
	page, err := r.db.readRawOutboxPageFor(
		afterOrdinal,
		afterDigest,
		r.snapshot.RetainedThrough(),
		r.snapshot.RetainedDigest(),
		core.RelayReplayByteBudget,
	)
	if err != nil {
		return nil, err
	}
	state := r.OperationalState()
	state.HarnessPreparation = preparation
	var known *string
	if knownStateDigest != nil {
		digest := *knownStateDigest
		known = &digest
	}
	return &rawRelayAttach{
		requestID:        requestID,
		protocolVersion:  protocolVersion,
		state:            state,
		page:             page,
		afterOrdinal:     afterOrdinal,
		afterDigest:      afterDigest,
		knownStateDigest: known,
		assembling:       r.replayPageAssembly,
	}, nil
}

// takeRawAttach splits an attach into the part that reads the outbox on the
// writer and the part that decodes it elsewhere. Catch-up over a long
// history decodes page after page; doing that on the writer would block live
// event recording. Nil means this envelope is not an attach, or is one that
// cannot be served at all; the caller falls back to handling it, which
// answers it.
func (r *DurableRelay) takeRawAttach(envelope *core.RelayRequestEnvelope, preparation core.HarnessPreparation) (*rawRelayAttach, error) {
	attach, ok := envelope.Request.(core.RelayRequestAttach)
	if !ok {
		return nil, nil
	}
	if r.envelopeRejection(envelope) != nil || r.validateDBCursor(attach.AfterOrdinal, attach.AfterDigest) != nil {
		return nil, nil
	}
	return r.prepareRawAttach(
		envelope.RequestID,
		envelope.ProtocolVersion,
		attach.AfterOrdinal,
		attach.AfterDigest,
		attach.KnownStateDigest,
		preparation,
	)
}
