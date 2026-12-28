package server

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func TestBrowserFeedIndexedRowsFollowChangesAndExceptions(t *testing.T) {
	parent := feedRow(t, "a-parent", "suspended")
	parent.State = "suspended"
	child := feedRow(t, "b-child", "running")
	child.SubagentParentID = &parent.ID
	decision := feedRow(t, "c-decision", "suspended")
	decision.State = "suspended"
	failure := feedRow(t, "d-failure", "suspended")
	failure.State = "suspended"
	snap := feedSnapshot(1, parent, child, decision, failure)
	for i := range 1000 {
		row := feedRow(t, fmt.Sprintf("history-%04d", i), "suspended")
		row.State = "suspended"
		snap.Sessions.Push(row)
	}
	snap.Sessions.IndexBrowserFeed()
	snap.DecisionCards.Insert("decision", core.DecisionCard{DecisionID: "decision", SessionID: decision.ID, Status: core.DecisionCardStatusOpen})
	snap.LaunchFailures = []ViewerLaunchFailure{{ID: "failure", SessionID: &failure.ID}}
	takeViewerSessionScanVisits()
	scope := browserFeedScopeOf(&snap)
	object, err := wireSnapshotWithScope(&snap, scope, nil, 0, l10n.Localizer{})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(object)
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Sessions []struct {
			ID string `json:"id"`
		} `json:"sessions"`
	}
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, row := range decoded.Sessions {
		ids = append(ids, row.ID)
	}
	if want := []string{"a-parent", "b-child", "c-decision", "d-failure"}; !slices.Equal(ids, want) {
		t.Fatalf("wire rows = %v, want %v", ids, want)
	}
	if visits := takeViewerSessionScanVisits(); visits != 0 {
		t.Fatalf("building scope and snapshot scanned %d rows", visits)
	}

	changed := snap
	changed.Sessions.Rows.GetMut(child.ID).State = "suspended"
	changed.DecisionCards.Remove("decision")
	changed.LaunchFailures = nil
	if got := browserFeedScopeOf(&changed); got.includes(parent.ID) || got.includes(child.ID) || got.includes(decision.ID) || got.includes(failure.ID) {
		t.Fatal("stale index kept stopped rows or their holder")
	}
	if !browserFeedScopeOf(&snap).includes(parent.ID) {
		t.Fatal("changing a copy changed the original snapshot")
	}
	changed.Sessions.Rows.GetMut(child.ID).State = "running"
	if !browserFeedScopeOf(&changed).includes(parent.ID) {
		t.Fatal("resumed child did not restore its holder")
	}
}

func TestBrowserFeedScopeAndInternedParity(t *testing.T) {
	parent := feedRow(t, "parent", "suspended")
	parent.State = "suspended"
	child := feedRow(t, "child", "suspended")
	child.State = core.SessionStateParked.AsStr()
	child.SubagentParentID = &parent.ID
	child.Verdict.LiveDashboard = true
	child.Capabilities.Open = true
	destroyed := feedRow(t, "destroyed", "suspended")
	destroyed.State = core.SessionStateDestroyedWithDataLoss.AsStr()
	destroyedNeedsPerson := feedRow(t, "destroyed-alert", "suspended")
	destroyedNeedsPerson.State = core.SessionStateDestroyedWithDataLoss.AsStr()
	destroyedNeedsPerson.Verdict.NeedsPerson = true
	destroyedNeedsPerson.Attention = core.SessionAttentionFailed
	live := feedRow(t, "live", "running")
	live.FormHolder = &parent.ID
	snap := feedSnapshot(1, parent, child, destroyed, destroyedNeedsPerson, live)
	scope := browserFeedScopeOf(&snap)
	if !scope.includes("parent") || !scope.includes("live") || scope.includes("child") || scope.includes("destroyed") || !scope.includes("destroyed-alert") {
		t.Fatal("incorrect holder, parked child, or destroyed-with-data-loss membership")
	}
	keys, err := internedKeysFromSnapshot(&snap, scope)
	if err != nil {
		t.Fatal(err)
	}
	expected := map[string]struct{}{}
	for row := range snap.Sessions.Iter() {
		if scope.includes(row.ID) {
			wire, err := WireRowOf(row, l10n.Localizer{})
			if err != nil {
				t.Fatal(err)
			}
			for key := range wire.Interned {
				expected[key] = struct{}{}
			}
		}
	}
	if !reflect.DeepEqual(keys, expected) {
		t.Fatalf("keys = %v, want %v", keys, expected)
	}
	snap.DecisionCards.Insert("decision", core.DecisionCard{DecisionID: "decision", SessionID: child.ID, Status: core.DecisionCardStatusOpen})
	if !browserFeedScopeOf(&snap).includes(child.ID) {
		t.Fatal("open decision omitted")
	}
}

func TestBrowserFeedScopeTransitions(t *testing.T) {
	row := feedRow(t, "session", "running")
	var feed testFeed
	frames, err := feed.start(feedSnapshot(1, row), nil)
	_ = mustEncode(t, frames, err)
	row.State = "suspended"
	frames, err = feed.update(feedSnapshot(2, row))
	frames = mustEncode(t, frames, err)
	changes := decodeFrame(t, frames[0])["sessions"].([]any)
	if len(changes) != 1 || changes[0].([]any)[1] != nil {
		t.Fatalf("removal: %v", changes)
	}
	row.State = "running"
	frames, err = feed.update(feedSnapshot(3, row))
	frames = mustEncode(t, frames, err)
	changes = decodeFrame(t, frames[0])["sessions"].([]any)
	if len(changes) != 1 || changes[0].([]any)[1] == nil {
		t.Fatalf("insertion: %v", changes)
	}
}

func TestViewerSessionsPageAndStoppedRow(t *testing.T) {
	app := newViewerApp(t, nil, func(s *ViewerSnapshot) {
		row := s.Sessions.Rows.GetMut("session-1")
		row.State = "suspended"
		row.Capabilities.Open = false
		row.Verdict.LiveDashboard = false
		row.Lifecycle = sessionruntime.ViewerLifecycleCategorySuspended
	}, nil)
	cookie := loginCookie(t, app.handler)
	for _, path := range []string{"/api/v1/viewer/sessions?scope=suspended&limit=1", "/api/v1/sessions/session-1/row"} {
		response := request(app.handler, http.MethodGet, path, cookieHeader(cookie), "")
		if response.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, response.Code, response.Body.String())
		}
	}
	for _, path := range []string{"/api/v1/viewer/sessions?scope=children", "/api/v1/viewer/sessions?scope=suspended&offset=-1"} {
		response := request(app.handler, http.MethodGet, path, cookieHeader(cookie), "")
		if response.Code != http.StatusBadRequest {
			t.Fatalf("%s: %d", path, response.Code)
		}
	}
}

func TestDecisionClosureRemovesStoppedSession(t *testing.T) {
	row := feedRow(t, "stopped", "suspended")
	row.State = "suspended"
	first := feedSnapshot(1, row)
	first.DecisionCards.Insert("d", core.DecisionCard{DecisionID: "d", SessionID: row.ID, Status: core.DecisionCardStatusOpen})
	var feed testFeed
	frames, err := feed.update(first)
	_ = mustEncode(t, frames, err)
	next := feedSnapshot(2, row)
	frames, err = feed.update(next)
	frames = mustEncode(t, frames, err)
	changes := decodeFrame(t, frames[0])["sessions"].([]any)
	if len(changes) != 1 || changes[0].([]any)[1] != nil {
		t.Fatalf("decision closure: %v", changes)
	}
}

