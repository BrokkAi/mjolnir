//go:build unix

// Port of mj-worker-staging/src/worker_binary/tests.rs: the `#[cfg(unix)]`
// profile staging tests that follow links.

package workerstaging

import (
	"crypto/rand"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func makeFixtureLink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

// Hard-won: c607200: symlinked Claude settings and instructions were silently dropped
func TestStageClaudeProfileFollowsSymlinkedEntries(t *testing.T) {
	outside := t.TempDir()
	writeFixture(t, filepath.Join(outside, "settings.json"), []byte("{\"model\":\"opus\"}"))
	writeFixture(t, filepath.Join(outside, "CLAUDE.md"), []byte("# linked instructions\n"))
	skills := filepath.Join(outside, "skills")
	writeFixture(t, filepath.Join(skills, "review/SKILL.md"), []byte("review skill\n"))
	// A dangling link inside a copied tree must not fail staging.
	makeFixtureLink(t, filepath.Join(outside, "missing"), filepath.Join(skills, "dangling.md"))

	home := t.TempDir()
	makeFixtureLink(t, filepath.Join(outside, "settings.json"), filepath.Join(home, "settings.json"))
	makeFixtureLink(t, filepath.Join(outside, "CLAUDE.md"), filepath.Join(home, "CLAUDE.md"))
	makeFixtureLink(t, skills, filepath.Join(home, "skills"))

	staged := t.TempDir()
	profile := core.NewHarnessProfile(core.HarnessKindClaude, home)

	if err := StageProfile(&profile, core.ProfileOnlySite(core.ThisMachineOS()), core.SkillSourcesForHome(profile.Home), staged); err != nil {
		t.Fatal(err)
	}

	for _, entry := range []struct{ relative, contents string }{
		{"settings.json", "{\"model\":\"opus\"}"},
		{"CLAUDE.md", "# linked instructions\n"},
		{"skills/review/SKILL.md", "review skill\n"},
	} {
		path := filepath.Join(staged, entry.relative)
		metadata, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		if !metadata.Mode().IsRegular() {
			t.Fatalf("%s should be staged as a regular file", entry.relative)
		}
		if readFixture(t, path) != entry.contents {
			t.Fatalf("%s: %q", entry.relative, readFixture(t, path))
		}
	}
	if fixtureExists(filepath.Join(staged, "skills/dangling.md")) {
		t.Fatal("a dangling link was staged")
	}
}

// Launch finding R4-8: a profile home linked `skills/tufte-viz` from
// elsewhere, and the linked skill held a 2.2 MB demo. Staging copied both
// through the link; the session's worker then failed every skills poll on
// the large file, and the sync's own copy of the home did not read through
// the link at all. Stage and sync now agree, so the first sync neither fails
// nor removes the linked skill. A large file that compresses under the
// per-file limit is part of both archives; an incompressible file stays
// staged but is not synced.
// Hard-won: 17a0618: a linked oversized skill made worker sync fail repeatedly
func TestStagingAndSyncAgreeOnLinkedAndOversizedSkills(t *testing.T) {
	outside := t.TempDir()
	writeFixture(t, filepath.Join(outside, "viz/SKILL.md"), []byte("viz skill\n"))
	writeFixture(t, filepath.Join(outside, "viz/demos/sunspot-pretty.html"),
		[]byte(strings.Repeat("<tr><td>1749-01</td><td>96.7</td></tr>\n", 60_000)))
	incompressible := make([]byte, int(core.MaxSkillsFileBytes)+200_000)
	if _, err := rand.Read(incompressible); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(outside, "viz/demos/large.bin"), incompressible)
	home := t.TempDir()
	writeFixture(t, filepath.Join(home, "skills/review/SKILL.md"), []byte("review skill\n"))
	makeFixtureLink(t, filepath.Join(outside, "viz"), filepath.Join(home, "skills/viz"))

	staged := t.TempDir()
	profile := core.NewHarnessProfile(core.HarnessKindClaude, home)

	if err := StageProfile(&profile, core.ProfileOnlySite(core.ThisMachineOS()), core.SkillSourcesForHome(profile.Home), staged); err != nil {
		t.Fatal(err)
	}
	if err := StageManagedSkills(profile.Kind, staged, core.SkillsScopeLocalhost); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(filepath.Join(staged, "skills/viz/demos/large.bin")); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("the oversized file is not staged: %v", err)
	}

	expected, err := core.SessionSkills(profile.Kind, home, core.SkillsArchiveFormatGzip, core.SkillsScopeLocalhost)
	if err != nil {
		t.Fatal(err)
	}
	installed, err := core.CollectSkills(profile.Kind, staged)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(installed, expected) {
		t.Fatal("the staged skills differ from what the sync pushes")
	}
	has := func(path string) bool {
		return slices.ContainsFunc(expected.Entries(), func(entry core.SkillsEntry) bool { return entry.Path == path })
	}
	if !has("skills/viz/SKILL.md") {
		t.Fatal("the linked skill is part of the canonical tree")
	}
	if !has("skills/viz/demos/sunspot-pretty.html") {
		t.Fatal("the large page compresses under the limit and is part of both sides")
	}
	if has("skills/viz/demos/large.bin") {
		t.Fatal("the oversized file is left out of both sides")
	}
}

