package checkpoint

import (
	"strconv"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestBlockerPathsVisible(t *testing.T) {
	name := "a\x1b[2Jb\r\n\t\u009b\u202e"
	check := func(got string) {
		if core.VisibleText(got) != got || !strings.Contains(got, strconv.Quote(name)) || strings.ContainsAny(got, "\x1b\r\t\u009b\u202e") {
			t.Errorf("unsafe or changed name: %q", got)
		}
	}
	check(SnapshotRefusedIntentToAdd{{Value: name}}.Error())
	if got := (SnapshotRefusedTrackedKeepFiles{KeepDir: "two words"}).Error(); !strings.Contains(got, "--cached 'two words'") {
		t.Errorf("%q", got)
	}
}

func TestRemedyShellNotice(t *testing.T) {
	const note = "Run these commands in bash, zsh, or ksh."
	for _, name := range []string{"two words", "bad\nname"} {
		for _, got := range []string{
			SnapshotRefusedIntentToAdd{{Value: name}, {Value: "plain"}}.Error(),
			SnapshotRefusedUnrepresentedGitState{Worktrees: []Scoped[UnrepresentedWorktree]{
				{Value: UnrepresentedWorktree{GitDir: name + "/.git", Path: name, Locked: true}},
			}}.Error(),
		} {
			if name == "two words" {
				if strings.Contains(got, "bash") {
					t.Error(got)
				}
			} else if strings.Count(got, note) != 1 || !strings.HasSuffix(got, ". "+note) || strings.HasSuffix(got, ".. "+note) {
				t.Error(got)
			}
		}
	}
}
