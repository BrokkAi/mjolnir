// Port of mj-server/src/server/handlers.rs.
//
// The viewer's own routes (everything outside `/api/v1`): sign-in, the
// snapshot and conversation reads, attachment upload, the action POST and the
// preflights. Each handler is a Handler; its doc names the axum extractors the
// Rust signature takes, which the body decodes itself.

package server

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// loginRequest is the body of `POST /auth/session` (the six-digit code). Rust:
// deny_unknown_fields.
type loginRequest struct {
	Code string `json:"code"`
}

// loginQuery is the query of `GET /auth/login` (a QR login token). Rust:
// deny_unknown_fields.
type loginQuery struct {
	Token string `json:"token"`
}

// createSessionFromQuery signs a viewer in with a login token. Extractors:
// Query<LoginQuery>.
func createSessionFromQuery(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	query, err := ExtractQuery[loginQuery](r, true)
	if err != nil {
		return nil, err
	}
	if !constantTimeEq([]byte(state.loginToken), []byte(strings.TrimSpace(query.Token))) {
		return nil, apiErrorUnauthorized()
	}
	response, err := issueSessionCookie(state, http.StatusSeeOther)
	if err != nil {
		return nil, err
	}
	response.Header.Set("Location", "/")
	response.Header.Set("Cache-Control", "no-store")
	return response, nil
}

// createSession signs a viewer in with the six-digit code. Extractors:
// Json<LoginRequest>.
func createSession(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[loginRequest](r, true)
	if err != nil {
		return nil, err
	}
	if codeLocked(state) {
		return nil, newApiErrorf(http.StatusTooManyRequests, "too many incorrect codes; wait and try again")
	}
	if !constantTimeEq([]byte(state.viewerCode), []byte(strings.TrimSpace(request.Code))) {
		recordCodeFailure(state)
		return nil, apiErrorUnauthorized()
	}
	resetCodeFailures(state)
	return issueSessionCookie(state, http.StatusNoContent)
}

func issueSessionCookie(state *serverState, status int) (*Response, error) {
	viewer, err := generateViewerID()
	if err != nil {
		return nil, newApiError(http.StatusInternalServerError, "cookie creation failed") //l10n:ignore an in-process random-number failure, not something a person acts on; the log has the cause
	}
	policy := "phone"
	if state.sessionTTL == 0 {
		policy = "session"
	}
	cookie, err := viewerSessionCookie(state, policy+":"+viewer, nowUnix())
	if err != nil {
		return nil, err
	}
	response := StatusResponse(status)
	response.Header.Set("Set-Cookie", cookie)
	return response, nil
}

// sessionStatus answers whether this browser holds a valid viewer cookie. The
// page asks before it loads anything protected, so a signed-out load shows
// the login form without a failed request in the console. It answers 200
// either way and neither issues nor renews a cookie. Extractors: HeaderMap.
func sessionStatus(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	_, err := authenticatedViewer(state, r.Header)
	response := JSONResponse(http.StatusOK, map[string]bool{"signed_in": err == nil})
	response.Header.Set("Cache-Control", "no-store")
	return response, nil
}

// clearSession signs the viewer out. Extractors: HeaderMap.
func clearSession(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	if err := revokeViewer(ctx, state, r.Header); err != nil {
		// Keep the cookie so retrying logout can persist the same revocation.
		return nil, err
	}
	response := StatusResponse(http.StatusNoContent)
	response.Header.Set("Set-Cookie", clearCookieHeader(state.secureCookie))
	return response, nil
}

// snapshot is `GET /api/v1/snapshot`.
func snapshot(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	projection, err := func() (jsonvalue.Object, error) {
		views, err := state.browser.Views(nil)
		if err != nil {
			return nil, err
		}
		return wireSnapshot(views.Current, &views.Cursor, core.EpochMillis(), requestLocalizer(ctx))
	}()
	if err != nil {
		slog.Error("could not project browser snapshot", "error", err.Error())
		return nil, newApiError(http.StatusInternalServerError, "could not create viewer snapshot") //l10n:ignore an internal failure that deliberately tells a browser only which step failed
	}
	response, err := valueResponse(http.StatusOK, projection)
	if err != nil {
		slog.Error("could not project browser snapshot", "error", err.Error())
		return nil, newApiError(http.StatusInternalServerError, "could not create viewer snapshot") //l10n:ignore an internal failure that deliberately tells a browser only which step failed
	}
	response.Header.Set("Cache-Control", "no-store")
	return response, nil
}

// valueResponse is `Json<serde_json::Value>`: the value as serde_json writes
// it.
func valueResponse(status int, value jsonvalue.Object) (*Response, error) {
	body, err := jsonvalue.Marshal(value)
	if err != nil {
		return nil, err
	}
	return BytesResponse(status, "application/json", body), nil
}

// rowUpdatedAt is the instant of a row's updated_at. The store writes it both
// as whole seconds with `Z` and with chrono's variable fractional precision and
// `+00:00`, so the text does not sort chronologically. An unreadable value
// reads as the zero time.
func rowUpdatedAt(row *ViewerSession) time.Time {
	at, _ := core.ParseChronoDateTime(row.UpdatedAt)
	return at
}

type suspendedCursor struct {
	Scope       string `json:"scope"`
	UpdatedAtNs int64  `json:"updated_at_ns"`
	ID          string `json:"id"`
}

func suspendedKey(scope string, row *ViewerSession) suspendedCursor {
	var updated int64
	if at := rowUpdatedAt(row); !at.IsZero() {
		updated = at.UnixNano()
	}
	return suspendedCursor{Scope: scope, UpdatedAtNs: updated, ID: row.ID}
}
func compareSuspendedKey(a, b suspendedCursor) int {
	if c := cmp.Compare(b.UpdatedAtNs, a.UpdatedAtNs); c != 0 {
		return c
	}
	return strings.Compare(a.ID, b.ID)
}

type childCursor struct {
	Scope string `json:"scope"`
	Stamp int64  `json:"stamp"`
	Title string `json:"title"`
	ID    string `json:"id"`
}

// rowCreatedAt is when the session was created; zero when the row has no
// readable creation time.
func rowCreatedAt(row *ViewerSession) time.Time {
	at, _ := core.ParseChronoDateTime(row.CreatedAt)
	return at
}

// childKey orders sessions like the web Workspaces list: the newest message
// first, a session without one by its creation time, then title and id.
// Attention does not move a row.
func childKey(scope string, row *ViewerSession) childCursor {
	var stamp int64
	if row.LastMessageAtMs != nil {
		stamp = *row.LastMessageAtMs
	} else if at := rowCreatedAt(row); !at.IsZero() {
		stamp = at.UnixMilli()
	}
	return childCursor{Scope: scope, Stamp: stamp, Title: row.Title, ID: row.ID}
}
func compareChildKey(a, b childCursor) int {
	if a.Stamp > b.Stamp {
		return -1
	}
	if a.Stamp < b.Stamp {
		return 1
	}
	if c := strings.Compare(a.Title, b.Title); c != 0 {
		return c
	}
	return strings.Compare(a.ID, b.ID)
}

// viewerSuspendedMatchesSearch is whether the session, as a reader of
// language reads it in its row and its detail (shownIn), holds needle.
func viewerSuspendedMatchesSearch(session *ViewerSession, needle string, language l10n.Localizer) bool {
	shown := session.shownIn(language, false)
	row := &shown
	matches := func(value string) bool { return strings.Contains(strings.ToLower(value), needle) }
	for _, value := range []string{row.Title, row.ID, row.ProjectLabel, row.DisplayLocation, row.TargetID, string(row.Lifecycle), row.State, row.Activity} {
		if matches(value) {
			return true
		}
	}
	for _, value := range []*string{row.QuestionMessage, row.LaunchError, row.StorageProblem} {
		if value != nil && matches(*value) {
			return true
		}
	}
	if row.MoveRecovery != nil && row.MoveRecovery.FailureNotice != nil && matches(*row.MoveRecovery.FailureNotice) {
		return true
	}
	if row.NotificationCard != nil {
		for _, entry := range row.NotificationCard.Entries {
			if found, ok := entry.Message.(core.EntryMessageFound); ok && matches(found.Value) {
				return true
			}
		}
	}
	if row.Operation != nil {
		if matches(string(row.Operation.Kind)) {
			return true
		}
		for _, stage := range row.Operation.Stages {
			if matches(stage.Label) {
				return true
			}
		}
	}
	for _, line := range row.Preview {
		if matches(line) {
			return true
		}
	}
	return false
}

func viewerSearchMatches(row *ViewerSession, needle string) bool {
	matches := func(value string) bool { return strings.Contains(strings.ToLower(value), needle) }
	label := row.Title
	if label == "" {
		label = row.ID
	}
	project := row.ProjectLabel
	if project == "" {
		project = row.DisplayLocation
	}
	for _, value := range []string{row.Title, row.ID, row.ProjectLabel, row.DisplayLocation, row.TargetID, label + " " + project + " · " + row.TargetID} {
		if matches(value) {
			return true
		}
	}
	return false
}