func TestViewerSessionsFiltersAndChildren(t *testing.T) {
	app := newViewerApp(t, nil, func(s *ViewerSnapshot) {
		parent := feedRow(t, "parent", "running")
		parent.SubagentSessionIDs = []string{"live-worker", "worker", "reviewer"}
		parent.ReviewerSessionIDs = []string{"reviewer"}
		// A running child is in the live feed, so the children catalog omits it.
		liveWorker := feedRow(t, "live-worker", "running")
		liveWorker.SubagentParentID = &parent.ID
		worker := feedRow(t, "worker", "parked")
		worker.State = "parked"
		worker.SubagentParentID = &parent.ID
		reviewer := feedRow(t, "reviewer", "parked")
		reviewer.State = "parked"
		reviewer.SubagentParentID = &parent.ID
		a := feedRow(t, "a", "suspended")
		a.State = "suspended"
		a.Lifecycle = sessionruntime.ViewerLifecycleCategorySuspended
		a.WorkspaceID = "w"
		a.Title = "Find Me"
		a.UpdatedAt = "2026-01-02T00:00:00Z"
		b := a
		b.ID = "b"
		b.UpdatedAt = "2026-01-01T00:00:00Z"
		s.Sessions = ViewerSessionsFromRows([]ViewerSession{parent, liveWorker, worker, reviewer, a, b})
	}, nil)
	cookie := loginCookie(t, app.handler)
	for _, tc := range []struct {
		path, id string
		total    float64
	}{
		{"/api/v1/viewer/sessions?scope=suspended&workspace_id=w&q=FIND&limit=1", "a", 2},
		{"/api/v1/viewer/sessions?scope=children&parent_id=parent&child_kind=reviewer", "reviewer", 1},
		{"/api/v1/viewer/sessions?scope=children&parent_id=parent&child_kind=subagent", "worker", 1},
	} {
		response := request(app.handler, http.MethodGet, tc.path, cookieHeader(cookie), "")
		if response.Code != 200 {
			t.Fatalf("%s: %d %s", tc.path, response.Code, response.Body.String())
		}
		body := jsonBody(t, response)
		rows := body["sessions"].([]any)
		if body["total"] != tc.total || len(rows) != 1 || rows[0].(map[string]any)["id"] != tc.id {
			t.Fatalf("%s: %v", tc.path, body)
		}
	}
	for _, tc := range []struct {
		path   string
		status int
	}{
		{"/api/v1/viewer/sessions?scope=children&parent_id=missing", 404},
		{"/api/v1/viewer/sessions?scope=children&parent_id=parent&child_kind=bad", 400},
	} {
		response := request(app.handler, http.MethodGet, tc.path, cookieHeader(cookie), "")
		if response.Code != tc.status {
			t.Fatalf("%s: %d", tc.path, response.Code)
		}
	}
}

func TestBrowserFeedExceptionalMembership(t *testing.T) {
	base := feedRow(t, "s", "suspended")
	base.State = "suspended"
	cases := []struct {
		name string
		set  func(*ViewerSession)
	}{
		{"operation", func(s *ViewerSession) { s.Operation = &ViewerOperation{} }},
		{"transition", func(s *ViewerSession) { s.Transitioning = true }},
		{"elicitation", func(s *ViewerSession) { s.PendingElicitations = []core.ElicitationRequest{{}} }},
		{"notification", func(s *ViewerSession) { s.NotificationCard = &wiretypes.NotificationCard{} }},
		{"attention", func(s *ViewerSession) { s.Verdict.NeedsPerson = true; s.Attention = core.SessionAttentionNeedsInput }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			row := base
			tc.set(&row)
			if !isDirectlyIncludedInBrowserFeed(&row, nil, nil) {
				t.Fatal("exception excluded")
			}
		})
	}
	// Muting silences notifications but the row still needs a person, and the
	// desktop status bar counts it among the sessions that need you.
	base.Verdict.NeedsPerson = true
	base.Attention = core.SessionAttentionFailed
	base.NotificationsIgnored = true
	if !isDirectlyIncludedInBrowserFeed(&base, nil, nil) {
		t.Fatal("muted attention excluded")
	}
}

func TestInternedKeysParityForDetail(t *testing.T) {
	row := feedRow(t, "detail", "running")
	row.Capabilities.Open = true
	row.AvailableCommands = []ViewerMjCommand{{Name: "test", Description: "description", Source: ViewerCommandSourceMj}}
	row.ConfigOptions = []ViewerConfigOption{{Key: "model", Label: "Model", Choices: []ViewerConfigChoice{{Value: "v", Name: "name"}}}}
	row.CompatibleResumeTargets = []string{"one"}
	row.IncompatibleResumeTargets = []string{"two"}
	snapshot := feedSnapshot(1, row)
	keys, err := internedKeysFromSnapshot(&snapshot, browserFeedScopeOf(&snapshot))
	if err != nil {
		t.Fatal(err)
	}
	wire, err := WireRowOf(&row, l10n.Localizer{})
	if err != nil {
		t.Fatal(err)
	}
	expected := map[string]struct{}{}
	for key := range wire.Interned {
		expected[key] = struct{}{}
	}
	if !reflect.DeepEqual(keys, expected) || len(keys) != 5 {
		t.Fatalf("keys %v, want %v", keys, expected)
	}
}

func TestIncrementalScopeMatchesFreshScope(t *testing.T) {
	parent := feedRow(t, "parent", "suspended")
	parent.State = "suspended"
	child := feedRow(t, "child", "suspended")
	child.State = "parked"
	child.SubagentParentID = &parent.ID
	other := feedRow(t, "other", "suspended")
	other.State = "suspended"
	first := feedSnapshot(1, parent, child, other)
	first.DecisionCards.Insert("d", core.DecisionCard{DecisionID: "d", SessionID: child.ID, Status: core.DecisionCardStatusOpen})
	second := feedSnapshot(2, parent, child, other)
	row := second.Sessions.Rows.GetMut("other")
	row.Operation = &ViewerOperation{}
	row.FormHolder = &parent.ID
	scope := browserFeedScopeOf(&first)
	candidates := scope.advance(&first, &second)
	fresh := browserFeedScopeOf(&second)
	for _, id := range []string{"parent", "child", "other", "absent"} {
		if scope.includes(id) != fresh.includes(id) {
			t.Fatalf("%s membership differs", id)
		}
	}
	// parent stayed included (transferred from child's ancestor closure to other's FormHolder).
	for _, id := range []string{"child", "other"} {
		if _, ok := candidates[id]; !ok {
			t.Fatalf("missing candidate %s", id)
		}
	}
	if _, spurious := candidates["parent"]; spurious {
		t.Fatalf("parent membership did not change, should not be a candidate: %v", candidates)
	}
	if !reflect.DeepEqual(scope.direct, fresh.direct) || !reflect.DeepEqual(scope.holderCounts, fresh.holderCounts) || !reflect.DeepEqual(scope.openDecisionCounts, fresh.openDecisionCounts) || !reflect.DeepEqual(scope.heldBy, fresh.heldBy) {
		t.Fatalf("incremental scope differs: %#v vs %#v", scope, fresh)
	}

	// Clearing other's operation removes both other and its now-unreferenced parent.
	third := feedSnapshot(3, parent, child, other)
	candidates = scope.advance(&second, &third)
	fresh = browserFeedScopeOf(&third)
	if !candidates["parent"] || scope.includes("parent") || fresh.includes("parent") {
		t.Fatalf("parent should leave feed once last holder clears: candidates=%v includes=%v", candidates, scope.includes("parent"))
	}
}

