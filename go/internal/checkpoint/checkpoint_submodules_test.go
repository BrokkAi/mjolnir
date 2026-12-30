// Port of mj-checkpoint/src/checkpoint/submodules/tests.rs.

package checkpoint

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// scriptedGitKey is the directory a command runs in and its subcommand.
type scriptedGitKey struct {
	directory string
	command   string
}

// scriptedGit answers each Git command from a script keyed by the directory
// it runs in and its subcommand, and records where each command ran.
type scriptedGit struct {
	answers map[scriptedGitKey]GitOutput
	mu      sync.Mutex
	ran     []scriptedGitKey
}

type scriptedGitAnswer struct {
	directory string
	command   string
	output    GitOutput
}

func newScriptedGit(answers ...scriptedGitAnswer) *scriptedGit {
	git := &scriptedGit{answers: map[scriptedGitKey]GitOutput{}}
	for _, answer := range answers {
		git.answers[scriptedGitKey{checkpointNormalize(answer.directory), answer.command}] = answer.output
	}
	return git
}

// directories are the distinct directories commands ran in, sorted as a
// Rust BTreeSet<PathBuf>.
func (g *scriptedGit) directories() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	var directories []string
	for _, ran := range g.ran {
		directories = append(directories, ran.directory)
	}
	slices.SortFunc(directories, checkpointPathCompare)
	return slices.Compact(directories)
}

// Git configuration overrides precede the subcommand in scan commands.
func gitSubcommand(command *GitCommand) []string {
	arguments := command.Arguments
	for len(arguments) >= 2 && arguments[0] == "-c" {
		arguments = arguments[2:]
	}
	return arguments
}

func (g *scriptedGit) Run(repository string, command *GitCommand) (GitOutput, error) {
	arguments := gitSubcommand(command)
	key := scriptedGitKey{checkpointNormalize(repository), arguments[0]}
	g.mu.Lock()
	g.ran = append(g.ran, key)
	g.mu.Unlock()
	if slices.Contains(arguments, "--unmerged") {
		return scriptedAnswer(""), nil
	}
	output, ok := g.answers[key]
	if !ok {
		return GitOutput{}, fmt.Errorf("unexpected Git command in %s: %q", repository, command.Arguments)
	}
	if key.command == "ls-files" && slices.Contains(arguments, "-v") {
		// -v tags each entry; H is an ordinary cached entry.
		var tagged []byte
		for _, entry := range bytes.SplitAfter(output.Stdout, []byte{0}) {
			if len(entry) != 0 {
				tagged = append(append(tagged, "H "...), entry...)
			}
		}
		output.Stdout = tagged
	}
	return output, nil
}

func scriptedAnswer(stdout string) GitOutput {
	return GitOutput{Status: 0, Stdout: []byte(stdout), Stderr: []byte{}}
}

func gitlinkEntries(paths ...string) string {
	var entries strings.Builder
	for _, path := range paths {
		fmt.Fprintf(&entries, "160000 %s 0\t%s\x00", strings.Repeat("b", 40), path)
	}
	return entries.String()
}

func registrations(paths ...string) string {
	var entries strings.Builder
	for _, path := range paths {
		fmt.Fprintf(&entries, "submodule.%s.path\n%s\x00", path, path)
	}
	return entries.String()
}

func TestOnlyCheckedOutRegisteredSubmodulesAreInspectedAndUnregisteredGitlinksAreNamed(t *testing.T) {
	t.Parallel()
	top := t.TempDir()
	project := filepath.Join(top, "project")
	clean := filepath.Join(top, "vendor/clean")
	inner := filepath.Join(clean, "inner")
	dirty := filepath.Join(top, "vendor/dirty")
	for _, checkout := range []string{clean, inner, dirty, filepath.Join(top, "projectsrc/tailscale")} {
		checkpointMkdirAll(t, filepath.Join(checkout, ".git"))
	}
	checkpointMkdirAll(t, filepath.Join(top, "vendor/absent"))
	checkpointWriteFile(t, filepath.Join(top, ".gitmodules"), []byte{})
	checkpointWriteFile(t, filepath.Join(clean, ".gitmodules"), []byte{})
	files := fmt.Sprintf("100644 %s 0\tproject/README.md\x00", strings.Repeat("a", 40))
	git := newScriptedGit(
		scriptedGitAnswer{project, "rev-parse", scriptedAnswer(top + "\n")},
		scriptedGitAnswer{top, "ls-files", scriptedAnswer(files + gitlinkEntries(
			"vendor/clean",
			"vendor/dirty",
			"vendor/absent",
			"projectsrc/tailscale",
		))},
		scriptedGitAnswer{top, "config", scriptedAnswer(registrations(
			"vendor/clean",
			"vendor/dirty",
			"vendor/absent",
		))},
		scriptedGitAnswer{clean, "status", scriptedAnswer("")},
		scriptedGitAnswer{clean, "ls-files", scriptedAnswer(gitlinkEntries("inner"))},
		scriptedGitAnswer{clean, "config", scriptedAnswer(registrations("inner"))},
		scriptedGitAnswer{inner, "status", scriptedAnswer("?? notes.txt\n")},
		scriptedGitAnswer{inner, "ls-files", scriptedAnswer("")},
		scriptedGitAnswer{dirty, "status", scriptedAnswer(" M lib.rs\n")},
		scriptedGitAnswer{dirty, "ls-files", scriptedAnswer("")},
	)

	inspection := checkpointMust(InspectSubmodules(git, project))(t)

	expected := SubmoduleInspection{
		Dirty:        []string{"vendor/clean/inner", "vendor/dirty"},
		Unregistered: []string{"projectsrc/tailscale"},
	}
	if !checkpointSamePaths(inspection.Dirty, expected.Dirty) || !checkpointSamePaths(inspection.Unregistered, expected.Unregistered) {
		t.Fatalf("inspection = %+v", inspection)
	}
	ran := []string{project, top, clean, inner, dirty}
	for i := range ran {
		ran[i] = checkpointNormalize(ran[i])
	}
	slices.SortFunc(ran, checkpointPathCompare)
	if directories := git.directories(); !reflect.DeepEqual(directories, ran) {
		t.Fatalf("Git never runs in an unregistered gitlink or a submodule that is not checked out: %v", directories)
	}
	err := rejectDirtySubmodules(git, project, CheckoutKey{})
	if err == nil || err.Error() != "submodules vendor/clean/inner, vendor/dirty have uncommitted changes; commit or stash them, then try again" {
		t.Fatalf("error = %v", err)
	}
}

