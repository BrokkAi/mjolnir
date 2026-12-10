// Port of mj-worker/src/relay/replay.rs.
//
// An attach whose page is read off the relay's writer: the writer reads the
// raw rows of the outbox page, and decoding, chain validation and the state
// digest run off it.

package worker

import (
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
}

func (a *rawRelayAttach) finishPayload() (core.RelayResponsePayload, error) {
	page, err := a.page.decode(a.afterOrdinal, a.afterDigest)
	if err != nil {
		return nil, err
	}
	digest, err := core.RelayStateDigest(&a.state)
	if err != nil {
		return nil, err
	}
	if a.knownStateDigest != nil && *a.knownStateDigest == digest {
		return core.RelayResponsePayloadAttachedWithKnownState{
			Events:         page.events,
			ThroughOrdinal: page.throughOrdinal,
			ThroughDigest:  page.throughDigest,
		}, nil
	}
	if err := core.EnsureSerializedBudget(a.state, core.RelayStateByteBudget, "relay operational state"); err != nil {
		return nil, err
	}
	return core.RelayResponsePayloadAttached{
		State:          a.state,
		Events:         page.events,
		ThroughOrdinal: page.throughOrdinal,
		ThroughDigest:  page.throughDigest,
		StateDigest:    &digest,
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
// outbox cannot be read past its cursor: the cursor to resume at, which skips
// the damage.
func (r *DurableRelay) desynchronizedAfterUnreadableOutbox(afterOrdinal uint64, afterDigest string, recoverAfter uint64, message string) (core.RelayProtocolError, error) {
	earliestAvailable, earliestDigest, err := r.db.recoveryCursorAfter(recoverAfter)
	if err != nil {
		return core.RelayProtocolError{}, err
	}
	return core.NewRelayProtocolError(
		core.RelayErrorCodeDesynchronized,
		message,
		false,
		core.RelayErrorDetailDesynchronized{
			RequestedAfter:    afterOrdinal,
			RequestedDigest:   afterDigest,
			EarliestAvailable: earliestAvailable,
			EarliestDigest:    earliestDigest,
			Latest:            r.snapshot.LatestOrdinal,
			LatestDigest:      r.snapshot.LatestDigest,
			// The worker detected the damage itself; the daemon cuts past
			// it from a live baseline instead of repairing from below.
			UnreadableHistory: true,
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