func TestIncrementalScopeTracksMissingHolder(t *testing.T) {
	live := feedRow(t, "live", "running")
	holderID := "holder"
	live.FormHolder = &holderID
	gp := feedRow(t, "gp", "suspended")
	gp.State = "suspended"
	first := feedSnapshot(1, live, gp)
	scope := browserFeedScopeOf(&first)
	if scope.includes(holderID) || scope.includes("gp") {
		t.Fatal("missing holder or unlinked grandparent should not be included yet")
	}
	holder := feedRow(t, holderID, "suspended")
	holder.State = "suspended"
	holder.SubagentParentID = &gp.ID
	second := feedSnapshot(2, live, holder, gp)
	candidates := scope.advance(&first, &second)
	fresh := browserFeedScopeOf(&second)
	if candidates[holderID] || !scope.includes(holderID) || candidates["gp"] || !scope.includes("gp") {
		t.Fatalf("holder + transitive ancestor insertion was not detected: candidates=%v", candidates)
	}
	if !reflect.DeepEqual(scope.holderCounts, fresh.holderCounts) || !reflect.DeepEqual(scope.heldBy, fresh.heldBy) {
		t.Fatalf("incremental scope differs after insertion: %#v vs %#v", scope, fresh)
	}
	third := feedSnapshot(3, live, gp)
	candidates = scope.advance(&second, &third)
	fresh = browserFeedScopeOf(&third)
	if !candidates[holderID] || scope.includes(holderID) || !candidates["gp"] || scope.includes("gp") {
		t.Fatalf("holder + transitive ancestor deletion was not detected: candidates=%v", candidates)
	}
	if !reflect.DeepEqual(scope.holderCounts, fresh.holderCounts) || !reflect.DeepEqual(scope.heldBy, fresh.heldBy) {
		t.Fatalf("incremental scope differs after deletion: %#v vs %#v", scope, fresh)
	}
}

func TestIncrementalScopeSkipsDescendantRecomputeOnMetadataOnlyAncestorEdit(t *testing.T) {
	gp1 := feedRow(t, "gp-1", "suspended")
	gp1.State = "suspended"
	gp2 := feedRow(t, "gp-2", "suspended")
	gp2.State = "suspended"
	mid := feedRow(t, "mid", "suspended")
	mid.State = "suspended"
	mid.SubagentParentID = &gp1.ID
	child := feedRow(t, "child", "running")
	child.SubagentParentID = &mid.ID

	first := feedSnapshot(1, gp1, gp2, mid, child)
	scope := browserFeedScopeOf(&first)
	if len(scope.directHolders["child"]) != 2 {
		t.Fatalf("expected [mid gp-1] holders, got %v", scope.directHolders["child"])
	}
	beforeBacking := &scope.directHolders["child"][0]

	// Metadata-only edit to a held ancestor must not rebuild live descendants' holder chains.
	midEdited := mid
	midEdited.Title = "Renamed ancestor"
	second := feedSnapshot(2, gp1, gp2, midEdited, child)
	candidates := scope.advance(&first, &second)
	if !candidates["mid"] || len(candidates) != 1 {
		t.Fatalf("expected only mid in candidates, got %v", candidates)
	}
	if &scope.directHolders["child"][0] != beforeBacking {
		t.Fatal("metadata-only ancestor edit unexpectedly recomputed descendant directHolders")
	}

	// Reparenting the held ancestor must recompute descendants and match a fresh scope.
	midReparented := midEdited
	midReparented.SubagentParentID = &gp2.ID
	third := feedSnapshot(3, gp1, gp2, midReparented, child)
	candidates = scope.advance(&second, &third)
	fresh := browserFeedScopeOf(&third)
	if !candidates["gp-1"] || scope.includes("gp-1") || candidates["gp-2"] || !scope.includes("gp-2") {
		t.Fatalf("reparenting did not swap held grandparents: candidates=%v gp1=%v gp2=%v", candidates, scope.includes("gp-1"), scope.includes("gp-2"))
	}
	if !reflect.DeepEqual(scope.directHolders, fresh.directHolders) || !reflect.DeepEqual(scope.holderCounts, fresh.holderCounts) || !reflect.DeepEqual(scope.heldBy, fresh.heldBy) {
		t.Fatalf("incremental scope differs after reparent: %#v vs %#v", scope, fresh)
	}
}

func TestViewerSessionsCursorPagination(t *testing.T) {
	app := newViewerApp(t, nil, func(s *ViewerSnapshot) {
		parent := feedRow(t, "parent", "running")
		parent.SubagentSessionIDs = []string{"c1", "c2", "c3", "c4"}
		rows := []ViewerSession{parent}
		// The store writes whole-second `Z` and fractional `+00:00` forms, whose
		// text order differs from their time order ("…:00Z" sorts after "…:00.500+00:00").
		for id, updated := range map[string]string{
			"a": "2026-12-11T12:00:00.500+00:00",
			"b": "2026-12-11T12:00:00Z",
			"c": "2026-12-11T11:59:59.25+00:00",
			"d": "2026-12-11T11:00:00Z",
		} {
			row := feedRow(t, id, "suspended")
			row.State = "suspended"
			row.Lifecycle = sessionruntime.ViewerLifecycleCategorySuspended
			row.UpdatedAt = updated
			rows = append(rows, row)
		}
		for _, id := range parent.SubagentSessionIDs {
			row := feedRow(t, id, "parked")
			row.State = "parked"
			row.SubagentParentID = &parent.ID
			row.Title = id
			rows = append(rows, row)
		}
		s.Sessions = ViewerSessionsFromRows(rows)
	}, nil)
	cookie := loginCookie(t, app.handler)
	get := func(path string) map[string]any {
		t.Helper()
		r := request(app.handler, http.MethodGet, path, cookieHeader(cookie), "")
		if r.Code != 200 {
			t.Fatalf("%s: %d %s", path, r.Code, r.Body.String())
		}
		return jsonBody(t, r)
	}
	ids := func(body map[string]any) []string {
		t.Helper()
		var result []string
		for _, row := range body["sessions"].([]any) {
			result = append(result, row.(map[string]any)["id"].(string))
		}
		return result
	}
	first := get("/api/v1/viewer/sessions?scope=suspended&limit=2")
	if !reflect.DeepEqual(ids(first), []string{"a", "b"}) {
		t.Fatal(first)
	}
	cursor := first["next_cursor"].(string)
	app.server.snapshotTx.SendModify(func(s *ViewerSnapshot) {
		row := s.Sessions.Rows.GetMut("a")
		row.State = "running"
		row.Lifecycle = sessionruntime.ViewerLifecycleCategory("")
	})
	second := get("/api/v1/viewer/sessions?scope=suspended&limit=2&cursor=" + url.QueryEscape(cursor))
	if !reflect.DeepEqual(ids(second), []string{"c", "d"}) || second["has_more"] != false || second["total"] != float64(3) {
		t.Fatal(second)
	}
	first = get("/api/v1/viewer/sessions?scope=children&parent_id=parent&limit=2")
	if !reflect.DeepEqual(ids(first), []string{"c1", "c2"}) {
		t.Fatal(first)
	}
	cursor = first["next_cursor"].(string)
	// A newer message moves c3 ahead of the cursor, which a flagged older
	// child (c4) does not do.
	newest := int64(9_000_000_000_000)
	app.server.snapshotTx.SendModify(func(s *ViewerSnapshot) {
		s.Sessions.Rows.GetMut("c3").LastMessageAtMs = &newest
		s.Sessions.Rows.GetMut("c4").Attention = core.SessionAttentionNeedsInput
	})
	second = get("/api/v1/viewer/sessions?scope=children&parent_id=parent&limit=2&cursor=" + url.QueryEscape(cursor))
	if !reflect.DeepEqual(ids(second), []string{"c4"}) {
		t.Fatal(second)
	}
	if all := get("/api/v1/viewer/sessions?scope=children&parent_id=parent&limit=4"); !reflect.DeepEqual(ids(all), []string{"c3", "c1", "c2", "c4"}) {
		t.Fatal(all)
	}
	wrong := base64.RawURLEncoding.EncodeToString([]byte(`{"scope":"children","id":"x"}`))
	for _, value := range []string{"%%%", wrong, base64.RawURLEncoding.EncodeToString([]byte(`{"scope":"suspended"}`))} {
		r := request(app.handler, http.MethodGet, "/api/v1/viewer/sessions?scope=suspended&cursor="+url.QueryEscape(value), cookieHeader(cookie), "")
		if r.Code != 400 {
			t.Fatalf("cursor %q: %d", value, r.Code)
		}
	}
}

