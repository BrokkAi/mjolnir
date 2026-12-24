// Port of mj-setup/src/doctor/tests.rs: the review residue tests and the
// retired-harness golden.

package setup

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// reviewResidueRepositories is the `#[cfg(test)] pub fn
// review_residue_repositories` helper of doctor.rs: the report's repositories
// for sessions that all own their workspace.
func reviewResidueRepositories(configured []string, sessions []*core.SessionRecord) []string {
	state := core.StateState{}
	for _, session := range sessions {
		state.EnvironmentOwners.Insert(session.ID, session.ID)
		state.Sessions.Insert(session.ID, *session)
	}
	return reviewResidueRepositoriesForState(configured, &state)
}

// Releases before this one wrote Mjolnir's own refs into user repositories
// and could leave a scratch index behind. Doctor tells the user what is there
// and changes nothing itself.
//
// Hard-won: #1065: interrupted review captures left large refs and scratch indexes in the user’s repository.
// Hard-won: #1542: doctor cleanup must retain the managed base's GC root.
func TestReviewLeftoversAreReportedAndLeftAlone(t *testing.T) {
	repository := controller.CommittedRepository(t)
	gitDir := filepath.Join(repository, ".git")
	f1MkdirAll(t, filepath.Join(gitDir, "refs/hel/worktrees/gone"))
	f1WriteFile(t, filepath.Join(gitDir, "refs/hel/review-capture"), strings.Repeat("a", 41))
	f1WriteFile(t, filepath.Join(gitDir, "refs/hel/worktrees/gone/review-baseline"), strings.Repeat("c", 41))
	f1WriteFile(t, filepath.Join(gitDir, "packed-refs"), strings.Repeat("b", 40)+" refs/hel/review-baseline\n")
	f1MkdirAll(t, filepath.Join(gitDir, "refs/mj"))
	f1WriteFile(t, filepath.Join(gitDir, "refs/mj/review-baseline"), strings.Repeat("d", 41))
	f1AppendFile(t, filepath.Join(gitDir, "packed-refs"), strings.Repeat("e", 40)+" refs/mj/reviewed/tree\n")
	baseRef := core.HistoryCutoffBaseRef
	f1WriteFile(t, filepath.Join(gitDir, baseRef), strings.Repeat("f", 41))
	f1WriteFile(t, filepath.Join(gitDir, baseRef+"-extra"), strings.Repeat("e", 41))
	f1AppendFile(t, filepath.Join(gitDir, "packed-refs"), strings.Repeat("f", 40)+" "+baseRef+"\n")
	scratch := filepath.Join(gitDir, "hel-review-index-AbCdEf")
	f1WriteFile(t, scratch, "scratch")

	residue := DoctorReviewResidue(repository)

	wantRefs := []string{
		"refs/hel/review-baseline",
		"refs/hel/review-capture",
		"refs/hel/worktrees/gone/review-baseline",
		"refs/mj/base",
		"refs/mj/base-extra",
		"refs/mj/review-baseline",
		"refs/mj/reviewed/tree",
	}
	if !reflect.DeepEqual(residue.Refs, wantRefs) {
		t.Fatalf("refs = %q", residue.Refs)
	}
	// Both markers are required; an incomplete managed marker is residue too.
	store.TestGit(repository, []string{"config", "mj.remoteWorkspace", "true"})
	if refs := DoctorReviewResidue(repository).Refs; !reflect.DeepEqual(refs, residue.Refs) {
		t.Fatalf("refs = %q", refs)
	}
	store.TestGit(repository, []string{"config", "mj.baseCommit", strings.Repeat("f", 40)})
	managed := DoctorReviewResidue(repository)
	withoutBase := []string{}
	for _, name := range residue.Refs {
		if name != baseRef {
			withoutBase = append(withoutBase, name)
		}
	}
	if !reflect.DeepEqual(managed.Refs, withoutBase) {
		t.Fatalf("managed refs = %q", managed.Refs)
	}
	if _, err := os.Stat(filepath.Join(gitDir, baseRef)); err != nil {
		t.Fatalf("doctor leaves the managed pin alone: %v", err)
	}
	// Packed-only base pins obey the same ownership rule.
	if err := os.Remove(filepath.Join(gitDir, baseRef)); err != nil {
		t.Fatal(err)
	}
	if refs := DoctorReviewResidue(repository).Refs; !reflect.DeepEqual(refs, managed.Refs) {
		t.Fatalf("refs = %q", refs)
	}
	store.TestGit(repository, []string{"config", "mj.remoteWorkspace", "false"})
	if refs := DoctorReviewResidue(repository).Refs; !reflect.DeepEqual(refs, residue.Refs) {
		t.Fatalf("refs = %q", refs)
	}
	if !reflect.DeepEqual(residue.ScratchIndexes, []string{scratch}) {
		t.Fatalf("scratch indexes = %q", residue.ScratchIndexes)
	}
	if info, err := os.Stat(scratch); err != nil || !info.Mode().IsRegular() {
		t.Fatal("doctor reports; it never removes anything from a user's repository")
	}
	if info, err := os.Stat(filepath.Join(gitDir, "refs/hel/review-capture")); err != nil || !info.Mode().IsRegular() {
		t.Fatal("doctor reports; it never removes anything from a user's repository")
	}
	capture, err := os.ReadFile(filepath.Join(gitDir, "refs/hel/review-capture"))
	if err != nil {
		t.Fatal(err)
	}
	if string(capture) != strings.Repeat("a", 41) {
		t.Fatalf("capture = %q", capture)
	}
	scratchBody, err := os.ReadFile(scratch)
	if err != nil {
		t.Fatal(err)
	}
	if string(scratchBody) != "scratch" {
		t.Fatalf("scratch = %q", scratchBody)
	}

	clean := t.TempDir()
	f1MkdirAll(t, filepath.Join(clean, ".git/refs/heads"))
	cleanResidue := DoctorReviewResidue(clean)
	if len(cleanResidue.Refs) != 0 {
		t.Fatalf("refs = %q", cleanResidue.Refs)
	}
	if len(cleanResidue.ScratchIndexes) != 0 {
		t.Fatalf("scratch indexes = %q", cleanResidue.ScratchIndexes)
	}
}