func TestAGitFailureWhileInspectingSubmodulesKeepsItsStderr(t *testing.T) {
	t.Parallel()
	top := t.TempDir()
	git := newScriptedGit(
		scriptedGitAnswer{top, "rev-parse", scriptedAnswer(top + "\n")},
		scriptedGitAnswer{top, "ls-files", GitOutput{
			Status: 128,
			Stdout: []byte{},
			Stderr: []byte("fatal: index file corrupt\n"),
		}},
	)

	err := rejectDirtySubmodules(git, top, CheckoutKey{})

	if err == nil || err.Error() != "failed to inspect submodules: fatal: index file corrupt" {
		t.Fatalf("error = %v", err)
	}
}

func initRepository(t testing.TB, path string) {
	t.Helper()
	checkpointMkdirAll(t, path)
	git(path, "init", "-q")
	git(path, "config", "user.email", "hel@example.test")
	git(path, "config", "user.name", "Hel Test")
}

// R18: a checkout that records a nested repository as a bare gitlink, with
// no `.gitmodules` entry, could not be checkpointed at all, because
// `git submodule foreach` fails on a gitlink it has no URL for. The
// session's project directory was a subdirectory of that checkout.
// Hard-won: 4d80f0eb: checkpointing a checkout with an unregistered gitlink failed with Git's missing-URL error.
func TestARealCheckoutRefusesADirtySubmoduleButNotAnUnregisteredGitlink(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	top := filepath.Join(temp, "checkout")
	project := filepath.Join(top, "project")
	initRepository(t, top)
	checkpointMkdirAll(t, project)
	checkpointWriteFile(t, filepath.Join(project, "README.md"), []byte("project"))
	git(top, "add", ".")
	git(top, "commit", "-q", "-m", "base")

	nested := filepath.Join(top, "projectsrc/tailscale")
	initRepository(t, nested)
	git(nested, "commit", "-q", "--allow-empty", "-m", "nested")
	nestedHead := gitLine(nested, "rev-parse", "HEAD")
	git(top, "update-index", "--add", "--cacheinfo", "160000,"+nestedHead+",projectsrc/tailscale")
	git(top, "commit", "-q", "-m", "record the nested repository")
	// Work inside an unregistered gitlink never blocks the checkpoint.
	checkpointWriteFile(t, filepath.Join(nested, "scratch.txt"), []byte("nested work"))

	library := filepath.Join(temp, "library")
	initRepository(t, library)
	checkpointWriteFile(t, filepath.Join(library, "lib.txt"), []byte("base"))
	git(library, "add", ".")
	git(library, "commit", "-q", "-m", "library")
	git(top, "-c", "protocol.file.allow=always", "submodule", "add", library, "vendor/library")
	git(top, "commit", "-q", "-m", "add the library")
	checkpointWriteFile(t, filepath.Join(top, "vendor/library/lib.txt"), []byte("changed"))

	inspection := checkpointMust(InspectSubmodules(SystemGit{}, project))(t)
	if !checkpointSamePaths(inspection.Dirty, []string{"vendor/library"}) ||
		!checkpointSamePaths(inspection.Unregistered, []string{"projectsrc/tailscale"}) {
		t.Fatalf("inspection = %+v", inspection)
	}
	err := rejectDirtySubmodules(SystemGit{}, project, CheckoutKey{})
	if err == nil || err.Error() != "submodule vendor/library has uncommitted changes; commit or stash them, then try again" {
		t.Fatalf("error = %v", err)
	}

	git(filepath.Join(top, "vendor/library"), "checkout", "--", "lib.txt")
	if err := rejectDirtySubmodules(SystemGit{}, project, CheckoutKey{}); err != nil {
		t.Fatalf("an unregistered gitlink never blocks the checkpoint: %v", err)
	}
}

// Nothing tells whether the gitlink is a submodule until the conflict is
// resolved in the index, so its unsaved file must not be passed over.
func TestEveryGitlinkIsInspectedWhileGitmodulesIsInConflict(t *testing.T) {
	t.Parallel()
	const other = "[submodule \"other\"]\n\tpath = other\n"
	const module = "[submodule \"module\"]\n\tpath = module\n"
	for name, test := range map[string]struct{ theirs, onDisk string }{
		"registered by a side Git cannot parse": {other + "=======\n" + module, "<<<<<<<\n"},
		"registered by an edit not yet staged":  {other, other + module},
		"not registered":                        {other, "<<<<<<<\n"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			top := filepath.Join(t.TempDir(), "checkout")
			nested := filepath.Join(top, "module")
			initRepository(t, top)
			initRepository(t, nested)
			git(nested, "commit", "-q", "--allow-empty", "-m", "module")
			git(top, "add", "module")
			var entries []stageEntry
			for index, content := range []string{other, test.theirs} {
				object := gitWithInput(t, top, content, "hash-object", "-w", "--stdin")
				entries = append(entries, stageEntry{"100644", object, index + 2, ".gitmodules"})
			}
			recordIndexEntries(t, top, entries)
			checkpointWriteFile(t, filepath.Join(top, ".gitmodules"), []byte(test.onDisk))

			if err := rejectDirtySubmodules(SystemGit{}, top, CheckoutKey{}); err != nil {
				t.Fatalf("a clean gitlink was refused: %v", err)
			}
			checkpointWriteFile(t, filepath.Join(nested, "unsaved.txt"), []byte("unsaved\n"))
			inspection := checkpointMust(InspectSubmodules(SystemGit{}, top))(t)
			if !checkpointSamePaths(inspection.Dirty, []string{"module"}) || len(inspection.Unregistered) != 0 {
				t.Fatalf("inspection = %+v", inspection)
			}
		})
	}
}