func TestViewerFeedOnDemandListInvalidation(t *testing.T) {
	suspended := feedRow(t, "suspended", "suspended")
	suspended.State = "suspended"
	parent := "parent-A"
	child := feedRow(t, "child", "suspended")
	child.State = "parked"
	child.SubagentParentID = &parent
	live := feedRow(t, "live", "running")
	var feed testFeed
	frames, err := feed.update(feedSnapshot(1, suspended, child, live))
	_ = mustEncode(t, frames, err)

	// Removing an excluded top-level row still invalidates the suspended list.
	frames, err = feed.update(feedSnapshot(2, child, live))
	frames = mustEncode(t, frames, err)
	delta := decodeFrame(t, frames[0])
	if delta["suspended_sessions_changed"] != true || delta["children_changed_parents"] != nil {
		t.Fatalf("suspended removal: %v", delta)
	}

	// Removing an excluded child invalidates only its parent's child list.
	frames, err = feed.update(feedSnapshot(3, live))
	frames = mustEncode(t, frames, err)
	delta = decodeFrame(t, frames[0])
	if delta["suspended_sessions_changed"] != nil || !reflect.DeepEqual(delta["children_changed_parents"], []any{"parent-A"}) {
		t.Fatalf("child removal: %v", delta)
	}

	live.Title = "updated"
	frames, err = feed.update(feedSnapshot(4, live))
	frames = mustEncode(t, frames, err)
	delta = decodeFrame(t, frames[0])
	if delta["suspended_sessions_changed"] != nil || delta["children_changed_parents"] != nil {
		t.Fatalf("live update: %v", delta)
	}
}

func TestViewerFeedSuspendedRowRemainsLiveAndExcludedDetail(t *testing.T) {
	root := feedRow(t, "root", "running")
	child := feedRow(t, "child", "suspended")
	child.State = "parked"
	child.SubagentParentID = &root.ID
	stopped := feedRow(t, "stopped", "suspended")
	stopped.State = "suspended"
	first := feedSnapshot(1, root, child, stopped)
	first.DecisionCards.Insert("d", core.DecisionCard{DecisionID: "d", SessionID: root.ID, Status: core.DecisionCardStatusOpen})
	var feed testFeed
	frames, err := feed.update(first)
	_ = mustEncode(t, frames, err)
	root.State = "suspended"
	root.Lifecycle = sessionruntime.ViewerLifecycleCategorySuspended
	child.Title = "renamed"
	second := feedSnapshot(2, root, child)
	second.DecisionCards.Insert("d", core.DecisionCard{DecisionID: "d", SessionID: root.ID, Status: core.DecisionCardStatusOpen})
	frames, err = feed.update(second)
	frames = mustEncode(t, frames, err)
	delta := decodeFrame(t, frames[0])
	if delta["suspended_sessions_changed"] != true || !reflect.DeepEqual(delta["children_changed_parents"], []any{"root"}) {
		t.Fatalf("hints: %v", delta)
	}
	if !reflect.DeepEqual(delta["detail_changed"], []any{"child", "stopped"}) {
		t.Fatalf("detail: %v", delta)
	}
	sessions := delta["sessions"].([]any)
	if len(sessions) != 1 || sessions[0].([]any)[0] != "root" || sessions[0].([]any)[1] == nil {
		t.Fatalf("sessions: %v", sessions)
	}
}

func TestViewerSessionsSearchesSnippetAndLocation(t *testing.T) {
	app := newViewerApp(t, nil, func(s *ViewerSnapshot) {
		rows := []ViewerSession{}
		for _, id := range []string{"question", "notification", "location", "preview"} {
			row := feedRow(t, id, "suspended")
			row.State = "suspended"
			row.Lifecycle = sessionruntime.ViewerLifecycleCategorySuspended
			switch id {
			case "question":
				text := "QuestionZebra"
				row.QuestionMessage = &text
			case "notification":
				row.NotificationCard = &wiretypes.NotificationCard{Entries: []core.NotificationStackEntry{{Message: core.EntryMessageFound{Value: "NoticeYak"}}}}
			case "location":
				row.DisplayLocation = "LocationOtter"
			case "preview":
				row.Preview = []string{"PreviewGiraffe"}
			}
			rows = append(rows, row)
		}
		s.Sessions = ViewerSessionsFromRows(rows)
	}, nil)
	cookie := loginCookie(t, app.handler)
	for _, tc := range []struct{ query, id string }{{"questionzebra", "question"}, {"noticeyak", "notification"}, {"locationotter", "location"}, {"previewgiraffe", "preview"}} {
		response := request(app.handler, http.MethodGet, "/api/v1/viewer/sessions?scope=suspended&q="+tc.query, cookieHeader(cookie), "")
		if response.Code != 200 {
			t.Fatalf("%s: %d %s", tc.query, response.Code, response.Body.String())
		}
		rows := jsonBody(t, response)["sessions"].([]any)
		if len(rows) != 1 || rows[0].(map[string]any)["id"] != tc.id {
			t.Fatalf("%s: %v", tc.query, rows)
		}
	}
	// Substrings from unrelated translations must not falsely match ordinary suspended rows.
	app2 := newViewerApp(t, nil, func(s *ViewerSnapshot) {
		db := feedRow(t, "db", "suspended")
		db.State = "suspended"
		db.Lifecycle = sessionruntime.ViewerLifecycleCategorySuspended
		db.Title = "database migration"
		other := feedRow(t, "other", "suspended")
		other.State = "suspended"
		other.Lifecycle = sessionruntime.ViewerLifecycleCategorySuspended
		other.Title = "frontend layout"
		s.Sessions = ViewerSessionsFromRows([]ViewerSession{db, other})
	}, nil)
	cookie2 := loginCookie(t, app2.handler)
	response := request(app2.handler, http.MethodGet, "/api/v1/viewer/sessions?scope=suspended&q=da", cookieHeader(cookie2), "")
	if response.Code != 200 {
		t.Fatalf("da: %d %s", response.Code, response.Body.String())
	}
	rows := jsonBody(t, response)["sessions"].([]any)
	if len(rows) != 1 || rows[0].(map[string]any)["id"] != "db" {
		t.Fatalf("da: %v", rows)
	}
	// A search matches the words its reader reads. The launch error, the
	// failed Move's notice that repeats it, and the preview are delivered in
	// the language of the request, so a reader of Spanish finds them by the
	// Spanish words and not by English ones they never see, in any letter
	// case.
	var launchRecovery *sessiontypes.ViewerMoveRecovery
	app3 := newViewerApp(t, nil, func(s *ViewerSnapshot) {
		settings := l10n.Msg("Settings")
		launch := feedRow(t, "launch", "suspended")
		launch.State = "suspended"
		launch.Lifecycle = sessionruntime.ViewerLifecycleCategorySuspended
		launch.LaunchError = ptr(settings.English())
		launch.LaunchErrorWords = &settings
		launch.MoveRecovery = &sessiontypes.ViewerMoveRecovery{OperationID: "move-1", Phase: "failed", FailureNotice: ptr(settings.English())}
		launchRecovery = launch.MoveRecovery
		preview := feedRow(t, "preview", "suspended")
		preview.State = "suspended"
		preview.Lifecycle = sessionruntime.ViewerLifecycleCategorySuspended
		preview.Preview = []string{"Mjolnir: " + settings.English()}
		preview.PreviewEntries = []*client.BrowserTranscriptEntry{{Role: "system", Label: "Mjolnir", Lines: []string{settings.English()}, Words: &settings}}
		s.Sessions = ViewerSessionsFromRows([]ViewerSession{launch, preview})
	}, nil)
	cookie3 := loginCookie(t, app3.handler)
	for _, tc := range []struct {
		language, query string
		found           bool
	}{
		{"", "settings", true},
		{"es", "settings", false},
		{"es", "Configuración", true},
		{"es", "CONFIGURACIÓN", true},
		{"fr", "settings", false},
		{"fr", "paramètres", true},
		{"fr", "PARAMÈTRES", true},
	} {
		headers := cookieHeader(cookie3)
		if tc.language != "" {
			headers["Accept-Language"] = tc.language
		}
		response := request(app3.handler, http.MethodGet, "/api/v1/viewer/sessions?scope=suspended&q="+url.QueryEscape(tc.query), headers, "")
		if response.Code != 200 {
			t.Fatalf("%s %q: %d %s", tc.language, tc.query, response.Code, response.Body.String())
		}
		ids := []string{}
		for _, row := range jsonBody(t, response)["sessions"].([]any) {
			fields := row.(map[string]any)
			ids = append(ids, fields["id"].(string))
			if recovery, ok := fields["move_recovery"].(map[string]any); ok && recovery["failure_notice"] != fields["launch_error"] {
				t.Errorf("%s %q: move_recovery.failure_notice %q beside launch_error %q", tc.language, tc.query, recovery["failure_notice"], fields["launch_error"])
			}
		}
		slices.Sort(ids)
		want := []string{}
		if tc.found {
			want = []string{"launch", "preview"}
		}
		if !slices.Equal(ids, want) {
			t.Errorf("%s %q: found %v, want %v", tc.language, tc.query, ids, want)
		}
	}
	// Wording a row for a reader copies the Move it shows; the snapshot's
	// own stays English for the next reader.
	if got := *launchRecovery.FailureNotice; got != "Settings" {
		t.Errorf("snapshot failure notice = %q, want Settings", got)
	}
}

