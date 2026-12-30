package checkpoint

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Hard-won: #2517: a checkout whose branch had no commit stopped every capture.
func TestACheckoutWhoseBranchHasNoCommitIsCapturedAndRestored(t *testing.T) {
	t.Parallel()
	write := func(checkout string, name string, text string) {
		snapMustDo(os.WriteFile(filepath.Join(checkout, name), []byte(text), 0o644))
	}
	edits := func(checkout string) {
		for _, name := range []string{"clean", "edited", "gone"} {
			write(checkout, name, "staged\n")
		}
		snapGit(checkout, "add", "clean", "edited", "gone")
		write(checkout, "edited", "on disk\n")
		snapMustDo(os.Remove(filepath.Join(checkout, "gone")))
	}
	for _, test := range []struct {
		name  string
		empty bool
		// checkout is the unborn one, when it is a linked worktree.
		checkout string
		prepare  func(t *testing.T, r *snapRepo)
	}{
		{name: "no files", empty: true, prepare: func(*testing.T, *snapRepo) {}},
		{name: "staged and unstaged files", empty: true, prepare: func(_ *testing.T, r *snapRepo) { edits(r.checkout) }},
		{name: "staged submodule", empty: true, prepare: func(t *testing.T, r *snapRepo) {
			snapGit(r.checkout, "submodule", "add", newSnapRepo(t).origin, "sub")
		}},
		{name: "orphan branch beside a branch with commits", prepare: func(_ *testing.T, r *snapRepo) {
			r.commit("not pushed\n")
			snapGit(r.checkout, "checkout", "--orphan", "pages")
			edits(r.checkout)
		}},
		{name: "deleted branch that origin has", prepare: func(_ *testing.T, r *snapRepo) {
			snapGit(r.checkout, "update-ref", "-d", "refs/heads/main")
		}},
		{name: "branch named like a directory of branches", prepare: func(_ *testing.T, r *snapRepo) {
			snapGit(r.checkout, "branch", "topic/one")
			snapGit(r.checkout, "symbolic-ref", "HEAD", "refs/heads/topic")
		}},
		{name: "branch with a branch below its name", prepare: func(_ *testing.T, r *snapRepo) {
			snapGit(r.checkout, "update-ref", "-d", "refs/heads/main")
			snapGit(r.checkout, "branch", "main/topic", "origin/main")
		}},
		{name: "branch below the name of one that origin has", prepare: func(_ *testing.T, r *snapRepo) {
			snapGit(r.checkout, "update-ref", "-d", "refs/heads/main")
			snapGit(r.checkout, "symbolic-ref", "HEAD", "refs/heads/main/topic")
		}},
		{name: "linked worktree on a branch with a branch below its name", checkout: "lane", prepare: func(_ *testing.T, r *snapRepo) {
			snapGit(r.checkout, "worktree", "add", "--detach", "lane")
			snapGit(r.checkout, "checkout", "--detach")
			snapGit(r.checkout, "update-ref", "-d", "refs/heads/main")
			snapGit(r.checkout, "checkout", "-b", "main/topic")
			snapGit(filepath.Join(r.checkout, "lane"), "symbolic-ref", "HEAD", "refs/heads/main")
		}},
		{name: "linked worktree", checkout: "lane", prepare: func(_ *testing.T, r *snapRepo) {
			snapGit(r.checkout, "worktree", "add", "--detach", "lane")
			snapGit(filepath.Join(r.checkout, "lane"), "checkout", "--orphan", "pages")
			edits(filepath.Join(r.checkout, "lane"))
		}},
	} {
		for _, mode := range []struct {
			name       string
			live       bool
			autocrlf   string
			attributes string
		}{
			{name: "archive"},
			{name: "live", live: true},
			{name: "archive with autocrlf", autocrlf: "true"},
			{name: "live with autocrlf", live: true, autocrlf: "true"},
			{name: "archive with eol=crlf", attributes: "* text eol=crlf\n"},
			{name: "live with eol=crlf", live: true, attributes: "* text eol=crlf\n"},
		} {
			t.Run(test.name+"/"+mode.name, func(t *testing.T) {
				t.Parallel()
				configure := func(checkout string) {
					if mode.autocrlf != "" {
						snapGit(checkout, "config", "core.autocrlf", mode.autocrlf)
					}
					if mode.attributes != "" {
						write(checkout, ".git/info/attributes", mode.attributes)
					}
				}
				// Short, for the linked worktree's Git directory on Windows.
				temp := core.ShortTempDir(t)
				var r *snapRepo
				if !test.empty {
					r = newSnapRepoIn(temp, "sha1")
				} else {
					r = &snapRepo{temp: temp, origin: filepath.Join(temp, "origin.git"), checkout: filepath.Join(temp, "source")}
					snapGit(r.temp, "init", "--bare", "--initial-branch=main", r.origin)
					snapGit(r.temp, "clone", r.origin, r.checkout)
				}
				configure(r.checkout)
				test.prepare(t, r)
				state := func(root string) string {
					checkout := filepath.Join(root, test.checkout)
					text := snapGit(checkout, "status", "--porcelain=v2", "--branch", "--untracked-files=no") + "\n" +
						snapGit(checkout, "ls-files", "--stage") + "\n" + snapGit(root, "for-each-ref", "refs/heads")
					for _, name := range []string{"clean", "edited", "gone", "file"} {
						text += "\n" + name + ": " + string(readOptional(filepath.Join(checkout, name)))
					}
					return text
				}
				list := []string{"cat-file", "--batch-all-objects", "--batch-check"}
				before, objects := state(r.checkout), snapGit(r.checkout, list...)
				keep := CheckoutKeepDir(r.checkout)
				snapMust(SuspendPreflight(&core.WorkerSuspendPreflightSpec{Repositories: []core.WorkerPreflightRepo{
					{ID: "project", Path: r.checkout, KeepDir: &keep},
				}}, fileGit{}))
				if after := snapGit(r.checkout, list...); after != objects {
					t.Fatalf("the preflight wrote objects:\n%s\nwant\n%s", after, objects)
				}
				restored, err := captureAndRestore(r, mode.live, configure)
				if err != nil {
					t.Fatal(err)
				}
				if after := state(restored); after != before {
					t.Fatalf("restored\n%s\nwant\n%s", after, before)
				}
			})
		}
	}
}

