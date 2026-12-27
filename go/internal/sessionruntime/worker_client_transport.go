// Port of mj-session-runtime/src/worker_client/transport.rs.

package sessionruntime

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// logRelayClientFailure keeps per-request diagnostics at debug. The session
// actor owns reachability transitions; logging here would warn again for
// every connection and retry.
func logRelayClientFailure(relay *RelayClient, operation string, requestID string, err error) {
	var rejected *RelayRejected
	transportDead := RelayTransportDeadMarks(err)
	if errors.As(err, &rejected) {
		slog.Debug("relay request rejected",
			"session_id", relay.sessionID,
			"relay_version", relay.relayVersion,
			"operation", operation,
			"request_id", requestID,
			"relay_error_code", relayErrorCodeDebug(rejected.Err.Code),
			"relay_retryable", rejected.Err.Retryable,
			"transport_dead", transportDead,
			"error", err.Error())
		return
	}
	slog.Debug("relay request failed",
		"session_id", relay.sessionID,
		"relay_version", relay.relayVersion,
		"operation", operation,
		"request_id", requestID,
		"transport_dead", transportDead,
		"error", err.Error())
}

// Close is Rust's Drop: it detaches or stops the proxy and reaps it.
func (c *RelayClient) Close() {
	// Async owners call `Detach` so EOF has a bounded chance to propagate
	// through Podman or SSH before the launcher is stopped. Close is the
	// shutdown-safe fallback: its bounded reaper uses no context and no
	// timers of the caller.
	c.closePipes()
	child := c.child
	c.child = nil
	if child == nil {
		return
	}
	sessionID := c.sessionID
	// The proxy's SSH session stays leased until the reaper is done with the
	// child.
	lease := c.sshSession
	c.sshSession = nil
	if !c.handshakeComplete {
		// A proxy dropped before its handshake finished (for example when
		// connect is cancelled on actor retirement or daemon shutdown) has no
		// established session to drain. Kill its process group synchronously so
		// the proxy cannot outlive a shutting-down caller.
		if err := child.StartKill(); err != nil {
			if exit, _ := child.TryWait(); exit == nil {
				slog.Warn("could not stop dropped relay proxy", "session_id", sessionID, "error", err)
			}
		}
		if exit, err := child.TryWait(); err == nil && exit != nil {
			child.Close()
			return
		}
		reaped := relayProxyWork.begin()
		go func() {
			defer reaped()
			reapKilledRelayProxy(child, sessionID)
			_ = lease
		}()
		return
	}
	// A reaper polls its proxy, so it can outlast the proxy by one poll.
	reaped := relayProxyWork.begin()
	go func() {
		defer reaped()
		reapDroppedRelayProxy(child, sessionID)
		// Hold the lease until the reaper has finished with the child.
		_ = lease
	}()
}

// closePipes drops the proxy's stdin and stdout, ending every exchange still
// running on them, and waits for those exchanges.
func (c *RelayClient) closePipes() {
	if c.input != nil {
		_ = c.input.Close()
		c.input = nil
	}
	if c.outputCloser != nil {
		_ = c.outputCloser.Close()
		c.outputCloser = nil
	}
	c.inflight.Wait()
}

// reapDroppedRelayProxy lets EOF traverse a proxy launcher, then stops and
// reaps it without relying on a context that may already be gone.
func reapDroppedRelayProxy(child *targets.ProxyChild, sessionID string) {
	// Rust moves the child into this function: dropping it kills what is left.
	defer child.Close()
	deadline := time.Now().Add(relayProxyDetachGrace)
	for {
		status, err := child.TryWait()
		switch {
		case err != nil:
			slog.Warn("could not reap dropped relay proxy", "session_id", sessionID, "error", err)
			return
		case status != nil:
			if !status.Success() {
				slog.Debug("dropped relay proxy exited unsuccessfully", "session_id", sessionID, "status", status.String())
			}
			return
		case time.Now().Before(deadline):
			time.Sleep(relayProxyReapPoll)
			continue
		}
		break
	}
	if err := child.StartKill(); err != nil {
		if exit, _ := child.TryWait(); exit == nil {
			slog.Warn("could not stop dropped relay proxy", "session_id", sessionID, "error", err)
			return
		}
	}
	reapKilledRelayProxy(child, sessionID)
}

func reapKilledRelayProxy(child *targets.ProxyChild, sessionID string) {
	defer child.Close()
	deadline := time.Now().Add(relayProxyDetachGrace)
	for {
		status, err := child.TryWait()
		switch {
		case err != nil:
			slog.Warn("could not reap stopped relay proxy", "session_id", sessionID, "error", err)
			return
		case status != nil:
			return
		case time.Now().Before(deadline):
			time.Sleep(relayProxyReapPoll)
		default:
			slog.Warn("stopped relay proxy could not be reaped in time", "session_id", sessionID)
			return
		}
	}
}

