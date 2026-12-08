// Tests of mj-daemon/src/server_runtime/tests.rs (module path
// mj_daemon::server_runtime::tests) lines 1954-2189 and 2984-3016: how the
// phone's project sources are resolved from a session's checkout, retried and
// logged.

package daemon

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// projectSourceWait bounds every wait for a project-source probe. It is not
// the probe's own deadline: it only keeps a broken test from hanging.
const projectSourceWait = 60 * time.Second

// gitInitWithOrigin runs the `git init` and `git remote add origin` that
// give directory the origin, as the Rust tests do through the process
// executor.
func gitInitWithOrigin(t *testing.T, directory string, origin string) {
	t.Helper()
	for _, args := range [][]string{{"init"}, {"remote", "add", "origin", origin}} {
		command := core.NewCommandSpec("git", append([]string{"-C", directory}, args...))
		output, err := core.ProcessExecutor{}.Execute(&command)
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		if output.Status != 0 {
			t.Fatalf("git %v exited with status %d: %s", args, output.Status, output.Stderr)
		}
	}
}

// completeProjectSourceJobs is the loop of the Rust tests that joins every
// running probe and completes it.
func completeProjectSourceJobs(t *testing.T, sources *phoneProjectSources) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), projectSourceWait)
	defer cancel()
	for {
		result, ok := sources.jobs.JoinNext(ctx)
		if !ok {
			if ctx.Err() != nil {
				t.Fatal("the project sources did not resolve in time")
			}
			return
		}
		if result.Err != nil {
			t.Fatalf("a project-source probe failed to finish: %v", result.Err)
		}
		sources.complete(result.Value)
	}
}

// nextProjectSourceResult is `sources.jobs.join_next().await.unwrap().unwrap()`.
func nextProjectSourceResult(t *testing.T, sources *phoneProjectSources) projectSourceResolved {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), projectSourceWait)
	defer cancel()
	result, ok := sources.jobs.JoinNext(ctx)
	if !ok {
		t.Fatal("no project-source probe finished")
	}
	if result.Err != nil {
		t.Fatalf("a project-source probe failed to finish: %v", result.Err)
	}
	return result.Value
}

func TestPhoneProjectsResolveOriginsAndDiscardResultsAfterLocationChanges(t *testing.T) {
	root := t.TempDir()
	controllerArg := controllerWithProfilesS2("codex")
	controllerArg.Config.Targets["local"] = core.TargetTemplateLocalBare{}
	for _, checkout := range []struct{ id, origin string }{
		{"first-checkout", "git@github.com:BrokkAi/hel.git"},
		{"second-checkout", "https://github.com/BrokkAi/hel.git"},
	} {
		directory := filepath.Join(root, checkout.id)
		if err := os.Mkdir(directory, 0o777); err != nil {
			t.Fatal(err)
		}
		gitInitWithOrigin(t, directory, checkout.origin)
		record := phoneSession(checkout.id, 0)
		record.ProjectDirectory = &directory
		record.TargetTemplateID = "local"
		controllerArg.State.EnvironmentOwners.Insert(checkout.id, checkout.id)
		controllerArg.State.Sessions.Insert(checkout.id, record)
	}
	sources := newPhoneProjectSources()
	sources.synchronize(&controllerArg)
	if got := sources.jobs.Len(); got != 2 {
		t.Fatalf("jobs = %d, want 2", got)
	}
	completeProjectSourceJobs(t, sources)
	snapshot := snapshotWithProjectSourcesS2(&controllerArg, sources)
	rows := snapshot.Sessions.IntoRows()
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(rows))
	}
	if rows[0].ProjectKey != rows[1].ProjectKey {
		t.Fatalf("the two checkouts of one origin have keys %q and %q", rows[0].ProjectKey, rows[1].ProjectKey)
	}
	for _, row := range rows {
		if row.ProjectLabel != "hel" {
			t.Fatalf("session %s project label = %q, want hel", row.ID, row.ProjectLabel)
		}
	}
	encoded, err := core.SerdeJSON(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), root) {
		t.Fatalf("the snapshot carries the checkout location %s", root)
	}
	sources.synchronize(&controllerArg)
	if !sources.jobs.IsEmpty() {
		t.Fatal("unchanged inputs reuse the resolved origin")
	}

	previous := sources.entries["first-checkout"]
	late := projectSourceResolved{
		cancelled: previous.cancelled,
		sessionID: "first-checkout",
		key:       previous.key,
	}
	wrong := core.ProjectSourceIdentityGitRemote("old/wrong", core.ShorthandAllowed)
	if wrong == nil {
		t.Fatal("old/wrong is not a git remote identity")
	}
	late.result.Value = *wrong
	controllerArg.State.Sessions.GetMut("first-checkout").ProjectDirectory = nil
	snapshot = snapshotWithProjectSourcesS2(&controllerArg, sources)
	rows = snapshot.Sessions.IntoRows()
	if rows[0].ProjectKey == rows[1].ProjectKey {
		t.Fatalf("after the checkout moved both sessions still share the key %q", rows[0].ProjectKey)
	}
	sources.synchronize(&controllerArg)
	if !late.cancelled.Load() {
		t.Fatal("the probe of the moved checkout was not cancelled")
	}
	sources.complete(late)
	if _, kept := sources.entries["first-checkout"]; kept {
		t.Fatal("a late result brought back the entry of the moved checkout")
	}
	if rows[0].ProjectLabel != "project" {
		t.Fatalf("project label = %q, want project", rows[0].ProjectLabel)
	}
}