func TestViewerSessionsSuspendedScopeIncludesRecoveryHolds(t *testing.T) {
	destroy := feedRow(t, "destroy", "failed")
	destroy.State = core.SessionStateError.AsStr()
	destroy.Verdict.FailedDestroy = true
	held := feedRow(t, "held", "failed")
	held.State = core.SessionStateError.AsStr()
	held.Verdict.ContainerUpgrade = core.RecoveryHoldHeldUpgrade
	committed := feedRow(t, "committed", "failed")
	committed.State = held.State
	committed.Verdict.ContainerUpgrade = core.RecoveryHoldCommittedUpgrade
	plain := feedRow(t, "plain", "failed")
	plain.State = held.State
	running := feedRow(t, "running", "running")
	running.Verdict.ContainerUpgrade = committed.Verdict.ContainerUpgrade
	child := feedRow(t, "child", "failed")
	child.State = held.State
	child.SubagentParentID = &running.ID
	child.Verdict.ContainerUpgrade = held.Verdict.ContainerUpgrade
	lost := feedRow(t, "lost", "failed")
	lost.State = core.SessionStateLost.AsStr()
	lost.Verdict.ContainerUpgrade = held.Verdict.ContainerUpgrade
	lostDestroy := feedRow(t, "lost-destroy", "failed")
	lostDestroy.State = lost.State
	lostDestroy.Verdict.FailedDestroy = true

	app := newViewerApp(t, nil, func(s *ViewerSnapshot) {
		s.Sessions = ViewerSessionsFromRows([]ViewerSession{destroy, held, committed, plain, running, child, lost, lostDestroy})
	}, nil)
	cookie := loginCookie(t, app.handler)
	resp := request(app.handler, http.MethodGet, "/api/v1/viewer/sessions?scope=suspended", cookieHeader(cookie), "")
	if resp.Code != http.StatusOK {
		t.Fatalf("suspended: %d %s", resp.Code, resp.Body.String())
	}
	rows := jsonBody(t, resp)["sessions"].([]any)
	ids := make(map[string]bool)
	for _, row := range rows {
		ids[row.(map[string]any)["id"].(string)] = true
	}
	if len(rows) != 4 || !ids[destroy.ID] || !ids[lostDestroy.ID] || !ids[held.ID] || !ids[committed.ID] {
		t.Fatalf("suspended rows: %v", ids)
	}
}

func TestViewerSessionsStoppedScopeIncludesDismissedFailedRoots(t *testing.T) {
	live := feedRow(t, "live-root", "running")
	susp := feedRow(t, "susp-root", "suspended")
	susp.State = "suspended"
	susp.Lifecycle = sessionruntime.ViewerLifecycleCategorySuspended
	susp.UpdatedAt = "2026-12-10T03:00:00Z"

	lost := feedRow(t, "lost-root", "failed")
	lost.State = core.SessionStateLost.AsStr()
	lost.Lifecycle = sessionruntime.ViewerLifecycleCategoryFailed
	lost.Attention = core.SessionAttentionInactive
	lost.Capabilities.Resume = false
	lost.UpdatedAt = "2026-12-10T02:00:00Z"

	dataLoss := feedRow(t, "loss-root", "failed")
	dataLoss.State = core.SessionStateDestroyedWithDataLoss.AsStr()
	dataLoss.Lifecycle = sessionruntime.ViewerLifecycleCategoryFailed
	dataLoss.Attention = core.SessionAttentionInactive
	dataLoss.Capabilities.Resume = false
	dataLoss.UpdatedAt = "2026-12-10T01:00:00Z"

	parentID := live.ID
	parkedChild := feedRow(t, "parked-child", "suspended")
	parkedChild.State = core.SessionStateParked.AsStr()
	parkedChild.SubagentParentID = &parentID

	app := newViewerApp(t, nil, func(s *ViewerSnapshot) {
		s.Sessions = ViewerSessionsFromRows([]ViewerSession{live, susp, lost, dataLoss, parkedChild})
	}, nil)
	cookie := loginCookie(t, app.handler)

	// The recovery catalog excludes lost and destroyed roots.
	suspResp := request(app.handler, http.MethodGet, "/api/v1/viewer/sessions?scope=suspended", cookieHeader(cookie), "")
	if suspResp.Code != 200 {
		t.Fatalf("suspended: %d %s", suspResp.Code, suspResp.Body.String())
	}
	suspBody := jsonBody(t, suspResp)
	if suspRows := suspBody["sessions"].([]any); len(suspRows) != 1 || suspRows[0].(map[string]any)["id"] != "susp-root" {
		t.Fatalf("suspended rows: %v", suspRows)
	}

	// scope=stopped includes suspended plus dismissed lost/destroyed-with-data-loss roots and paginates with its own cursor scope.
	page1Resp := request(app.handler, http.MethodGet, "/api/v1/viewer/sessions?scope=stopped&limit=2", cookieHeader(cookie), "")
	if page1Resp.Code != 200 {
		t.Fatalf("stopped page 1: %d %s", page1Resp.Code, page1Resp.Body.String())
	}
	page1 := jsonBody(t, page1Resp)
	if page1["total"].(float64) != 3 || page1["has_more"] != true {
		t.Fatalf("stopped page 1 meta: %v", page1)
	}
	p1Rows := page1["sessions"].([]any)
	if len(p1Rows) != 2 || p1Rows[0].(map[string]any)["id"] != "susp-root" || p1Rows[1].(map[string]any)["id"] != "lost-root" {
		t.Fatalf("stopped page 1 rows: %v", p1Rows)
	}
	nextCursor := page1["next_cursor"].(string)

	// Cursor from scope=stopped must be rejected by scope=suspended.
	wrongScope := request(app.handler, http.MethodGet, "/api/v1/viewer/sessions?scope=suspended&cursor="+nextCursor, cookieHeader(cookie), "")
	if wrongScope.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for cross-scope cursor, got %d", wrongScope.Code)
	}

	page2Resp := request(app.handler, http.MethodGet, "/api/v1/viewer/sessions?scope=stopped&limit=2&cursor="+nextCursor, cookieHeader(cookie), "")
	if page2Resp.Code != 200 {
		t.Fatalf("stopped page 2: %d %s", page2Resp.Code, page2Resp.Body.String())
	}
	page2 := jsonBody(t, page2Resp)
	p2Rows := page2["sessions"].([]any)
	if len(p2Rows) != 1 || p2Rows[0].(map[string]any)["id"] != "loss-root" || page2["has_more"] != false {
		t.Fatalf("stopped page 2: %v", page2)
	}

	// Feed deltas invalidate the stopped/suspended catalog when a dismissed failed root changes or is destroyed.
	var feed testFeed
	frames, err := feed.update(feedSnapshot(1, live, lost, dataLoss))
	_ = mustEncode(t, frames, err)
	frames, err = feed.update(feedSnapshot(2, live, dataLoss))
	frames = mustEncode(t, frames, err)
	delta := decodeFrame(t, frames[0])
	if delta["suspended_sessions_changed"] != true {
		t.Fatalf("expected suspended_sessions_changed on dismissed lost root destroy: %v", delta)
	}
	if !reflect.DeepEqual(delta["detail_changed"], []any{"lost-root"}) {
		t.Fatalf("expected detail_changed for destroyed dismissed lost root: %v", delta)
	}
}