func f1MkdirAll(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o777); err != nil {
		t.Fatal(err)
	}
}

func f1AppendFile(t *testing.T, path string, contents string) {
	t.Helper()
	existing, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	f1WriteFile(t, path, string(existing)+contents)
}

// R2-6: every running session's own managed clone holds
// `refs/hel/review-baseline`, and doctor reported each one as left in a
// repository Mjolnir does not own. A managed checkout is Mjolnir's working
// state, and a repository a live session works in has its refs in use.
//
// Hard-won: c69618f4: doctor reported active sessions’ managed refs as user-owned leftover residue and failed.
func TestReviewLeftoversSkipManagedCheckoutsAndRepositoriesInUse(t *testing.T) {
	project := "/srv/project"
	managed := func(id string, kind core.ManagedCheckoutKind, state core.SessionState) *core.SessionRecord {
		directory := "worktrees"
		if kind == core.ManagedCheckoutKindClone {
			directory = "clones"
		}
		root := filepath.Join(project, ".mj", directory, id)
		session := store.CheckpointTestSession(id)
		session.State = state
		session.ProjectDirectory = &root
		session.ManagedWorktree = &core.ManagedWorktree{
			Kind:                   kind,
			SourceProjectDirectory: project,
			SourceRepository:       project,
			WorktreeRoot:           root,
			Branch:                 "mj/" + id,
			Target:                 core.ManagedWorktreeTargetLocal{},
			BaseCommit:             nil,
		}
		return &session
	}
	runningClone := managed("a1", core.ManagedCheckoutKindClone, core.SessionStateRunning)
	stoppedClone := managed("b2", core.ManagedCheckoutKindClone, core.SessionStateStopped)
	liveBareRecord := store.CheckpointTestSession("c3")
	liveDirectory := "/home/me/live"
	liveBareRecord.ProjectDirectory = &liveDirectory
	stoppedBareRecord := store.CheckpointTestSession("d4")
	stoppedBareRecord.State = core.SessionStateStopped
	stoppedDirectory := "/home/me/stopped"
	stoppedBareRecord.ProjectDirectory = &stoppedDirectory

	sessions := []*core.SessionRecord{runningClone, stoppedClone, &liveBareRecord, &stoppedBareRecord}
	repositories := reviewResidueRepositories([]string{project, "/srv/other/.mj/clones/e5/"}, sessions)
	if want := []string{"/home/me/stopped", project}; !reflect.DeepEqual(repositories, want) {
		t.Fatalf("only repositories a person works in by hand, and not while a live session uses them: %q", repositories)
	}

	// A linked worktree shares its refs with the repository it came from, so
	// a live worktree session keeps that repository out of the report.
	runningWorktree := managed("f6", core.ManagedCheckoutKindWorktree, core.SessionStateRunning)
	repositories = reviewResidueRepositories([]string{project}, []*core.SessionRecord{runningWorktree})
	if len(repositories) != 0 {
		t.Fatalf("%q", repositories)
	}
}