// A zero-length ref, as a crash leaves, also has no commit to read. Taking it
// for a branch without commits would drop the branch's work. A missing ref that
// is not a branch could not be restored as one.
func TestAnUnreadableHeadIsNotTakenForABranchWithNoCommit(t *testing.T) {
	t.Parallel()
	for name, damage := range map[string]func(r *snapRepo){
		"zero-length branch": func(r *snapRepo) {
			snapMustDo(os.WriteFile(filepath.Join(r.checkout, ".git", "refs", "heads", "main"), nil, 0o644))
		},
		"missing tag": func(r *snapRepo) { snapGit(r.checkout, "symbolic-ref", "HEAD", "refs/tags/missing") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newSnapRepo(t)
			damage(r)
			if _, err := CaptureWorkspaceSnapshot(fileGit{}, r.checkout, CheckoutOwnershipManaged(), filepath.Join(r.temp, "snapshot"), anyConsent(), nil); err == nil {
				t.Fatal("captured a checkout whose HEAD cannot be read")
			}
		})
	}
}

// The clone a snapshot is restored into has origin's branch and tags. Git
// cannot hold a ref whose name is a directory of another one, so the clone's
// has to make room; its other refs stay.
func TestRestoreMakesRoomForSavedRefs(t *testing.T) {
	t.Parallel()
	for _, live := range []bool{false, true} {
		t.Run(fmt.Sprintf("live=%t", live), func(t *testing.T) {
			t.Parallel()
			r := newSnapRepo(t)
			for _, tag := range []string{"v1", "v2/first", "v2/second", "v20", "unrelated"} {
				snapGit(r.checkout, "tag", tag)
			}
			snapGit(r.checkout, "push", "origin", "--tags")
			snapGit(r.checkout, "tag", "-d", "v1", "v2/first", "v2/second", "v20", "unrelated")
			snapGit(r.checkout, "checkout", "--detach")
			snapGit(r.checkout, "branch", "-D", "main")
			snapGit(r.checkout, "checkout", "-b", "main/topic")
			r.commit("not pushed\n")
			snapGit(r.checkout, "tag", "v1/one")
			snapGit(r.checkout, "tag", "v2")
			restored, err := captureAndRestore(r, live, func(string) {})
			if err != nil {
				t.Fatal(err)
			}
			got := snapGit(restored, "for-each-ref", "--format=%(refname)", "refs/heads", "refs/tags")
			if want := "refs/heads/main/topic\nrefs/tags/unrelated\nrefs/tags/v1/one\nrefs/tags/v2\nrefs/tags/v20"; got != want {
				t.Fatalf("restored refs\n%s\nwant\n%s", got, want)
			}
			if got, want := snapGit(restored, "rev-parse", "HEAD"), snapGit(r.checkout, "rev-parse", "HEAD"); got != want {
				t.Fatalf("restored HEAD = %s, want %s", got, want)
			}
		})
	}
}