// Both readers of .gitmodules must read the version that Git reads, and must
// not take a version they can read only in part for one that registers fewer
// submodules. The archive check does not read the file while it is in conflict.
//
// Hard-won: #2488: a deleted, partly readable or unusual .gitmodules hid submodules or stopped a suspend.
func TestBothReadersOfGitmodulesFindEverySubmoduleOrFail(t *testing.T) {
	t.Parallel()
	const registered, unregistered, refused = "registered", "unregistered", "refused"
	const other = "[submodule \"other\"]\n\tpath = other\n"
	const good = other + "[submodule \"module\"]\n\tpath = module\n\turl = /library\n"
	const broken = other + "=======\n[submodule \"module\"]\n\tpath = module\n"
	const empty = good + "[submodule \"unset\"]\n\tpath =\n"
	const syntax = "Git found a syntax error on line 3."
	const missingPath = "A submodule path is empty."
	const working = "Mjolnir checked the working copy of .gitmodules. %s Correct the file, stage it and try again."
	const restore = " %s Restore or create a valid working copy, stage it and try again."
	const staged = "Mjolnir checked the staged copy of .gitmodules because the working file is missing." + restore
	const committed = "Mjolnir checked the committed copy of .gitmodules because the working file and index entry are missing." + restore
	const conflict = "Mjolnir checked the committed copy of .gitmodules because the file has an unresolved merge conflict. %s Review both sides, resolve the conflict, stage the valid result and try again."
	for name, test := range map[string]struct {
		// The versions of .gitmodules. An empty one does not exist, and
		// without a commit there is no HEAD.
		commit                bool
		head, index, onDisk   string
		conflicted            bool
		archiveCheck, liveCut string
		source, problem       string
	}{
		"no commit and no file":                 {archiveCheck: unregistered, liveCut: unregistered},
		"no commit, deleted on disk":            {index: good, archiveCheck: registered, liveCut: registered},
		"no commit, in conflict":                {conflicted: true, onDisk: good, archiveCheck: registered, liveCut: unregistered},
		"deleted on disk":                       {commit: true, head: good, index: good, archiveCheck: registered, liveCut: registered},
		"deleted on disk and in the index":      {commit: true, head: good, archiveCheck: registered, liveCut: registered},
		"broken on disk":                        {commit: true, head: good, index: good, onDisk: broken, archiveCheck: refused, liveCut: refused, source: working, problem: syntax},
		"broken in the index, not on disk":      {commit: true, head: good, index: broken, archiveCheck: refused, liveCut: refused, source: staged, problem: syntax},
		"broken in HEAD and nowhere else":       {commit: true, head: broken, archiveCheck: refused, liveCut: refused, source: committed, problem: syntax},
		"in conflict, HEAD registers it":        {commit: true, head: good, conflicted: true, onDisk: "<<<<<<<\n", archiveCheck: registered, liveCut: registered},
		"in conflict, only the disk has it":     {commit: true, head: other, conflicted: true, onDisk: good, archiveCheck: registered, liveCut: unregistered},
		"in conflict, HEAD broken":              {commit: true, head: broken, conflicted: true, onDisk: good, archiveCheck: registered, liveCut: refused, source: conflict, problem: syntax},
		"in conflict, HEAD empty path":          {commit: true, head: empty, conflicted: true, onDisk: good, archiveCheck: registered, liveCut: refused, source: conflict, problem: missingPath},
		"URL that is not UTF-8":                 {onDisk: strings.ReplaceAll(good, "library", "\xff"), archiveCheck: registered, liveCut: registered},
		"name that is not UTF-8":                {onDisk: strings.ReplaceAll(good, "\"module\"", "\"\xff\""), archiveCheck: registered, liveCut: registered},
		"URL with no value":                     {onDisk: strings.ReplaceAll(good, "url = /library", "url"), archiveCheck: registered, liveCut: registered},
		"another submodule's path has no value": {onDisk: good + "[submodule \"unset\"]\n\tpath\n", archiveCheck: refused, liveCut: refused, source: working, problem: missingPath},
		"empty path":                            {onDisk: empty, archiveCheck: refused, liveCut: refused, source: working, problem: missingPath},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			top := filepath.Join(t.TempDir(), "checkout")
			nested := filepath.Join(top, "module")
			initRepository(t, top)
			initRepository(t, nested)
			git(nested, "commit", "-q", "--allow-empty", "-m", "module")
			checkpointWriteFile(t, filepath.Join(nested, "unsaved.txt"), []byte("unsaved\n"))
			git(top, "add", "module")
			record := func(stage int, content string) {
				entry := stageEntry{path: ".gitmodules"}
				if content != "" {
					entry = stageEntry{"100644", gitWithInput(t, top, content, "hash-object", "-w", "--stdin"), stage, ".gitmodules"}
				}
				recordIndexEntries(t, top, []stageEntry{entry})
			}
			if test.commit {
				record(0, test.head)
				git(top, "commit", "-q", "-m", "base")
			}
			record(0, test.index)
			if test.conflicted {
				record(2, other)
				record(3, good)
			}
			if test.onDisk != "" {
				checkpointWriteFile(t, filepath.Join(top, ".gitmodules"), []byte(test.onDisk))
			}

			unmerged := func() []byte { return git(top, "ls-files", "-u", "--", ".gitmodules") }
			var stages []byte
			if test.conflicted && test.liveCut == refused {
				stages = unmerged()
				if !bytes.Contains(stages, []byte(" 2\t")) || !bytes.Contains(stages, []byte(" 3\t")) {
					t.Fatalf("missing conflict stages: %q", stages)
				}
			}
			checkRefusal := func(err error) {
				t.Helper()
				refusal, ok := core.RefusalOf(err)
				if !ok || refusal.Kind() != core.RefusalKindPrecondition {
					t.Errorf("expected a repairable .gitmodules problem, got %v", err)
					return
				}
				private := "bad config line"
				if test.problem == missingPath {
					private = "unset"
				}
				if cause := errors.Unwrap(err); cause == nil || !strings.Contains(cause.Error(), private) {
					t.Errorf("lost diagnostic %q: %v", private, cause)
				}
				if want := fmt.Sprintf(test.source, test.problem); refusal.Message() != want {
					t.Errorf("got %q, want %q", refusal.Message(), want)
				}
				for _, language := range []l10n.Language{"en", "es", "fr", "pt-BR"} {
					message := refusal.MessageIn(l10n.For(language))
					if !strings.Contains(message, ".gitmodules") || strings.Contains(message, private) || strings.Contains(message, top) || (language != "en" && (strings.Contains(message, "Mjolnir checked") || strings.Contains(message, test.problem))) {
						t.Errorf("unsafe or untranslated %s message: %q", language, message)
					}
				}
			}
			inspection, err := InspectSubmodules(SystemGit{}, top)
			if test.archiveCheck == refused {
				checkRefusal(err)
			}
			got := registered
			switch {
			case err != nil:
				got = refused
			case checkpointSamePaths(inspection.Unregistered, []string{"module"}):
				got = unregistered
			case !checkpointSamePaths(inspection.Dirty, []string{"module"}):
				t.Fatalf("the unsaved file was not found: %+v", inspection)
			}
			if got != test.archiveCheck {
				t.Errorf("archive check: %s, want %s (error %v)", got, test.archiveCheck, err)
			}
			live, err := inspectSnapshotSubmodules(SystemGit{}, top, CheckoutKey{}, nil, false)
			if test.liveCut == refused {
				checkRefusal(err)
			}
			got = registered
			switch {
			case err != nil:
				got = refused
			case checkpointSamePaths(live.unregistered, []string{"module"}):
				got = unregistered
			case len(live.initialized) != 1 || live.initialized[0].Path != "module":
				t.Fatalf("the submodule was not found: %+v", live)
			}
			if got != test.liveCut {
				t.Errorf("live snapshot: %s, want %s (error %v)", got, test.liveCut, err)
			}
			if len(stages) != 0 {
				if after := unmerged(); !bytes.Equal(after, stages) {
					t.Fatalf("refusal changed conflict stages: %q -> %q", stages, after)
				}
				git(top, "add", ".gitmodules")
				if after := unmerged(); len(after) != 0 {
					t.Fatalf("staging left conflict entries: %q", after)
				}
				retry, err := inspectSnapshotSubmodules(SystemGit{}, top, CheckoutKey{}, nil, false)
				if err != nil || len(retry.initialized) != 1 || retry.initialized[0].Path != "module" {
					t.Fatalf("snapshot after resolving conflict: %+v, %v", retry, err)
				}
			}
		})
	}
}