// viewerSessions returns a page from the complete browser view.
func viewerSessions(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	q := r.URL.Query()
	for key, values := range q {
		if !slices.Contains([]string{"scope", "workspace_id", "parent_id", "child_kind", "q", "limit", "cursor"}, key) || len(values) != 1 {
			return nil, newApiError(http.StatusBadRequest, "invalid query parameter") //l10n:ignore internal API query or server failure
		}
	}
	scope, parentID, kind := q.Get("scope"), q.Get("parent_id"), q.Get("child_kind")
	isRootCatalog := scope == "suspended" || scope == "stopped"
	isSearch := scope == "search"
	trimmedSearch := strings.TrimSpace(q.Get("q"))
	if (!isRootCatalog && !isSearch && scope != "children") || (scope == "children" && parentID == "") || (kind != "" && kind != "subagent" && kind != "reviewer") || ((isRootCatalog || isSearch) && (parentID != "" || kind != "")) || (isSearch && trimmedSearch == "") || (scope == "children" && (q.Get("workspace_id") != "" || q.Get("q") != "")) {
		return nil, newApiError(http.StatusBadRequest, "invalid viewer sessions query") //l10n:ignore internal API query or server failure
	}
	if scope == "children" {
		if err := validatePublicID(parentID); err != nil {
			return nil, err
		}
	}
	workspaceID := q.Get("workspace_id")
	limit := 50
	if q.Has("limit") {
		n, err := strconv.Atoi(q.Get("limit"))
		if err != nil || n <= 0 {
			return nil, newApiError(http.StatusBadRequest, "invalid pagination") //l10n:ignore internal API query or server failure
		}
		limit = min(n, 200)
	}
	var suspendedAfter suspendedCursor
	var childAfter childCursor
	hasCursor := q.Has("cursor")
	if hasCursor {
		decoded, err := base64.RawURLEncoding.DecodeString(q.Get("cursor"))
		if err != nil {
			return nil, newApiError(http.StatusBadRequest, "invalid pagination") //l10n:ignore internal API query or server failure
		}
		if isRootCatalog {
			err = json.Unmarshal(decoded, &suspendedAfter)
			if err != nil || suspendedAfter.Scope != scope || suspendedAfter.ID == "" {
				return nil, newApiError(http.StatusBadRequest, "invalid pagination") //l10n:ignore internal API query or server failure
			}
		} else {
			err = json.Unmarshal(decoded, &childAfter)
			if err != nil || childAfter.Scope != scope || childAfter.ID == "" {
				return nil, newApiError(http.StatusBadRequest, "invalid pagination") //l10n:ignore internal API query or server failure
			}
		}
	}
	snapshot, err := currentViewerSnapshot(state)
	if err != nil {
		return nil, err
	}
	language := requestLocalizer(ctx)
	rows := []*ViewerSession{}
	var feedScope browserFeedScope
	includeExcludedChildren := false
	if isRootCatalog {
		search := strings.ToLower(q.Get("q"))
		includeExcludedChildren = scope == "stopped" && search != ""
		if includeExcludedChildren {
			feedScope = browserFeedScopeOf(snapshot)
		}
		for row := range snapshot.Sessions.Iter() {
			if workspaceID != "" && row.WorkspaceID != workspaceID {
				continue
			}
			include := viewerSuspendedRow(row)
			if scope == "stopped" {
				include = viewerStoppedRoot(row)
			}
			if include {
				if search == "" || viewerSuspendedMatchesSearch(row, search, language) {
					rows = append(rows, row)
				}
				continue
			}
			if includeExcludedChildren && row.SubagentParentID != nil && !feedScope.includes(row.ID) && viewerSuspendedMatchesSearch(row, search, language) {
				rows = append(rows, row)
			}
		}
		slices.SortFunc(rows, func(a, b *ViewerSession) int {
			return compareSuspendedKey(suspendedKey(scope, a), suspendedKey(scope, b))
		})
	} else if isSearch {
		search := strings.ToLower(trimmedSearch)
		feedScope := browserFeedScopeOf(snapshot)
		for row := range snapshot.Sessions.Iter() {
			if feedScope.includes(row.ID) || (workspaceID != "" && row.WorkspaceID != workspaceID) || !viewerSearchMatches(row, search) {
				continue
			}
			rows = append(rows, row)
		}
		slices.SortFunc(rows, func(a, b *ViewerSession) int { return compareChildKey(childKey(scope, a), childKey(scope, b)) })
	} else {
		parent, ok := snapshot.Sessions.Get(parentID)
		if !ok {
			return nil, apiErrorNotFound(language.T("Session not found"))
		}
		reviewerSet := make(map[string]struct{}, len(parent.ReviewerSessionIDs))
		for _, id := range parent.ReviewerSessionIDs {
			reviewerSet[id] = struct{}{}
		}
		// Clients render the children the live feed carries; like scope=search,
		// return only the ones it omits so no page is spent on duplicates.
		feedScope := browserFeedScopeOf(snapshot)
		for _, id := range parent.SubagentSessionIDs {
			_, reviewer := reviewerSet[id]
			if (kind == "reviewer" && !reviewer) || (kind == "subagent" && reviewer) || feedScope.includes(id) {
				continue
			}
			if row, ok := snapshot.Sessions.Get(id); ok {
				rows = append(rows, row)
			}
		}
		slices.SortFunc(rows, func(a, b *ViewerSession) int { return compareChildKey(childKey(scope, a), childKey(scope, b)) })
	}
	total := len(rows)
	if hasCursor {
		rows = slices.DeleteFunc(rows, func(row *ViewerSession) bool {
			if isRootCatalog {
				return compareSuspendedKey(suspendedKey(scope, row), suspendedAfter) <= 0
			}
			return compareChildKey(childKey(scope, row), childAfter) <= 0
		})
	}
	hasMore := len(rows) > limit
	page := rows[:min(limit, len(rows))]
	// `total`, `has_more`, and `next_cursor` describe direct matches only. For
	// filtered `scope=stopped`, append each selected hit's connected excluded
	// ancestor chain as context on the same page so matching children never
	// render as orphans while keeping expansion bounded by limit * depth.
	emit := page
	if includeExcludedChildren {
		emitted := make(map[string]struct{}, len(page))
		for _, row := range page {
			emitted[row.ID] = struct{}{}
		}
		emit = make([]*ViewerSession, len(page))
		copy(emit, page)
		for _, row := range page {
			if row.SubagentParentID == nil {
				continue
			}
			visited := map[string]struct{}{row.ID: {}}
			parentID := row.SubagentParentID
			for parentID != nil {
				if _, cycle := visited[*parentID]; cycle {
					break
				}
				visited[*parentID] = struct{}{}
				parent, ok := snapshot.Sessions.Get(*parentID)
				if !ok || (workspaceID != "" && parent.WorkspaceID != workspaceID) {
					break
				}
				if !feedScope.includes(parent.ID) {
					if _, dup := emitted[parent.ID]; !dup {
						emitted[parent.ID] = struct{}{}
						emit = append(emit, parent)
					}
				}
				parentID = parent.SubagentParentID
			}
		}
	}
	projected := make([]any, 0, len(emit))
	interned := map[string]any{}
	for _, row := range emit {
		wire, err := WireRowOf(row, language)
		if err != nil {
			return nil, err
		}
		projected = append(projected, wire.Row)
		for key, value := range wire.Interned {
			interned[key] = value
		}
	}
	body := jsonvalue.Object{{Key: "sessions", Value: projected}, {Key: "interned", Value: jsonvalue.ObjectOf(interned)}, {Key: "total", Value: total}, {Key: "has_more", Value: hasMore}}
	if hasMore {
		var key any
		if isRootCatalog {
			key = suspendedKey(scope, page[len(page)-1])
		} else {
			key = childKey(scope, page[len(page)-1])
		}
		encoded, err := json.Marshal(key)
		if err != nil {
			return nil, err
		}
		body.Set("next_cursor", base64.RawURLEncoding.EncodeToString(encoded))
	}
	response, err := valueResponse(http.StatusOK, body)
	if err != nil {
		return nil, err
	}
	response.Header.Set("Cache-Control", "no-store")
	return response, nil
}

// sessionRow is `GET /api/v1/sessions/{session_id}/row`: one session's detail row.
// Extractors: Path<String>.
func sessionRow(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("session_id")
	if err := validatePublicID(sessionID); err != nil {
		return nil, err
	}
	// The SSE stream may already have sent a newer view than the API
	// waiter's watch has observed. Serve detail from the same history as SSE.
	snapshot, err := currentViewerSnapshot(state)
	if err != nil {
		return nil, err
	}
	session, ok := snapshot.Sessions.Get(sessionID)
	if !ok {
		response := JSONResponse(http.StatusNotFound, map[string]string{"error": requestLocalizer(ctx).T("session not found")})
		response.Header.Set("Cache-Control", "no-store")
		return response, nil
	}
	row, err := wireDetailRow(session, requestLocalizer(ctx))
	if err != nil {
		slog.Error("could not project browser detail row", "error", err.Error(), "session_id", sessionID)
		return nil, newApiError(http.StatusInternalServerError, "could not read viewer session") //l10n:ignore an internal failure that deliberately tells a browser only which step failed
	}
	response, err := valueResponse(http.StatusOK, jsonvalue.Object{
		{Key: "revision", Value: snapshot.Revision},
		{Key: "row", Value: row},
	})
	if err != nil {
		slog.Error("could not project browser detail row", "error", err.Error(), "session_id", sessionID)
		return nil, newApiError(http.StatusInternalServerError, "could not read viewer session") //l10n:ignore an internal failure that deliberately tells a browser only which step failed
	}
	response.Header.Set("Cache-Control", "no-store")
	return response, nil
}

// notificationMessageQuery is the identity a card captured: the session it
// opens, the pending request ids (comma separated) and the question message
// id. The answer is for exactly this identity or a conflict, so text is never
// shown under another's card. Rust: deny_unknown_fields.
type notificationMessageQuery struct {
	MessageID  *string `json:"message_id"`
	Through    *uint64 `json:"through"`
	Holder     *string `json:"holder"`
	RequestID  *string `json:"request_id"`
	RaisedAtMs *int64  `json:"raised_at_ms"`
}