// Launch finding R11-2: a Mjolnir sub-agent's project directory is its
// parent's clone, which the parent's suspend removes, so resolving the
// child's own directory failed and logged a WARN every 30 seconds. A child's
// source is its parent's, as every other listing already reads it, and the
// parent resolves from its durable source repository.
// Hard-won: 1c4b4ab1: Resolve a suspended child through its parent instead of probing its removed clone.
func TestPhoneProjectsResolveASubAgentFromItsSuspendedParent(t *testing.T) {
	root := t.TempDir()
	project := filepath.Join(root, "project")
	if err := os.Mkdir(project, 0o777); err != nil {
		t.Fatal(err)
	}
	gitInitWithOrigin(t, project, "git@github.com:BrokkAi/hel.git")
	// The parent is suspended, so its clone is gone.
	clone := filepath.Join(project, ".mj/clones/parent")
	controllerArg := controllerWithProfilesS2("codex")
	controllerArg.Config.Targets["local"] = core.TargetTemplateLocalBare{}
	parent := phoneSession("parent", 0)
	parent.State = core.SessionStateStopped
	parent.TargetTemplateID = "local"
	parent.ProjectDirectory = &clone
	parent.ManagedWorktree = &core.ManagedWorktree{
		Kind:                   core.ManagedCheckoutKindClone,
		SourceProjectDirectory: project,
		SourceRepository:       project,
		WorktreeRoot:           clone,
		Branch:                 "mj/parent",
		Target:                 core.ManagedWorktreeTargetLocal{},
		BaseCommit:             nil,
	}
	child := phoneSession("child", 0)
	child.State = core.SessionStateStopped
	child.TargetTemplateID = "local"
	child.ProjectDirectory = &clone
	subagent := core.SubagentRecord{
		Kind:             core.SubagentKindWorker,
		ChildSessionID:   child.ID,
		ParentSessionID:  parent.ID,
		TaskName:         "Answer project codename",
		ProfileID:        "codex",
		WorkingDirectory: "",
		InitialPrompt:    "What is the project codename?",
		RequestKey:       "request",
		CreatedAt:        child.CreatedAt,
		HandbackTool:     true,
	}
	controllerArg.State.Subagents.Insert(child.ID, core.SubagentMetadataFrom(&subagent))
	controllerArg.State.EnvironmentOwners.Insert(parent.ID, parent.ID)
	controllerArg.State.EnvironmentOwners.Insert(child.ID, parent.ID)
	controllerArg.State.Sessions.Insert(parent.ID, parent)
	controllerArg.State.Sessions.Insert(child.ID, child)

	sources := newPhoneProjectSources()
	sources.synchronize(&controllerArg)
	if got := sources.jobs.Len(); got != 1 {
		t.Fatalf("the child shares its parent's probe: jobs = %d, want 1", got)
	}
	completeProjectSourceJobs(t, sources)
	for id, entry := range sources.entries {
		if entry.source == nil || entry.retryAt != nil {
			t.Fatalf("nothing failed, so nothing is retried: entry %s = %+v", id, entry)
		}
	}
	snapshot := snapshotWithProjectSourcesS2(&controllerArg, sources)
	childRow, found := snapshot.Sessions.Get("child")
	if !found {
		t.Fatal("no row for the child")
	}
	parentRow, found := snapshot.Sessions.Get("parent")
	if !found {
		t.Fatal("no row for the parent")
	}
	if childRow.ProjectLabel != "hel" {
		t.Fatalf("child project label = %q, want hel", childRow.ProjectLabel)
	}
	if childRow.ProjectKey != parentRow.ProjectKey {
		t.Fatalf("child project key %q differs from the parent's %q", childRow.ProjectKey, parentRow.ProjectKey)
	}
	sources.synchronize(&controllerArg)
	if !sources.jobs.IsEmpty() {
		t.Fatal("the resolved source is reused")
	}
}

