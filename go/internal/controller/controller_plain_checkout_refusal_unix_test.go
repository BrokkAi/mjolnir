//go:build unix

package controller

import (
	"errors"
	"os/exec"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// A folder without a commit cannot give a session the worktree, branch, or
// base it asks for; registration refuses before a session exists instead of
// accepting it and failing at launch (#2738). A request for a worktree when
// available gets one only from a committed folder, and the session records a
// plain project exactly when it has none (#2838).
func TestRegistrationRefusesACheckoutRequestInAFolderWithoutACommit(t *testing.T) {
	if !inRegistrationChild(t, "MJ_TEST_PLAIN_CHECKOUT_REQUEST_CHILD") {
		return
	}
	installIsolatedWriter(t)
	plain := t.TempDir()
	unborn := t.TempDir()
	if output, err := exec.Command("git", "init", "-q", unborn).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, output)
	}
	committed := CommittedRepository(t)
	yes, no := true, false
	config := registrationConfig()
	config.Targets["local"] = core.TargetTemplateLocalBare{}
	for _, tc := range []struct {
		name          string
		target        string
		directory     string
		create        *bool
		whenAvailable bool
		branch        *string
		base          *string
		refused       bool
		want          string
	}{
		{name: "plain worktree", directory: plain, create: &yes, refused: true, want: "Run `git init`"},
		{name: "unborn worktree", directory: unborn, create: &yes, refused: true, want: "has no commit yet"},
		{name: "plain branch", directory: plain, branch: ctlStr("feature"), refused: true, want: "Run `git init`"},
		{name: "unborn direct branch", directory: unborn, create: &no, branch: ctlStr("feature"), refused: true},
		{name: "unborn base", directory: unborn, base: ctlStr("HEAD"), refused: true, want: "has no commit yet"},
		{name: "plain direct", directory: plain, create: &no},
		{name: "unborn automatic", directory: unborn},
		{name: "committed worktree", directory: committed, create: &yes},
		{name: "plain when available", directory: plain, whenAvailable: true},
		{name: "unborn when available", directory: unborn, whenAvailable: true},
		{name: "committed when available", directory: committed, whenAvailable: true},
		{name: "plain when available branch", directory: plain, whenAvailable: true, branch: ctlStr("feature"), refused: true},
		{name: "unborn when available base", directory: unborn, whenAvailable: true, base: ctlStr("HEAD"), refused: true},
		{name: "when available and worktree", directory: committed, whenAvailable: true, create: &yes, refused: true},
		{name: "when available and direct", directory: plain, whenAvailable: true, create: &no, refused: true},
		{name: "when available on a container", target: "podman", whenAvailable: true, refused: true},
	} {
		controller := registrationController(config)
		options := launchOptions(nil)
		target := "local"
		if tc.target != "" {
			target = tc.target
		} else {
			directory := tc.directory
			options.ProjectDirectory = &directory
		}
		options.CreateManagedWorktree = tc.create
		options.ManagedWorktreeWhenAvailable = tc.whenAvailable
		options.Branch = tc.branch
		options.Base = tc.base
		registration, err := controller.RegisterSessionReportingReview("codex", "project", target, tc.name, options)
		if !tc.refused {
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			if tc.whenAvailable {
				session, _ := controller.State.Sessions.Get(registration.ID)
				worktree := session.CreateManagedWorktree != nil && *session.CreateManagedWorktree
				if session.CreateManagedWorktree == nil || worktree != (tc.directory == committed) {
					t.Fatalf("%s: recorded worktree choice %v, want %v", tc.name, session.CreateManagedWorktree, tc.directory == committed)
				}
				if session.Project.PrimaryIsPlainDirectory() == worktree {
					t.Fatalf("%s: plain project %v with worktree %v", tc.name, session.Project.PrimaryIsPlainDirectory(), worktree)
				}
			}
			continue
		}
		if tc.want != "" {
			requireErrorContains(t, err, tc.want)
		}
		var refusal core.Refusal
		if !errors.As(err, &refusal) || refusal.Kind() != core.RefusalKindUnusable {
			t.Fatalf("%s: err = %v, want an unusable refusal", tc.name, err)
		}
		if controller.State.Sessions.Len() != 0 {
			t.Fatalf("%s: a refused registration left a session", tc.name)
		}
	}
}
