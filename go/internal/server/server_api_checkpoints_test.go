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

	"github.com/BrokkAi/mjolnir/go/internal/l10n"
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
			Warnings: []string{"could not read one stash", "missing bundle"},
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
	dry.Sessions[0].Warnings = []string{"Purge reported 2 warnings. See daemon logs for details."}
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
		InnerErr[PurgeUntrackedResponse, PurgeUntrackedFailure](PurgeUntrackedFailureNotFound{Words: l10n.Msg("unknown session %s", "missing01")}))
	if missing.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", missing.Code)
	}
	requireContains(t, errorOf(missing), "unknown session missing01")

	busy := roundTrip(`{"session_id": "busybusy"}`,
		PurgeUntrackedRequest{SessionID: sessionID("busybusy")},
		InnerErr[PurgeUntrackedResponse, PurgeUntrackedFailure](PurgeUntrackedFailureConflict{Words: l10n.Msg("lifecycle operation in progress for session %s", "busybusy")}))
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

	// A purge the controller could not finish reaches a browser as just that,
	// in its language, without a host path or Git's output, and a terminal,
	// which authenticates over loopback, as the failure itself. A handoff
	// keeps the marks a browser asks again after. Every other refusal is
	// worded in the request's language.
	const diagnostic = "inventory repository /home/private/project: git status failed"
	server.options.SetLoopbackToken("terminal-token")
	handler := serve(server.options)
	for _, test := range []struct {
		name          string
		authorization string
		failure       PurgeUntrackedFailure
		status        int
		body          string
		upgrade       string
	}{
		{"could not complete", apiBearer["Authorization"], PurgeUntrackedFailureInternal{Message: diagnostic},
			http.StatusServiceUnavailable, `{"error":"le contrôleur n'a pas pu purger les données non suivies"}`, ""},
		{"terminal", "Bearer terminal-token", PurgeUntrackedFailureInternal{Message: diagnostic},
			http.StatusInternalServerError, `{"error":"` + diagnostic + `"}`, ""},
		{"handoff", apiBearer["Authorization"], PurgeUntrackedFailureUnavailable{Words: l10n.Msg("the Mjolnir daemon is being replaced by an upgrade; ask again"), Handoff: true},
			http.StatusServiceUnavailable, `{"error":"le démon Mjolnir est remplacé par une mise à niveau ; refaites la demande","code":"daemon_handoff"}`, "pending"},
		{"not found", "Bearer terminal-token", PurgeUntrackedFailureNotFound{Words: l10n.Msg("unknown session %s", "missing01")},
			http.StatusNotFound, `{"error":"session inconnue missing01"}`, ""},
		{"busy", apiBearer["Authorization"], PurgeUntrackedFailureConflict{Words: l10n.Msg("lifecycle operation in progress for session %s", "busybusy")},
			http.StatusConflict, `{"error":"opération de cycle de vie en cours pour la session busybusy"}`, ""},
		{"cancelled", apiBearer["Authorization"], PurgeUntrackedFailureUnavailable{Words: l10n.Msg("purge untracked was cancelled")},
			http.StatusServiceUnavailable, `{"error":"la purge des données non suivies a été annulée"}`, ""},
	} {
		inFlight := spawnRequest(func() *httptest.ResponseRecorder {
			return postJSON(handler, "/api/v1/checkpoints/purge-untracked",
				map[string]string{"Authorization": test.authorization, "Accept-Language": "fr"}, `{"session_id": "session-1"}`)
		})
		nextPurgeCall(t, server).Reply.Send(InnerErr[PurgeUntrackedResponse](test.failure))
		response := inFlight.Await(t)
		if response.Code != test.status {
			t.Fatalf("%s: status = %d, want %d: %s", test.name, response.Code, test.status, response.Body.String())
		}
		requireJSONEqual(t, response.Body.String(), test.body)
		if got := response.Header().Get(UpgradeHeader); got != test.upgrade {
			t.Errorf("%s: %s = %q, want %q", test.name, UpgradeHeader, got, test.upgrade)
		}
	}

	// The handler's own refusal of a session ID is in the request's language.
	invalidFrench := postJSON(handler, "/api/v1/checkpoints/purge-untracked",
		map[string]string{"Authorization": apiBearer["Authorization"], "Accept-Language": "fr"}, `{"session_id": "bad id"}`)
	if invalidFrench.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", invalidFrench.Code)
	}
	requireJSONEqual(t, invalidFrench.Body.String(),
		`{"error":"l'identifiant de session doit comporter de 8 à 128 lettres ASCII, chiffres, '-' ou '_'"}`)

	// A batch row whose purge failed tells a browser only that, in its
	// language, and a browser reads each row's warnings as how many there
	// were. A skip reason the daemon made in pieces is in the request's
	// language for every caller. A terminal reads the row's failure itself
	// and each warning in its language with the detail kept.
	batch := func() PurgeUntrackedResponse {
		cleanWords := l10n.Msg("untracked payloads are already empty")
		warning := l10n.Msg("repository %s: could not read bundle to inspect stash entries (%s); stash entries may still contain untracked files", "project", "/private/archive")
		clean, failure := cleanWords.English(), diagnostic
		return PurgeUntrackedResponse{
			Sessions: []PurgeUntrackedSession{
				{SessionID: "aaaaaaaa", Status: PurgeUntrackedStatusPurged, BytesReclaimed: 4096, StashUntrackedNotes: []PurgeUntrackedStashNote{}, Warnings: []string{warning.English()}, WarningWords: []l10n.Message{warning}},
				{SessionID: "bbbbbbbb", Status: PurgeUntrackedStatusFailed, Reason: &failure, StashUntrackedNotes: []PurgeUntrackedStashNote{}, Warnings: []string{}},
				{SessionID: "cccccccc", Status: PurgeUntrackedStatusSkipped, Reason: &clean, ReasonWords: &cleanWords, StashUntrackedNotes: []PurgeUntrackedStashNote{}, Warnings: []string{warning.English()}, WarningWords: []l10n.Message{warning}},
			},
			TotalBytesReclaimed: 4096,
		}
	}
	report := func(failed, clean, warning string) string {
		return `{"sessions":[` +
			`{"session_id":"aaaaaaaa","status":"purged","bytes_reclaimed":4096,"reason":null,"stash_untracked_notes":[],"warnings":["` + warning + `"]},` +
			`{"session_id":"bbbbbbbb","status":"failed","bytes_reclaimed":0,"reason":"` + failed + `","stash_untracked_notes":[],"warnings":[]},` +
			`{"session_id":"cccccccc","status":"skipped","bytes_reclaimed":0,"reason":"` + clean + `","stash_untracked_notes":[],"warnings":["` + warning + `"]}` +
			`],"total_bytes_reclaimed":4096,"dry_run":false}`
	}
	for _, test := range []struct {
		lang, authorization, body string
	}{
		{"fr", apiBearer["Authorization"], report("le contrôleur n'a pas pu purger les données non suivies", "les données non suivies sont déjà vides", "La purge a signalé 1 avertissement. Consultez les journaux du démon pour plus de détails.")},
		{"fr", "Bearer terminal-token", report(diagnostic, "les données non suivies sont déjà vides", "dépôt project : impossible de lire le bundle pour vérifier les entrées de stash (/private/archive) ; les entrées de stash peuvent encore contenir des fichiers non suivis")},
		{"es", apiBearer["Authorization"], report("el controlador no pudo purgar los datos sin seguimiento", "los datos sin seguimiento ya están vacíos", "La purga generó 1 advertencia. Consulte los registros del demonio para obtener más detalles.")},
		{"en", apiBearer["Authorization"], report("the controller could not purge untracked payloads", "untracked payloads are already empty", "Purge reported 1 warning. See daemon logs for details.")},
	} {
		inFlight := spawnRequest(func() *httptest.ResponseRecorder {
			return postJSON(handler, "/api/v1/checkpoints/purge-untracked",
				map[string]string{"Authorization": test.authorization, "Accept-Language": test.lang}, `{"all": true}`)
		})
		nextPurgeCall(t, server).Reply.Send(InnerOk[PurgeUntrackedResponse, PurgeUntrackedFailure](batch()))
		response := inFlight.Await(t)
		if response.Code != http.StatusOK {
			t.Fatalf("%s: status = %d, want 200: %s", test.lang, response.Code, response.Body.String())
		}
		requireJSONEqual(t, response.Body.String(), test.body)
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
