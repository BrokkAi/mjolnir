package checkpoint

import (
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
// for a branch without commits would drop the branch's work.
func TestADamagedBranchIsNotTakenForOneWithNoCommit(t *testing.T) {
	t.Parallel()
	r := newSnapRepo(t)
	snapMustDo(os.WriteFile(filepath.Join(r.checkout, ".git", "refs", "heads", "main"), nil, 0o644))
	if _, err := CaptureWorkspaceSnapshot(fileGit{}, r.checkout, CheckoutOwnershipManaged(), filepath.Join(r.temp, "snapshot"), anyConsent(), nil); err == nil {
		t.Fatal("captured a checkout whose branch cannot be read")
	}
}