// The disk decides which names are one file: main and Main on most Macs and on
// Windows, and the two ways to write an accent on a Mac. Wherever this runs, a
// branch saved with no commit must not find the clone's commit under its name.
func TestABranchWithNoCommitStaysSoBesideASimilarBranchOfTheClone(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ name, seed, saved string }{
		{name: "case", seed: "main", saved: "Main"},
		{name: "accent", seed: "caf\u00e9", saved: "cafe\u0301"},
	} {
		for _, below := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/branch below the name=%t", test.name, below), func(t *testing.T) {
				t.Parallel()
				r := newSnapRepo(t)
				if test.seed != "main" {
					snapGit(r.origin, "branch", "-m", "main", test.seed)
				}
				commit := snapGit(r.checkout, "rev-parse", "HEAD")
				// Git on a Mac would otherwise rewrite the accent.
				asWritten := []string{"-c", "core.precomposeunicode=false"}
				snapGit(r.checkout, "update-ref", "-d", "refs/heads/main")
				snapGit(r.checkout, append(asWritten, "symbolic-ref", "HEAD", "refs/heads/"+test.saved)...)
				if below {
					snapGit(r.checkout, append(asWritten, "update-ref", "refs/heads/"+test.saved+"/topic", commit)...)
				}
				restored, err := captureAndRestore(r, false, func(checkout string) {
					if got := snapGit(checkout, "rev-parse", "HEAD"); got != commit {
						t.Fatalf("the clone starts on %s, want %s", got, commit)
					}
				})
				if err != nil {
					t.Fatal(err)
				}
				if head := snapMust(headOID(fileGit{}, restored)); head != "" {
					t.Fatalf("restored HEAD has commit %s", head)
				}
				if below {
					if got := snapGit(restored, "rev-parse", "refs/heads/"+test.saved+"/topic"); got != commit {
						t.Fatalf("the branch below the name is at %s, want %s", got, commit)
					}
				}
			})
		}
	}
}