func checkGitmodulesScope(t *testing.T, err error, key core.CheckoutKey, root string) {
	t.Helper()
	refusal, ok := core.RefusalOf(err)
	if !ok || refusal.Kind() != core.RefusalKindPrecondition {
		t.Errorf("expected a repairable .gitmodules problem, got %v", err)
		return
	}
	want := key.ScopedPath(".gitmodules")
	for _, language := range []l10n.Language{"en", "es", "fr", "pt-BR"} {
		message := refusal.MessageIn(l10n.For(language))
		if strings.Contains(message, root) || strings.Contains(message, "private") || strings.Contains(message, "bad config line") || strings.Contains(message, "fatal:") || (language != "en" && message == refusal.Message()) {
			t.Errorf("unsafe or untranslated %s message: %q", language, message)
		}
		if !strings.Contains(message, want) {
			t.Errorf("%s message missing %q: %q", language, want, message)
		}
	}
}

func TestNestedGitmodulesRefusalNamesTheCheckout(t *testing.T) {
	root := newSnapRepoIn(core.ShortTempDir(t), "sha1")
	module := newSnapRepoIn(core.ShortTempDir(t), "sha1")
	addSubmodule(module, newSnapRepoIn(core.ShortTempDir(t), "sha1"))
	snapGit(root.checkout, "submodule", "add", "--name", "private-outer", module.origin, "libs/nested")
	snapGit(root.checkout, "commit", "-am", "registered nested module")
	snapGit(root.checkout, "submodule", "update", "--init", "--recursive")
	for name, line := range map[string]string{"malformed": "=======", "empty path": "path ="} {
		t.Run(name, func(t *testing.T) {
			file := filepath.Join(root.checkout, "libs", "nested", ".gitmodules")
			checkpointWriteFile(t, file, []byte("[submodule \"private-inner\"]\n"+line+"\n"))
			key := core.CheckoutKey{CheckoutPath: "libs/nested"}
			_, err := InspectSubmodules(SystemGit{}, root.checkout)
			checkGitmodulesScope(t, err, key, root.checkout)
			key.RepositoryID = "project"
			_, err = SuspendPreflight(&core.WorkerSuspendPreflightSpec{
				Repositories: []core.WorkerPreflightRepo{{ID: key.RepositoryID, Path: root.checkout}},
			}, SystemGit{})
			checkGitmodulesScope(t, err, key, root.checkout)
		})
	}
}