// notificationMessage reads only the item explicitly selected from the current
// published card. Extractors: Path<String>, Query<NotificationMessageQuery>.
func notificationMessage(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("session_id")
	expected, err := ExtractQuery[notificationMessageQuery](r, true)
	if err != nil {
		return nil, err
	}
	if err := validatePublicID(sessionID); err != nil {
		return nil, err
	}
	const (
		byMessage = iota
		byCompletion
		byForm
	)
	var selector int
	switch {
	case expected.MessageID != nil && expected.Through == nil && expected.Holder == nil && expected.RequestID == nil && expected.RaisedAtMs == nil:
		selector = byMessage
	case expected.MessageID == nil && expected.Through != nil && expected.Holder == nil && expected.RequestID == nil && expected.RaisedAtMs == nil:
		selector = byCompletion
	case expected.MessageID == nil && expected.Through == nil && expected.Holder != nil && expected.RequestID != nil && expected.RaisedAtMs != nil:
		selector = byForm
	default:
		return nil, apiErrorBadRequestf("select a notification entry with message_id or through, or a live form with holder, request_id and raised_at_ms")
	}
	if selector == byForm {
		snapshot := state.snapshotRx.Borrow()
		view, session, err := sessionView(state, &snapshot, sessionID)
		if err != nil {
			return nil, err
		}
		l := requestLocalizer(ctx)
		message, found := func() (string, bool) {
			if card := session.NotificationCard; card != nil && card.Form != nil &&
				card.ItemDestination(sessionID, len(card.Entries)) == *expected.Holder &&
				card.Form.RequestID == *expected.RequestID && card.Form.RaisedAtMs == *expected.RaisedAtMs {
				return card.Form.In(l).Message, true
			}
			// Other live requests can share a session. History already carries
			// its prompt and must never satisfy a live form selector.
			for ref := range core.PriorityReferences(view.PriorityNotifications, nil) {
				if !ref.Historical && ref.SessionID == sessionID && ref.Form != nil && ref.Form.Holder == *expected.Holder && ref.Form.RequestID == *expected.RequestID && ref.Form.RaisedAtMs == *expected.RaisedAtMs {
					return ref.Form.In(l).Message, true
				}
			}
			return "", false
		}()
		if !found {
			return nil, apiErrorNotFoundf("notification form not found")
		}
		// The web viewer draws this text as it is, as readNotificationMessage's does.
		return JSONResponse(http.StatusOK, map[string]string{"session_id": *expected.Holder, "text": core.SanitizeTerminalText(message)}), nil
	}
	var entry *core.NotificationStackEntry
	{
		snapshot := state.snapshotRx.Borrow()
		view, session, err := sessionView(state, &snapshot, sessionID)
		if err != nil {
			return nil, err
		}
		matches := func(candidate *core.NotificationStackEntry) bool {
			if selector == byCompletion {
				return *expected.Through == candidate.CompletedOrdinal
			}
			message, ok := candidate.Message.(core.EntryMessageFound)
			return ok && selector == byMessage && *expected.MessageID == message.Value
		}
		// Check Priority references before the live notification card so a
		// normalized Activity through_ordinal lookup still resolves while the
		// live card entry for that completion is still EntryMessageLocating.
		for ref := range core.PriorityReferences(view.PriorityNotifications, view.PriorityActivity) {
			if ref.SessionID != sessionID || ref.Message == nil {
				continue
			}
			if selector == byMessage && ref.Message.MessageID != "" && ref.Message.MessageID == *expected.MessageID {
				entry = &core.NotificationStackEntry{Message: core.EntryMessageFound{Value: ref.Message.MessageID}}
				break
			}
			if selector == byCompletion && ref.Message.ThroughOrdinal > 0 && ref.Message.ThroughOrdinal == *expected.Through {
				entry = &core.NotificationStackEntry{Message: core.EntryMessageNone{}, CompletedOrdinal: ref.Message.ThroughOrdinal}
				break
			}
		}
		if card := session.NotificationCard; entry == nil && card != nil {
			for i := range card.Entries {
				if matches(&card.Entries[i]) {
					entry = &card.Entries[i]
					break
				}
			}
		}
		if entry == nil {
			return nil, apiErrorNotFoundf("notification entry not found")
		}
	}
	return readNotificationMessage(ctx, sessionID, func(id string) (*string, error) {
		switch message := entry.Message.(type) {
		case core.EntryMessageFound:
			return readNotificationItem(id, message.Value)
		case core.EntryMessageNone:
			return readNotificationCompletion(id, entry.CompletedOrdinal)
		case core.EntryMessageLocating:
			return nil, nil
		default:
			panic(fmt.Sprintf("unclassified entry message %T", message))
		}
	})
}

func readNotificationCompletion(sessionID string, through uint64) (*string, error) {
	item, err := store.LoadMaterializedAgentItemThrough(sessionID, through)
	if err != nil || item == nil {
		return nil, err
	}
	text, ok := core.MaterializedAgentMessageText([]core.TranscriptItem{*item}, item.StableID)
	if !ok {
		return nil, nil
	}
	return &text, nil
}

func readNotificationItem(sessionID, target string) (*string, error) {
	item, err := store.LoadMaterializedTranscriptItem(sessionID, target)
	if err != nil || item == nil {
		return nil, err
	}
	text, ok := core.MaterializedAgentMessageText([]core.TranscriptItem{*item}, target)
	if !ok {
		return nil, nil
	}
	return &text, nil
}

// readNotificationMessage runs the blocking read off the request goroutine.
func readNotificationMessage(ctx context.Context, sessionID string, read func(sessionID string) (*string, error)) (*Response, error) {
	text, err := read(sessionID)
	if err != nil {
		slog.Error("could not read the notification message", "error", err.Error(), "session_id", sessionID)
		return nil, newApiErrorf(http.StatusInternalServerError, "could not read the notification message")
	}
	// The web viewer draws this text as it is.
	if text != nil {
		drawn := core.SanitizeTerminalText(*text)
		text = &drawn
	}
	response := JSONResponse(http.StatusOK, struct {
		SessionID string  `json:"session_id"`
		Text      *string `json:"text"`
	}{sessionID, text})
	response.Header.Set("Cache-Control", "no-store")
	return response, nil
}

// uploadAttachmentQuery is the query of the attachment upload. It does not
// deny unknown fields.
type uploadAttachmentQuery struct {
	Mode *string `json:"mode" serde:"default"`
}

// uploadedAttachment is what an upload answers: serde's untagged enum, so the
// wire form is either a ViewerPromptImage as it is, or `{"file": ...}`.
//
//sumtype:decl
type uploadedAttachment interface {
	isUploadedAttachment()
}

// uploadedAttachmentImage serializes as the ViewerPromptImage itself.
type uploadedAttachmentImage struct{ Image ViewerPromptImage }

// uploadedAttachmentFile serializes as `{"file": ...}`.
type uploadedAttachmentFile struct {
	File core.FileAttachmentRef `json:"file"`
}

func (uploadedAttachmentImage) isUploadedAttachment() {}
func (uploadedAttachmentFile) isUploadedAttachment()  {}

// MarshalJSON writes the image untagged.
func (a uploadedAttachmentImage) MarshalJSON() ([]byte, error) {
	return core.SerdeJSON(a.Image)
}

// uploadAttachment stages a raw attachment and returns the reference the
// prompt needs. Extractors: Path<String>, Query<UploadAttachmentQuery>, the
// raw Request body (limit maxAttachmentUploadBytes).
func uploadAttachment(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("session_id")
	query, err := ExtractQuery[uploadAttachmentQuery](r, false)
	if err != nil {
		return nil, err
	}
	var imageMode bool
	switch {
	case query.Mode == nil || *query.Mode == "image":
		imageMode = true
	case *query.Mode == "file":
		imageMode = false
	default:
		return nil, apiErrorBadRequestf("unsupported attachment upload mode")
	}
	if err := validatePublicID(sessionID); err != nil {
		return nil, err
	}
	// The terminal stages attachments even while a worker is starting, before
	// the viewer projection can advertise the harness's image capability.
	if !loopbackAuthenticated(state, r.Header) {
		snapshot := state.snapshotRx.Borrow()
		_, session, err := sessionView(state, &snapshot, sessionID)
		if err != nil {
			return nil, err
		}
		if imageMode && !session.PromptImagesSupported {
			return nil, apiErrorBadRequestf("this session does not support image prompts")
		}
	}
	if !imageMode {
		r = withBodyLimit(r, bodyLimitValue{limit: core.MaxFileBytes})
	}
	body, err := ExtractBytes(r)
	if err != nil {
		var rejection *Rejection
		if !imageMode && errors.As(err, &rejection) && rejection.Status == http.StatusRequestEntityTooLarge {
			return nil, newApiErrorf(http.StatusRequestEntityTooLarge, "file is too large; files must be 5 MiB or smaller")
		}
		return nil, err
	}
	var result uploadedAttachment
	if imageMode {
		image, err := uploadImageAttachment(ctx, sessionID, body)
		if err != nil {
			return nil, err
		}
		result = uploadedAttachmentImage{Image: image}
	} else {
		file, err := uploadFileAttachment(ctx, sessionID, r.Header, body)
		if err != nil {
			return nil, err
		}
		result = uploadedAttachmentFile{File: file}
	}
	return JSONResponse(http.StatusOK, result), nil
}

func uploadFileAttachment(ctx context.Context, sessionID string, headers http.Header, body []byte) (core.FileAttachmentRef, error) {
	filename := "attachment"
	if value := headers.Values("X-Mjolnir-Filename"); len(value) > 0 {
		decoded, ok := percentDecodeUTF8(value[0])
		if !ok {
			return core.FileAttachmentRef{}, apiErrorBadRequestf("the attachment filename must be valid UTF-8")
		}
		if strings.TrimSpace(decoded) != "" {
			filename = decoded
		}
	}
	mimeType := "application/octet-stream"
	if value := headers.Values("Content-Type"); len(value) > 0 && visibleASCII(value[0]) {
		first, _, _ := strings.Cut(value[0], ";")
		if parsed, ok := parseMimeEssence(strings.TrimSpace(first)); ok {
			mimeType = parsed
		}
	}
	storeError := func() error {
		return newApiErrorf(http.StatusInternalServerError, "could not store the file attachment")
	}
	reference, err := core.NewFileAttachmentRef(body, filename, mimeType)
	if err != nil {
		return core.FileAttachmentRef{}, apiErrorBadRequest(err.Error())
	}
	attachments, err := core.AttachmentStoreController(sessionID)
	if err != nil {
		return core.FileAttachmentRef{}, storeError()
	}
	if err := attachments.InstallFile(&reference, body); err != nil {
		return core.FileAttachmentRef{}, storeError()
	}
	return reference, nil
}