// A snapshot records a submodule only as the commit it is on, so every
// capture refuses one whose own branch has no commit and names it, at any
// depth and in a linked worktree. A branch whose ref is damaged has no commit
// to read either, and must not be taken for one with none.
func TestASubmoduleWhoseBranchHasNoCommitIsRefusedByName(t *testing.T) {
	t.Parallel()
	orphan := func(sub string) { snapGit(sub, "switch", "--orphan", "pages") }
	for _, test := range []struct {
		name    string
		prepare func(r *snapRepo, module *snapRepo, sub string)
		// named names the refused submodules after the repository ID a
		// capture gives them; it is empty when HEAD cannot be read.
		named string
	}{
		{name: "no files", named: "submodule %ssub is",
			prepare: func(_, _ *snapRepo, sub string) { orphan(sub) }},
		{name: "staged and untracked files", named: "submodule %ssub is",
			prepare: func(_, _ *snapRepo, sub string) {
				orphan(sub)
				for _, name := range []string{"staged", "loose"} {
					snapMustDo(os.WriteFile(filepath.Join(sub, name), []byte(name+"\n"), 0o644))
				}
				snapGit(sub, "add", "staged")
			}},
		{name: "two submodules", named: "submodules %[1]sother, %[1]ssub are",
			prepare: func(r, module *snapRepo, sub string) {
				snapGit(r.checkout, "submodule", "add", module.origin, "other")
				snapGit(r.checkout, "commit", "-m", "another")
				orphan(sub)
				orphan(filepath.Join(r.checkout, "other"))
			}},
		{name: "nested submodule", named: "submodule %ssub/inner is",
			prepare: func(r, module *snapRepo, sub string) {
				inner := newSnapRepoIn(core.ShortTempDir(t), "sha1")
				snapGit(module.checkout, "submodule", "add", inner.origin, "inner")
				snapGit(module.checkout, "commit", "-m", "inner")
				snapGit(module.checkout, "push", "origin", "main")
				snapGit(sub, "pull", "origin", "main")
				snapGit(r.checkout, "commit", "-am", "next")
				snapGit(r.checkout, "submodule", "update", "--init", "--recursive")
				orphan(filepath.Join(sub, "inner"))
			}},
		{name: "nested submodule staged on a branch with no commit", named: "submodules %[1]ssub, %[1]ssub/inner are",
			prepare: func(_, _ *snapRepo, sub string) {
				orphan(sub)
				inner := newSnapRepoIn(core.ShortTempDir(t), "sha1")
				snapGit(sub, "submodule", "add", inner.origin, "inner")
				orphan(filepath.Join(sub, "inner"))
			}},
		{name: "linked worktree", named: "submodule %slane:sub is",
			prepare: func(r, _ *snapRepo, _ string) {
				snapGit(r.checkout, "worktree", "add", "--detach", "lane")
				lane := filepath.Join(r.checkout, "lane")
				snapGit(lane, "submodule", "update", "--init")
				orphan(filepath.Join(lane, "sub"))
			}},
		{name: "zero-length branch", prepare: func(_, _ *snapRepo, sub string) {
			gitDir := snapGit(sub, "rev-parse", "--absolute-git-dir")
			snapMustDo(os.WriteFile(filepath.Join(gitDir, "refs", "heads", "main"), nil, 0o644))
		}},
		{name: "damaged HEAD", prepare: func(_, _ *snapRepo, sub string) {
			gitDir := snapGit(sub, "rev-parse", "--absolute-git-dir")
			snapMustDo(os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("damaged\n"), 0o644))
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			// Short, for the Git directories of the submodules on Windows.
			temp := core.ShortTempDir(t)
			r := newSnapRepoIn(temp, "sha1")
			module := newSnapRepoIn(core.ShortTempDir(t), "sha1")
			test.prepare(r, module, addSubmodule(r, module))
			keep := CheckoutKeepDir(r.checkout)
			_, preflight := SuspendPreflight(&core.WorkerSuspendPreflightSpec{Repositories: []core.WorkerPreflightRepo{
				{ID: "project", Path: r.checkout, KeepDir: &keep},
			}}, fileGit{})
			_, managed := CaptureWorkspaceSnapshot(fileGit{}, r.checkout, CheckoutOwnershipManaged(), filepath.Join(temp, "managed"), anyConsent(), nil)
			_, raw := CaptureWorkspaceSnapshot(fileGit{}, r.checkout, CheckoutOwnershipRaw(nil), filepath.Join(temp, "raw"), anyConsent(), nil)
			_, live := CaptureLiveWorkspaceSnapshotWithCutoff(fileGit{}, r.checkout, filepath.Join(temp, "live"), nil, nil, nil, false, true)
			// A live capture names a submodule from its checkout.
			for _, capture := range []struct {
				name, repository string
				err              error
			}{
				{"suspend preflight", "project:", preflight},
				{"managed capture", "workspace:", managed},
				{"raw capture", "workspace:", raw},
				{"live capture", "", live},
			} {
				named := fmt.Sprintf(test.named, capture.repository)
				switch message := fmt.Sprint(capture.err); {
				case capture.err == nil:
					t.Errorf("%s: captured a submodule with no commit to record", capture.name)
				case test.named == "" && strings.Contains(message, "no commit"):
					t.Errorf("%s took a damaged branch for one with no commit: %s", capture.name, message)
				case test.named != "" && !strings.Contains(message, named+" on "):
					t.Errorf("%s: %s\nwant it to name %q", capture.name, message, named)
				case test.named != "" && strings.Contains(message, temp):
					t.Errorf("%s names a host path: %s", capture.name, message)
				}
			}
		})
	}
}

