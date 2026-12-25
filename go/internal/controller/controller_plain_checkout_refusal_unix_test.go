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
// accepting it and failing at launch (#2738).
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
		name      string
		directory string
		create    *bool
		branch    *string
		base      *string
		refused   bool
	}{
		{name: "plain worktree", directory: plain, create: &yes, refused: true},
		{name: "unborn worktree", directory: unborn, create: &yes, refused: true},
		{name: "plain branch", directory: plain, branch: ctlStr("feature"), refused: true},
		{name: "unborn direct branch", directory: unborn, create: &no, branch: ctlStr("feature"), refused: true},
		{name: "unborn base", directory: unborn, base: ctlStr("HEAD"), refused: true},
		{name: "plain direct", directory: plain, create: &no},
		{name: "unborn automatic", directory: unborn},
		{name: "committed worktree", directory: committed, create: &yes},
	} {
		controller := registrationController(config)
		options := launchOptions(nil)
		directory := tc.directory
		options.ProjectDirectory = &directory
		options.CreateManagedWorktree = tc.create
		options.Branch = tc.branch
		options.Base = tc.base
		_, err := controller.RegisterSessionReportingReview("codex", "project", "local", tc.name, options)
		if !tc.refused {
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			continue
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