// percentDecodeUTF8 is `percent_encoding::percent_decode(..).decode_utf8()`:
// each `%XX` becomes its byte, a `%` that is not followed by two hex digits
// stays as it is, and the result must be UTF-8.
func percentDecodeUTF8(text string) (string, bool) {
	decoded := make([]byte, 0, len(text))
	for i := 0; i < len(text); i++ {
		if text[i] == '%' && i+2 < len(text) && isHex(text[i+1]) && isHex(text[i+2]) {
			decoded = append(decoded, unhex(text[i+1])<<4|unhex(text[i+2]))
			i += 2
			continue
		}
		decoded = append(decoded, text[i])
	}
	if !utf8.Valid(decoded) {
		return "", false
	}
	return string(decoded), true
}

// parseMimeEssence is `value.parse::<mime::Mime>()` for a value without
// parameters, refusing a wildcard type or subtype, and the lowercase text the
// parsed type prints as. Over 128 bytes is refused first, as the handler does.
func parseMimeEssence(value string) (string, bool) {
	if len(value) > 128 {
		return "", false
	}
	mimeType, subtype, ok := strings.Cut(value, "/")
	if !ok || mimeType == "" || subtype == "" || strings.Contains(subtype, "/") {
		return "", false
	}
	token := func(part string) bool {
		for i := 0; i < len(part); i++ {
			c := part[i]
			switch {
			case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
			case strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0:
			default:
				return false
			}
		}
		return true
	}
	if !token(mimeType) || !token(subtype) || mimeType == "*" || subtype == "*" {
		return "", false
	}
	return strings.ToLower(value), true
}

func uploadImageAttachment(ctx context.Context, sessionID string, body []byte) (ViewerPromptImage, error) {
	if len(body) == 0 {
		return ViewerPromptImage{}, apiErrorBadRequestf("image upload must not be empty")
	}
	optimized, err := client.OptimizeImage(body)
	if err != nil {
		return ViewerPromptImage{}, apiErrorBadRequestf("unsupported image format or image could not be decoded")
	}
	if len(optimized.Bytes) == 0 || len(optimized.Bytes) > core.MaxImageBytes {
		return ViewerPromptImage{}, newApiError(http.StatusInternalServerError, "the image optimizer returned an invalid image size") //l10n:ignore an internal invariant, not something a person acts on
	}
	reference, err := core.NewAttachmentRef(optimized.Bytes, optimized.MimeType, optimized.Width, optimized.Height)
	if err != nil {
		return ViewerPromptImage{}, newApiError(http.StatusInternalServerError, "could not create image attachment") //l10n:ignore an internal failure that deliberately tells a browser only which step failed
	}
	attachments, err := core.AttachmentStoreController(sessionID)
	if err != nil {
		return ViewerPromptImage{}, newApiErrorf(http.StatusInternalServerError, "could not open the image attachment store")
	}
	if err := attachments.Install(&reference, optimized.Bytes); err != nil {
		return ViewerPromptImage{}, newApiErrorf(http.StatusInternalServerError, "could not store the image attachment")
	}
	return ViewerPromptImage{
		DataBase64: "",
		MimeType:   reference.MimeType,
		Width:      reference.Width,
		Height:     reference.Height,
		Attachment: &reference,
	}, nil
}

// action hands one validated action to the controller and answers as soon as
// the controller accepts it. Waiting for completion would hold the request
// open for the whole of a provision, resume or close, which mobile networks
// end long before the work does, reporting failure for an action that is in
// fact still running. Extractors: Json<serde_json::Value> (body limit
// maxPromptBodyBytes), decoded with DecodeControllerAction after the
// validation the Rust handler does on the raw value.
func action(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	data, err := ExtractJSONBody(r)
	if err != nil {
		return nil, err
	}
	if err := core.SerdeJSONValueError(data); err != nil {
		return nil, JSONSyntaxRejection(err)
	}
	var members map[string]json.RawMessage
	if json.Unmarshal(data, &members) == nil {
		var name string
		if raw, ok := members["action"]; ok && json.Unmarshal(raw, &name) == nil && name == "set-container-settings" {
			_, hasCPUs := members["cpus"]
			_, hasMemory := members["memory"]
			if hasCPUs || hasMemory {
				return nil, apiErrorBadRequestf("Container settings now take resource_allocation (whole CPUs and memory bytes); reload the page or update the script.")
			}
		}
	}
	decoded, err := DecodeControllerAction(data)
	if err != nil {
		return nil, apiErrorBadRequest(err.Error())
	}
	committed := false
	var autoPrimarySelection *SubagentSelection
	if created, ok := decoded.(ControllerActionNew); ok {
		launch, err := state.sessionLaunch(ctx)
		if err != nil {
			return nil, apiErrorFromFailure(ApiFailureFromError(ctx, err))
		}
		preparation, stop := state.createPreparation(ctx)
		defer stop()
		created.Preparation = preparation
		created.LaunchConfig = launch.Config
		created.RememberLaunchChoices = true
		if created.ProfileID == "" {
			backend := launch.Backend
			if backend == nil {
				return nil, apiErrorControllerUnavailable()
			}
			subagents, err := backend.SubagentConfig(ctx)
			if err != nil {
				return nil, newApiError(http.StatusServiceUnavailable, err.Error())
			}
			if !subagents.PrimaryConfigured() {
				return nil, apiErrorBadRequestf("primary auto-selection is not configured; set [subagents] primary in config.toml or choose an explicit profile")
			}
			selection, err := ResolvePrimarySessionSelection(ctx, NewSessionHost(created.TargetID, created.BundleID, created.ProjectDirectory, created.AdditionalMounts, created.NoGithubCredentials), backend, nil, subagents.PrimaryChoices(), created.Subagents)
			if err != nil {
				return nil, apiErrorFromFailure(ApiFailureFromError(ctx, err))
			}
			created.ProfileID = selection.ProfileID
			created.ExpectedHarness = &selection.SelectedHarness
			created.DelegationFallback = selection.DelegationFallback
			autoPrimarySelection = &selection
			defer func() {
				if !committed {
					selection.Reservation.CommitSession(nil)
				}
			}()
		}
		if err := launch.validate(ctx, created); err != nil {
			return nil, err
		}
		decoded = created
	} else if err := validateActionLive(ctx, state, decoded); err != nil {
		return nil, err
	}
	if subscribed, ok := decoded.(ControllerActionPushSubscribe); ok {
		subscribed.Language = requestLocalizer(ctx).Language()
		decoded = subscribed
	}
	if renewed, ok := decoded.(ControllerActionPushRenew); ok {
		renewed.Language = requestLocalizer(ctx).Language()
		decoded = renewed
	}
	if action, ok := decoded.(ControllerActionAskDecisionQuestion); ok {
		return askDecisionQuestionAction(ctx, state, action)
	}
	if action, ok := decoded.(ControllerActionRespondDecision); ok {
		return respondDecisionAction(ctx, state, action)
	}
	if action, ok := decoded.(ControllerActionPriorityAction); ok {
		return dashboardMutation(ctx, state, "priority action", func(ctx context.Context, backend DashboardBackend) (*Response, error) {
			result, err := backend.PriorityAction(ctx, action.PriorityAction)
			if err != nil {
				return nil, err
			}
			return JSONResponse(http.StatusOK, result), nil
		})
	}
	if settings, ok := decoded.(ControllerActionSetContainerSettings); ok {
		backend, err := viewerBackend(state)
		if err != nil {
			return nil, err
		}
		result, err := backend.SetContainerSettings(ctx, settings.SessionID, settings.ResourceAllocation, settings.Mounts)
		if err != nil {
			return nil, err
		}
		if result.Failed {
			if rejection := result.Err.rejection(); rejection != nil {
				return nil, rejection
			}
			return nil, apiErrorControllerUnavailable()
		}
		if result.Value != nil {
			return JSONResponse(http.StatusOK, result.Value), nil
		}
		return StatusResponse(http.StatusAccepted), nil
	}
	identifyRawProject(&decoded)
	decoded, err = decodePromptAttachmentsOffTask(ctx, decoded)
	if err != nil {
		return nil, err
	}
	reply, outcomeRx := async.NewOneshot[ActionOutcome]()
	if err := state.actionTx.Send(ctx, ControllerRequest{Action: decoded, Reply: reply}); err != nil {
		return nil, apiErrorControllerUnavailable()
	}
	outcome, err := outcomeRx.Recv(ctx)
	if err != nil {
		return nil, apiErrorControllerUnavailable()
	}
	if rejection := outcome.rejection(); rejection != nil {
		return nil, rejection
	}
	accepted, ok := outcome.(ActionOutcomeAccepted)
	if ok && autoPrimarySelection != nil && accepted.ID != nil && state.subagent != nil {
		sessionID := *accepted.ID
		committed = true
		autoPrimarySelection.Reservation.CommitSession(&sessionID)
		model := autoPrimarySelection.Model
		err := state.subagent.StartFollowup(ctx, sessionID, store.StartFollowup{Model: &model, Effort: autoPrimarySelection.Effort})
		if err != nil {
			slog.Warn("failed to queue selected primary model/effort after creating session",
				"session_id", sessionID, "model", model, "effort", autoPrimarySelection.Effort, "error", err.Error())
			state.subagent.PushNotice(sessionID, l10n.Msg(
				"Session created on profile %s, but applying primary model %s failed (%s). Select the model manually in the session.",
				autoPrimarySelection.ProfileID, model, err.Error()))
		}
	}
	if notice := accepted.NoticeIn(requestLocalizer(ctx)); notice != nil {
		return JSONResponse(http.StatusAccepted, map[string]string{"notice": *notice}), nil
	}
	return StatusResponse(http.StatusAccepted), nil
}

