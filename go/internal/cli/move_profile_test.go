package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"

	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestMoveProfileBatch(t *testing.T) {
	if rerunInIsolatedChild(t, "MJ_TEST_MOVE_BATCH") {
		return
	}
	guard, err := controller.ControllerStoreGuardAcquire()
	check(t, err)
	t.Cleanup(guard.Drop)
	session := store.CheckpointTestSession("session-1")
	check(t, store.SaveSessionTo(store.DatabasePath(), &session))
	var mu sync.Mutex
	var requests []string
	var cancel context.CancelFunc
	var cancelPrepare, failPrepare, failWith, stallMove, handoffMove string
	var interrupt chan<- os.Signal
	defaultInterrupts := profileMoveInterrupts
	profileMoveInterrupts = func(signals chan<- os.Signal) func() {
		mu.Lock()
		defer mu.Unlock()
		interrupt = signals
		return func() {}
	}
	t.Cleanup(func() { profileMoveInterrupts = defaultInterrupts })
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		reply := func(body string) {
			if _, err := io.WriteString(w, body); err != nil {
				t.Error(err)
			}
		}
		path := r.Method + " " + r.URL.RequestURI()
		switch path {
		case "GET /api/v1/options":
			// Profile a is no longer enabled; its sessions can still leave it.
			requests = append(requests, "options")
			reply(`{"revision":1,"profiles":[{"id":"b","harness":"codex"},{"id":"c","harness":"codex"}],"targets":[],"bundles":[]}`)
		case "GET /api/v1/sessions?all=true":
			requests = append(requests, "list")
			reply(`{"sessions":[
{"id":"z","profile_id":"b"},
{"id":"n","profile_id":"a","state":"running","lifecycle":"live"},
{"id":"m","profile_id":"a","state":"running","lifecycle":"live"},
{"id":"l","profile_id":"a","state":"running","lifecycle":"live"},
{"id":"k","profile_id":"a","state":"running","lifecycle":"live"},
{"id":"j","profile_id":"a","state":"parked","lifecycle":"live"},
{"id":"i","profile_id":"a","state":"running","lifecycle":"live","has_error":true},
{"id":"h","profile_id":"a","state":"running","lifecycle":"live"},
{"id":"g","profile_id":"a","state":"running","lifecycle":"live"},
{"id":"f","profile_id":"a","state":"running","lifecycle":"live"},
{"id":"e","profile_id":"a","state":"running","lifecycle":"live"},
{"id":"d","profile_id":"a","state":"running","lifecycle":"live"},
{"id":"c","profile_id":"a","state":"running","lifecycle":"live"},
{"id":"b","profile_id":"a","state":"running","lifecycle":"live"},
{"id":"a","profile_id":"a","state":"running","lifecycle":"live","title":"Build"},
{"id":"0","profile_id":"a","state":"suspended","lifecycle":"suspended"}]}`)
		case "POST /api/v1/moves/prepare":
			var selection core.MoveSelection
			if err := json.NewDecoder(r.Body).Decode(&selection); err != nil || selection.ProfileID == nil || *selection.ProfileID != "b" {
				t.Errorf("selection %v: %v", selection, err)
				return
			}
			id := selection.SessionID
			requests = append(requests, "prepare "+id)
			if id == "f" {
				w.WriteHeader(409)
				reply(`{"error":"owner unavailable"}`)
				return
			}
			if id == failPrepare {
				if failWith == "401" {
					w.WriteHeader(http.StatusUnauthorized)
					reply(`{"error":"terminal authentication required"}`)
					return
				}
				// The connection drops before any answer.
				conn, _, err := w.(http.Hijacker).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				check(t, conn.Close())
				return
			}
			if id == cancelPrepare {
				// Ctrl-C while this preparation is in flight.
				cancel()
				<-r.Context().Done()
				return
			}
			if id == "m" {
				reply(`{"selection":{"session_id":"m","profile_id":"b","resource_allocation":{"kind":"container","cpus":2,"memory_bytes":4294967296}},"source_profile_id":"a","operation_id":"op-m","in_place":true}`)
				return
			}
			if id == "n" {
				// A fresh Move onto a bare profile: the daemon clears the size and
				// mounts it cannot keep and says so.
				reply(`{"selection":{"session_id":"n","profile_id":"b","additional_mounts":[],"clear_resource_allocation":true},"sized_by_destination_default":true,"dropped_settings":"Drops attached directory /data","source_profile_id":"a","operation_id":"op-n","in_place":true}`)
				return
			}
			if id == "k" {
				reply(`{"selection":{"session_id":"k","profile_id":"b","consent":{"discard_untracked":"Any"}},"source_profile_id":"a","in_place":true}`)
				return
			}
			extra := map[string]string{"b": `,"active":true`, "c": `,"queued_commands":[{}]`, "d": `,"stops_subagents":true`, "e": `,"cross_harness":true`}
			reply(fmt.Sprintf(`{"selection":{"session_id":%q,"profile_id":"b"},"source_profile_id":"a","operation_id":"op-%s","in_place":true%s}`, id, id, extra[id]))
		default:
			var req core.MoveSessionRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("%s: %v", path, err)
				return
			}
			id := req.Preparation.Selection.SessionID
			requests = append(requests, "move "+id)
			if path != "POST /api/v1/sessions/"+id+"/lifecycle/move" || req.Queue != nil || req.AcknowledgeInterruption || req.Preparation.OperationID != "op-"+id {
				t.Errorf("unexpected %s: %+v", path, req)
			}
			if id == handoffMove {
				// Ctrl-C, then a draining daemon refuses the Move.
				cancel()
				w.WriteHeader(http.StatusServiceUnavailable)
				reply(`{"error":"restarting","code":"daemon_handoff"}`)
				return
			}
			if id == stallMove {
				// A Move that never answers, and Ctrl-C twice.
				interrupt <- os.Interrupt
				interrupt <- os.Interrupt
				<-r.Context().Done()
				return
			}
			switch id {
			case "g":
				w.WriteHeader(409)
				reply(`{"error":"now active"}`)
			case "m":
				// An answer before acceptance that is no refusal.
				w.WriteHeader(http.StatusInternalServerError)
				reply(`{"error":"store unavailable"}`)
			case "h":
				reply("{")
			case "i":
				reply(`{"operation_id":"op-i","outcome":"failed","error":"broken"}`)
			case "l":
				reply(`{"operation_id":"op-l","outcome":"interrupted","recovery":"Move will continue after the daemon upgrade"}`)
			default:
				if cancel != nil {
					cancel()
				}
				reply(fmt.Sprintf(`{"operation_id":"op-%s","outcome":"completed"}`, id))
			}
		}
	}))
	t.Cleanup(api.Close)
	serveMetadataControl(t, api.Listener)
	invoke := func(ctx context.Context, flags string) (int, string, string) {
		var stderr bytes.Buffer
		var code int
		output := captureStdout(t, func() error {
			root := newCommandTree(func(parsed cli) error { return moveSession(ctx, parsed.command.(commandMove).args) })
			cmd, err := clapParse(root, strings.Fields("move "+flags))
			if err == nil {
				err = clapOf(cmd).run()
			}
			if err != nil {
				code = reportError(&stderr, err)
			}
			return nil
		})
		return code, output, stderr.String()
	}
	const pair = "--from-profile a --to-profile b "
	for _, flags := range []string{"--from-profile a", "--to-profile b",
		pair + "--session x",
		pair + "--target x",
		pair + "--profile x",
		pair + "--cpus 2 --memory-gib 4",
		pair + "--queue start",
		pair + "--cancel",
		pair + "--skip x",
		pair + "--clear-resources",
		pair + "--discard-untracked",
		pair + "--abort-operation",
		pair + "--subagents none",
		pair + "--orchestrators",
		pair + "--subagent-subtle x"} {
		if code, _, stderr := invoke(t.Context(), flags+" --dry-run"); code != 2 {
			t.Fatalf("%s: %d %s", flags, code, stderr)
		}
	}
	for flags, want := range map[string]string{"--json --from-profile a --to-profile a --dry-run": "same profile", "--json --from-profile a --to-profile= --dry-run": "need a profile name"} {
		if code, out, stderr := invoke(t.Context(), flags); code == 0 || !strings.Contains(out, want) {
			t.Fatalf("%s: %d %s %s", flags, code, out, stderr)
		}
	}
	assertRequests := func(want []string) {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		if !slices.Equal(requests, want) {
			t.Fatalf("requests %v, want %v", requests, want)
		}
		requests = nil
	}
	assertRequests(nil)
	preview := []string{"options", "list",
		"prepare a",
		"prepare b",
		"prepare c",
		"prepare d",
		"prepare e",
		"prepare f",
		"prepare g",
		"prepare h",
		"prepare i",
		"prepare j", "prepare k", "prepare l", "prepare m", "prepare n"}
	for _, mode := range []string{"--dry-run", "--yes", "cancel"} {
		ctx := t.Context()
		flags := mode
		if mode == "cancel" {
			var stop context.CancelFunc
			ctx, stop = context.WithCancel(ctx)
			defer stop()
			mu.Lock()
			cancel = stop
			mu.Unlock()
			flags = "--yes"
		}
		code, output, stderr := invoke(ctx, "--json "+pair+flags)
		if (code == 0) != (mode == "--dry-run") {
			t.Fatalf("%s: exit %d %s %s", mode, code, output, stderr)
		}
		var report profileMoveReport
		check(t, json.Unmarshal([]byte(output), &report))
		if report.From != "a" || report.To != "b" || report.DryRun != (mode == "--dry-run") || len(report.Sessions) != 15 || report.Sessions[1].Title != "Build" {
			t.Fatal(output)
		}
		var rows []string
		for _, row := range report.Sessions {
			reason := row.Reason
			if row.Status == "ambiguous" && strings.Contains(reason, "before retrying") {
				reason = "unknown"
			}
			rows = append(rows, strings.Join([]string{row.ID, row.Status, reason, row.OperationID}, "/"))
		}
		want := []string{"0/skipped/Session state is suspended/", "a/planned//",
			"b/skipped/Active turn/", "c/skipped/Queued commands/",
			"d/skipped/Would stop sub-agents/", "e/skipped/Requires a target or harness change/",
			"f/skipped/owner unavailable/", "g/planned//", "h/planned//", "i/planned//", "j/planned//", "k/skipped/Requires choices beyond a profile change/", "l/planned//",
			"m/planned//", "n/skipped/Drops attached directory /data/"}
		calls := preview
		totals := "0 0 0 0 7 8"
		if mode != "--dry-run" {
			want[1] = "a/moved//op-a"
			calls = append(slices.Clone(preview), "move a")
			if mode == "--yes" {
				copy(want[7:], []string{"g/skipped/now active/", "h/ambiguous/unknown/", "i/failed/broken/op-i", "j/moved//op-j"})
				want[12] = "l/ambiguous/Move will continue after the daemon upgrade/op-l"
				want[13] = "m/failed/HTTP 500 Internal Server Error: store unavailable/"
				calls = append(calls, "move g", "move h", "move i", "move j", "move l", "move m")
				totals = "2 2 2 0 7 9"
			} else {
				copy(want[7:], []string{"g/not-started//", "h/not-started//", "i/not-started//", "j/not-started//"})
				want[12] = "l/not-started//"
				want[13] = "m/not-started//"
				totals = "0 0 1 6 7 8"
			}
		}
		n := report.Totals
		if !slices.Equal(rows, want) || len(n) != 6 || fmt.Sprintln(n["ambiguous"], n["failed"], n["moved"], n["not_started"], n["planned"], n["skipped"]) != totals+"\n" {
			t.Fatalf("%s: %s", mode, output)
		}
		assertRequests(calls)
	}
	// Ctrl-C during a preparation: that session and every later one are not
	// started, the planned one is left alone, and nothing is moved.
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	mu.Lock()
	cancel, cancelPrepare = stop, "g"
	mu.Unlock()
	code, output, stderr := invoke(ctx, "--json "+pair+"--yes")
	var report profileMoveReport
	check(t, json.Unmarshal([]byte(output), &report))
	var rows []string
	for _, row := range report.Sessions {
		rows = append(rows, row.ID+"/"+row.Status)
	}
	if want := "0/skipped a/not-started b/skipped c/skipped d/skipped e/skipped f/skipped g/not-started h/not-started i/not-started j/not-started k/not-started l/not-started m/not-started n/not-started"; code == 0 || strings.Join(rows, " ") != want || report.Totals["planned"] != 1 || report.Error != "Move cancelled" {
		t.Fatalf("cancelled preparation: exit %d %s %s", code, output, stderr)
	}
	assertRequests(preview[:9])
	mu.Lock()
	cancel, cancelPrepare = nil, ""
	mu.Unlock()
	code, output, stderr = invoke(t.Context(), pair+"--dry-run")
	if code != 0 {
		t.Fatalf("human dry run: exit %d %s", code, stderr)
	}
	assertGolden(t, "move-profile-dry-run.txt", output)
	assertRequests(preview)

	statuses := func(output string) (profileMoveReport, string) {
		t.Helper()
		var report profileMoveReport
		check(t, json.Unmarshal([]byte(output), &report))
		var rows []string
		for _, row := range report.Sessions {
			rows = append(rows, row.ID+"/"+row.Status)
		}
		return report, strings.Join(rows, " ")
	}
	// The second Ctrl-C stops waiting for a Move that never answers: it is
	// ambiguous, not sent again, and nothing after it starts.
	mu.Lock()
	stallMove = "a"
	mu.Unlock()
	code, output, stderr = invoke(t.Context(), "--json "+pair+"--yes")
	report, got := statuses(output)
	if want := "0/skipped a/ambiguous b/skipped c/skipped d/skipped e/skipped f/skipped g/not-started h/not-started i/not-started j/not-started k/skipped l/not-started m/not-started n/skipped"; code == 0 || got != want || report.Error != "Move cancelled" {
		t.Fatalf("second interrupt: exit %d %s %s", code, output, stderr)
	}
	assertRequests(append(slices.Clone(preview), "move a"))
	// After Ctrl-C, a Move a draining daemon refused is not sent to the next
	// daemon: it was not started.
	ctx, stop = context.WithCancel(t.Context())
	defer stop()
	mu.Lock()
	cancel, stallMove, handoffMove = stop, "", "a"
	mu.Unlock()
	code, output, stderr = invoke(ctx, "--json "+pair+"--yes")
	report, got = statuses(output)
	if want := "0/skipped a/not-started b/skipped c/skipped d/skipped e/skipped f/skipped g/not-started h/not-started i/not-started j/not-started k/skipped l/not-started m/not-started n/skipped"; code == 0 || got != want || report.Error != "Move cancelled" || report.Sessions[1].Reason != "" {
		t.Fatalf("handoff after interrupt: exit %d %s %s", code, output, stderr)
	}
	assertRequests(append(slices.Clone(preview), "move a"))
	mu.Lock()
	cancel, handoffMove = nil, ""
	mu.Unlock()
	// A preparation that failed without a refusal decided nothing: the row
	// fails and so does the command, a dry run included.
	// Without a terminal and --yes, a batch with something to move lists it
	// and refuses; one with nothing to move succeeds.
	code, output, stderr = invoke(t.Context(), "--json "+pair)
	report, got = statuses(output)
	if code == 0 || !strings.Contains(report.Error, "require --yes") || !strings.Contains(got, "a/not-started") || report.Totals["planned"] != 7 {
		t.Fatalf("non-interactive batch: exit %d %s %s", code, output, stderr)
	}
	assertRequests(preview)
	code, output, stderr = invoke(t.Context(), "--json --from-profile b --to-profile c")
	if report, got = statuses(output); code != 0 || got != "z/skipped" || report.Error != "" {
		t.Fatalf("non-interactive empty batch: exit %d %s %s", code, output, stderr)
	}
	assertRequests([]string{"options", "list"})
	for _, mode := range []string{"--dry-run drop", "--dry-run 401", "--yes drop"} {
		flag, with, _ := strings.Cut(mode, " ")
		mu.Lock()
		failPrepare, failWith = "g", with
		mu.Unlock()
		code, output, stderr = invoke(t.Context(), "--json "+pair+flag)
		report, got = statuses(output)
		if code == 0 || !strings.Contains(got, "g/failed") || report.Totals["failed"] < 1 || report.Error == "" {
			t.Fatalf("%s with a failed preparation: exit %d %s %s", mode, code, output, stderr)
		}
		mu.Lock()
		moved := slices.Contains(requests, "move g")
		requests = nil
		mu.Unlock()
		if moved {
			t.Fatalf("%s moved a session whose preparation failed", mode)
		}
	}
	mu.Lock()
	failPrepare = ""
	mu.Unlock()
	// Profiles are checked before any session is prepared.
	for flags, want := range map[string][]string{
		"--from-profile x --to-profile b": {"no session uses it", "options", "list"},
		"--from-profile a --to-profile y": {"is not an enabled profile", "options"},
	} {
		code, output, stderr = invoke(t.Context(), "--json --dry-run "+flags)
		if code == 0 || !strings.Contains(output, want[0]) {
			t.Fatalf("%s: exit %d %s %s", flags, code, output, stderr)
		}
		assertRequests(want[1:])
	}
}
