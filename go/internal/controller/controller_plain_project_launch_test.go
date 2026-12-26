package controller

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Launch reads the folder's classification that registration recorded with
// the project, as checkpoints and review do, instead of probing the folder
// again (#2840). A plain folder that gets its first commit after registration
// still runs directly in that folder; a committed repository keeps the
// automatic rule, and one whose repository vanished fails rather than turning
// into direct edits of a session recorded as a Git checkout. A session
// recorded as plain that asks for a managed worktree or a `base` is still
// refused, finally: the record outlives the first commit, so the refusal
// points to a new session instead of a retry that cannot help (#2905).
//
// `branch` asks for a managed clone as `base` does, so a linked worktree
// given one gets the clone registration reported (#2839). A record that says
// no managed worktree, as one registered before admission refused that pair
// carries, still runs in its folder.
func TestLaunchFollowsTheRecordedPlainFolderClassification(t *testing.T) {
	if !inRegistrationChild(t, "MJ_TEST_PLAIN_PROJECT_LAUNCH_CHILD") {
		return
	}
	installIsolatedWriter(t)
	config := registrationConfig()
	config.Targets["local"] = core.TargetTemplateLocalBare{}
	firstCommit := func(directory string) {
		store.TestGit(directory, []string{"init", "-q", "--initial-branch=master"})
		if err := os.WriteFile(filepath.Join(directory, "file.txt"), []byte("first\n"), 0o666); err != nil {
			t.Fatal(err)
		}
		store.TestGit(directory, []string{"add", "."})
		store.TestGit(directory, []string{"-c", "user.name=Hel Tests", "-c", "user.email=hel@example.invalid", "commit", "-q", "-m", "first"})
	}
	linkedWorktree := func() string {
		linked := filepath.Join(t.TempDir(), "linked")
		store.TestGit(CommittedRepository(t), []string{"worktree", "add", "-q", "-b", "linked", linked})
		return linked
	}
	yes, no := true, false
	for _, tc := range []struct {
		name string
		// directory returns the folder to register in.
		directory func() string
		// betweenRegistrationAndLaunch changes the folder after registration.
		betweenRegistrationAndLaunch func(directory string)
		// branch is the registration's `branch`.
		branch *string
		// recordedCreate is stored after registration, as a session
		// registered before admission refused it (c841f1b0c0, #2839) carries it.
		recordedCreate *bool
		// recordedBase is stored after registration the same way.
		recordedBase *string
		plain        bool
		managedClone bool
		failure      string
		// final is whether the failure is a final refusal.
		final bool
	}{
		{
			name:                         "plain folder that gets its first commit",
			directory:                    t.TempDir,
			betweenRegistrationAndLaunch: firstCommit,
			plain:                        true,
		},
		{
			name: "unborn repository that gets its first commit",
			directory: func() string {
				directory := t.TempDir()
				store.TestGit(directory, []string{"init", "-q", "--initial-branch=master"})
				return directory
			},
			betweenRegistrationAndLaunch: firstCommit,
			plain:                        true,
		},
		{
			name:                         "plain folder asking for a managed worktree that gets its first commit",
			directory:                    t.TempDir,
			betweenRegistrationAndLaunch: firstCommit,
			recordedCreate:               &yes,
			plain:                        true,
			failure:                      "When this session was registered, Mjolnir found no checked-out Git commit",
			final:                        true,
		},
		{
			name:                         "plain folder with a base that gets its first commit",
			directory:                    t.TempDir,
			betweenRegistrationAndLaunch: firstCommit,
			recordedBase:                 ctlStr("HEAD"),
			plain:                        true,
			failure:                      "When this session was registered, Mjolnir found no checked-out Git commit",
			final:                        true,
		},
		{
			name:         "primary checkout",
			directory:    func() string { return CommittedRepository(t) },
			managedClone: true,
		},
		{
			name:         "subdirectory of a primary checkout",
			directory:    func() string { return filepath.Join(CommittedRepository(t), "nested") },
			managedClone: true,
		},
		{
			name:      "linked worktree",
			directory: linkedWorktree,
		},
		{
			name: "subdirectory of a primary checkout with a branch",
			directory: func() string {
				repository := CommittedRepository(t)
				store.TestGit(repository, []string{"branch", "topic"})
				return filepath.Join(repository, "nested")
			},
			branch:       ctlStr("topic"),
			managedClone: true,
		},
		{
			name:         "linked worktree with a branch",
			directory:    linkedWorktree,
			branch:       ctlStr("master"),
			managedClone: true,
		},
		{
			name:           "linked worktree with a branch recorded with no managed worktree",
			directory:      linkedWorktree,
			branch:         ctlStr("master"),
			recordedCreate: &no,
		},
		{
			name:      "primary checkout whose repository was removed",
			directory: func() string { return CommittedRepository(t) },
			betweenRegistrationAndLaunch: func(directory string) {
				if err := os.Rename(filepath.Join(directory, ".git"), filepath.Join(t.TempDir(), "moved")); err != nil {
					t.Fatal(err)
				}
			},
			failure: "not a git repository",
		},
	} {
		controller := registrationController(config)
		directory := tc.directory()
		options := launchOptions(nil)
		options.ProjectDirectory = &directory
		options.Branch = tc.branch
		registration, err := controller.RegisterSessionReportingReview("codex", "project", "local", tc.name, options)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		session, _ := controller.State.Sessions.Get(registration.ID)
		if session.Project == nil || session.Project.PrimaryIsPlainDirectory() != tc.plain {
			t.Fatalf("%s: recorded project %+v, want plain %v", tc.name, session.Project, tc.plain)
		}
		recordedDirectory := *session.ProjectDirectory
		if tc.recordedCreate != nil {
			controller.State.Sessions.GetMut(registration.ID).CreateManagedWorktree = tc.recordedCreate
		}
		if tc.recordedBase != nil {
			controller.State.Sessions.GetMut(registration.ID).LaunchBase = tc.recordedBase
		}
		if tc.betweenRegistrationAndLaunch != nil {
			tc.betweenRegistrationAndLaunch(directory)
		}

		prepared, err := controller.prepareManagedRawWorktree(registration.ID, core.ProcessExecutor{})
		session, _ = controller.State.Sessions.Get(registration.ID)
		if tc.failure != "" {
			requireErrorContains(t, err, tc.failure)
			if refusal, refused := core.RefusalOf(err); (refused && refusal.IsFinal()) != tc.final {
				t.Fatalf("%s: final refusal = %v, want %v", tc.name, refused && refusal.IsFinal(), tc.final)
			}
		} else if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if prepared != tc.managedClone || (session.ManagedWorktree != nil) != tc.managedClone {
			t.Fatalf("%s: managed clone prepared=%v recorded=%v, want %v", tc.name, prepared, session.ManagedWorktree != nil, tc.managedClone)
		}
		if tc.managedClone && tc.branch != nil && session.ManagedWorktree.Branch != *tc.branch {
			t.Fatalf("%s: managed clone branch = %q, want %q", tc.name, session.ManagedWorktree.Branch, *tc.branch)
		}
		if !tc.managedClone {
			if session.ProjectDirectory == nil || *session.ProjectDirectory != recordedDirectory {
				t.Fatalf("%s: project directory = %v, want %q", tc.name, session.ProjectDirectory, recordedDirectory)
			}
			if _, err := os.Stat(filepath.Join(directory, ".mj", "clones")); err == nil {
				t.Fatalf("%s: a managed clone was created in the folder", tc.name)
			}
		}
		if tc.failure != "" {
			// The failure ends the launch. Retry launch runs the same
			// request again, so it is offered only when that can help.
			launchErr := err
			requireNoError(t, store.WorkerTestScope(context.Background(), registration.ID, func(ctx context.Context) error {
				_ = controller.failCreate(ctx, registration.ID, launchErr, core.ProcessExecutor{}, func() bool { return false })
				return nil
			}))
			failed, err := store.ReadDurableSessionRecord(registration.ID)
			requireNoError(t, err)
			if failed == nil || failed.State != core.SessionStateError {
				t.Fatalf("%s: failed launch record = %+v, want state Error", tc.name, failed)
			}
			retry, err := store.ReadFailedLaunchRecord(registration.ID)
			requireNoError(t, err)
			if (retry != nil) == tc.final {
				t.Fatalf("%s: Retry launch offered = %v after a final refusal = %v", tc.name, retry != nil, tc.final)
			}
		}
	}
}
