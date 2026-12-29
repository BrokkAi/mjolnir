// Port of the projection tests of mj-server/src/server/tests.rs: what the
// viewer's snapshot publishes and what it keeps back.

package server

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/setup"
)

// firstViewerSession is `snapshot.sessions[0]`.
func firstViewerSession(t *testing.T, snapshot *ViewerSnapshot) *ViewerSession {
	t.Helper()
	for session := range snapshot.Sessions.Iter() {
		return session
	}
	t.Fatal("the snapshot has no session")
	return nil
}

func marshalToString(t *testing.T, value any) string {
	t.Helper()
	encoded, err := core.SerdeJSON(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func reviewChoices(count int) []core.SubagentChoice {
	effort := "private-review-effort"
	choices := make([]core.SubagentChoice, count)
	for i := range choices {
		choices[i] = core.SubagentChoice{Model: "private-review-model", Effort: &effort}
	}
	return choices
}

const publicReviewConfig = `{"trigger":"push","reviewers":[{"model":"private-review-model","effort":"private-review-effort"},{"model":"private-review-model","effort":"private-review-effort"}]}`

func TestMoveExcludedHarnessesUseCheckoutAndReviewerLaunch(t *testing.T) {
	config, state := sampleConfigState()
	session := *state.Sessions.GetShared("session-1")
	session.ProjectDirectory = nil
	session.Project = nil
	config.Bundles[session.BundleID] = core.ProjectBundle{Repositories: []core.ProjectRepository{{}, {}}}
	state.Sessions.Insert(session.ID, session)
	snapshot := ViewerSnapshotFromConfigState(&config, &state, 1)
	row := snapshot.Sessions.Rows.GetShared(session.ID)
	if !slices.Contains(row.MoveExcludedHarnesses, core.HarnessKindMuse.ID()) || slices.Contains(row.MoveExcludedHarnesses, core.HarnessKindMuseNative.ID()) {
		t.Fatalf("multi-root exclusions = %v", row.MoveExcludedHarnesses)
	}
	relation := core.SubagentRecord{Kind: core.SubagentKindReviewer, ReviewerLaunch: &core.ReviewerLaunchConfig{}}
	state.Subagents.Insert(session.ID, core.SubagentMetadataFrom(&relation))
	snapshot = ViewerSnapshotFromConfigState(&config, &state, 2)
	row = snapshot.Sessions.Rows.GetShared(session.ID)
	if slices.Contains(row.MoveExcludedHarnesses, session.HarnessKind.ID()) || !slices.Contains(row.MoveExcludedHarnesses, core.HarnessKindOpenCode.ID()) {
		t.Fatalf("reviewer exclusions = %v", row.MoveExcludedHarnesses)
	}
}

func TestPublicSnapshotOmitsHomesEnvironmentLocatorsAndRawErrors(t *testing.T) {
	config, state := sampleConfigState()
	config.Review = core.ReviewConfig{Reviewers: reviewChoices(2)}

	snapshot := ViewerSnapshotFromConfigState(&config, &state, 9)
	text := marshalToString(t, snapshot)
	var value map[string]json.RawMessage
	if err := json.Unmarshal([]byte(text), &value); err != nil {
		t.Fatal(err)
	}
	if got := string(value["review_config"]); got != publicReviewConfig {
		t.Fatalf("review_config = %s, want %s", got, publicReviewConfig)
	}
	for _, secret := range []string{"/highly/secret", "secret-token", "secret-target", "secret.registry", "native-secret-id"} {
		if strings.Contains(text, secret) {
			t.Fatalf("the snapshot publishes %q: %s", secret, text)
		}
	}
	for _, public := range []string{"private-review-model", "private-review-effort", `"has_error":true`} {
		if !strings.Contains(text, public) {
			t.Fatalf("the snapshot does not publish %q: %s", public, text)
		}
	}
}

func TestPublicSnapshotKeepsRunningSessionsButOmitsDisabledProfiles(t *testing.T) {
	config, state := sampleConfigState()
	profile := config.Profiles["codex-1"]
	profile.Enabled = false
	config.Profiles["codex-1"] = profile

	retired, err := core.UnmarshalTargetTemplateJSON([]byte(`{
		"kind": "aws-ec2", "region": "us-east-1", "launch_template": "lt-old", "ssh_user": "ubuntu"
	}`))
	if err != nil {
		t.Fatal(err)
	}
	config.Targets["retired-ec2"] = retired
	snapshot := ViewerSnapshotFromConfigState(&config, &state, 9)

	for _, target := range snapshot.Targets {
		if target.ID == "retired-ec2" {
			t.Fatal("a retired target is published")
		}
	}
	if len(snapshot.Profiles) != 0 {
		t.Fatalf("profiles = %v, want none", snapshot.Profiles)
	}
	if snapshot.Sessions.Len() != 1 {
		t.Fatalf("sessions = %d, want 1", snapshot.Sessions.Len())
	}
	if got := firstViewerSession(t, &snapshot).ProfileID; got != "codex-1" {
		t.Fatalf("profile id = %q, want codex-1", got)
	}
}

func TestTargetSnapshotOffersAttachedDirectoriesOnlyWhereTheTargetAttachesThem(t *testing.T) {
	config, state := sampleConfigState()
	config.Targets["bare"] = core.TargetTemplateLocalBare{}
	config.Targets["nitro"] = core.TargetTemplateSshNitro{}
	want := map[string]bool{"podman": true, "bare": false, "nitro": false}
	snapshot := ViewerSnapshotFromConfigState(&config, &state, 1)
	options := launchOptions(&snapshot, "")
	for i, target := range snapshot.Targets {
		if expected, ok := want[target.ID]; ok {
			data, err := json.Marshal(target)
			if err != nil {
				t.Fatal(err)
			}
			if target.OffersAttachedDirectories != expected || !strings.Contains(string(data), `"offers_attached_directories":`) {
				t.Errorf("%s: want offers_attached_directories=%t, got %s", target.ID, expected, data)
			}
			launch := options.Targets[i]
			data, err = json.Marshal(launch)
			if err != nil {
				t.Fatal(err)
			}
			if launch.ID != target.ID || launch.OffersAttachedDirectories != expected || !strings.Contains(string(data), `"offers_attached_directories":`) {
				t.Errorf("options %s: want offers_attached_directories=%t, got %s", target.ID, expected, data)
			}
			delete(want, target.ID)
		}
	}
	if len(want) > 0 {
		t.Fatalf("missing targets: %v", want)
	}
}

func TestTargetSnapshotUsesEachRawHostProjectHistoryAndLeavesManagedEmpty(t *testing.T) {
	config, state := sampleConfigState()
	config.Targets["raw-local"] = core.TargetTemplateLocalBare{}
	config.Targets["raw-builder"] = core.TargetTemplateSshBare{
		SSH:             core.SshConnection{Host: "builder-a"},
		Permissions:     core.PermissionModeGuardian,
		WorkspacePrefix: "workspaces",
	}
	state.RememberProjectDirectory("local", "/work/local")
	state.RememberProjectDirectory("builder-a", "/srv/builder")
	state.RememberProjectDirectory("other-host", "/not-published")

	snapshot := ViewerSnapshotFromConfigState(&config, &state, 1)
	target := func(id string) ViewerTarget {
		for _, candidate := range snapshot.Targets {
			if candidate.ID == id {
				return candidate
			}
		}
		t.Fatalf("no target %s", id)
		return ViewerTarget{}
	}
	if got := target("raw-local").RecentProjectDirectories; !slices.Equal(got, []string{"/work/local"}) {
		t.Fatalf("raw-local directories = %v", got)
	}
	if got := target("raw-builder").RecentProjectDirectories; !slices.Equal(got, []string{"/srv/builder"}) {
		t.Fatalf("raw-builder directories = %v", got)
	}
	if got := target("podman").RecentProjectDirectories; len(got) != 0 {
		t.Fatalf("podman directories = %v, want none", got)
	}
}

func TestAParentListsItsReviewersApartFromItsOtherChildren(t *testing.T) {
	config, state := sampleConfigState()
	parent := *state.Sessions.GetShared("session-1")
	for _, child := range []struct {
		id   string
		kind core.SubagentKind
	}{{"worker", core.SubagentKindWorker}, {"reviewer", core.SubagentKindReviewer}} {
		record := parent
		record.ID = child.id
		if child.id == "reviewer" {
			record.State = core.SessionStateError
		} else {
			record.State = core.SessionStateStopped
		}
		state.EnvironmentOwners.Insert(child.id, parent.ID)
		state.Sessions.Insert(child.id, record)
		state.Subagents.Insert(child.id, core.SubagentMetadata{
			Kind:            child.kind,
			ChildSessionID:  child.id,
			ParentSessionID: "session-1",
			TaskName:        child.id,
			ProfileID:       "codex-1",
			RequestKey:      child.id,
			CreatedAt:       "now",
		})
	}

	snapshot := ViewerSnapshotFromConfigState(&config, &state, 1)
	row := func(snapshot *ViewerSnapshot, id string) *ViewerSession {
		session, ok := snapshot.Sessions.Get(id)
		if !ok {
			t.Fatalf("no row %s", id)
		}
		return session
	}
	if got := row(&snapshot, "session-1").SubagentSessionIDs; !slices.Equal(got, []string{"reviewer", "worker"}) {
		t.Fatalf("subagent ids = %v", got)
	}
	if got := row(&snapshot, "session-1").ReviewerSessionIDs; !slices.Equal(got, []string{"reviewer"}) {
		t.Fatalf("reviewer ids = %v", got)
	}
	if got := row(&snapshot, "worker").ReviewerSessionIDs; len(got) != 0 {
		t.Fatalf("worker reviewers = %v", got)
	}
	if !row(&snapshot, "reviewer").Active {
		t.Fatal("the reviewer in the error state is not active")
	}
	if row(&snapshot, "worker").Active {
		t.Fatal("the stopped worker is active")
	}

	if row(&snapshot, "worker").SubagentOrchestrator {
		t.Fatal("the worker is an orchestrator")
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal([]byte(marshalToString(t, row(&snapshot, "worker"))), &members); err != nil {
		t.Fatal(err)
	}
	if _, present := members["subagent_orchestrator"]; present {
		t.Fatal("a worker publishes subagent_orchestrator")
	}
	worker := *state.Subagents.GetMut("worker")
	worker.Orchestrator = true
	state.Subagents.Insert("worker", worker)
	orchestratorSnapshot := ViewerSnapshotFromConfigState(&config, &state, 2)
	orchestrator := row(&orchestratorSnapshot, "worker")
	if !orchestrator.SubagentOrchestrator {
		t.Fatal("the orchestrator is not published as one")
	}
	if err := json.Unmarshal([]byte(marshalToString(t, orchestrator)), &members); err != nil {
		t.Fatal(err)
	}
	if string(members["subagent_orchestrator"]) != "true" {
		t.Fatalf("subagent_orchestrator = %s, want true", members["subagent_orchestrator"])
	}

	// The summary rows a compact client sees carry both lists, so Reviewers
	// and Subagents never wait for a child's own record.
	stopped := state
	stoppedParent := *state.Sessions.GetShared("session-1")
	stoppedParent.State = core.SessionStateStopped
	stopped.Sessions = state.Sessions
	stopped.Sessions.Insert("session-1", stoppedParent)
	snapshot = ViewerSnapshotFromConfigState(&config, &stopped, 1)
	wire, err := WireRowOf(row(&snapshot, "session-1"), l10n.Localizer{})
	if err != nil {
		t.Fatal(err)
	}
	if detail, _ := wire.Row.Get("detail"); detail != false {
		t.Fatalf("detail = %v, want false", detail)
	}
	reviewers, _ := wire.Row.Get("reviewer_session_ids")
	encoded, err := json.Marshal(reviewers)
	if err != nil {
		t.Fatal(err)
	}
	if string(encoded) != `["reviewer"]` {
		t.Fatalf("reviewer_session_ids = %s, want [\"reviewer\"]", encoded)
	}

	// Summary rows carry `notifications_ignored` so muted suspended sessions
	// reconcile cleanly across clients without fetching detail rows.
	muted := stopped
	mutedParent := *stopped.Sessions.GetShared("session-1")
	mutedParent.NotificationsIgnored = true
	mutedParent.WorkCompleteIgnored = true
	muted.Sessions = stopped.Sessions
	muted.Sessions.Insert("session-1", mutedParent)
	mutedSnapshot := ViewerSnapshotFromConfigState(&config, &muted, 2)
	mutedWire, err := WireRowOf(row(&mutedSnapshot, "session-1"), l10n.Localizer{})
	if err != nil {
		t.Fatal(err)
	}
	if detail, _ := mutedWire.Row.Get("detail"); detail != false {
		t.Fatalf("muted detail = %v, want false", detail)
	}
	if ignored, _ := mutedWire.Row.Get("notifications_ignored"); ignored != true {
		t.Fatalf("muted summary notifications_ignored = %v, want true", ignored)
	}
	if ignored, _ := mutedWire.Row.Get("work_complete_ignored"); ignored != true {
		t.Fatalf("summary work_complete_ignored = %v", ignored)
	}
	if _, present := wire.Row.Get("notifications_ignored"); present {
		t.Fatal("unmuted summary should omit notifications_ignored")
	}
}

func TestPublicSnapshotExposesOnlyReviewStatusConfiguration(t *testing.T) {
	config, state := sampleConfigState()
	config.Review = core.ReviewConfig{Reviewers: reviewChoices(2)}

	text := marshalToString(t, ViewerSnapshotFromConfigState(&config, &state, 9))
	var value map[string]json.RawMessage
	if err := json.Unmarshal([]byte(text), &value); err != nil {
		t.Fatal(err)
	}
	if got := string(value["review_config"]); got != publicReviewConfig {
		t.Fatalf("review_config = %s, want %s", got, publicReviewConfig)
	}
	if !strings.Contains(text, "private-review-model") || !strings.Contains(text, "private-review-effort") {
		t.Fatalf("the snapshot does not publish the review status configuration: %s", text)
	}
}

func TestSessionReviewCountOverridesPhoneStatusProjection(t *testing.T) {
	config, state := sampleConfigState()
	config.Review.Reviewers = []core.SubagentChoice{{Model: "model-a"}, {Model: "model-a"}}
	session := *state.Sessions.GetShared("session-1")
	var review core.SessionReview = core.SessionReviewPush{Reviewers: &[]core.SubagentChoice{{Model: "model-b"}}}
	session.Review = &review
	state.Sessions.Insert("session-1", session)
	snapshot := ViewerSnapshotFromConfigState(&config, &state, 9)
	if len(snapshot.ReviewConfig.Reviewers) != 2 {
		t.Fatalf("review reviewers = %d, want 2", len(snapshot.ReviewConfig.Reviewers))
	}
	published, ok := snapshot.Sessions.Get("session-1")
	if !ok {
		t.Fatal("no session-1 row")
	}
	if published.ReviewTrigger != core.ReviewTriggerPush {
		t.Fatalf("review trigger = %v, want push", published.ReviewTrigger)
	}
	if published.ReviewCount != 1 {
		t.Fatalf("review count = %d, want 1", published.ReviewCount)
	}
	var wire map[string]json.RawMessage
	if err := json.Unmarshal([]byte(marshalToString(t, published)), &wire); err != nil {
		t.Fatal(err)
	}
	if string(wire["review_count"]) != "1" {
		t.Fatalf("wire review_count = %s, want 1", wire["review_count"])
	}
}

func TestViewerReportsConfigurationDriftWithoutExposingPrivateConfiguration(t *testing.T) {
	config, state := sampleConfigState()
	bundle := config.Bundles["hel"]
	delete(config.Bundles, "hel")
	snapshot := ViewerSnapshotFromConfigState(&config, &state, 1)
	first := firstViewerSession(t, &snapshot)
	if !first.HasError {
		t.Fatal("a session whose bundle is gone has no error")
	}
	if first.ConfigurationIssue == nil || !strings.Contains(*first.ConfigurationIssue, "missing bundle") {
		t.Fatalf("configuration issue = %v, want one naming the missing bundle", first.ConfigurationIssue)
	}
	english := *first.ConfigurationIssue
	for language, want := range map[l10n.Language]string{
		"en": "missing bundle", "es": "falta", "fr": "manquant", "pt-BR": "ausente",
	} {
		shown := first.shownIn(l10n.For(language), false)
		if issue := shown.ConfigurationIssue; issue == nil {
			t.Errorf("%s: missing configuration issue", language)
		} else if !strings.Contains(strings.ToLower(*issue), want) || !strings.Contains(*issue, "hel") {
			t.Errorf("%s: configuration issue = %q, want %q and bundle hel", language, *issue, want)
		}
	}
	if first.ConfigurationIssue == nil || *first.ConfigurationIssue != english {
		t.Fatal("localization changed the shared configuration issue")
	}
	text := marshalToString(t, snapshot)
	if strings.Contains(text, "secret-token") || strings.Contains(text, "/highly/secret") {
		t.Fatalf("the snapshot publishes private configuration: %s", text)
	}
	config.Bundles["hel"] = bundle
	repaired := ViewerSnapshotFromConfigState(&config, &state, 2)
	fixed := firstViewerSession(t, &repaired)
	if fixed.ConfigurationIssue != nil || fixed.shownIn(l10n.For("fr"), false).ConfigurationIssue != nil {
		t.Fatal("configuration issue remains after the repair")
	}
}

// The projection publishes what the browser needs to group and filter
// without publishing what the redaction contract keeps back. A project key
// groups two sessions in one project together and says nothing about where
// that project lives.
func TestTheProjectKeyGroupsWithoutNamingAPath(t *testing.T) {
	config, state := sampleConfigState()
	second := *state.Sessions.GetShared("session-1")
	second.ID = "session-2"
	state.EnvironmentOwners.Insert(second.ID, second.ID)
	state.Sessions.Insert(second.ID, second)
	snapshot := ViewerSnapshotFromConfigState(&config, &state, 1)

	keys := map[string]struct{}{}
	for session := range snapshot.Sessions.Iter() {
		keys[session.ProjectKey] = struct{}{}
	}
	if len(keys) != 1 {
		t.Fatalf("two sessions in one project did not group: %v", keys)
	}
	var key string
	for candidate := range keys {
		key = candidate
	}
	if key == "" {
		t.Fatal("the project key is empty")
	}
	if strings.Contains(key, "/") || strings.Contains(key, "hel") {
		t.Fatalf("the project key leaks its identity: %s", key)
	}
	if label := firstViewerSession(t, &snapshot).ProjectLabel; label != "hel" {
		t.Fatalf("the project label should be a name a person recognises, got %q", label)
	}
}

func TestWebProjectKeysFollowTheCompleteRepositorySet(t *testing.T) {
	config, state := sampleConfigState()
	config.Bundles["other"] = core.ProjectBundle{
		PrimaryRepo:  config.Bundles["hel"].PrimaryRepo,
		Repositories: slices.Clone(config.Bundles["hel"].Repositories),
	}

	other := *state.Sessions.GetShared("session-1")
	other.ID = "session-2"
	other.BundleID = "other"
	state.EnvironmentOwners.Insert(other.ID, other.ID)
	state.Sessions.Insert(other.ID, other)

	if config.Bundles["hel"].PrimaryRepo != config.Bundles["other"].PrimaryRepo {
		t.Fatal("the bundles do not share a primary repository")
	}
	snapshot := ViewerSnapshotFromConfigState(&config, &state, 1)
	first, _ := snapshot.Sessions.Get("session-1")
	second, _ := snapshot.Sessions.Get("session-2")
	if first == nil || second == nil {
		t.Fatal("a session is missing from the snapshot")
	}

	if first.ProjectLabel != "hel" || second.ProjectLabel != "hel" {
		t.Fatalf("project labels = %q and %q, want hel", first.ProjectLabel, second.ProjectLabel)
	}
	if first.ProjectKey != second.ProjectKey {
		t.Fatal("the same bundle contents did not group")
	}

	github := "owner/secondary"
	secondary := core.ProjectRepository{ID: "secondary", Github: &github, Destination: "secondary"}
	other2 := config.Bundles["other"]
	other2.Repositories = append(other2.Repositories, secondary)
	config.Bundles["other"] = other2
	projectKeys := func(config *core.Config) []string {
		var keys []string
		snapshot := ViewerSnapshotFromConfigState(config, &state, 1)
		for session := range snapshot.Sessions.Iter() {
			keys = append(keys, session.ProjectKey)
		}
		return keys
	}
	keys := projectKeys(&config)
	if keys[0] == keys[1] {
		t.Fatal("an added repository must change the bundle identity")
	}

	firstBundle := config.Bundles["hel"]
	firstBundle.Repositories = append([]core.ProjectRepository{secondary}, firstBundle.Repositories...)
	firstBundle.PrimaryRepo = "secondary"
	config.Bundles["hel"] = firstBundle
	keys = projectKeys(&config)
	if keys[0] != keys[1] {
		t.Fatal("the same repository set must group together despite order or primary choice")
	}
}

func TestViewerSessionAppliesAResolvedSourceWithoutPublishingIt(t *testing.T) {
	config, state := sampleConfigState()
	snapshot := ViewerSnapshotFromConfigState(&config, &state, 1)
	viewer := *firstViewerSession(t, &snapshot)
	source := core.ProjectSourceIdentityGitRemote("git@github.com:BrokkAi/bifrost-dev.git", core.ShorthandAllowed)
	if source == nil {
		t.Fatal("not a GitHub source")
	}

	viewer.SetProjectSource(source)

	if viewer.ProjectLabel != "bifrost-dev" {
		t.Fatalf("project label = %q, want bifrost-dev", viewer.ProjectLabel)
	}
	if viewer.ProjectKey != projectKey(source.Key) {
		t.Fatalf("project key = %q, want %q", viewer.ProjectKey, projectKey(source.Key))
	}
	text := marshalToString(t, viewer)
	if strings.Contains(text, "BrokkAi") || strings.Contains(text, "github.com") {
		t.Fatalf("the session publishes its source: %s", text)
	}
}

func TestViewerSuspendableChildrenMatchState(t *testing.T) {
	config, state := sampleConfigState()
	parent := *state.Sessions.GetShared("session-1")
	for _, child := range []struct {
		id                 string
		state              core.SessionState
		borrowed, archived bool
	}{
		{"owned-running", core.SessionStateRunning, false, false},
		{"owned-parked", core.SessionStateParked, false, false},
		{"owned-stopped", core.SessionStateStopped, false, false},
		{"owned-archived", core.SessionStateRunning, false, true},
		{"borrowed", core.SessionStateRunning, true, false},
	} {
		record := parent
		record.ID, record.State, record.Archived = child.id, child.state, child.archived
		state.Sessions.Insert(child.id, record)
		owner := child.id
		if child.borrowed {
			owner = parent.ID
		}
		state.EnvironmentOwners.Insert(child.id, owner)
		state.Subagents.Insert(child.id, core.SubagentMetadata{ChildSessionID: child.id, ParentSessionID: parent.ID, Kind: core.SubagentKindWorker})
	}
	snapshot := ViewerSnapshotFromConfigState(&config, &state, 1)
	for session := range snapshot.Sessions.Iter() {
		if want := len(state.SuspendableOwnedChildIDs(session.ID)); session.owningChildrenToSuspend != want {
			t.Fatalf("%s: got %d suspendable children, want %d", session.ID, session.owningChildrenToSuspend, want)
		}
	}
}

// The viewer marks a standard target as a default candidate whether config.toml
// omits it or repeats it word for word; a target the user changed is not one
// (#2865).
func TestViewerDockerDefaultCandidate(t *testing.T) {
	_, standard := setup.LocalRuntimeTarget(setup.RuntimeKindDocker, core.DefaultSessionImage)
	custom := core.TargetTemplateLocalDocker{ContainerTemplate: core.ContainerTemplate{Image: "example.test/own:1"}}
	for _, tc := range []struct {
		name   string
		docker core.TargetTemplate
		want   bool
	}{
		{name: "omitted", want: true},
		{name: "copy", docker: standard, want: true},
		{name: "customized", docker: custom},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := core.DefaultConfig()
			if tc.docker != nil {
				config.Targets["docker"] = tc.docker
			}
			config = config.WithLocalTargets()
			state := core.NewStateState()
			snapshot := ViewerSnapshotFromConfigState(&config, &state, 1)
			for _, target := range snapshot.Targets {
				if target.ID == "docker" {
					if target.DefaultCandidate != tc.want {
						t.Fatalf("docker DefaultCandidate = %t, want %t", target.DefaultCandidate, tc.want)
					}
					return
				}
			}
			t.Fatal("docker missing from viewer snapshot")
		})
	}
}

// A Move of a sub-agent that works in another session's environment must name
// the size and directories that environment runs with
// (core.AppliedContainerSettingsOf), which can differ from the ones saved on
// its record for a later container. The row carries them only for the
// sessions state.MoveKeepsTarget names, and a standalone orchestrator that
// owns its environment is not one.
func TestViewerRowCarriesTheEnvironmentASubagentMoveKeeps(t *testing.T) {
	config, state := sampleConfigState()
	parent := *state.Sessions.GetShared("session-1")
	applied := []core.AdditionalMount{{Source: "/shared", Destination: "/shared", Access: core.MountAccessRo}}
	child := parent
	child.ID = "child"
	runtime := core.TargetRuntimeSettingsFromTemplate(config.Targets["podman"])
	runtime.ContainerSettings = &core.ContainerSettings{
		AdditionalMounts:   applied,
		ResourceAllocation: core.SessionResourceAllocationContainer{Cpus: 2, MemoryBytes: 4 << 30},
	}
	child.TargetRuntime = &runtime
	child.AdditionalMounts = append(slices.Clone(applied), core.AdditionalMount{Source: "/pending", Destination: "/pending", Access: core.MountAccessRw})
	child.ResourceAllocation = core.SessionResourceAllocationContainer{Cpus: 8, MemoryBytes: 16 << 30}
	state.Sessions.Insert(child.ID, child)
	state.EnvironmentOwners.Insert(child.ID, parent.ID)
	metadata := core.SubagentMetadata{
		Kind:            core.SubagentKindWorker,
		ChildSessionID:  child.ID,
		ParentSessionID: parent.ID,
		TaskName:        "piece",
		ProfileID:       "codex-1",
		RequestKey:      "piece",
		CreatedAt:       "now",
	}
	state.Subagents.Insert(child.ID, metadata)
	published := func(id string) string {
		t.Helper()
		snapshot := ViewerSnapshotFromConfigState(&config, &state, 1)
		row, ok := snapshot.Sessions.Get(id)
		if !ok {
			t.Fatalf("no row %s", id)
		}
		var members map[string]json.RawMessage
		if err := json.Unmarshal([]byte(marshalToString(t, row)), &members); err != nil {
			t.Fatal(err)
		}
		return string(members["move_keeps_target"])
	}
	const kept = `{"resource_allocation":{"kind":"container","cpus":2,"memory_bytes":4294967296},"additional_mounts":[{"source":"/shared","destination":"/shared","read_only":true}]}`
	if got := published(child.ID); got != kept {
		t.Fatalf("borrowed worker move_keeps_target = %s, want %s", got, kept)
	}
	// A client of the Go API reads the field back: the size is an interface.
	for _, wire := range []string{`{}`, kept} {
		var decoded ViewerKeptEnvironment
		if err := json.Unmarshal([]byte(wire), &decoded); err != nil {
			t.Fatalf("decode %s: %v", wire, err)
		}
		if again := marshalToString(t, &decoded); again != wire {
			t.Fatalf("round trip of %s = %s", wire, again)
		}
	}
	if got := published(parent.ID); got != "" {
		t.Fatalf("top-level session move_keeps_target = %s, want none", got)
	}
	metadata.Orchestrator = true
	state.Subagents.Insert(child.ID, metadata)
	if got := published(child.ID); got != kept {
		t.Fatalf("orchestrator in its parent's environment move_keeps_target = %s, want %s", got, kept)
	}
	state.EnvironmentOwners.Insert(child.ID, child.ID)
	if got := published(child.ID); got != "" {
		t.Fatalf("standalone orchestrator move_keeps_target = %s, want none", got)
	}
}
