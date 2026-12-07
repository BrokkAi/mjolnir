// Port of the purge-untracked route test of mj-server/src/server/api/tests.rs
// (checkpoints.rs).

package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"
)

func TestPurgeUntrackedValidatesTheSelectorAndReturnsTheDaemonReport(t *testing.T) {
	app, server := apiApp(t, &FakeBackend{}, nil)
	post := func(body string) *httptest.ResponseRecorder {
		return postJSON(app, "/api/v1/checkpoints/purge-untracked", apiBearer, body)
	}
	errorOf := func(response *httptest.ResponseRecorder) string {
		t.Helper()
		message, _ := valueMember(mustParse(t, response.Body.String()), "error").(string)
		return message
	}

	for _, body := range []string{
		`{}`,
		`{"all": false}`,
		`{"session_id": "session-1", "all": true}`,
		`{"session_id": ""}`,
		`{"session_id": "", "all": true}`,
	} {
		response := post(body)
		if response.Code != http.StatusBadRequest {
			t.Fatalf("%s: status = %d, want 400", body, response.Code)
		}
		requireContains(t, errorOf(response), "name exactly one of session_id or all")
	}

	invalid := post(`{"session_id": "bad id"}`)
	if invalid.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", invalid.Code)
	}
	requireContains(t, errorOf(invalid), "session ID must be 8-128")

	unknownField := post(`{"session_id": "session-1", "extra": true}`)
	if unknownField.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422", unknownField.Code)
	}

	anonymous := request(app, http.MethodPost, "/api/v1/checkpoints/purge-untracked",
		map[string]string{"Content-Type": "application/json"}, `{"all":true}`)
	if anonymous.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", anonymous.Code)
	}

	roundTrip := func(body string, expected PurgeUntrackedRequest, answer InnerResult[PurgeUntrackedResponse, PurgeUntrackedFailure]) *httptest.ResponseRecorder {
		t.Helper()
		inFlight := spawnRequest(func() *httptest.ResponseRecorder { return post(body) })
		call := nextPurgeCall(t, server)
		if !reflect.DeepEqual(call.Request, expected) {
			t.Fatalf("request = %+v, want %+v", call.Request, expected)
		}
		call.Reply.Send(answer)
		return inFlight.Await(t)
	}
	sessionID := func(id string) *string { return &id }
	encode := func(value any) string {
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return string(encoded)
	}

	dry := PurgeUntrackedResponse{
		Sessions: []PurgeUntrackedSession{{
			SessionID:      "session-1",
			Status:         PurgeUntrackedStatusDryRun,
			BytesReclaimed: 4096,
			StashUntrackedNotes: []PurgeUntrackedStashNote{{
				RepositoryID: "project",
				Commit:       "abcdef",
				Message:      "WIP notes",
			}},
			Warnings: []string{"could not read one stash"},
		}},
		TotalBytesReclaimed: 4096,
		DryRun:              true,
	}
	response := roundTrip(`{"session_id": "session-1", "dry_run": true}`,
		PurgeUntrackedRequest{SessionID: sessionID("session-1"), All: false, DryRun: true},
		InnerOk[PurgeUntrackedResponse, PurgeUntrackedFailure](dry))
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", response.Code, response.Body.String())
	}
	requireJSONEqual(t, response.Body.String(), encode(dry))

	reason := "lifecycle operation in progress"
	live := PurgeUntrackedResponse{
		Sessions: []PurgeUntrackedSession{
			{
				SessionID:           "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
				Status:              PurgeUntrackedStatusPurged,
				BytesReclaimed:      4096,
				StashUntrackedNotes: []PurgeUntrackedStashNote{},
				Warnings:            []string{},
			},
			{
				SessionID:           "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				Status:              PurgeUntrackedStatusSkipped,
				BytesReclaimed:      0,
				Reason:              &reason,
				StashUntrackedNotes: []PurgeUntrackedStashNote{},
				Warnings:            []string{},
			},
		},
		TotalBytesReclaimed: 4096,
		DryRun:              false,
	}
	response = roundTrip(`{"all": true}`,
		PurgeUntrackedRequest{SessionID: nil, All: true, DryRun: false},
		InnerOk[PurgeUntrackedResponse, PurgeUntrackedFailure](live))
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", response.Code, response.Body.String())
	}
	requireJSONEqual(t, response.Body.String(), encode(live))

	missing := roundTrip(`{"session_id": "missing01"}`,
		PurgeUntrackedRequest{SessionID: sessionID("missing01")},
		InnerErr[PurgeUntrackedResponse, PurgeUntrackedFailure](PurgeUntrackedFailureNotFound{Message: "unknown session missing01"}))
	if missing.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", missing.Code)
	}
	requireContains(t, errorOf(missing), "unknown session missing01")

	busy := roundTrip(`{"session_id": "busybusy"}`,
		PurgeUntrackedRequest{SessionID: sessionID("busybusy")},
		InnerErr[PurgeUntrackedResponse, PurgeUntrackedFailure](PurgeUntrackedFailureConflict{Message: "lifecycle operation in progress for session busybusy"}))
	if busy.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", busy.Code)
	}
	requireContains(t, errorOf(busy), "lifecycle operation in progress")

	dropped := spawnRequest(func() *httptest.ResponseRecorder { return post(`{"session_id": "session-1"}`) })
	nextPurgeCall(t, server).Reply.Drop()
	answer := dropped.Await(t)
	if answer.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", answer.Code)
	}
	if got := errorOf(answer); got != "the controller is unavailable" {
		t.Fatalf("error = %q", got)
	}
}

// nextPurgeCall is `client_state.recv().await.expect("purge request")`.
func nextPurgeCall(t *testing.T, server *testServer) PurgeCall {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	call, ok := server.purges.Recv(ctx)
	if !ok {
		t.Fatal("no purge request")
	}
	return call
}