func TestSuspendPreflightIdentifiesTheBrokenGitmodulesLine(t *testing.T) {
	t.Parallel()
	root := newSnapRepoIn(core.ShortTempDir(t), "sha1")
	addSubmodule(root, newSnapRepoIn(core.ShortTempDir(t), "sha1"))
	checkpointWriteFile(t, filepath.Join(root.checkout, ".gitmodules"), []byte("[submodule \"private\"]\n=======\n"))
	_, err := SuspendPreflight(&core.WorkerSuspendPreflightSpec{
		Repositories: []core.WorkerPreflightRepo{
			{ID: "first", Path: newSnapRepoIn(core.ShortTempDir(t), "sha1").checkout},
			{ID: "project", Path: root.checkout},
		},
	}, SystemGit{})
	checkGitmodulesScope(t, err, core.CheckoutKey{RepositoryID: "project"}, root.checkout)
	refusal, ok := core.RefusalOf(err)
	if !ok || !strings.Contains(refusal.MessageIn(l10n.For("fr")), "ligne 2") {
		t.Fatalf("expected a localized .gitmodules syntax error on line 2, got %v", err)
	}
}

func TestLinkedWorktreeGitmodulesRefusalNamesTheCheckout(t *testing.T) {
	t.Parallel()
	root := newSnapRepoIn(core.ShortTempDir(t), "sha1")
	addSubmodule(root, newSnapRepoIn(core.ShortTempDir(t), "sha1"))
	snapGit(root.checkout, "worktree", "add", "--detach", "lane")
	checkpointWriteFile(t, filepath.Join(root.checkout, "lane", ".gitmodules"), []byte("[submodule \"private\"]\npath =\n"))
	key := CheckoutKey{RepositoryID: "project", CheckoutPath: "lane"}
	_, err := SuspendPreflight(&core.WorkerSuspendPreflightSpec{
		Repositories: []core.WorkerPreflightRepo{{ID: key.RepositoryID, Path: root.checkout}},
	}, SystemGit{})
	checkGitmodulesScope(t, err, key, root.checkout)
	_, err = collectCheckpointRepositories(root.temp, []CheckpointRepositorySpec{{
		ID:                  key.RepositoryID,
		RelativeDestination: filepath.Base(root.checkout),
		Capture:             CheckpointRepositoryCapture{Mode: CheckpointRepositoryCaptureManagedClone, BaseCommit: snapGit(root.checkout, "rev-parse", "HEAD")},
	}}, SystemGit{}, root.temp)
	checkGitmodulesScope(t, err, key, root.checkout)
}

func TestGitmodulesProbeErrorsStayPrivate(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	initRepository(t, repo)
	file := gitmodulesSource{gitmodulesWorking, []string{"--file", ".gitmodules"}}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := readGitmodules(SystemGit{Context: ctx}, repo, file, CheckoutKey{}, "")
	if _, refused := core.RefusalOf(err); refused || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled probe: %v", err)
	}
	check := func(version gitmodulesSource) {
		t.Helper()
		_, err := readGitmodules(SystemGit{}, repo, version, CheckoutKey{}, "")
		if _, refused := core.RefusalOf(err); refused || err == nil {
			t.Errorf("misclassified %v probe: %v", version, err)
		}
	}
	check(file)
	check(gitmodulesSource{gitmodulesStaged, []string{"--blob", ":.gitmodules"}})
	// Git's syntax diagnostic for the repository config differs only in the source.
	checkpointWriteFile(t, filepath.Join(repo, ".gitmodules"), nil)
	checkpointWriteFile(t, filepath.Join(repo, ".git", "config"), []byte("[broken\n"))
	check(file)
}

func submoduleGitArgs(args ...string) []string {
	return append([]string{"-c", "user.name=Hel Test", "-c", "user.email=hel@example.test"}, args...)
}

func submoduleLibrary(t *testing.T) string {
	t.Helper()
	library := filepath.Join(t.TempDir(), "library")
	initRepository(t, library)
	checkpointWriteFile(t, filepath.Join(library, "lib.txt"), []byte("base\n"))
	git(library, "add", ".")
	git(library, submoduleGitArgs("commit", "-q", "-m", "library")...)
	return library
}

// addSubmodulesOnBothSides makes two commits on the checkout's HEAD, each of
// which adds one submodule of library, and leaves the checkout at ours.
func addSubmodulesOnBothSides(t *testing.T, checkout, library string) (base, ours, theirs string) {
	t.Helper()
	base = gitLine(checkout, "rev-parse", "HEAD")
	add := func(path string) string {
		git(checkout, "checkout", "-q", "--detach", base)
		git(checkout, "-c", "protocol.file.allow=always", "submodule", "add", "-q", library, path)
		git(checkout, submoduleGitArgs("commit", "-qm", path)...)
		return gitLine(checkout, "rev-parse", "HEAD")
	}
	theirs = add("theirs")
	ours = add("ours")
	return base, ours, theirs
}

// requireRestoredConflict requires that Git reads the restored checkout as it
// reads the source, and that it can read the other side's .gitmodules.
func requireRestoredConflict(t *testing.T, from, to string) {
	t.Helper()
	for _, arguments := range [][]string{{"status", "--porcelain=v1", "--untracked-files=no"}, {"ls-files", "--stage"}} {
		want := string(git(from, arguments...))
		if status, got := operationStep(t, to, arguments...); status != 0 || got != want {
			t.Errorf("git %q in %s exits %d:\n%s\nwant exit 0:\n%s", arguments, to, status, got, want)
		}
	}
	operationStepOK(t, to, "cat-file", "blob", ":3:.gitmodules")
}

