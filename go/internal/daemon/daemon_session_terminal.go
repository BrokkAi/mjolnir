// The session terminal, as the daemon sees it: a relay between a viewer and
// the shell the session's worker hosts (internal/worker/session_terminal.go).
//
// The worker owns the shell and what it printed. The daemon owns only relay
// connections, for as long as a viewer is attached: one that waits for
// output, and one that carries what the viewer types, because a relay
// connection serves one request at a time and the first is busy waiting. A
// daemon that restarts loses the connections and nothing else; the viewer
// attaches again through the next daemon, naming the shell and the offset it
// had reached.

package daemon

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// sessionTerminalLink is the connection that carries input to one session
// terminal, shared by the viewers attached to it and by the requests that
// type into it.
type sessionTerminalLink struct {
	sessionID string
	// users counts the attached streams and the input requests in flight;
	// the link leaves the registry, and its connection closes, at zero.
	users int

	// mu admits one request at a time, as the connection does.
	mu     sync.Mutex
	client *sessionruntime.RelayClient
}

// sessionTerminalRelay opens a relay connection to the session's worker for
// the terminal, refusing a session with no live target, as a checkout read
// is refused, and a worker too old to host one.
func (r *RuntimeState) sessionTerminalRelay(ctx context.Context, sessionID string) (*sessionruntime.RelayClient, error) {
	// One snapshot decides whether the session has a live target and plans
	// the connection to it, so a placement lost meanwhile cannot pass the
	// check and still be dialed.
	current := withOwner(r, func(owner *runtimeStateOwner) controller.Controller {
		held := owner.controller()
		return controller.Controller{Config: held.Config, State: held.State}
	})
	record := current.State.Sessions.GetShared(sessionID)
	if record == nil {
		return nil, server.ApiFailureNotFoundf("no session %s", sessionID)
	}
	if err := liveTargetRefusal(ctx, r, record, record.HasLiveCheckout(&current.Config)); err != nil {
		return nil, err
	}
	spec, err := current.ReconnectCommand(sessionID)
	if err != nil {
		return nil, server.ApiFailureConflictf("this session has no running worker to open a terminal in: %s", errorChainText(err))
	}
	relay, err := sessionruntime.ConnectRelayClient(ctx, &spec, sessionID)
	if err != nil {
		return nil, server.ApiFailureUnavailablef("could not reach the session's worker: %s", errorChainText(err))
	}
	if !core.RelayRequestSupportedAt(core.RelayRequestSessionTerminal{}, relay.ProtocolVersion()) {
		relay.Close()
		return nil, sessionTerminalFailure(sessionruntime.ErrSessionTerminalUnsupported)
	}
	return relay, nil
}

// sessionTerminalFailure is the answer to a session terminal operation the
// worker refused or could not be asked.
func sessionTerminalFailure(err error) error {
	var rejected *sessionruntime.RelayRejected
	switch {
	case errors.Is(err, sessionruntime.ErrSessionTerminalUnsupported):
		return server.ApiFailureConflictf("This session's worker was started by an older Mjolnir, which has no terminal. " +
			"It is replaced with the current build by itself the next time the session is idle; open the terminal again then.")
	case errors.As(err, &rejected):
		// The worker answered: the shell has ended, or none may start now.
		return server.NewApiFailure(http.StatusGone, rejected.Err.Message)
	}
	return server.ApiFailureUnavailablef("the session's worker did not answer: %s", errorChainText(err))
}

// sessionTerminalLinkAcquire is the input link of a terminal, registered for
// one more user.
func (r *RuntimeState) sessionTerminalLinkAcquire(sessionID, terminalID string) *sessionTerminalLink {
	links := r.sessionTerminals.Lock()
	defer r.sessionTerminals.Unlock()
	link := (*links)[terminalID]
	if link == nil {
		link = &sessionTerminalLink{sessionID: sessionID}
		(*links)[terminalID] = link
	}
	link.users++
	return link
}