func TestGoldenDoctorRetiredHarnessSessions(t *testing.T) {
	const child = "MJ_TEST_RETIRED_HARNESS_DOCTOR"
	if _, isChild := os.LookupEnv(child); !isChild {
		root := t.TempDir()
		targets.NewIsolatedTest(targets.TestName(
			"mj_setup::doctor::tests",
			"TestGoldenDoctorRetiredHarnessSessions",
		)).
			Env(child, "1").
			Env("MJ_INSTANCE", "retired-harness-doctor").
			IsolatedStore(root).
			Run(t)
		return
	}

	if _, ok := retiredHarnessSessionsCheck(); ok {
		t.Fatal("an absent session store has no retired-harness sessions")
	}
	writer := store.InstallIsolatedTestWriter()
	defer func() {
		if err := writer.Shutdown(); err != nil {
			t.Errorf("shut the isolated writer down: %v", err)
		}
	}()
	session := store.CheckpointTestSession("retired-session")
	session.TargetTemplateID = "remote-podman"
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	if _, ok := retiredHarnessSessionsCheck(); ok {
		t.Fatal("a supported harness is not retired")
	}
	if err := store.RetireTestHarness(session.ID); err != nil {
		t.Fatal(err)
	}

	check, ok := retiredHarnessSessionsCheck()
	if !ok {
		t.Fatal("the retired-harness session is reported")
	}
	var rendered bytes.Buffer
	if err := RenderHuman([]DoctorCheck{check}, &rendered); err != nil {
		t.Fatal(err)
	}
	core.AssertGolden(t, "testdata", "doctor-retired-harness-sessions", rendered.String())
}

// Hard-won: #2208: a fresh instance suggested deleting refs that may belong to live sessions sharing the repository.
func TestReviewResidueOnFreshInstanceReportsSharedRefsWithoutRemediation(t *testing.T) {
	t.Setenv("MJ_INSTANCE", "doctor-review-residue-test")
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	repository := controller.CommittedRepository(t)
	families := []string{"session-start", "push-base", "push-base-stacked", "reviewed", "reviewed-stacked", "overridden", "overridden-stacked"}
	for _, family := range families {
		for i := range 8 {
			ref := fmt.Sprintf("refs/mj/%s/session-%d/scope", family, i)
			store.TestGit(repository, []string{"update-ref", ref, "HEAD"})
		}
	}
	store.TestGit(repository, []string{"pack-refs", "--all"})
	f1WriteFile(t, filepath.Join(repository, ".git", "hel-review-index-test"), "scratch")
	config := core.DefaultConfig()
	config.Bundles["shared"] = core.ProjectBundle{
		PrimaryRepo:  "repo",
		Repositories: []core.ProjectRepository{{ID: "repo", Local: &repository, Destination: "repo"}},
	}
	checks := reviewResidueChecks(configStatus{Value: &config})
	if len(checks) != 1 || checks[0].ID != "review.residue" ||
		checks[0].Status != CheckStatusReady || checks[0].Remediation != nil {
		t.Fatalf("expected an informational review-state check, got %#v", checks)
	}
	report, err := json.Marshal(checks)
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"update-ref -d", "gc --prune", "rm -f", "repositories it does not own"} {
		if strings.Contains(string(report), text) {
			t.Errorf("doctor report contains %q: %s", text, report)
		}
	}
	for _, family := range families {
		want := "refs/mj/" + family + " (8)"
		if !strings.Contains(checks[0].Detail, want) {
			t.Errorf("doctor report omitted %q: %s", want, checks[0].Detail)
		}
	}
	for _, text := range []string{repository, "1 review scratch index file", "other Mjolnir instances", "keep Git objects alive"} {
		if !strings.Contains(checks[0].Detail, text) {
			t.Errorf("doctor report omitted %q: %s", text, checks[0].Detail)
		}
	}
	refs := store.TestGit(repository, []string{"for-each-ref", "--format=%(refname)", "refs/mj/"})
	if got, want := len(strings.Fields(refs)), len(families)*8; got != want {
		t.Errorf("doctor left %d refs, want %d", got, want)
	}
}