// identifyRawProject is called after request validation. Bare projects need a
// durable context id, not a saved bundle; the daemon resolves their paths on
// the selected host.
func identifyRawProject(action *ControllerAction) {
	created, ok := (*action).(ControllerActionNew)
	if !ok || created.DirectoryLaunch || created.ProjectDirectory == nil || created.BundleID != "" {
		return
	}
	created.BundleID = core.RawProjectContextID(*created.ProjectDirectory)
	*action = created
}

const (
	maxBundleSourceChars = 1024
	maxBundleSources     = 32
)

// createBundleRequest is the body of `POST /api/v1/bundles`. Rust:
// deny_unknown_fields.
type createBundleRequest struct {
	Source         *string   `json:"source"`
	Sources        *[]string `json:"sources"`
	IncludeProject bool      `json:"include_project" serde:"default"`
}

// createBundle creates a quick bundle through the controller's dedicated
// persistence path. The control loop publishes the resulting config before
// resolving `reply`, so a successful response can immediately use the
// returned bundle id in the next new-session request. Extractors: HeaderMap,
// Json<CreateBundleRequest>.
func createBundle(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[createBundleRequest](r, true)
	if err != nil {
		return nil, err
	}
	direct := loopbackAuthenticated(state, r.Header)
	var source string
	var exactSources *[]string
	switch {
	case request.Source != nil && request.Sources == nil:
		if err := validateBundleSource(*request.Source); err != nil {
			return nil, err
		}
		source = *request.Source
	case request.Source == nil && request.Sources != nil:
		if !direct {
			if len(*request.Sources) == 0 || len(*request.Sources) > maxBundleSources {
				return nil, apiErrorBadRequestf("provide between 1 and 32 repository sources")
			}
			for _, candidate := range *request.Sources {
				if err := validateBundleSource(candidate); err != nil {
					return nil, err
				}
			}
		}
		exactSources = request.Sources
	default:
		return nil, apiErrorBadRequestf("provide either source or sources, but not both")
	}
	created, err := createBundleResponse(ctx, state, source, exactSources, request.IncludeProject)
	if err != nil {
		return nil, err
	}
	created.Notice = noticesIn(created.Notices, requestLocalizer(ctx))
	return JSONResponse(http.StatusOK, created), nil
}

func validateBundleSource(source string) error {
	if strings.TrimSpace(source) == "" {
		return apiErrorBadRequestf("repository source cannot be empty")
	}
	if utf8.RuneCountInString(source) > maxBundleSourceChars {
		return apiErrorBadRequestf("repository source must contain 1024 characters or fewer")
	}
	return nil
}

func mutationAdmission(state *serverState, label string) (*core.UpgradeWork, error) {
	admission, err := state.upgradeGate.EnterUnlessDraining(label)
	if err != nil {
		return nil, apiErrorFromFailure(ApiFailureHandoff())
	}
	return admission, nil
}

// createBundleResponse hands the admission to the backend, which releases it
// when the bundle is created or refused.
func createBundleResponse(ctx context.Context, state *serverState, source string, exactSources *[]string, includeProject bool) (CreateBundleResponse, error) {
	admission, err := mutationAdmission(state, "bundle creation")
	if err != nil {
		return CreateBundleResponse{}, err
	}
	backend, err := viewerBackend(state)
	if err != nil {
		admission.Release()
		return CreateBundleResponse{}, err
	}
	result, err := backend.CreateBundle(ctx, source, exactSources, includeProject, admission)
	if err != nil {
		return CreateBundleResponse{}, err
	}
	if !result.Failed {
		return result.Value, nil
	}
	switch failure := result.Err.(type) {
	case BundleFailureRefused:
		return CreateBundleResponse{}, apiErrorWording(http.StatusBadRequest, failure.Refusal)
	case BundleFailureController:
		return CreateBundleResponse{}, newApiErrorf(http.StatusInternalServerError, "the controller could not create the bundle")
	default:
		panic(fmt.Sprintf("unclassified bundle failure %T", failure))
	}
}

// conversationQuery is the query of `GET /api/v1/conversations/{session_id}`.
type conversationQuery struct {
	AfterSeq        *uint64 `json:"after_seq"`
	PresentationKey *string `json:"presentation_key"`
}

// conversation is `GET /api/v1/conversations/{session_id}`. Extractors: Path<String>,
// Query<ConversationQuery>.
func conversation(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("session_id")
	query, err := ExtractQuery[conversationQuery](r, false)
	if err != nil {
		return nil, err
	}
	if err := validatePublicID(sessionID); err != nil {
		return nil, err
	}
	snapshot := state.snapshotRx.Borrow()
	_, session, err := sessionView(state, &snapshot, sessionID)
	if err != nil {
		return nil, err
	}
	if session.Transitioning {
		return nil, newApiErrorf(http.StatusConflict, "conversation unavailable while the session is transitioning")
	}
	conversations := state.conversationRx.Borrow()
	transcript := conversations.GetShared(sessionID)
	projectedOnDemand := false
	if transcript == nil && state.browser.ProjectConversation != nil {
		transcript, err = state.browser.ProjectConversation(ctx, sessionID)
		if err != nil {
			if errors.Is(err, context.Canceled) || core.IsRuntimeShuttingDown(err) {
				slog.Debug("could not project conversation", "error", err)
			} else {
				slog.Error("could not project conversation", "error", err)
			}
			return nil, newApiErrorf(http.StatusInternalServerError, "could not create conversation")
		}
		projectedOnDemand = transcript != nil
	}
	if transcript == nil {
		return nil, apiErrorNotFoundf("conversation unavailable")
	}
	// Presentation grouping can remove or reorder rows without moving the
	// relay cursor. A client carrying a key from the previous Rich topology
	// must replace its append-only DOM when that topology changed.
	// A one-shot on-demand projection has no prior projector state to advance
	// UpdatedSeq for in-place updates, so force a full reset.
	presentationMismatch := query.PresentationKey != nil && *query.PresentationKey != transcript.PresentationKey
	var reset bool
	if query.AfterSeq != nil {
		missingHistory := query.PresentationKey == nil && transcript.ResetThroughSeq > 0 && *query.AfterSeq <= transcript.ResetThroughSeq
		reset = projectedOnDemand || presentationMismatch || missingHistory || *query.AfterSeq < transcript.WindowStartSeq
	} else {
		reset = projectedOnDemand || presentationMismatch || transcript.Reset
	}
	response := client.WebBrowserTranscript{
		LatestSeq:       transcript.LatestSeq,
		PresentationKey: transcript.PresentationKey,
		WindowStartSeq:  transcript.WindowStartSeq,
		Reset:           reset,
	}
	// The conversation is projected once for every viewer, in English; its
	// labels and the lines the daemon recorded with their words are worded for
	// this request's reader.
	reader := requestLocalizer(ctx)
	for _, entry := range transcript.Entries {
		if reset || query.AfterSeq == nil || entry.UpdatedSeq > *query.AfterSeq {
			worded := entry.WordedIn(reader)
			response.Entries = append(response.Entries, &worded)
		}
	}
	return JSONResponse(http.StatusOK, response), nil
}

// readRequest is the body of the mark-read route. Rust: deny_unknown_fields.
type readRequest struct {
	Through uint64 `json:"through"`
}

// markConversationRead is `POST /api/v1/conversations/{session_id}/read`. Extractors:
// Path<String>, HeaderMap, Json<ReadRequest>.
func markConversationRead(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("session_id")
	request, err := ExtractJSON[readRequest](r, true)
	if err != nil {
		return nil, err
	}
	if err := validatePublicID(sessionID); err != nil {
		return nil, err
	}
	snapshot := state.snapshotRx.Borrow()
	_, session, err := sessionView(state, &snapshot, sessionID)
	if err != nil {
		return nil, err
	}
	if session.Transitioning {
		return nil, newApiErrorf(http.StatusConflict, "conversation unavailable while the session is transitioning")
	}
	clientID := viewerClientID(state, r.Header)
	if clientID == nil {
		return nil, apiErrorUnauthorized()
	}
	backend, err := viewerBackend(state)
	if err != nil {
		return nil, err
	}
	result, err := backend.MarkConversationRead(ctx, *clientID, sessionID, request.Through)
	if err != nil {
		return nil, err
	}
	if result.Failed {
		return nil, newApiErrorf(http.StatusConflict, "read receipt failed")
	}
	return StatusResponse(http.StatusNoContent), nil
}

// preflightNewRequest is the body of the new-session preflight.
type preflightNewRequest = client.NewSessionPreflightRequest

// preflightNew answers whether a new session would launch cleanly, and what
// to warn about.
//
// The same validation the action itself runs happens here, so a phone learns
// about an impossible combination while it can still change it rather than
// after it has committed. Extractors: HeaderMap, Json<PreflightNewRequest>.
func preflightNew(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[preflightNewRequest](r, false)
	if err != nil {
		return nil, err
	}
	projectValidation := request.ProjectDirectory != nil
	direct := loopbackAuthenticated(state, r.Header)
	if !direct {
		snapshot, err := currentViewerSnapshot(state)
		if err != nil {
			return nil, err
		}
		if err := ValidateNewPreflight(&request, snapshot); err != nil {
			return nil, newActionHTTPError(err)
		}
	}
	var admission *core.UpgradeWork
	if len(request.RemoteRepairs) != 0 {
		admission, err = mutationAdmission(state, "new-session preflight remote repairs")
		if err != nil {
			return nil, err
		}
	}
	backend, err := viewerBackend(state)
	if err != nil {
		admission.Release()
		return nil, err
	}
	result, err := backend.PreflightNew(ctx, request, direct, admission, state.shutdown)
	if err != nil {
		return nil, err
	}
	if !result.Failed {
		return JSONResponse(http.StatusOK, result.Value.In(requestLocalizer(ctx))), nil
	}
	switch failure := result.Err.(type) {
	case PreflightFailureTerminal:
		return nil, failure.Err
	case PreflightFailureInvalidMount:
		return nil, apiErrorBadRequestf("attached directory validation failed; check that each host directory exists and is accessible on the selected target's host")
	case PreflightFailureValidation:
		if projectValidation {
			return nil, apiErrorBadRequestf("project validation failed; check that the directory exists and is accessible, and that Git can inspect it if it is a Git project")
		}
		return nil, apiErrorBadRequestf("isolated session repositories need a network Git remote; use a raw local target for a local-only checkout")
	case PreflightFailureInvalidRepository:
		return nil, apiErrorBadRequestf("could not resolve the network repository; check its remote URL, authentication, connectivity, and default branch. Repositories without network remotes require a raw local session")
	case PreflightFailureController:
		return nil, newApiErrorf(http.StatusServiceUnavailable, "the controller could not check this project")
	default:
		panic(fmt.Sprintf("unclassified preflight failure %T", failure))
	}
}