// R11-2: a source that cannot be resolved is retried every 30 seconds, and
// each retry logged the same WARN again. The failure is reported once; a
// retry that fails the same way is logged at debug level.
//
// Other tests reach these log lines on their own goroutines, and the default
// logger is process-wide, so this runs alone in a child process with its own
// handler.
// Hard-won: 1c4b4ab1: Repeated project-source failures must not emit the same warning every retry.
func TestPhoneProjectsWarnOnceForARepeatedFailure(t *testing.T) {
	const child = "MJ_PHONE_PROJECT_LOG_TEST_CHILD"
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName("mj_daemon::server_runtime::tests", t.Name())).
			Env(child, "1").
			IsolatedStore(t.TempDir()))
		return
	}
	phoneProjectsLogARepeatedFailureOnce(t)
}

func phoneProjectsLogARepeatedFailureOnce(t *testing.T) {
	t.Helper()
	log := core.NewCapturedLog()
	previous := slog.Default()
	slog.SetDefault(slog.New(log))
	t.Cleanup(func() { slog.SetDefault(previous) })
	root := t.TempDir()
	controllerArg := controllerWithProfilesS2("codex")
	controllerArg.Config.Targets["local"] = core.TargetTemplateLocalBare{}
	record := phoneSession("gone", 0)
	removed := filepath.Join(root, "removed")
	record.ProjectDirectory = &removed
	record.TargetTemplateID = "local"
	controllerArg.State.EnvironmentOwners.Insert(record.ID, record.ID)
	controllerArg.State.Sessions.Insert(record.ID, record)

	sources := newPhoneProjectSources()
	for range 3 {
		sources.synchronize(&controllerArg)
		if got := sources.jobs.Len(); got != 1 {
			t.Fatalf("jobs = %d, want 1", got)
		}
		resolved := nextProjectSourceResult(t, sources)
		if resolved.result.Err == nil {
			t.Fatal("the removed checkout resolved a source")
		}
		sources.complete(resolved)
		// Retry at once rather than after 30 seconds.
		sources.retryNow("gone")
	}
	const message = "could not resolve web project source"
	warnings := 0
	for _, event := range log.AtOrAbove(slog.LevelWarn) {
		if strings.Contains(event, message) {
			warnings++
		}
	}
	if warnings != 1 {
		t.Fatalf("warnings = %d, want 1: %v", warnings, log.Events())
	}
	debugs := 0
	for _, event := range log.At(slog.LevelDebug) {
		if strings.Contains(event, message) {
			debugs++
		}
	}
	if debugs != 2 {
		t.Fatalf("debug events = %d, want 2: %v", debugs, log.Events())
	}
}

func TestAMissingHistoricalCheckoutIsNotProbedOnEveryRetryTick(t *testing.T) {
	root := t.TempDir()
	controllerArg := controllerWithProfilesS2("codex")
	controllerArg.Config.Targets["local"] = core.TargetTemplateLocalBare{}
	session := phoneSession("history", 0)
	session.State = core.SessionStateStopped
	session.TargetTemplateID = "local"
	gone := filepath.Join(root, "gone")
	session.ProjectDirectory = &gone
	insertSessionFixture(&controllerArg, session, nil)
	sources := newPhoneProjectSources()
	sources.synchronize(&controllerArg)
	result := nextProjectSourceResult(t, sources)
	if result.result.Err == nil {
		t.Fatal("the missing checkout resolved a source")
	}
	sources.complete(result)
	if sources.entries["history"].retryAt != nil {
		t.Fatal("a stopped history was scheduled for a retry")
	}
	for range 10 {
		sources.synchronize(&controllerArg)
	}
	if !sources.jobs.IsEmpty() {
		t.Fatal("a stopped history was probed again")
	}
	controllerArg.State.Sessions.GetMut("history").State = core.SessionStateRunning
	sources.synchronize(&controllerArg)
	if got := sources.jobs.Len(); got != 1 {
		t.Fatalf("resuming makes source discovery relevant again: jobs = %d, want 1", got)
	}
	sources.complete(nextProjectSourceResult(t, sources))
}