// sessionTerminalLinkRelease returns one use of a link; the last closes its
// connection.
func (r *RuntimeState) sessionTerminalLinkRelease(terminalID string, link *sessionTerminalLink) {
	links := r.sessionTerminals.Lock()
	link.users--
	last := link.users == 0
	if last {
		delete(*links, terminalID)
	}
	r.sessionTerminals.Unlock()
	if !last {
		return
	}
	link.mu.Lock()
	defer link.mu.Unlock()
	if link.client != nil {
		link.client.Close()
		link.client = nil
	}
}

// send runs one operation on the link's connection, opening it when there is
// none. A connection that failed is dropped, so the next operation opens a
// new one instead of reusing a broken one.
func (r *RuntimeState) sessionTerminalSend(ctx context.Context, link *sessionTerminalLink, request core.RelayRequestSessionTerminal) error {
	link.mu.Lock()
	defer link.mu.Unlock()
	if link.client == nil {
		relay, err := r.sessionTerminalRelay(ctx, link.sessionID)
		if err != nil {
			return err
		}
		link.client = relay
	}
	if _, err := link.client.SessionTerminal(ctx, request); err != nil {
		var rejected *sessionruntime.RelayRejected
		if !errors.As(err, &rejected) {
			link.client.Close()
			link.client = nil
		}
		return sessionTerminalFailure(err)
	}
	return nil
}

// ViewerAttachSessionTerminal attaches a viewer to the session's terminal.
func (r *RuntimeState) ViewerAttachSessionTerminal(ctx context.Context, sessionID string, attach server.SessionTerminalAttach, shutdown context.Context) (string, server.TerminalStream, error) {
	if attach.TerminalID == nil {
		// A new shell needs a worker. One that is being reattached ended with
		// its worker if the session was parked.
		release, err := r.EnsureSessionAwakeForInput(ctx, sessionID)
		if err != nil {
			return "", nil, err
		}
		defer release()
	}
	relay, err := r.sessionTerminalRelay(ctx, sessionID)
	if err != nil {
		return "", nil, err
	}
	var terminalID string
	var after, liveFrom uint64
	if attach.TerminalID != nil {
		terminalID = *attach.TerminalID
		if attach.After != nil {
			after = *attach.After
		}
		// The viewer's window may have changed size while it was away, and
		// the answer says how much the shell has printed by now. A shell
		// that is gone refuses; the stream then says so in its own frame.
		liveFrom = after
		resized, err := relay.SessionTerminal(ctx, core.RelayRequestSessionTerminal{
			Operation:  core.RelaySessionTerminalResize,
			TerminalID: terminalID,
			Cols:       attach.Cols,
			Rows:       attach.Rows,
		})
		var rejected *sessionruntime.RelayRejected
		switch {
		case err == nil:
			liveFrom = resized.End
		case !errors.As(err, &rejected):
			relay.Close()
			return "", nil, sessionTerminalFailure(err)
		}
	} else {
		ensured, err := relay.SessionTerminal(ctx, core.RelayRequestSessionTerminal{
			Operation: core.RelaySessionTerminalEnsure,
			Cols:      attach.Cols,
			Rows:      attach.Rows,
		})
		if err != nil {
			relay.Close()
			return "", nil, sessionTerminalFailure(err)
		}
		terminalID = ensured.TerminalID
		liveFrom = ensured.End
	}
	// The stream ends with this daemon as well as with the viewer.
	reading, stop := context.WithCancel(shutdown)
	return terminalID, &sessionTerminalStream{
		state:      r,
		terminalID: terminalID,
		link:       r.sessionTerminalLinkAcquire(sessionID, terminalID),
		relay:      relay,
		after:      after,
		liveFrom:   &liveFrom,
		reading:    reading,
		stop:       stop,
	}, nil
}

// sessionTerminalStream is the NDJSON body of one attachment: it asks the
// worker for output after the offset it has reached, again and again.
type sessionTerminalStream struct {
	state      *RuntimeState
	terminalID string
	link       *sessionTerminalLink
	relay      *sessionruntime.RelayClient
	after      uint64
	// liveFrom is sent on the first frame and then cleared.
	liveFrom *uint64
	finished bool
	reading  context.Context
	stop     context.CancelFunc
	closing  sync.Once
}