func TestViewerMetadataTotalSessionsTracksExcludedDestroy(t *testing.T) {
	stopped := feedRow(t, "quiet-stopped", "suspended")
	stopped.State = "suspended"
	stopped.Lifecycle = sessionruntime.ViewerLifecycleCategorySuspended
	var feed testFeed
	initial, err := feed.start(feedSnapshot(1, stopped), nil)
	initial = mustEncode(t, initial, err)
	snap := decodeFrame(t, initial[0])["snapshot"].(map[string]any)
	if snap["total_sessions"].(float64) != 1 {
		t.Fatalf("initial total_sessions = %v, want 1", snap["total_sessions"])
	}
	if rows := snap["sessions"].([]any); len(rows) != 0 {
		t.Fatalf("expected quiet stopped row omitted from snapshot: %v", rows)
	}

	// Unchanged count must omit total_sessions from delta metadata.
	unchanged, err := feed.update(feedSnapshot(2, stopped))
	unchanged = mustEncode(t, unchanged, err)
	if _, present := decodeFrame(t, unchanged[0])["metadata"].(map[string]any)["total_sessions"]; present {
		t.Fatalf("unexpected total_sessions in unchanged delta metadata")
	}

	// Destroying the last excluded stopped row updates total_sessions to 0 even with no live row changes.
	destroyed, err := feed.update(feedSnapshot(3))
	destroyed = mustEncode(t, destroyed, err)
	meta := decodeFrame(t, destroyed[0])["metadata"].(map[string]any)
	if meta["total_sessions"] != float64(0) {
		t.Fatalf("after destroy total_sessions = %v, want 0", meta["total_sessions"])
	}
}

func TestViewerFeedScopeRetainsLaunchFailureSession(t *testing.T) {
	stopped := feedRow(t, "stopped-launch", "suspended")
	stopped.State = "suspended"
	stopped.Lifecycle = sessionruntime.ViewerLifecycleCategorySuspended
	missingID := "rolled-back"

	first := feedSnapshot(1, stopped)
	var feed testFeed
	frames, err := feed.start(first, nil)
	frames = mustEncode(t, frames, err)
	if rows := decodeFrame(t, frames[0])["snapshot"].(map[string]any)["sessions"].([]any); len(rows) != 0 {
		t.Fatalf("expected stopped row excluded initially: %v", rows)
	}

	// Launch failure naming an existing quiet stopped row brings it into the live feed;
	// a failure naming a rolled-back/deleted session emits no phantom row or detail_changed.
	withFailures := feedSnapshot(2, stopped)
	withFailures.LaunchFailures = []ViewerLaunchFailure{
		{ID: "lf-1", WorkspaceID: "w1", SessionID: &stopped.ID},
		{ID: "lf-2", WorkspaceID: "w1", SessionID: &missingID},
	}
	frames, err = feed.update(withFailures)
	frames = mustEncode(t, frames, err)
	delta := decodeFrame(t, frames[0])
	sessions := delta["sessions"].([]any)
	if len(sessions) != 1 || sessions[0].([]any)[0] != stopped.ID || sessions[0].([]any)[1] == nil {
		t.Fatalf("expected stopped-launch included on launch failure: %v", sessions)
	}
	if details := delta["detail_changed"].([]any); len(details) != 0 {
		t.Fatalf("unexpected detail_changed for missing launch failure session: %v", details)
	}
	if fresh := browserFeedScopeOf(&withFailures); !fresh.includes(stopped.ID) || fresh.includes(missingID) {
		t.Fatalf("fresh scope mismatch for launch failures")
	}

	// Dismissing the failure removes the quiet stopped row from the live feed again.
	cleared := feedSnapshot(3, stopped)
	frames, err = feed.update(cleared)
	frames = mustEncode(t, frames, err)
	delta = decodeFrame(t, frames[0])
	sessions = delta["sessions"].([]any)
	if len(sessions) != 1 || sessions[0].([]any)[0] != stopped.ID || sessions[0].([]any)[1] != nil {
		t.Fatalf("expected stopped-launch removal after dismissal: %v", sessions)
	}
}

