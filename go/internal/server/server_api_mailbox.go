// Port of mj-server/src/server/api/mailbox.rs.

package server

import (
	"context"
	"net/http"
)

const (
	maxEventKeyBytes  = 512
	maxEventTextBytes = 64 * 1024
)

// enqueueEvent is `POST /api/v1/sessions/{session_id}/events`: it accepts a
// mailbox event and answers 202 with a MailboxEventResponse. Extractors:
// Path<String>, Json<MailboxEventRequest> (deny_unknown_fields).
func enqueueEvent(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/mailbox.rs enqueue_event")
}

// sendMessage is `POST /api/v1/sessions/{session_id}/message`: it delivers a
// message to a session and answers with a SessionMessageResponse. Extractors:
// Path<String>, Json<SessionMessageRequest> (deny_unknown_fields).
func sendMessage(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/mailbox.rs send_message")
}
