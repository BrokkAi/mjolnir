package checkpoint

import (
	"fmt"
	"os"
	"path/filepath"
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

// On a disk that ignores case, the clone's main and a saved Main are the same
// file. Git records such a disk in core.ignorecase.
func TestRestoreMakesRoomForSavedRefsThatDifferInCase(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		prepare func(r *snapRepo)
		refs    string
	}{
		"branch with no commit": {prepare: func(*snapRepo) {}},
		"branch below the name": {refs: "refs/heads/Main/topic", prepare: func(r *snapRepo) {
			snapGit(r.checkout, "branch", "Main/topic", "origin/main")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newSnapRepo(t)
			snapGit(r.checkout, "update-ref", "-d", "refs/heads/main")
			snapGit(r.checkout, "symbolic-ref", "HEAD", "refs/heads/Main")
			test.prepare(r)
			restored, err := captureAndRestore(r, false, func(checkout string) {
				snapGit(checkout, "config", "core.ignorecase", "true")
			})
			if err != nil {
				t.Fatal(err)
			}
			if got := snapGit(restored, "for-each-ref", "--format=%(refname)", "refs/heads"); got != test.refs {
				t.Fatalf("restored branches %q, want %q", got, test.refs)
			}
			if got := snapGit(restored, "symbolic-ref", "HEAD"); got != "refs/heads/Main" {
				t.Fatalf("restored HEAD names %s", got)
			}
			if head := snapMust(headOID(fileGit{}, restored)); head != "" {
				t.Fatalf("restored HEAD has commit %s", head)
			}
		})
	}
}

// core.ignorecase in the user's own configuration says nothing about the disk,
// so the clone's main stays beside a saved Main.
func TestRestoreIgnoresTheUsersSettingForCase(t *testing.T) {
	r := newSnapRepo(t)
	settings := filepath.Join(r.temp, "settings")
	snapMustDo(os.WriteFile(settings, []byte("[core]\n\tignorecase = true\n"), 0o644))
	t.Setenv("GIT_CONFIG_GLOBAL", settings)
	snapGit(r.checkout, "checkout", "--detach")
	snapGit(r.checkout, "branch", "-D", "main")
	snapGit(r.checkout, "checkout", "-b", "Main")
	restored, err := captureAndRestore(r, false, func(checkout string) {
		// Have the clone's own setting and refs as on a disk that minds case,
		// on every platform: packed refs are lines of a file.
		snapMust(runGit(fileGit{}, checkout, []string{"config", "--local", "--unset-all", "core.ignorecase"}, nil))
		snapGit(checkout, "pack-refs", "--all")
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := snapGit(restored, "for-each-ref", "--format=%(refname)", "refs/heads"), "refs/heads/Main\nrefs/heads/main"; got != want {
		t.Fatalf("restored branches %q, want %q", got, want)
	}
}