// maxCompletionPrefixBytes is the longest path prefix worth completing. A
// longer one is not a path a person is typing, and it has no business reaching
// a shell.
const maxCompletionPrefixBytes = 4096

// completePathRequest is the body of the path completion. Rust:
// deny_unknown_fields.
type completePathRequest struct {
	// TargetID is the target whose machine owns the path, or absent for the
	// controller's own filesystem.
	TargetID *string `json:"target_id" serde:"default"`
	// Machine is read by core.UnmarshalMachineJSON (an interface value); nil
	// when absent or null.
	Machine core.Machine        `json:"-"`
	Prefix  string              `json:"prefix"`
	Kind    core.CompletionKind `json:"kind" serde:"default"`
}

// UnmarshalJSON reads the request as serde does, the machine through its own
// decoder.
func (c *completePathRequest) UnmarshalJSON(data []byte) error {
	var members map[string]json.RawMessage
	if err := json.Unmarshal(data, &members); err != nil || members == nil {
		return fmt.Errorf("invalid type: %s, expected struct CompletePathRequest", jsonKindDescription(data))
	}
	machine, hasMachine := members["machine"]
	delete(members, "machine")
	rest, err := json.Marshal(members)
	if err != nil {
		return err
	}
	type plain completePathRequest
	var decoded plain
	if err := core.SerdeDecodeStruct(rest, &decoded, true); err != nil {
		return err
	}
	if hasMachine && !isJSONNull(machine) {
		parsed, err := core.UnmarshalMachineJSON(machine)
		if err != nil {
			return err
		}
		decoded.Machine = parsed
	}
	*c = completePathRequest(decoded)
	return nil
}

// completePath lists what a half-typed path could be, on the machine that
// owns it.
//
// The browser asks this while a person types, so the answer says only what
// the candidates are: a controller failure is a single fixed sentence, and the
// reason it failed stays in the log. Extractors: HeaderMap,
// Json<CompletePathRequest>.
func completePath(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[completePathRequest](r, true)
	if err != nil {
		return nil, err
	}
	if len(request.Prefix) > maxCompletionPrefixBytes {
		return nil, apiErrorBadRequestf("path prefix is too long")
	}
	direct := loopbackAuthenticated(state, r.Header)
	var host core.CompletionHost
	switch {
	case request.Machine != nil && !direct:
		return nil, newApiErrorf(http.StatusForbidden, "terminal authentication is required")
	case request.TargetID != nil && request.Machine != nil:
		return nil, apiErrorBadRequestf("provide a target or a machine")
	case request.Machine != nil:
		host = core.CompletionHostMachine{Machine: request.Machine}
	case request.TargetID != nil:
		if !direct {
			view, err := currentViewerSnapshot(state)
			if err != nil {
				return nil, err
			}
			if _, err := requireTarget(view, *request.TargetID); err != nil {
				return nil, err
			}
		}
		host = core.CompletionHostTarget{ID: *request.TargetID}
	default:
		host = core.CompletionHostLocal{}
	}
	backend, err := viewerBackend(state)
	if err != nil {
		return nil, err
	}
	result, err := preflightUntilShutdown(ctx, state, func(ctx context.Context) (InnerResult[core.PathCompletion, string], error) {
		return backend.CompletePath(ctx, host, request.Prefix, request.Kind)
	})
	if err != nil {
		return nil, err
	}
	if result.Failed {
		slog.Debug("path completion failed", "error", result.Err)
		return nil, newApiErrorf(http.StatusServiceUnavailable, "the controller could not list that directory")
	}
	return JSONResponse(http.StatusOK, result.Value), nil
}

// discoverProjects is `POST /api/v1/projects/discover`. Extractors:
// Json<ProjectDiscoveryRequest>.
func discoverProjects(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	data, err := ExtractJSONBody(r)
	if err != nil {
		return nil, err
	}
	if err := core.SerdeJSONValueError(data); err != nil {
		return nil, JSONSyntaxRejection(err)
	}
	request, err := core.UnmarshalProjectDiscoveryRequestJSON(data)
	if err != nil {
		return nil, JSONDataRejection(err)
	}
	if err := mjimport.ValidateRequest(request); err != nil {
		return nil, err
	}
	backend, err := viewerBackend(state)
	if err != nil {
		return nil, err
	}
	direct := loopbackAuthenticated(state, r.Header)
	result, err := preflightUntilShutdown(ctx, state, func(ctx context.Context) (InnerResult[core.ProjectDiscovery, PreflightFailureController], error) {
		return backend.DiscoverProjects(ctx, request, direct)
	})
	if err != nil {
		return nil, err
	}
	if result.Failed {
		return nil, newApiErrorf(http.StatusServiceUnavailable, "the controller could not look for projects")
	}
	return JSONResponse(http.StatusOK, result.Value), nil
}

// createProject is `POST /api/v1/projects/create`. Extractors:
// Json<CreateProjectRequest>.
func createProject(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[core.CreateProjectRequest](r, true)
	if err != nil {
		return nil, err
	}
	admission, err := mutationAdmission(state, "project creation")
	if err != nil {
		return nil, err
	}
	backend, err := viewerBackend(state)
	if err != nil {
		admission.Release()
		return nil, err
	}
	result, err := backend.CreateProject(ctx, request, admission)
	if err != nil {
		return nil, err
	}
	if result.Failed {
		return nil, apiErrorFromRefusal(http.StatusConflict, result.Err)
	}
	return JSONResponse(http.StatusOK, result.Value), nil
}

// preflightUntilShutdown runs a preflight, ending it when the daemon shuts
// down. The operation runs on the handler's goroutine under a context the
// shutdown cancels, and a shutdown that comes first wins, as the Rust
// `biased` select does.
func preflightUntilShutdown[T, E any](ctx context.Context, state *serverState, operation func(ctx context.Context) (InnerResult[T, E], error)) (InnerResult[T, E], error) {
	var none InnerResult[T, E]
	if state.shutdown != nil && state.shutdown.Err() != nil {
		return none, apiErrorControllerUnavailable()
	}
	operationCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if state.shutdown != nil {
		stop := context.AfterFunc(state.shutdown, cancel)
		defer stop()
	}
	result, err := operation(operationCtx)
	if state.shutdown != nil && state.shutdown.Err() != nil {
		return none, apiErrorControllerUnavailable()
	}
	return result, err
}

// preflightResumeRequest is the body of the resume preflight. Rust:
// deny_unknown_fields.
type preflightResumeRequest struct {
	ProfileID *string `json:"profile_id,omitempty"`
	SessionID string  `json:"session_id"`
	TargetID  string  `json:"target_id"`
}

// preflightResume answers what resuming this session on this target would do
// to its repository content, before the person commits to it.
//
// A request that keeps the session's profile and target answers without
// touching the disk. Changing the profile or target of a session with a
// retained target (Error or Running) may probe its environment.
func preflightResume(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[preflightResumeRequest](r, true)
	if err != nil {
		return nil, err
	}
	recordRequestSession(ctx, request.SessionID)
	view, err := currentViewerSnapshot(state)
	if err != nil {
		return nil, err
	}
	if _, err := requireSessionRecord(view, request.SessionID); err != nil {
		return nil, err
	}
	// The Resume action refuses a restore's placement before the daemon
	// decides anything (validateActionLive), so the preflight answers that
	// refusal first. The daemon's preflight then answers for what the daemon
	// does, including the placement of a wake or a launch retry.
	if err := ValidateResumePreflight(request.SessionID, request.ProfileID, request.TargetID, view); err != nil {
		var refused *apiError
		if !errors.As(err, &refused) || refused.status >= http.StatusInternalServerError {
			return nil, err
		}
		detail := refused.message
		if !refused.words.IsZero() {
			detail = refused.words.In(requestLocalizer(ctx))
		}
		return JSONResponse(http.StatusOK, PreflightResumeUnavailable{Detail: detail, Words: refused.words}), nil
	}
	backend, err := viewerBackend(state)
	if err != nil {
		return nil, err
	}
	result, err := preflightUntilShutdown(ctx, state, func(ctx context.Context) (InnerResult[PreflightResume, PreflightFailure], error) {
		return backend.PreflightResume(ctx, request.SessionID, request.ProfileID, request.TargetID)
	})
	if err != nil {
		return nil, err
	}
	if !result.Failed {
		answer := result.Value
		if unavailable, ok := answer.(PreflightResumeUnavailable); ok && !unavailable.Words.IsZero() {
			unavailable.Detail = unavailable.Words.In(requestLocalizer(ctx))
			answer = unavailable
		}
		return JSONResponse(http.StatusOK, answer), nil
	}
	if _, controller := result.Err.(PreflightFailureController); controller {
		return nil, newApiErrorf(http.StatusServiceUnavailable, "the controller could not check this checkout")
	}
	return nil, apiErrorBadRequestf("this session cannot resume on that target")
}

