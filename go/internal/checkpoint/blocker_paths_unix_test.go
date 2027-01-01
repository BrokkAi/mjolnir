//go:build unix

package checkpoint

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

func TestMoveKeepBlockerPathsVisible(t *testing.T) {
	name := "a\x1b[2Jb\r\n\t\u009b\u202e"

	dir := filepath.Join(t.TempDir(), name)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	keep, err := core.NewMoveKeep(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := moveKeepBlockers(keep)[0].Remedy; core.VisibleText(got) != got || !strings.Contains(got, strconv.Quote(dir)) {
		t.Errorf("%q", got)
	}
}

// The worker sends plain text. Translating the refusal must preserve the worker's command and warning.
func TestWorkerKeepRemedySurvivesLocalizedRefusal(t *testing.T) {
	dir := filepath.Join(t.TempDir(), ".mj", "keep", "session")
	snapMustDo(os.MkdirAll(dir, 0o755))
	link := filepath.Join(dir, "link")
	snapMustDo(os.Symlink("missing", link))
	spec := core.WorkerSuspendPreflightSpec{SessionID: "session", MoveKeep: &core.MoveKeepSpec{Directory: dir}}
	encoded := snapMust(json.Marshal(snapMust(SuspendPreflight(&spec, fileGit{}))))
	var result core.WorkerSuspendPreflightResult
	snapMustDo(json.Unmarshal(encoded, &result))
	if len(result.Blockers) != 1 || result.Blockers[0].Kind != core.SuspendBlockerUncopyableKeepFiles ||
		!slices.Equal(result.Blockers[0].Paths, []string{link}) {
		t.Fatalf("%+v", result.Blockers)
	}
	remedy := result.Blockers[0].Remedy
	command := "`" + core.MjCommand("move --skip <path>") + "`"
	if !strings.Contains(remedy, command) {
		t.Fatalf("the remedy does not name the command: %q", remedy)
	}

	refusals := map[l10n.Text]core.Refusal{
		"Cannot suspend until these blockers are resolved:\n%s":          core.SuspendBlockedRefusal(result.Blockers),
		"cannot stop the session until these blockers are resolved:\n%s": core.StopBlockedRefusal(result.Blockers),
		"cannot move until these blockers are resolved:\n%s":             core.MoveBlockedRefusal(result.Blockers),
	}
	for _, language := range []l10n.Language{"es", "fr", "pt-BR"} {
		loc := l10n.For(language)
		heading := loc.Count(1, "%d. %s (%d item)", "%d. %s (%d items)", 1, loc.T(".mj/keep files that cannot be copied"), 1)
		fix := loc.F("Fix: %s", remedy)
		for intro, refusal := range refusals {
			got := refusal.MessageIn(loc)
			translated := strings.TrimSuffix(loc.T(intro), "%s")
			if translated == strings.TrimSuffix(string(intro), "%s") || !strings.HasPrefix(got, translated) {
				t.Errorf("%s: the refusal is not worded for the reader:\n%s", language, got)
			}
			for _, want := range []string{heading, "  - " + core.VisiblePath(link), fix, command} {
				if !strings.Contains(got, want) {
					t.Errorf("%s: missing %q in:\n%s", language, want, got)
				}
			}
		}
	}
}