// Hard-won: #2386: Git cannot read conflict markers in .gitmodules, so the submodule check failed.
func TestAConflictInGitmodulesKeepsTheSubmodulesOfBothSides(t *testing.T) {
	t.Parallel()
	library := submoduleLibrary(t)
	// Git keeps the directory of a submodule when it leaves the branch, so
	// both are checked out.
	lab := removedLab(t, map[string]string{"plain.txt": "plain\n"}, func(checkout string) {
		_, _, theirs := addSubmodulesOnBothSides(t, checkout, library)
		operationStepStops(t, checkout, submoduleGitArgs("merge", theirs)...)
		archiveWriteFile(t, filepath.Join(checkout, "plain.txt"), []byte("changed\n"))
	})

	for _, relative := range []string{"", "linked"} {
		checkout := filepath.Join(lab.source, relative)
		if err := rejectDirtySubmodules(SystemGit{}, checkout, CheckoutKey{}); err != nil {
			t.Fatalf("%q: clean submodules were refused: %v", relative, err)
		}
		for _, side := range []string{"ours", "theirs"} {
			unsaved := filepath.Join(checkout, side, "unsaved.txt")
			checkpointWriteFile(t, unsaved, []byte("unsaved\n"))
			inspection := checkpointMust(InspectSubmodules(SystemGit{}, checkout))(t)
			if !checkpointSamePaths(inspection.Dirty, []string{side}) || len(inspection.Unregistered) != 0 {
				t.Fatalf("%q: work in %s: inspection = %+v", relative, side, inspection)
			}
			if err := os.Remove(unsaved); err != nil {
				t.Fatal(err)
			}
		}
	}

	restored, _ := conflictRoundTrip(t, lab, strictGit{})
	for _, relative := range []string{"", "linked"} {
		from, to := filepath.Join(lab.source, relative), filepath.Join(restored, relative)
		for _, name := range []string{".gitmodules", "plain.txt"} {
			requireSameFile(t, from, to, name)
		}
		requireRestoredConflict(t, from, to)
	}

	// A live copy taken during a merge restores .gitmodules with its conflict
	// markers, as it is on disk, and still checks out our submodule. Only the
	// other side registers theirs, so Git cannot check that one out.
	snapshot := checkpointMust(CaptureLiveWorkspaceSnapshotWithCutoff(fileGit{}, lab.source, filepath.Join(lab.directory, "live"),
		nil, nil, nil, false, true))(t)
	live := filepath.Join(lab.directory, "live-restored")
	git(lab.directory, "clone", "-q", "--no-checkout", lab.origin, live)
	for _, notice := range checkpointMust(RestoreWorkspaceSnapshot(fileGit{}, snapshot, live))(t) {
		if !strings.HasPrefix(notice, "submodule theirs was not initialized") {
			t.Errorf("live restore: %q", notice)
		}
	}
	for _, relative := range []string{"", "linked"} {
		from, to := filepath.Join(lab.source, relative), filepath.Join(live, relative)
		for _, name := range []string{".gitmodules", "plain.txt"} {
			requireSameFile(t, from, to, name)
		}
		if content := readOptional(filepath.Join(to, ".gitmodules")); !strings.Contains(string(content), "<<<<<<<") {
			t.Errorf("live restore %q: .gitmodules has no conflict markers: %q", relative, content)
		}
		requireRestoredConflict(t, from, to)
		if got, want := gitLine(filepath.Join(to, "ours"), "rev-parse", "HEAD"), gitLine(library, "rev-parse", "HEAD"); got != want {
			t.Errorf("live restore %q: our submodule is at %s, want %s", relative, got, want)
		}
		requireSameFile(t, filepath.Join(from, "ours"), filepath.Join(to, "ours"), "lib.txt")
	}
}

// Hard-won: #2475: git status and the next capture failed on restored .gitmodules conflict markers.
func TestALiveRestoreKeepsAConflictedGitmodulesConflicted(t *testing.T) {
	t.Parallel()
	// Both sides add a submodule, so .gitmodules conflicts. The cherry-pick has
	// a .gitmodules in the base too, so it conflicts at three stages, the others at two.
	for _, command := range [][]string{{"cherry-pick", "-n"}, {"merge", "--squash"}, {"stash", "pop"}} {
		t.Run(strings.Join(command, " "), func(t *testing.T) {
			t.Parallel()
			library := submoduleLibrary(t)
			files := map[string]string{"tracked.txt": "tracked\n", "staged.txt": "staged\n", "removed.txt": "removed\n"}
			if command[0] == "cherry-pick" {
				files[".gitmodules"] = "[submodule \"base\"]\n\tpath = base\n\turl = ../base\n"
			}
			lab := removedLab(t, files, func(checkout string) {
				base, ours, theirs := addSubmodulesOnBothSides(t, checkout, library)
				arguments := submoduleGitArgs(command...)
				if command[0] == "stash" {
					// The stash holds theirs, added on top of the base.
					git(checkout, "checkout", "-q", "--detach", theirs)
					git(checkout, "reset", "-q", "--soft", base)
					git(checkout, submoduleGitArgs("stash", "push", "-q")...)
					git(checkout, "checkout", "-q", "--detach", ours)
				} else {
					arguments = append(arguments, theirs)
				}
				expectConflict(t, checkout, arguments...)
				// Work that is not part of the conflict.
				checkpointWriteFile(t, filepath.Join(checkout, "tracked.txt"), []byte("edited\r\nunstaged\n"))
				checkpointWriteFile(t, filepath.Join(checkout, "staged.txt"), []byte("edited and staged\n"))
				git(checkout, "add", "staged.txt")
				// A file that is only out of the index is carried. One that was never
				// tracked is not part of a live capture, but the capture must not touch it.
				git(checkout, "rm", "-q", "--cached", "removed.txt")
				checkpointWriteFile(t, filepath.Join(checkout, "untracked.txt"), []byte("untracked\n"))
			})
			// read is the index and the files the capture must leave as they are.
			read := func(checkout string) [][]byte {
				index := checkpointMust(gitPath(fileGit{}, checkout, "index"))(t)
				files := [][]byte{checkpointMust(os.ReadFile(index))(t)}
				for _, name := range []string{".gitmodules", "tracked.txt", "staged.txt", "removed.txt", "untracked.txt"} {
					files = append(files, readOptional(filepath.Join(checkout, name)))
				}
				return files
			}
			trees := []string{"", "linked"}
			before := map[string][][]byte{}
			for _, relative := range trees {
				before[relative] = read(filepath.Join(lab.source, relative))
			}
			snapshot := checkpointMust(CaptureLiveWorkspaceSnapshotWithCutoff(fileGit{}, lab.source, filepath.Join(lab.directory, "live"),
				nil, nil, nil, false, true))(t)
			for _, relative := range trees {
				if after := read(filepath.Join(lab.source, relative)); !slices.EqualFunc(before[relative], after, bytes.Equal) {
					t.Errorf("%q: the capture changed the checkout", relative)
				}
			}

			restored := filepath.Join(lab.directory, "restored")
			git(lab.directory, "clone", "-q", "--no-checkout", lab.origin, restored)
			// The other side's submodule cannot be checked out, which is a notice.
			checkpointMust(RestoreWorkspaceSnapshot(fileGit{}, snapshot, restored))(t)
			for _, relative := range trees {
				from, to := filepath.Join(lab.source, relative), filepath.Join(restored, relative)
				requireRestoredConflict(t, from, to)
				for _, name := range []string{".gitmodules", "tracked.txt", "staged.txt", "removed.txt", "ours/lib.txt"} {
					requireSameFile(t, from, to, name)
				}
				if content := readOptional(filepath.Join(to, ".gitmodules")); !bytes.Contains(content, []byte("<<<<<<<")) {
					t.Errorf("%q: .gitmodules has no conflict markers: %q", relative, content)
				}
			}
			// The resumed session can be suspended or moved again.
			checkpointMust(CaptureLiveWorkspaceSnapshotWithCutoff(fileGit{}, restored, filepath.Join(lab.directory, "second"),
				nil, nil, nil, false, true))(t)
		})
	}
}