// prepareMove prepares a move without changing the source session. The
// returned preparation is an expiring, fingerprinted capability: the
// confirmation action must send it back verbatim, and the daemon rechecks it
// immediately before interrupting work. Extractors: Query<HashMap<String,
// String>>, HeaderMap, Json<MoveSelection>.
func prepareMove(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	query, err := ExtractQuery[map[string]string](r, false)
	if err != nil {
		return nil, err
	}
	selection, err := ExtractJSON[core.MoveSelection](r, false)
	if err != nil {
		return nil, err
	}
	direct := loopbackAuthenticated(state, r.Header)
	if !direct {
		if err := validatePublicID(selection.SessionID); err != nil {
			return nil, err
		}
	}
	backend, err := viewerBackend(state)
	if err != nil {
		return nil, err
	}
	// Move takes a full id or a unique prefix, as `mj message` does, and
	// refuses an unknown or ambiguous one in the same words, for every caller.
	resolved, err := backend.ResolveMessageTarget(ctx, selection.SessionID)
	if err != nil {
		return nil, ApiFailureFromError(ctx, err)
	}
	selection.SessionID = resolved
	if !direct {
		view, err := currentViewerSnapshot(state)
		if err != nil {
			return nil, err
		}
		if err := validateMoveSelection(&selection, view); err != nil {
			return nil, err
		}
	}
	result, err := backend.PrepareMove(ctx, selection, direct)
	if err != nil {
		return nil, err
	}
	if result.Failed {
		if refusal := result.Err; refusal != nil {
			return nil, apiErrorFromCallerRefusal(*refusal)
		}
		return nil, newApiErrorf(http.StatusConflict, "move preparation was rejected; refresh and try again")
	}
	preparation := result.Value
	if message := preparation.DroppedSettingsMessage; message != nil {
		preparation.DroppedSettings = message.In(requestLocalizer(ctx))
	}
	if !direct && preparation.SuspendPreflightFailure != nil {
		preparation.SuspendPreflightFailure = &core.SuspendPreflightFailure{}
	}
	if preparation.SuspendPreflight != nil {
		preparation.SuspendPreflight.Localize(requestLocalizer(ctx))
	}
	hint, hasHint := preparation.RecoveryHint()
	response, err := serdeObject(&preparation, "move preparation")
	if err != nil {
		return nil, apiErrorFromFailure(ApiFailureInternal(ctx, err.Error()))
	}
	if query["include_recovery_hint"] == "true" && hasHint {
		response.Set("recovery_hint", hint)
	}
	body, err := valueResponse(http.StatusOK, response)
	if err != nil {
		return nil, apiErrorFromFailure(ApiFailureInternal(ctx, err.Error()))
	}
	return body, nil
}

func viewerBackend(state *serverState) (SubagentBackend, error) {
	if state.subagent == nil {
		return nil, apiErrorControllerUnavailable()
	}
	return state.subagent, nil
}

func storedViewerState[T any](answer InnerResult[T, string]) (T, error) {
	if answer.Failed {
		var none T
		return none, newApiErrorf(http.StatusServiceUnavailable, "the controller could not reach stored viewer state")
	}
	return answer.Value, nil
}

// clientState is this viewer's draft and read frontier for one session.
// Extractors: Path<String>, HeaderMap.
func clientState(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("session_id")
	if err := validatePublicID(sessionID); err != nil {
		return nil, err
	}
	snapshot := state.snapshotRx.Borrow()
	if _, _, err := sessionView(state, &snapshot, sessionID); err != nil {
		return nil, err
	}
	clientID := viewerClientID(state, r.Header)
	if clientID == nil {
		return JSONResponse(http.StatusOK, ViewerClientState{}), nil
	}
	backend, err := viewerBackend(state)
	if err != nil {
		return nil, err
	}
	answer, err := backend.ClientState(ctx, *clientID, sessionID)
	if err != nil {
		return nil, err
	}
	stored, err := storedViewerState(answer)
	if err != nil {
		return nil, err
	}
	return JSONResponse(http.StatusOK, stored), nil
}

// draftRequest is the body of the draft save. Rust: deny_unknown_fields.
type draftRequest struct {
	Draft string `json:"draft"`
}

// saveDraft is `PUT /api/v1/sessions/{session_id}/draft`. Extractors: Path<String>,
// HeaderMap, Json<DraftRequest>.
func saveDraft(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("session_id")
	request, err := ExtractJSON[draftRequest](r, true)
	if err != nil {
		return nil, err
	}
	if err := validatePublicID(sessionID); err != nil {
		return nil, err
	}
	snapshot := state.snapshotRx.Borrow()
	if _, _, err := sessionView(state, &snapshot, sessionID); err != nil {
		return nil, err
	}
	if len(request.Draft) > maxDraftBytes {
		return nil, newApiErrorf(http.StatusRequestEntityTooLarge, "draft must be %d bytes or fewer", maxDraftBytes)
	}
	clientID := viewerClientID(state, r.Header)
	if clientID == nil {
		// Nothing to key it to. The phone keeps its draft in the composer, and
		// silently accepting would promise a persistence that is not there.
		return nil, newApiErrorf(http.StatusConflict, "this viewer has no stored identity; unlock again to keep drafts")
	}
	backend, err := viewerBackend(state)
	if err != nil {
		return nil, err
	}
	answer, err := backend.SaveDraft(ctx, *clientID, sessionID, request.Draft)
	if err != nil {
		return nil, err
	}
	if _, err := storedViewerState(answer); err != nil {
		return nil, err
	}
	return StatusResponse(http.StatusNoContent), nil
}

// markWorkspaceRead marks every session in a workspace read, in one request.
//
// Opening a workspace should not cost one request per session. Extractors:
// Path<String>, HeaderMap.
func markWorkspaceRead(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	workspaceID := r.PathValue("workspace_id")
	if err := validatePublicID(workspaceID); err != nil {
		return nil, err
	}
	clientID := viewerClientID(state, r.Header)
	if clientID == nil {
		return StatusResponse(http.StatusNoContent), nil
	}
	backend, err := viewerBackend(state)
	if err != nil {
		return nil, err
	}
	answer, err := backend.MarkWorkspaceRead(ctx, *clientID, workspaceID)
	if err != nil {
		return nil, err
	}
	if _, err := storedViewerState(answer); err != nil {
		return nil, err
	}
	return StatusResponse(http.StatusNoContent), nil
}

// historyQuery is the query of the prompt history search.
type historyQuery struct {
	Q     string  `json:"q" serde:"default"`
	Scope *string `json:"scope" serde:"default"`
}

// promptHistory searches this session's or this project's earlier prompts.
// Extractors: Path<String>, Query<HistoryQuery>.
func promptHistory(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("session_id")
	query, err := ExtractQuery[historyQuery](r, false)
	if err != nil {
		return nil, err
	}
	if err := validatePublicID(sessionID); err != nil {
		return nil, err
	}
	snapshot := state.snapshotRx.Borrow()
	if _, _, err := sessionView(state, &snapshot, sessionID); err != nil {
		return nil, err
	}
	if utf8.RuneCountInString(query.Q) > maxTitleChars {
		return nil, apiErrorBadRequestf("search text is too long")
	}
	scope := "project"
	if query.Scope != nil {
		scope = *query.Scope
	}
	if !slices.Contains([]string{"session", "project", "all"}, scope) {
		return nil, apiErrorBadRequestf("scope must be session, project or all")
	}
	backend, err := viewerBackend(state)
	if err != nil {
		return nil, err
	}
	answer, err := backend.PromptHistory(ctx, sessionID, query.Q, scope)
	if err != nil {
		return nil, err
	}
	history, err := storedViewerState(answer)
	if err != nil {
		return nil, err
	}
	return JSONResponse(http.StatusOK, history), nil
}

// handlersEventsQuery is the query of the viewer's event stream (`format`,
// `since`).
type handlersEventsQuery struct {
	Format *string `json:"format"`
	Since  *string `json:"since"`
	// CardsSince is the cursor the client has taken every open card through;
	// when it is the since cursor, the cards are not sent again.
	CardsSince *string `json:"cards_since"`
}

// handlersEvents is the viewer's event stream (`GET /api/v1/viewer/events`). Extractors:
// Query<EventsQuery>, HeaderMap.
func handlersEvents(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	query, err := ExtractQuery[handlersEventsQuery](r, false)
	if err != nil {
		return nil, err
	}
	// The channel holds one event, as `mpsc::channel(1)` does; the publisher
	// ends with the request, the server's shutdown or a failure, and ending
	// the stream is closing the channel.
	streamCtx, cancel := context.WithCancel(ctx)
	stopOnShutdown := context.AfterFunc(state.shutdown, cancel)
	events := make(chan SSEEvent, 1)
	send := func(event SSEEvent) bool {
		select {
		case events <- event:
			return true
		case <-streamCtx.Done():
			return false
		}
	}
	var releaseConversations func()
	if state.browser.WatchConversations != nil {
		releaseConversations = state.browser.WatchConversations()
	}
	finish := func() {
		if releaseConversations != nil {
			releaseConversations()
		}
		stopOnShutdown()
		cancel()
		close(events)
	}
	if query.Format != nil && *query.Format == "changes" {
		var requestedCursor *wiretypes.RuntimeCursor
		switch {
		case query.Since != nil:
			requestedCursor = parseCursor(*query.Since)
		default:
			if last := r.Header.Values("Last-Event-ID"); len(last) > 0 && visibleASCII(last[0]) {
				requestedCursor = parseCursor(last[0])
			}
		}
		// The cards are not sent again to a client that has them all through
		// the cursor it resumes at.
		cardsSynced := false
		if query.Since != nil && query.CardsSince != nil {
			cards := parseCursor(*query.CardsSince)
			cardsSynced = requestedCursor != nil && cards != nil &&
				requestedCursor.Incarnation == cards.Incarnation && requestedCursor.Sequence == cards.Sequence
		}
		source := state.browser
		go func() {
			defer finish()
			publishBrowserChanges(streamCtx, state, source, requestedCursor, cardsSynced, send)
		}()
		return SSEResponse(streamCtx, events, 15), nil
	}
	snapshots := state.snapshotRx.Clone()
	go func() {
		defer finish()
		defer snapshots.Close()
		initial := snapshots.Borrow().Revision
		if !send(SSEEvent{Event: "revision", Data: strconv.FormatUint(initial, 10)}) {
			return
		}
		for snapshots.Changed(streamCtx) == nil {
			revision := snapshots.BorrowAndUpdate().Revision
			if !send(SSEEvent{Event: "revision", Data: strconv.FormatUint(revision, 10)}) {
				return
			}
		}
	}()
	return SSEResponse(streamCtx, events, 15), nil
}