func TestStageClaudeProfileSkipsDanglingAllowlistSymlinks(t *testing.T) {
	outside := t.TempDir()
	home := t.TempDir()
	writeFixture(t, filepath.Join(outside, "CLAUDE.md"), []byte("default instructions"))
	makeFixtureLink(t, filepath.Join(outside, "missing"), filepath.Join(home, "CLAUDE.md"))
	writeFixture(t, filepath.Join(home, "settings.json"), []byte("{}"))
	staged := t.TempDir()
	profile := core.NewHarnessProfile(core.HarnessKindClaude, home)

	if err := StageProfile(&profile, core.ProfileOnlySite(core.ThisMachineOS()), core.SkillSourcesForHome(outside), staged); err != nil {
		t.Fatal(err)
	}

	if fixtureExists(filepath.Join(staged, "CLAUDE.md")) {
		t.Fatal("a dangling link was staged")
	}
	if !isFile(filepath.Join(staged, "settings.json")) {
		t.Fatal("the settings were not staged")
	}
}

func TestDanglingCodexRulesLinkNeverEnablesInheritedApprovals(t *testing.T) {
	defaultHome := t.TempDir()
	profile := core.NewHarnessProfile(core.HarnessKindCodex, t.TempDir())
	writeFixture(t, filepath.Join(defaultHome, "rules/default.rules"), []byte("prefix_rule(pattern=[\"example\"], decision=\"allow\")\n"))
	makeFixtureLink(t, filepath.Join(defaultHome, "missing"), filepath.Join(profile.Home, "rules"))
	staged := t.TempDir()
	if err := StageProfile(&profile, core.ProfileOnlySite(core.ThisMachineOS()), core.SkillSourcesForHome(defaultHome), staged); err != nil {
		t.Fatal(err)
	}
	if fixtureExists(filepath.Join(staged, "rules")) {
		t.Fatal("a broken profile link enabled default approvals")
	}
}

func TestUnusableSkillEntriesLeaveDefaultsAvailable(t *testing.T) {
	profile := core.NewHarnessProfile(core.HarnessKindClaude, t.TempDir())
	root := filepath.Join(profile.Home, "skills")
	makeFixtureDir(t, root)
	if err := syscall.Mkfifo(filepath.Join(root, "review"), 0o600); err != nil {
		t.Fatal(err)
	}
	makeFixtureLink(t, root, filepath.Join(root, "cycle"))
	makeFixtureLink(t, "self", filepath.Join(root, "self"))
	makeFixtureLink(t, "second", filepath.Join(root, "first"))
	makeFixtureLink(t, "first", filepath.Join(root, "second"))
	checkDefaultSkills(t, profile)
}

func TestUnusableSkillsDirectoryLeavesDefaultsAvailable(t *testing.T) {
	profile := core.NewHarnessProfile(core.HarnessKindClaude, t.TempDir())
	makeFixtureLink(t, "skills", filepath.Join(profile.Home, "skills"))
	checkDefaultSkills(t, profile)
}

func checkDefaultSkills(t *testing.T, profile core.HarnessProfile) {
	t.Helper()
	defaultHome := t.TempDir()
	names := []string{"review", "cycle", "self", "first", "second"}
	for _, name := range names {
		writeFixture(t, filepath.Join(defaultHome, "skills", name, "SKILL.md"), []byte(name))
	}
	staged := t.TempDir()
	sources := core.SkillSourcesForHome(defaultHome)
	if err := StageProfile(&profile, core.ProfileOnlySite(core.ThisMachineOS()), sources, staged); err != nil {
		t.Fatal(err)
	}
	synced, err := core.SessionSkillsFromSources(profile.Kind, sources.ForProfile(profile.Home), core.SkillsArchiveFormatGzip, core.SkillsScopeIsolated)
	if err != nil {
		t.Fatal(err)
	}
	installed, err := core.CollectSkills(profile.Kind, staged)
	if err != nil {
		t.Fatal(err)
	}
	if len(synced.Entries()) != len(names) || !reflect.DeepEqual(installed.Entries(), synced.Entries()) {
		t.Fatalf("want all default skills, staged %v, synced %v", installed.Entries(), synced.Entries())
	}
}

func TestBedrockStagingIgnoresUnreadableClaudeLogin(t *testing.T) {
	home, staged := t.TempDir(), t.TempDir()
	writeFixture(t, filepath.Join(home, ".claude.json"), []byte("{}"))
	// A loop inside the entry fails even a privileged copy, while the
	// initial Stat of the entry itself succeeds.
	login := filepath.Join(home, ".credentials.json")
	if err := os.Mkdir(login, 0o700); err != nil {
		t.Fatal(err)
	}
	makeFixtureLink(t, "loop", filepath.Join(login, "loop"))
	profile := core.NewHarnessProfile(core.HarnessKindClaude, home)
	profile.Environment = core.EnvironmentFromMap(map[string]string{"CLAUDE_CODE_USE_BEDROCK": "1"})
	if err := StageProfile(&profile, core.ProfileOnlySite(core.ThisMachineOS()), core.SkillSources{}, staged); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(staged, ".claude.json")); err != nil {
		t.Error(err)
	}
	if _, err := os.Lstat(filepath.Join(staged, ".credentials.json")); !os.IsNotExist(err) {
		t.Errorf("expected no staged login, got %v", err)
	}
}