func TestGitmodulesConflictWithAGitlink(t *testing.T) {
	t.Parallel()
	// The gitlink names a commit that only the library has.
	theirs := gitLine(submoduleLibrary(t), "rev-parse", "HEAD")
	lab := removedLab(t, map[string]string{".gitmodules": "# working copy\n"}, func(checkout string) {
		ours := gitWithInput(t, checkout, "# ours\n", "hash-object", "-w", "--stdin")
		recordIndexEntries(t, checkout, []stageEntry{
			{path: ".gitmodules"}, {"100644", ours, 2, ".gitmodules"}, {"160000", theirs, 3, ".gitmodules"},
		})
	})
	archive, _ := conflictRoundTrip(t, lab, fileGit{})
	snapshot := checkpointMust(CaptureLiveWorkspaceSnapshotWithCutoff(fileGit{}, lab.source, filepath.Join(lab.directory, "live"),
		nil, nil, nil, false, true))(t)
	live := filepath.Join(lab.directory, "live-restored")
	git(lab.directory, "clone", "-q", "--no-checkout", lab.origin, live)
	checkpointMust(RestoreWorkspaceSnapshot(fileGit{}, snapshot, live))(t)
	for _, restored := range []string{archive, live} {
		requireSameRemovals(t, lab, restored, []string{".gitmodules"})
		for _, relative := range []string{"", "linked"} {
			operationStepOK(t, filepath.Join(restored, relative), "cat-file", "blob", ":2:.gitmodules")
		}
	}
}

func TestLiveCaptureKeepsGitmodulesStagesWhenTheFileMatchesHEAD(t *testing.T) {
	t.Parallel()
	r := newSnapRepo(t)
	snapMustDo(os.WriteFile(filepath.Join(r.checkout, ".gitmodules"), []byte("# no submodules\n"), 0o644))
	snapGit(r.checkout, "add", ".gitmodules")
	snapGit(r.checkout, submoduleGitArgs("commit", "-m", "modules")...)
	snapGit(r.checkout, "push", "origin", "main")
	// Our side is HEAD's file, so the file on disk adds nothing to HEAD. The
	// other side is a blob that no reference reaches.
	ours := snapGit(r.checkout, "rev-parse", "HEAD:.gitmodules")
	theirs := gitWithInput(t, r.checkout, "# theirs\n", "hash-object", "-w", "--stdin")
	recordIndexEntries(t, r.checkout, []stageEntry{
		{path: ".gitmodules"}, {"100644", ours, 2, ".gitmodules"}, {"100644", theirs, 3, ".gitmodules"},
	})

	snapshot := checkpointMust(CaptureLiveWorkspaceSnapshotWithCutoff(fileGit{}, r.checkout, filepath.Join(r.temp, "live"),
		nil, nil, nil, false, true))(t)
	restored := r.provision("restored")
	checkpointMust(RestoreWorkspaceSnapshot(fileGit{}, snapshot, restored))(t)
	requireRestoredConflict(t, r.checkout, restored)
	want := checkedOut(t, restored, ".gitmodules", []byte("# no submodules\n"))
	if got := string(snapMust(os.ReadFile(filepath.Join(restored, ".gitmodules")))); got != want {
		t.Fatalf(".gitmodules = %q, want %q", got, want)
	}
}

// Git reports what a submodule's configuration tells it to, so a setting that
// hides files must not make unsaved work look clean (#2392).
func TestSubmoduleWorkHiddenByGitConfigurationIsStillDirty(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		directory string
		setting   [2]string
		file      string
	}{
		"untracked file":                 {"", [2]string{"status.showUntrackedFiles", "no"}, "new.txt"},
		"file in a nested repository":    {"", [2]string{"diff.ignoreSubmodules", "all"}, "nested/new.txt"},
		"file a nested repository hides": {"nested", [2]string{"status.showUntrackedFiles", "no"}, "nested/new.txt"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			temp := t.TempDir()
			library := filepath.Join(temp, "library")
			initRepository(t, library)
			checkpointWriteFile(t, filepath.Join(library, "lib.txt"), []byte("base\n"))
			git(library, "add", ".")
			git(library, "commit", "-q", "-m", "library")
			top := filepath.Join(temp, "checkout")
			initRepository(t, top)
			git(top, "-c", "protocol.file.allow=always", "submodule", "add", library, "sub")
			sub := filepath.Join(top, "sub")
			// Git for Windows checks out with this setting.
			git(sub, "config", "core.autocrlf", "true")
			// The gitlink has no .gitmodules entry, so only the submodule that
			// holds it can report work in it.
			git(sub, "clone", "-q", library, "nested")
			git(sub, "add", "nested")
			git(sub, "-c", "user.name=Hel Test", "-c", "user.email=hel@example.test", "commit", "-q", "-m", "nested")
			git(top, "add", ".")
			git(top, "commit", "-q", "-m", "submodule")
			git(filepath.Join(sub, test.directory), "config", test.setting[0], test.setting[1])

			inspection := checkpointMust(InspectSubmodules(SystemGit{}, top))(t)
			if len(inspection.Dirty) != 0 {
				t.Fatalf("a clean submodule is dirty: %+v", inspection)
			}
			checkpointWriteFile(t, filepath.Join(sub, test.file), []byte("unsaved\n"))
			inspection = checkpointMust(InspectSubmodules(SystemGit{}, top))(t)
			if !checkpointSamePaths(inspection.Dirty, []string{"sub"}) {
				t.Fatalf("inspection = %+v", inspection)
			}
		})
	}
}