func TestViewerSessionsSearchScopeMatchesStoppedAndParkedChildren(t *testing.T) {
	live := feedRow(t, "live-parent", "running")
	live.Title = "Needle Live parent"
	susp := feedRow(t, "susp-root", "suspended")
	susp.State = "suspended"
	susp.Lifecycle = sessionruntime.ViewerLifecycleCategorySuspended
	susp.Title = "Needle Alpha suspended"
	susp.UpdatedAt = "2026-12-10T02:00:00Z"

	parentID := live.ID
	parked := feedRow(t, "parked-child", "suspended")
	parked.State = core.SessionStateParked.AsStr()
	parked.SubagentParentID = &parentID
	parked.Title = "Needle Beta parked"
	parked.UpdatedAt = "2026-12-10T03:00:00Z"

	stoppedParentID := susp.ID
	parkedUnderStopped := feedRow(t, "parked-under-stopped", "suspended")
	parkedUnderStopped.State = core.SessionStateParked.AsStr()
	parkedUnderStopped.SubagentParentID = &stoppedParentID
	parkedUnderStopped.Title = "Orchid child under stopped"
	parkedUnderStopped.UpdatedAt = "2026-12-10T01:00:00Z"

	app := newViewerApp(t, nil, func(s *ViewerSnapshot) {
		s.Sessions = ViewerSessionsFromRows([]ViewerSession{live, susp, parked, parkedUnderStopped})
	}, nil)
	cookie := loginCookie(t, app.handler)

	// Empty query is rejected for scope=search.
	bad := request(app.handler, http.MethodGet, "/api/v1/viewer/sessions?scope=search&q=+", cookieHeader(cookie), "")
	if bad.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty search q, got %d", bad.Code)
	}

	// Search by unique parked child title returns the parked child (and excludes live rows).
	byTitle := request(app.handler, http.MethodGet, "/api/v1/viewer/sessions?scope=search&q=beta+parked", cookieHeader(cookie), "")
	if byTitle.Code != http.StatusOK {
		t.Fatalf("search by title: %d %s", byTitle.Code, byTitle.Body.String())
	}
	titleRows := jsonBody(t, byTitle)["sessions"].([]any)
	if len(titleRows) != 1 || titleRows[0].(map[string]any)["id"] != "parked-child" {
		t.Fatalf("search by title rows: %v", titleRows)
	}

	// Unfiltered scope=stopped remains strictly root-only (never loads parked children).
	unfilteredStopped := request(app.handler, http.MethodGet, "/api/v1/viewer/sessions?scope=stopped", cookieHeader(cookie), "")
	if unfilteredStopped.Code != http.StatusOK {
		t.Fatalf("unfiltered stopped: %d %s", unfilteredStopped.Code, unfilteredStopped.Body.String())
	}
	unfilteredRows := jsonBody(t, unfilteredStopped)["sessions"].([]any)
	if len(unfilteredRows) != 1 || unfilteredRows[0].(map[string]any)["id"] != "susp-root" {
		t.Fatalf("unfiltered stopped rows: %v", unfilteredRows)
	}

	// Filtered scope=stopped returns matching parked descendants under live parents so the sidebar keeps the branch visible.
	stoppedByLiveChild := request(app.handler, http.MethodGet, "/api/v1/viewer/sessions?scope=stopped&q=beta+parked", cookieHeader(cookie), "")
	if stoppedByLiveChild.Code != http.StatusOK {
		t.Fatalf("stopped by live child: %d %s", stoppedByLiveChild.Code, stoppedByLiveChild.Body.String())
	}
	liveChildRows := jsonBody(t, stoppedByLiveChild)["sessions"].([]any)
	if len(liveChildRows) != 1 || liveChildRows[0].(map[string]any)["id"] != "parked-child" {
		t.Fatalf("stopped by live child rows: %v", liveChildRows)
	}

	// Filtered scope=stopped also returns a stopped parent alongside its matching parked child.
	stoppedByStoppedChild := request(app.handler, http.MethodGet, "/api/v1/viewer/sessions?scope=stopped&q=orchid", cookieHeader(cookie), "")
	if stoppedByStoppedChild.Code != http.StatusOK {
		t.Fatalf("stopped by stopped child: %d %s", stoppedByStoppedChild.Code, stoppedByStoppedChild.Body.String())
	}
	var orchidIDs []string
	for _, raw := range jsonBody(t, stoppedByStoppedChild)["sessions"].([]any) {
		orchidIDs = append(orchidIDs, raw.(map[string]any)["id"].(string))
	}
	slices.Sort(orchidIDs)
	if !reflect.DeepEqual(orchidIDs, []string{"parked-under-stopped", "susp-root"}) {
		t.Fatalf("stopped by stopped child ids: %v", orchidIDs)
	}

	// Paginated search across both parked children and quiet suspended roots uses its own cursor scope.
	p1 := request(app.handler, http.MethodGet, "/api/v1/viewer/sessions?scope=search&q=needle&limit=1", cookieHeader(cookie), "")
	if p1.Code != http.StatusOK {
		t.Fatalf("search page 1: %d %s", p1.Code, p1.Body.String())
	}
	b1 := jsonBody(t, p1)
	if b1["total"].(float64) != 2 || b1["has_more"] != true {
		t.Fatalf("search page 1 meta: %v", b1)
	}
	nextCursor := b1["next_cursor"].(string)
	wrongScope := request(app.handler, http.MethodGet, "/api/v1/viewer/sessions?scope=children&parent_id=live-parent&cursor="+nextCursor, cookieHeader(cookie), "")
	if wrongScope.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for search cursor used with children scope, got %d", wrongScope.Code)
	}
	p2 := request(app.handler, http.MethodGet, "/api/v1/viewer/sessions?scope=search&q=needle&limit=1&cursor="+nextCursor, cookieHeader(cookie), "")
	if p2.Code != http.StatusOK {
		t.Fatalf("search page 2: %d %s", p2.Code, p2.Body.String())
	}
	b2 := jsonBody(t, p2)
	id1 := b1["sessions"].([]any)[0].(map[string]any)["id"].(string)
	id2 := b2["sessions"].([]any)[0].(map[string]any)["id"].(string)
	if b2["has_more"] != false || id1 == id2 || (id1 != "parked-child" && id2 != "parked-child") || (id1 != "susp-root" && id2 != "susp-root") {
		t.Fatalf("search pages mismatch: p1=%s p2=%s has_more=%v", id1, id2, b2["has_more"])
	}
}

func TestLaunchOptionsRecentBundlesIncludeStoppedSessions(t *testing.T) {
	olderLive := feedRow(t, "live-old", "running")
	olderLive.BundleID = "bundle-live-old"
	olderMs := int64(1000)
	olderLive.LastActivityAtMs = &olderMs

	newerStopped := feedRow(t, "stopped-new", "suspended")
	newerStopped.State = "suspended"
	newerStopped.Lifecycle = sessionruntime.ViewerLifecycleCategorySuspended
	newerStopped.BundleID = "bundle-stopped-new"
	newerMs := int64(5000)
	newerStopped.LastActivityAtMs = &newerMs

	snap := feedSnapshot(1, olderLive, newerStopped)
	opts := launchOptions(&snap, "")
	want := []RecentBundle{
		{BundleID: "bundle-stopped-new", LastActivityAtMs: newerMs},
		{BundleID: "bundle-live-old", LastActivityAtMs: olderMs},
	}
	if !reflect.DeepEqual(opts.RecentBundles, want) {
		t.Fatalf("RecentBundles = %v, want %v", opts.RecentBundles, want)
	}
}