func (s *sessionTerminalStream) Next(ctx context.Context) (server.TerminalChunk, bool) {
	if s.finished {
		return server.TerminalChunk{}, false
	}
	if s.liveFrom != nil {
		// The first frame carries no output: it says where history ends,
		// before the viewer is sent any.
		frame := server.SessionTerminalFrame{Offset: s.after, LiveFrom: s.liveFrom}
		s.liveFrom = nil
		line, err := json.Marshal(frame)
		if err != nil {
			return server.TerminalChunk{Err: err}, true
		}
		return server.TerminalChunk{Bytes: append(line, '\n')}, true
	}
	stopWithRequest := context.AfterFunc(ctx, s.stop)
	defer stopWithRequest()
	for {
		answer, err := s.relay.SessionTerminal(s.reading, core.RelayRequestSessionTerminal{
			Operation:  core.RelaySessionTerminalRead,
			TerminalID: s.terminalID,
			After:      s.after,
		})
		if s.reading.Err() != nil {
			return server.TerminalChunk{}, false
		}
		var frame server.SessionTerminalFrame
		var rejected *sessionruntime.RelayRejected
		switch {
		case errors.As(err, &rejected):
			// The worker has no such shell: it ended, or this is another
			// worker than the one the viewer was attached to.
			frame.Offset, frame.Gone = s.after, true
			s.finished = true
		case err != nil:
			// The connection failed. That is not an end of output: the body
			// is cut, and the viewer attaches again.
			return server.TerminalChunk{Err: fmt.Errorf("read the session terminal: %w", err)}, true
		default:
			data, err := base64.StdEncoding.DecodeString(answer.Data)
			if err != nil {
				return server.TerminalChunk{Err: fmt.Errorf("decode session terminal output: %w", err)}, true
			}
			if len(data) == 0 && !answer.Exited && !answer.Reset {
				// The worker's wait for output ended with none; ask again.
				s.after = answer.Offset
				continue
			}
			frame.Offset, frame.Data, frame.Reset = answer.Offset, answer.Data, answer.Reset
			s.after = answer.Offset + uint64(len(data))
			if answer.Exited {
				code := answer.ExitCode
				frame.Exited = &code
				s.finished = true
			}
		}
		line, err := json.Marshal(frame)
		if err != nil {
			return server.TerminalChunk{Err: err}, true
		}
		return server.TerminalChunk{Bytes: append(line, '\n')}, true
	}
}

func (s *sessionTerminalStream) Close() {
	s.closing.Do(func() {
		s.stop()
		s.relay.Close()
		s.state.sessionTerminalLinkRelease(s.terminalID, s.link)
	})
}

// ViewerSessionTerminalInput types into the session's terminal or resizes it.
func (r *RuntimeState) ViewerSessionTerminalInput(ctx context.Context, sessionID, terminalID string, input client.TerminalInput, identity server.SessionTerminalInputIdentity) error {
	request := core.RelayRequestSessionTerminal{TerminalID: terminalID}
	switch input := input.(type) {
	case client.TerminalInputBytes:
		request.Operation = core.RelaySessionTerminalWrite
		request.Data = base64.StdEncoding.EncodeToString(input.Bytes)
		request.InputAttachment = identity.Attachment
		request.InputSequence = identity.Sequence
	case client.TerminalInputResize:
		request.Operation = core.RelaySessionTerminalResize
		request.Cols, request.Rows = input.Cols, input.Rows
	}
	link := r.sessionTerminalLinkAcquire(sessionID, terminalID)
	defer r.sessionTerminalLinkRelease(terminalID, link)
	return r.sessionTerminalSend(ctx, link, request)
}

// ViewerEndSessionTerminal ends the session terminal's shell.
func (r *RuntimeState) ViewerEndSessionTerminal(ctx context.Context, sessionID, terminalID string) error {
	link := r.sessionTerminalLinkAcquire(sessionID, terminalID)
	defer r.sessionTerminalLinkRelease(terminalID, link)
	return r.sessionTerminalSend(ctx, link, core.RelayRequestSessionTerminal{
		Operation:  core.RelaySessionTerminalClose,
		TerminalID: terminalID,
	})
}