func TestAnEmptyRegularFileAtGitModulesIsIgnoredButNothingElseNotADirectoryIs(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("a file is not reported as ENOTDIR on Windows")
	}
	inspect := func(t *testing.T, plant func(modules string)) error {
		t.Helper()
		admin := t.TempDir()
		plant(filepath.Join(admin, "modules"))
		inspection := structuralInspection{}
		return inspection.admin(admin, false)
	}
	t.Run("empty read-only file", func(t *testing.T) {
		t.Parallel()
		err := inspect(t, func(modules string) {
			if err := os.WriteFile(modules, nil, 0o444); err != nil {
				t.Fatal(err)
			}
		})
		if err != nil {
			t.Fatalf("an empty file at modules must be ignored: %v", err)
		}
	})
	t.Run("non-empty file", func(t *testing.T) {
		t.Parallel()
		err := inspect(t, func(modules string) {
			if err := os.WriteFile(modules, []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
		})
		if err == nil || !strings.Contains(err.Error(), "modules") {
			t.Fatalf("want an error naming modules, got %v", err)
		}
	})
	t.Run("symlink to an empty file", func(t *testing.T) {
		t.Parallel()
		err := inspect(t, func(modules string) {
			target := modules + ".target"
			if err := os.WriteFile(target, nil, 0o444); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, modules); err != nil {
				t.Fatal(err)
			}
		})
		if err == nil || !strings.Contains(err.Error(), "modules") {
			t.Fatalf("want an error naming modules, got %v", err)
		}
	})
	t.Run("empty file at worktrees", func(t *testing.T) {
		t.Parallel()
		admin := t.TempDir()
		if err := os.WriteFile(filepath.Join(admin, "worktrees"), nil, 0o444); err != nil {
			t.Fatal(err)
		}
		inspection := structuralInspection{}
		err := inspection.admin(admin, false)
		if err == nil || !strings.Contains(err.Error(), "worktrees") {
			t.Fatalf("want an error naming worktrees, got %v", err)
		}
	})
}

// The check before a scan keeps the gitlinks Git looks up, each once, and
// copies nothing for the other entries of a large index.
func TestComparedGitlinksKeepOnlyTheGitlinksGitLooksUp(t *testing.T) {
	object := strings.Repeat("b", 40)
	record := func(tag, mode string, stage int, path string) string {
		return fmt.Sprintf("%s %s %s %d\t%s\x00", tag, mode, object, stage, path)
	}
	listed := record("H", "100644", 0, "file") +
		record("H", "160000", 0, "plain") +
		record("M", "160000", 1, "conflicted") +
		record("M", "160000", 2, "conflicted") +
		record("M", "160000", 3, "conflicted") +
		record("S", "160000", 0, "skipped") +
		record("h", "160000", 0, "assumed") +
		record("H", "100644", 0, "zz-file")
	links, err := comparedGitlinks([]byte(listed), "probe")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, link := range links {
		got = append(got, string(link))
	}
	if want := []string{"plain", "conflicted"}; !slices.Equal(got, want) {
		t.Errorf("gitlinks %q, want %q", got, want)
	}
	files := func(count int) []byte {
		var listing strings.Builder
		for index := range count {
			listing.WriteString(record("H", "100644", 0, fmt.Sprintf("file-%06d", index)))
		}
		return []byte(listing.String())
	}
	small, large := files(1), files(10000)
	allocations := func(listed []byte) float64 {
		return testing.AllocsPerRun(10, func() { checkpointMust(comparedGitlinks(listed, "probe"))(t) })
	}
	if one, many := allocations(small), allocations(large); many > one {
		t.Errorf("allocations: %v for one file, %v for 10000 files", one, many)
	}
}

// A .git file larger than Git reads is left to Git without being read, so a
// large or sparse file cannot make the checks read all of it. One at Git's
// limit is still read whole.
func TestAGitFileLargerThanGitReadsIsNotRead(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	large := filepath.Join(dir, "large")
	snapMustDo(os.WriteFile(large, []byte("gitdir: x\n"), 0o644))
	snapMustDo(os.Truncate(large, 2<<20))
	info, contents, err := openGitFile(large)
	if err != nil || info == nil || info.Size() != 2<<20 || contents != nil {
		t.Errorf("large file: info %v, %d bytes read, error %v; want its metadata, nothing read, no error", info, len(contents), err)
	}
	limit := filepath.Join(dir, "limit")
	pointer := []byte("gitdir: x")
	snapMustDo(os.WriteFile(limit, append(pointer, bytes.Repeat([]byte("\n"), gitFileMaxBytes-len(pointer))...), 0o644))
	_, contents, err = openGitFile(limit)
	if named, ok, _ := gitFilePointer(contents); err != nil || len(contents) != gitFileMaxBytes || !ok || named != "x" {
		t.Errorf("file at the limit: %d bytes read, error %v; want all %d bytes naming x", len(contents), err, gitFileMaxBytes)
	}
}