// publishBrowserChanges is the `changes` stream's publisher: it encodes each
// publication of the runtime or of a transcript for this one client, and
// ends when send says the client or the server is gone, or on an encoding
// failure.
func publishBrowserChanges(ctx context.Context, state *serverState, source BrowserSource, requestedCursor *wiretypes.RuntimeCursor, reconnectCardsSynced bool, send func(SSEEvent) bool) {
	revisions := source.Revisions.Clone()
	defer revisions.Close()
	// Transcripts publish on their own channel and can advance without a
	// runtime revision.
	conversations := state.conversationRx.Clone()
	defer conversations.Close()
	conversationsOpen := true
	feed := viewerFeed{language: requestLocalizer(ctx)}
	reconnect := requestedCursor
	for {
		// Observe the wake before reading, so a runtime change that races the
		// capture remains pending.
		revision := revisions.BorrowAndUpdate()
		versions := map[string]conversationVersion{}
		for id, transcript := range conversations.BorrowAndUpdate().All() {
			versions[id] = conversationVersion{LatestSeq: transcript.LatestSeq, PresentationKey: transcript.PresentationKey}
		}
		views, err := source.Views(reconnect)
		if err != nil {
			state.reportBrowserPublicationFailure(fmt.Sprintf("views:%d:%s", revision, err.Error()), err)
			return
		}
		sent := true
		taken, takenCardsSynced := reconnect, reconnectCardsSynced
		reconnectCardsSynced = false
		err = feed.write(views, taken, takenCardsSynced, versions, func(frame encodedFrame) bool {
			sent = send(SSEEvent{Event: "runtime", ID: frame.id, Data: frame.data})
			return sent
		})
		if err != nil {
			state.reportBrowserPublicationFailure(fmt.Sprintf("write:%s:%d:%d:%s", views.Cursor.Incarnation, views.Cursor.Sequence, revision, err.Error()), err)
			return
		}
		reconnect = nil
		if !sent {
			return
		}
		waitCtx, cancel := context.WithCancel(ctx)
		revisionChanged := make(chan error, 1)
		conversationChanged := make(chan error, 1)
		go func() { revisionChanged <- revisions.Changed(waitCtx) }()
		if conversationsOpen {
			go func() { conversationChanged <- conversations.Changed(waitCtx) }()
		}
		select {
		case err := <-revisionChanged:
			cancel()
			if err != nil {
				return
			}
		case err := <-conversationChanged:
			cancel()
			conversationsOpen = err == nil
		case <-ctx.Done():
			cancel()
			return
		case <-state.shutdown.Done():
			cancel()
			return
		}
	}
}

// reportBrowserPublicationFailure logs a browser feed failure once for its
// publication and error. A reconnect reads the same failed publication again;
// it is reported at DEBUG until the publication or error changes.
func (s *serverState) reportBrowserPublicationFailure(key string, err error) {
	s.publicationFailureMu.Lock()
	repeated := s.publicationFailureKey == key
	if !repeated {
		s.publicationFailureKey = key
	}
	s.publicationFailureMu.Unlock()
	if repeated {
		slog.Debug("could not encode browser publication", "error", err.Error())
		return
	}
	slog.Error("could not encode browser publication", "error", err.Error())
}

// projectCatalogQuery is the query of the project catalog refresh.
type projectCatalogQuery struct {
	Retry bool `json:"retry" serde:"default"`
}

// readProjects is `GET /api/v1/projects`.
func readProjects(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	return catalogResponse(ctx, state, r, false, false)
}

// refreshProjects is `POST /api/v1/projects`. Extractors: Query<ProjectCatalogQuery>.
func refreshProjects(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	query, err := ExtractQuery[projectCatalogQuery](r, false)
	if err != nil {
		return nil, err
	}
	return catalogResponse(ctx, state, r, true, query.Retry)
}

func catalogResponse(ctx context.Context, state *serverState, r *http.Request, refresh, retry bool) (*Response, error) {
	backend, err := viewerBackend(state)
	if err != nil {
		return nil, err
	}
	direct := loopbackAuthenticated(state, r.Header)
	result, err := backend.ProjectCatalog(ctx, refresh, retry, direct)
	if err != nil {
		return nil, err
	}
	if result.Failed {
		return nil, apiErrorControllerUnavailable()
	}
	view := result.Value
	// A failed discovery's errors name host paths and carry error chains,
	// which are for a terminal (#2927); the daemon logged them. A browser
	// reads how many there were. This replaces the slice, leaving the one
	// the view shares with the controller's catalog as it was.
	if !direct {
		if summary := view.Status.FailureSummary(requestLocalizer(ctx)); summary != nil {
			view.Status.Errors = []string{*summary}
		} else {
			view.Status.Errors = nil
		}
	}
	return JSONResponse(http.StatusOK, view), nil
}

// readGitIdentity is the commit author in this host's global Git
// configuration. Sessions inherit it, so the new-session form asks for one
// when a part is missing.
func readGitIdentity(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	identity, err := sessionruntime.ControllerGitIdentity()
	if err != nil {
		return nil, gitIdentityReadFailure(err)
	}
	return JSONResponse(http.StatusOK, identity), nil
}

// gitIdentityRequest is the body of the identity save. Rust:
// deny_unknown_fields.
type gitIdentityRequest struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

// saveGitIdentity saves the commit author with `git config --global` on this
// host and answers with the identity Git now reports, so the form can confirm
// what it wrote. Extractors: Json<GitIdentityRequest>.
func saveGitIdentity(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[gitIdentityRequest](r, true)
	if err != nil {
		return nil, err
	}
	// A short write the person can repeat, so a waiting handoff refuses it
	// and the browser sends it again to the next daemon.
	admission, err := state.upgradeGate.EnterUnlessDraining("viewer Git identity")
	if err != nil {
		return upgradePendingResponse(), nil
	}
	defer admission.Release()
	identity, err := sessionruntime.SetControllerGitIdentity(request.Name, request.Email)
	if err != nil {
		// Validation and Git's own refusal both read as a sentence the form
		// shows beside the fields.
		return nil, newApiError(http.StatusUnprocessableEntity, err.Error())
	}
	return JSONResponse(http.StatusOK, identity), nil
}

func gitIdentityReadFailure(err error) *apiError {
	slog.Warn("read controller Git identity failed", "error", err.Error())
	return newApiErrorf(http.StatusInternalServerError, "could not read the Git identity: %v", err)
}

func askResolveSuspendBlockers(ctx context.Context, state *serverState, sessionID string, direct bool) (core.ResolveSuspendBlockersResponse, error) {
	backend, err := viewerBackend(state)
	if err != nil {
		return core.ResolveSuspendBlockersResponse{}, err
	}
	result, err := backend.ResolveSuspendBlockers(ctx, sessionID, direct)
	if err != nil {
		return core.ResolveSuspendBlockersResponse{}, err
	}
	if result.Failed {
		return core.ResolveSuspendBlockersResponse{}, newApiErrorf(http.StatusServiceUnavailable, "the controller could not fix this session's suspend blockers")
	}
	return result.Value, nil
}

func askSuspendPreflight(ctx context.Context, state *serverState, sessionID string, dryRun, withoutCheckpoint, historyOnly, direct bool) (core.SuspendPreflight, error) {
	backend, err := viewerBackend(state)
	if err != nil {
		return core.SuspendPreflight{}, err
	}
	result, err := backend.SuspendPreflight(ctx, sessionID, dryRun, withoutCheckpoint, historyOnly, direct)
	if err != nil {
		return core.SuspendPreflight{}, err
	}
	if result.Failed {
		return core.SuspendPreflight{}, newApiErrorf(http.StatusServiceUnavailable, "the controller could not check this session")
	}
	return result.Value, nil
}

// ValidateResumePreflight applies the Resume action's snapshot checks,
// leaving wakes and launch retries to the daemon.
func ValidateResumePreflight(sessionID string, profileID *string, targetID string, snapshot *ViewerSnapshot) error {
	session, err := requireSessionRecord(snapshot, sessionID)
	if err != nil {
		return err
	}
	profile := session.ProfileID
	if profileID != nil && strings.TrimSpace(*profileID) != "" {
		profile = *profileID
	}
	return validateResumeOnto(snapshot, session, profile, targetID)
}

// ValidateNewPreflight validates a new-session preflight request against a
// snapshot, as the action itself would.
func ValidateNewPreflight(request *client.NewSessionPreflightRequest, snapshot *ViewerSnapshot) error {
	return validateNewPreflight(request, snapshot, false)
}

// ValidateNewPreflightBeforeDiscovery checks an isolated directory launch
// before Git resolves the bundle to validate.
func ValidateNewPreflightBeforeDiscovery(request *client.NewSessionPreflightRequest, snapshot *ViewerSnapshot) error {
	return validateNewPreflight(request, snapshot, true)
}

func validateNewPreflight(request *client.NewSessionPreflightRequest, snapshot *ViewerSnapshot, directoryLaunch bool) error {
	// Auto (Primary) and provider load-balancing submit an empty profile_id;
	// preflight only validates target, bundle, and mounts, while actual
	// profile resolution runs when session creation starts.
	profileID := request.ProfileID
	if profileID == "" {
		if len(snapshot.Profiles) == 0 {
			return apiErrorBadRequestf("no enabled profile is configured")
		}
		profileID = snapshot.Profiles[0].ID
	}
	action := ControllerActionNew{
		WorkspaceID:      request.WorkspaceID,
		ProfileID:        profileID,
		BundleID:         request.BundleID,
		TargetID:         request.TargetID,
		ProjectDirectory: request.ProjectDirectory,
		DirectoryLaunch:  directoryLaunch,
		AdditionalMounts: request.AdditionalMounts,
	}
	return validateNewAction(action, snapshot)
}