func TestViewerSessionsStoppedFilterPaginatesDirectMatchesWithAncestorContext(t *testing.T) {
	t.Run("paginated_siblings_keep_nonmatching_stopped_root_on_each_page", func(t *testing.T) {
		root := feedRow(t, "stopped-root", "suspended")
		root.State = "suspended"
		root.Lifecycle = sessionruntime.ViewerLifecycleCategorySuspended
		root.Title = "Unrelated parent"
		root.UpdatedAt = "2026-12-10T01:00:00Z"

		sib1 := feedRow(t, "sib-1", "suspended")
		sib1.State = core.SessionStateParked.AsStr()
		sib1.SubagentParentID = &root.ID
		sib1.Title = "Jasmine alpha"
		sib1.UpdatedAt = "2026-12-10T03:00:00Z"

		sib2 := feedRow(t, "sib-2", "suspended")
		sib2.State = core.SessionStateParked.AsStr()
		sib2.SubagentParentID = &root.ID
		sib2.Title = "Jasmine beta"
		sib2.UpdatedAt = "2026-12-10T02:00:00Z"

		app := newViewerApp(t, nil, func(s *ViewerSnapshot) {
			s.Sessions = ViewerSessionsFromRows([]ViewerSession{root, sib1, sib2})
		}, nil)
		cookie := loginCookie(t, app.handler)

		p1Resp := request(app.handler, http.MethodGet, "/api/v1/viewer/sessions?scope=stopped&q=jasmine&limit=1", cookieHeader(cookie), "")
		if p1Resp.Code != http.StatusOK {
			t.Fatalf("page 1: %d %s", p1Resp.Code, p1Resp.Body.String())
		}
		p1 := jsonBody(t, p1Resp)
		if p1["total"].(float64) != 2 || p1["has_more"] != true {
			t.Fatalf("page 1 meta: %v", p1)
		}
		var p1IDs []string
		for _, raw := range p1["sessions"].([]any) {
			p1IDs = append(p1IDs, raw.(map[string]any)["id"].(string))
		}
		if !reflect.DeepEqual(p1IDs, []string{"sib-1", "stopped-root"}) {
			t.Fatalf("page 1 ids = %v, want [sib-1 stopped-root]", p1IDs)
		}

		p2Resp := request(app.handler, http.MethodGet, "/api/v1/viewer/sessions?scope=stopped&q=jasmine&limit=1&cursor="+url.QueryEscape(p1["next_cursor"].(string)), cookieHeader(cookie), "")
		if p2Resp.Code != http.StatusOK {
			t.Fatalf("page 2: %d %s", p2Resp.Code, p2Resp.Body.String())
		}
		p2 := jsonBody(t, p2Resp)
		if p2["total"].(float64) != 2 || p2["has_more"] != false {
			t.Fatalf("page 2 meta: %v", p2)
		}
		var p2IDs []string
		for _, raw := range p2["sessions"].([]any) {
			p2IDs = append(p2IDs, raw.(map[string]any)["id"].(string))
		}
		if !reflect.DeepEqual(p2IDs, []string{"sib-2", "stopped-root"}) {
			t.Fatalf("page 2 ids = %v, want [sib-2 stopped-root]", p2IDs)
		}
	})

	t.Run("live_child_retains_stopped_ancestor_in_feed_and_excluded_chain_attaches_ancestors", func(t *testing.T) {
		grandparent := feedRow(t, "stopped-gp", "suspended")
		grandparent.State = "suspended"
		grandparent.Lifecycle = sessionruntime.ViewerLifecycleCategorySuspended
		grandparent.Title = "Grandparent"
		grandparent.WorkspaceID = "w1"
		grandparent.UpdatedAt = "2026-12-10T01:00:00Z"

		liveMid := feedRow(t, "live-mid", "running")
		liveMid.SubagentParentID = &grandparent.ID
		liveMid.Title = "Blazing live child"
		liveMid.WorkspaceID = "w1"
		liveMid.UpdatedAt = "2026-12-10T02:00:00Z"

		grandchild := feedRow(t, "parked-gc", "suspended")
		grandchild.State = core.SessionStateParked.AsStr()
		grandchild.SubagentParentID = &liveMid.ID
		grandchild.Title = "Marigold grandchild"
		grandchild.WorkspaceID = "w1"
		grandchild.UpdatedAt = "2026-12-10T03:00:00Z"

		stoppedRoot := feedRow(t, "stopped-chain-root", "suspended")
		stoppedRoot.State = "suspended"
		stoppedRoot.Lifecycle = sessionruntime.ViewerLifecycleCategorySuspended
		stoppedRoot.Title = "Stopped chain root"
		stoppedRoot.WorkspaceID = "w1"
		stoppedRoot.UpdatedAt = "2026-12-10T01:00:00Z"

		parkedMid := feedRow(t, "parked-chain-mid", "suspended")
		parkedMid.State = core.SessionStateParked.AsStr()
		parkedMid.SubagentParentID = &stoppedRoot.ID
		parkedMid.Title = "Parked chain mid"
		parkedMid.WorkspaceID = "w1"
		parkedMid.UpdatedAt = "2026-12-10T02:00:00Z"

		parkedLeaf := feedRow(t, "parked-chain-leaf", "suspended")
		parkedLeaf.State = core.SessionStateParked.AsStr()
		parkedLeaf.SubagentParentID = &parkedMid.ID
		parkedLeaf.Title = "Dahlia deep leaf"
		parkedLeaf.WorkspaceID = "w1"
		parkedLeaf.UpdatedAt = "2026-12-10T03:00:00Z"

		gapRoot := feedRow(t, "gap-root", "suspended")
		gapRoot.State = "suspended"
		gapRoot.Lifecycle = sessionruntime.ViewerLifecycleCategorySuspended
		gapRoot.Title = "Gap root"
		gapRoot.WorkspaceID = "w1"

		gapMid := feedRow(t, "gap-mid", "suspended")
		gapMid.State = core.SessionStateParked.AsStr()
		gapMid.SubagentParentID = &gapRoot.ID
		gapMid.Title = "Other workspace mid"
		gapMid.WorkspaceID = "w2"

		gapChild := feedRow(t, "gap-child", "suspended")
		gapChild.State = core.SessionStateParked.AsStr()
		gapChild.SubagentParentID = &gapMid.ID
		gapChild.Title = "Lotus bridged gap"
		gapChild.WorkspaceID = "w1"

		snap := feedSnapshot(1, grandparent, liveMid, grandchild, stoppedRoot, parkedMid, parkedLeaf, gapRoot, gapMid, gapChild)
		feedScope := browserFeedScopeOf(&snap)
		// Live child keeps its stopped ancestor in the live feed so filtered and unfiltered sidebars keep the hierarchy attached.
		if !feedScope.includes("live-mid") || !feedScope.includes("stopped-gp") || feedScope.includes("parked-gc") {
			t.Fatalf("unexpected feed membership: live-mid=%v stopped-gp=%v parked-gc=%v", feedScope.includes("live-mid"), feedScope.includes("stopped-gp"), feedScope.includes("parked-gc"))
		}
		parkedMidCopy := liveMid
		parkedMidCopy.State = core.SessionStateParked.AsStr()
		afterPark := feedSnapshot(2, grandparent, parkedMidCopy, grandchild, stoppedRoot, parkedMid, parkedLeaf, gapRoot, gapMid, gapChild)
		parkCandidates := feedScope.advance(&snap, &afterPark)
		if !parkCandidates["live-mid"] || feedScope.includes("live-mid") || !parkCandidates["stopped-gp"] || feedScope.includes("stopped-gp") {
			t.Fatalf("expected live-mid and stopped-gp to leave feed once live-mid parks: candidates=%v live=%v gp=%v", parkCandidates, feedScope.includes("live-mid"), feedScope.includes("stopped-gp"))
		}

		app := newViewerApp(t, nil, func(s *ViewerSnapshot) {
			s.Sessions = snap.Sessions
		}, nil)
		cookie := loginCookie(t, app.handler)

		// Both live-mid and stopped-gp are already in the live feed, so scope=stopped only emits parked-gc.
		resp := request(app.handler, http.MethodGet, "/api/v1/viewer/sessions?scope=stopped&workspace_id=w1&q=marigold", cookieHeader(cookie), "")
		if resp.Code != http.StatusOK {
			t.Fatalf("marigold: %d %s", resp.Code, resp.Body.String())
		}
		var ids []string
		for _, raw := range jsonBody(t, resp)["sessions"].([]any) {
			ids = append(ids, raw.(map[string]any)["id"].(string))
		}
		if !reflect.DeepEqual(ids, []string{"parked-gc"}) {
			t.Fatalf("marigold ids = %v, want [parked-gc]", ids)
		}

		// Multi-level all-excluded chain attaches every excluded ancestor in order.
		chainResp := request(app.handler, http.MethodGet, "/api/v1/viewer/sessions?scope=stopped&workspace_id=w1&q=dahlia", cookieHeader(cookie), "")
		if chainResp.Code != http.StatusOK {
			t.Fatalf("dahlia: %d %s", chainResp.Code, chainResp.Body.String())
		}
		var chainIDs []string
		for _, raw := range jsonBody(t, chainResp)["sessions"].([]any) {
			chainIDs = append(chainIDs, raw.(map[string]any)["id"].(string))
		}
		if !reflect.DeepEqual(chainIDs, []string{"parked-chain-leaf", "parked-chain-mid", "stopped-chain-root"}) {
			t.Fatalf("dahlia ids = %v, want [parked-chain-leaf parked-chain-mid stopped-chain-root]", chainIDs)
		}

		gapResp := request(app.handler, http.MethodGet, "/api/v1/viewer/sessions?scope=stopped&workspace_id=w1&q=lotus", cookieHeader(cookie), "")
		if gapResp.Code != http.StatusOK {
			t.Fatalf("lotus: %d %s", gapResp.Code, gapResp.Body.String())
		}
		var gapIDs []string
		for _, raw := range jsonBody(t, gapResp)["sessions"].([]any) {
			gapIDs = append(gapIDs, raw.(map[string]any)["id"].(string))
		}
		if !reflect.DeepEqual(gapIDs, []string{"gap-child"}) {
			t.Fatalf("workspace gap ids = %v, want [gap-child]", gapIDs)
		}
	})
}