// Hard-won: #2316. Revision lookup can resolve refs/heads/main through
// refs/tags/refs/heads/main when the checked-out branch has no commit.
func TestCloneCaptureUnbornBranchBesideTagNamedLikeFullRef(t *testing.T) {
	t.Parallel()
	lab := newOperationLab(t)
	git(lab.source, "update-ref", "refs/tags/refs/heads/main", lab.base)
	git(lab.source, "update-ref", "-d", "refs/heads/main")
	snapshot, err := CollectGitSnapshot(SystemGit{}, lab.source, &GitCollectionSpec{
		ID: "repo", RelativeDestination: "repo", History: GitHistoryModeCloneFrom(lab.base),
	})
	if err != nil {
		t.Fatal(err)
	}
	meta := snapshot.Metadata
	if meta.Branch == nil || *meta.Branch != "main" {
		t.Fatal("the archive lost the main branch")
	}
	if meta.HeadCommit != "" {
		t.Fatalf("want unborn main, got commit %q", meta.HeadCommit)
	}
	if len(snapshot.StagedPatch) == 0 {
		t.Fatal("no staged files against the empty tree")
	}
}

func TestReadHeadUsesRefBackendCaseSemantics(t *testing.T) {
	t.Parallel()
	checkout := newSnapRepo(t).checkout
	// Rename through a temporary name so case-insensitive filesystems do not
	// reject renaming main to Main as an existing branch.
	snapGit(checkout, "branch", "-m", "tmp")
	snapGit(checkout, "branch", "-m", "Main")
	snapGit(checkout, "symbolic-ref", "HEAD", "refs/heads/main")
	// A loose Main resolves as main only on case-insensitive filesystems.
	resolved := snapMust(runGit(fileGit{}, checkout, []string{"rev-parse", "--verify", "-q", "HEAD"}, nil))
	if resolved.Status != 0 && resolved.Status != 1 {
		t.Fatal(gitFailure("resolve HEAD", &resolved))
	}
	want := SnapshotHead{Kind: core.SnapshotHeadBranch, Name: "refs/heads/main", Commit: core.GitOutputLine(string(resolved.Stdout))}
	if got := snapMust(readHead(fileGit{}, checkout)); got != want {
		t.Fatalf("read HEAD as %+v, want %+v", got, want)
	}
}

func TestReadHeadAttachesDuringDetachedLookup(t *testing.T) {
	t.Parallel()
	checkout := newSnapRepo(t).checkout
	snapGit(checkout, "commit", "--allow-empty", "-m", "new tip")
	tip := snapGit(checkout, "rev-parse", "HEAD")
	snapGit(checkout, "checkout", "--detach", "HEAD^")
	runner := &mutateAfterGit{checkout: checkout, argument: "symbolic-ref", mutate: func() {
		snapGit(checkout, "checkout", "main")
	}}
	want := SnapshotHead{Kind: core.SnapshotHeadBranch, Name: "refs/heads/main", Commit: tip}
	if got := snapMust(readHead(runner, checkout)); got != want {
		t.Fatalf("read HEAD as %+v, want %+v", got, want)
	}
}