func credentialSnapshot(payload core.RelayResponsePayload) (core.CredentialSnapshot, error) {
	if state, ok := payload.(core.RelayResponsePayloadCredentialState); ok {
		return core.CredentialSnapshot{
			Present:          state.Present,
			Fingerprint:      state.Fingerprint,
			FreshnessEpochMs: state.FreshnessEpochMs,
		}, nil
	}
	return core.CredentialSnapshot{}, errors.New("relay returned an unexpected credential state response")
}

func skillsSyncState(payload core.RelayResponsePayload) (core.SkillsSyncState, error) {
	if state, ok := payload.(core.RelayResponsePayloadSkillsState); ok {
		return core.SkillsSyncState{Present: state.Present, Fingerprint: state.Fingerprint}, nil
	}
	return core.SkillsSyncState{}, errors.New("relay returned an unexpected skills state response")
}

func githubTokenSnapshot(payload core.RelayResponsePayload) (core.GithubTokenSnapshot, error) {
	if state, ok := payload.(core.RelayResponsePayloadGithubTokenState); ok {
		return core.GithubTokenSnapshot{Present: state.Present, Fingerprint: state.Fingerprint}, nil
	}
	return core.GithubTokenSnapshot{}, errors.New("relay returned an unexpected GitHub token state response")
}

// ReadBoundedFrame reads one newline-terminated frame; ok is false at EOF.
func ReadBoundedFrame(ctx context.Context, reader *bufio.Reader, kind ExchangeKind) (line string, ok bool, err error) {
	return ReadBoundedFrameWithLimit(ctx, reader, core.MaxFrameBytes, kind)
}

func ReadBoundedFrameWithLimit(ctx context.Context, reader *bufio.Reader, maximumBytes int, kind ExchangeKind) (line string, ok bool, err error) {
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	// A failed read and a half-written frame are transport deaths; the limit
	// and encoding failures are protocol violations that a worker restart
	// would not fix, so only the first two carry the marker.
	frame, err := core.ReadBoundedFrame(reader, maximumBytes)
	if err != nil {
		var ioFailure core.BoundedFrameErrorIo
		if errors.As(err, &ioFailure) {
			return "", false, RelayTransportDeadFromIO(ioFailure.Err, kind)
		}
		var tooLarge core.BoundedFrameErrorTooLarge
		if errors.As(err, &tooLarge) {
			return "", false, errors.New("relay response frame is too large")
		}
		return "", false, err
	}
	var bytes []byte
	switch frame := frame.(type) {
	case core.BoundedFrameLine:
		bytes = frame.Bytes
	case core.BoundedFrameEnd:
		return "", false, nil
	case core.BoundedFrameTruncated:
		return "", false, RelayTransportDeadDuringExchange("relay proxy disconnected in the middle of a response frame", kind)
	default:
		return "", false, fmt.Errorf("unexpected bounded frame %T", frame)
	}
	if n := len(bytes); n > 0 && bytes[n-1] == '\r' {
		bytes = bytes[:n-1]
	}
	if message := relayFrameUtf8Error(bytes); message != "" {
		return "", false, fmt.Errorf("relay response is not UTF-8: %s", message)
	}
	return string(bytes), true, nil
}

// relayFrameUtf8Error is Rust's Utf8Error text for data, or "" when data is
// valid UTF-8 ("invalid utf-8 sequence of N bytes from index I", "incomplete
// utf-8 byte sequence from index I").
func relayFrameUtf8Error(data []byte) string {
	i := 0
	for i < len(data) {
		first := data[i]
		if first < 0x80 {
			i++
			continue
		}
		var width int
		var low, high byte = 0x80, 0xBF
		switch {
		case first >= 0xC2 && first <= 0xDF:
			width = 2
		case first == 0xE0:
			width, low = 3, 0xA0
		case first >= 0xE1 && first <= 0xEC, first == 0xEE, first == 0xEF:
			width = 3
		case first == 0xED:
			width, high = 3, 0x9F
		case first == 0xF0:
			width, low = 4, 0x90
		case first >= 0xF1 && first <= 0xF3:
			width = 4
		case first == 0xF4:
			width, high = 4, 0x8F
		default:
			return fmt.Sprintf("invalid utf-8 sequence of 1 bytes from index %d", i)
		}
		for offset := 1; offset < width; offset++ {
			if i+offset >= len(data) {
				return fmt.Sprintf("incomplete utf-8 byte sequence from index %d", i)
			}
			next := data[i+offset]
			lo, hi := byte(0x80), byte(0xBF)
			if offset == 1 {
				lo, hi = low, high
			}
			if next < lo || next > hi {
				return fmt.Sprintf("invalid utf-8 sequence of %d bytes from index %d", offset, i)
			}
		}
		i += width
	}
	return ""
}

func ClipCatchUpPage(page RelayEventPage, previous *core.RelayCursor, frontier *core.RelayCursor) (RelayEventPage, error) {
	if previous.Ordinal > frontier.Ordinal {
		return RelayEventPage{}, errors.New("relay catch-up starts beyond its fixed frontier")
	}
	if previous.Ordinal == frontier.Ordinal {
		if *previous != *frontier {
			return RelayEventPage{}, errors.New("relay catch-up cursor digest differs from its fixed frontier")
		}
		if len(page.Events) != 0 || page.ThroughOrdinal != previous.Ordinal {
			return RelayEventPage{}, errors.New("relay attachment advanced beyond its advertised frontier")
		}
		return RelayEventPage{
			Events:         []core.RelayEvent{},
			ThroughOrdinal: previous.Ordinal,
			ThroughDigest:  previous.Digest,
			Clock:          page.Clock,
		}, nil
	}
	if page.ThroughOrdinal <= previous.Ordinal || len(page.Events) == 0 {
		return RelayEventPage{}, errors.New("relay catch-up page did not advance")
	}
	if page.ThroughOrdinal <= frontier.Ordinal {
		through := core.RelayCursor{Ordinal: page.ThroughOrdinal, Digest: page.ThroughDigest}
		if through.Ordinal == frontier.Ordinal && through != *frontier {
			return RelayEventPage{}, errors.New("relay catch-up page digest differs from its fixed frontier")
		}
		events := page.Events
		if through.Ordinal < frontier.Ordinal {
			// The page ended short of the frontier, because the next event
			// did not fit or could not be read, so it can end between an event
			// and the mode restatement committed with it. Leave the last event,
			// with the restatements after it, to the next page. The frontier is
			// a commit boundary, so a page that reaches it keeps everything. A
			// page that is one such group keeps it, so catch-up always
			// advances; it is whole, because an event (at most
			// core.RelayEventByteBudget) and its restatements always fit in a
			// core.RelayReplayByteBudget page. An event has at most
			// len(core.SessionModeKeys) restatements (core.ModeRestatements,
			// checked by stageModeRestatements), so the scan back stops there
			// even in a run of mode values the worker stated one by one.
			last := len(events) - 1
			floor := max(0, last-len(core.SessionModeKeys))
			for last > floor && core.RelayEventFollowsItsPredecessor(&events[last]) {
				last--
			}
			if last > 0 {
				events = events[:last]
				through = core.RelayCursor{Ordinal: events[last-1].Ordinal, Digest: events[last-1].Digest}
			}
		}
		return RelayEventPage{
			Events:         events,
			ThroughOrdinal: through.Ordinal,
			ThroughDigest:  through.Digest,
			Clock:          page.Clock,
		}, nil
	}

	events := []core.RelayEvent{}
	for _, event := range page.Events {
		if event.Ordinal > frontier.Ordinal {
			break
		}
		events = append(events, event)
	}
	if len(events) == 0 {
		return RelayEventPage{}, errors.New("relay catch-up page skipped its fixed frontier")
	}
	last := events[len(events)-1]
	reached := core.RelayCursor{Ordinal: last.Ordinal, Digest: last.Digest}
	if reached != *frontier {
		return RelayEventPage{}, errors.New("relay catch-up page does not contain its fixed frontier")
	}
	return RelayEventPage{
		Events:         events,
		ThroughOrdinal: reached.Ordinal,
		ThroughDigest:  reached.Digest,
		Clock:          page.Clock,
	}, nil
}

func DecodeRelayResponse(line string, requestID string, protocol uint32) (core.RelayResponsePayload, error) {
	var response core.RelayResponseEnvelope
	if err := json.Unmarshal([]byte(line), &response); err != nil {
		return nil, fmt.Errorf("decode relay response: %w", err)
	}
	if response.RequestID != requestID {
		return nil, fmt.Errorf("relay response ID mismatch: expected %s, got %s", requestID, response.RequestID)
	}
	if response.ProtocolVersion != protocol {
		return nil, fmt.Errorf("relay response protocol mismatch: expected %d, got %d", protocol, response.ProtocolVersion)
	}
	switch body := response.Body.(type) {
	case core.RelayResponseBodyOk:
		return body.Payload, nil
	case core.RelayResponseBodyError:
		return nil, &RelayRejected{Err: body.Error}
	}
	return nil, errors.New("relay response has no body")
}

func DecodeRelayHelloResponse(line string, requestID string) (core.RelayResponsePayload, error) {
	var response core.RelayResponseEnvelope
	if err := json.Unmarshal([]byte(line), &response); err != nil {
		return nil, fmt.Errorf("decode relay hello response: %w", err)
	}
	if response.RequestID != requestID {
		return nil, fmt.Errorf("relay response ID mismatch: expected %s, got %s", requestID, response.RequestID)
	}
	switch body := response.Body.(type) {
	case core.RelayResponseBodyOk:
		hello, ok := body.Payload.(core.RelayResponsePayloadHello)
		if !ok {
			return nil, errors.New("relay returned an unexpected hello response")
		}
		if response.ProtocolVersion != hello.Negotiated {
			return nil, fmt.Errorf("relay hello envelope uses protocol %d, negotiated %d", response.ProtocolVersion, hello.Negotiated)
		}
		return hello, nil
	case core.RelayResponseBodyError:
		return nil, &RelayRejected{Err: body.Error}
	}
	return nil, errors.New("relay response has no body")
}
