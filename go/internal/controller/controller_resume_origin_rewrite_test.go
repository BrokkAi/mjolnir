package controller

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// rewriteWorld is a project checkout whose origin is a path, the session
// clone made from it, and the repositories a url.*.insteadOf rule can send
// that path to.
type rewriteWorld struct {
	project  string
	alias    string
	real     string
	upstream string
	// scratch holds the upstream commit and is reached by no rewrite.
	scratch  string
	worktree *core.ManagedWorktree
}

func bareRepository(t *testing.T, path string, extra ...string) {
	t.Helper()
	output, err := exec.Command("git", append([]string{"init", "--bare", "--initial-branch=master"}, append(extra, path)...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git init: %v: %s", err, output)
	}
}

// newRewriteWorld builds the world a session is captured in. The project's
// origin is `alias`, a path that holds no repository, and a rule
// url.<real>.insteadOf=<alias> sends it to `real`; global puts the rule in the
// user's configuration instead of the project's. The session clone ends one
// commit past `upstream`, which `real` holds and the project does not, so the
// capture records it as a prerequisite and a restore seeded from the project
// must fetch it from origin.
func newRewriteWorld(t *testing.T, global bool, shape originShape) *rewriteWorld {
	t.Helper()
	base := t.TempDir()
	world := &rewriteWorld{alias: filepath.Join(base, "alias.git"), real: filepath.Join(base, "real.git"), scratch: filepath.Join(base, "scratch")}
	shorthand := strings.TrimSuffix(world.real, ".git")
	world.project = CommittedRepository(t)
	var destination string
	switch shape {
	case ruleToHomeRepository:
		t.Setenv("HOME", base)
		t.Setenv("USERPROFILE", base)
		world.alias = "~/alias.git"
		world.real = filepath.Join(base, "mirror.git")
		destination = "~/mirror.git"
	case ruleToRepository:
		destination = world.real
	case ruleToRelativeRepository:
		relative, err := filepath.Rel(world.project, world.real)
		requireNoError(t, err)
		destination = filepath.ToSlash(relative)
	case originShorthand:
		world.alias = shorthand
	case originShorthandFileURL:
		world.alias = "file://" + shorthand + "/"
	case ruleToShorthand:
		destination = shorthand
	}
	store.TestGit(world.project, []string{"remote", "add", "origin", world.alias})
	if destination != "" {
		scope := "--local"
		if global {
			scope = "--global"
		}
		store.TestGit(world.project, []string{"config", scope, "url." + destination + ".insteadOf", world.alias})
	}
	world.resetReal(t)
	session := ManagedCloneSession(world.project, "rewrite")
	world.worktree = session.ManagedWorktree
	clone := world.worktree.WorktreeRoot
	store.TestGit(base, []string{"clone", "-q", "file://" + world.real, world.scratch})
	store.TestGit(world.scratch, []string{"-c", "user.name=Tests", "-c", "user.email=tests@example.invalid", "commit", "--allow-empty", "-m", "upstream"})
	world.upstream = store.TestGit(world.scratch, []string{"rev-parse", "HEAD"})
	world.publishUpstream(t, world.real)
	if out := worktreeTestsCapture(t, clone, "fetch", "-q", "origin"); !out.Status.Success() {
		t.Fatalf("fetch origin: %s", out.Stderr)
	}
	store.TestGit(clone, []string{"reset", "-q", "--hard", world.upstream})
	store.TestGit(clone, []string{"-c", "user.name=Tests", "-c", "user.email=tests@example.invalid", "commit", "--allow-empty", "-m", "work"})
	return world
}

// originShape is how the project's origin names `real`.
type originShape int

const (
	// A rule sends the origin, `alias`, to `real`.
	ruleToRepository originShape = iota
	ruleToHomeRepository
	// The project names the same repository relative to its own checkout.
	ruleToRelativeRepository
	// A rule sends `alias` to `real` without its .git suffix, which Git's
	// local transport adds.
	ruleToShorthand
	// The origin is `real` without its .git suffix, and no rule applies.
	originShorthand
	// The origin is a file URL of `real` without its .git suffix, with a
	// trailing slash.
	originShorthandFileURL
)

// shorthandInsideRepository makes `real` without its .git suffix a plain
// directory inside a repository that holds the upstream commit, and leaves
// `real` with the project's commit only. Git's transport still opens
// `real`; a command run in the directory would read the repository around it.
func (w *rewriteWorld) shorthandInsideRepository(t *testing.T) {
	t.Helper()
	base := filepath.Dir(w.real)
	requireNoError(t, os.Mkdir(strings.TrimSuffix(w.real, ".git"), 0o777))
	store.TestGit(base, []string{"init", "-q"})
	store.TestGit(base, []string{"fetch", "-q", w.scratch, "HEAD"})
	w.resetReal(t)
}

// resetReal makes `real` a repository that holds the project's commit only.
func (w *rewriteWorld) resetReal(t *testing.T) {
	t.Helper()
	w.baseOnly(t, w.real)
}

// baseOnly makes repository one that holds the project's commit only.
func (w *rewriteWorld) baseOnly(t *testing.T, repository string) {
	t.Helper()
	requireNoError(t, os.RemoveAll(repository))
	bareRepository(t, repository)
	store.TestGit(w.project, []string{"push", "-q", "file://" + repository, "HEAD:refs/heads/master"})
}

// publishUpstream pushes the upstream commit to repository, creating it.
// A file URL keeps every rewrite rule away from the destination.
func (w *rewriteWorld) publishUpstream(t *testing.T, repository string) {
	t.Helper()
	if _, err := os.Stat(repository); err != nil {
		bareRepository(t, repository)
	}
	store.TestGit(w.scratch, []string{"push", "-q", "file://" + repository, "HEAD:refs/heads/master"})
}

// sendOriginTo replaces the project's rule with one that sends origin to
// replacement.
func (w *rewriteWorld) sendOriginTo(t *testing.T, replacement string) {
	t.Helper()
	store.TestGit(w.project, []string{"config", "--local", "--unset-all", "url." + w.real + ".insteadof"})
	store.TestGit(w.project, []string{"config", "--local", "url." + replacement + ".insteadOf", w.alias})
}

// capture snapshots the session clone into a mirror the preflight reads.
func (w *rewriteWorld) capture(t *testing.T, wantOrigin string) (checkpoint.WorkspaceSnapshot, string, checkpoint.Manifest) {
	t.Helper()
	mirror := t.TempDir()
	snapshot, err := checkpoint.CaptureLiveWorkspaceSnapshot(checkpoint.SystemGit{}, w.worktree.WorktreeRoot, filepath.Join(mirror, "pack"), nil, nil)
	requireNoError(t, err)
	if snapshot.Metadata.OriginURL == nil || *snapshot.Metadata.OriginURL != wantOrigin {
		t.Fatalf("recorded origin = %v, want %s", snapshot.Metadata.OriginURL, wantOrigin)
	}
	if !slices.Contains(snapshot.Metadata.Prerequisites, w.upstream) {
		t.Fatalf("prerequisites = %v, want %s among them", snapshot.Metadata.Prerequisites, w.upstream)
	}
	metadata, err := core.SerdeJSON(snapshot.Metadata)
	requireNoError(t, err)
	var files []checkpoint.ManifestFile
	for _, part := range []struct {
		name  string
		bytes []byte
	}{
		{"metadata.json", metadata},
		{"checkout.json", []byte(`{"checkout_subdirectory":null}`)},
	} {
		requireNoError(t, os.WriteFile(filepath.Join(mirror, part.name), part.bytes, 0o666))
		files = append(files, unhashedManifestFile("git/"+part.name, part.name, len(part.bytes)))
	}
	ordinal := uint64(0)
	manifest := checkpoint.Manifest{
		Files:               files,
		RepositoriesCovered: []string{"project"},
		PrimaryRepository:   ctlStr("project"),
		Trigger:             "test",
		Git:                 core.GitCaptureCaptured{},
		GitOrdinal:          &ordinal,
		GitOrdinals:         map[string]uint64{},
		RetainedCheckouts:   map[string]string{},
		GitNotices:          []string{},
	}
	return snapshot, mirror, manifest
}

// TestLocalOriginPreflightAgreesWithTheRestoreItGuards runs the preflight
// that guards Suspend, Destroy and Resume, then the real restore, for a
// path-shaped origin that url.*.insteadOf rules may send elsewhere. A
// preflight that accepts must be followed by a restore that succeeds.
func TestLocalOriginPreflightAgreesWithTheRestoreItGuards(t *testing.T) {
	type world = rewriteWorld
	// Leave the base in the origin's object store but outside its advertised refs.
	rewindUnderProtocolV0 := func(t *testing.T, w *world) {
		store.TestGit(w.project, []string{"config", "--global", "protocol.version", "0"})
		w.worktree.SourceRepository = filepath.Join(t.TempDir(), "gone")
		store.TestGit(w.real, []string{"update-ref", "refs/heads/master", "master^", w.upstream})
	}
	// urlRule is one insteadOf rule as Git's configuration file spells it, where
	// a backslash starts an escape.
	urlRule := func(url, insteadOf string) string {
		escape := strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace
		return "[url \"" + escape(url) + "\"]\n\tinsteadOf = \"" + escape(insteadOf) + "\"\n"
	}
	cases := []struct {
		name string
		// global puts the rule in the user's configuration.
		global bool
		// shape is how the project's origin names the repository.
		shape originShape
		// trace turns on Git's performance trace, which Git writes to
		// stderr after a fatal message too.
		trace             bool
		relativeAtCapture bool
		// arrange changes the world after capture and before both checks.
		arrange       func(t *testing.T, w *world)
		wantPreflight bool
		wantRestore   bool
		// skipRestore leaves out a restore that would reach the network.
		skipRestore bool
		// refusal is text the preflight's refusal must contain, and
		// resumeRefusal, when set, the text once the session's clone is
		// gone.
		refusal       string
		resumeRefusal string
		// secret is text no preflight command or refusal may hold.
		secret string
	}{
		{
			name:          "project rule to a relative path at clone creation",
			shape:         ruleToRelativeRepository,
			arrange:       func(*testing.T, *world) {},
			wantPreflight: true,
			wantRestore:   true,
		},
		{
			name: "project origin repointed after capture",
			arrange: func(t *testing.T, w *world) {
				// Anchoring the new origin would trigger another rewrite.
				// Resume only needs the recorded alias and its original rule.
				store.TestGit(w.project, []string{"remote", "set-url", "origin", "mirror:other.git"})
				store.TestGit(w.project, []string{"config", "url.other.git.insteadOf", "mirror:other.git"})
				store.TestGit(w.project, []string{"config", "url.decoy.git.insteadOf", filepath.Join(w.project, "other.git")})
			},
			wantPreflight: true,
			wantRestore:   true,
		},
		{
			name:              "session alias rewritten to a relative path at capture",
			relativeAtCapture: true,
			arrange:           func(*testing.T, *world) {},
			wantPreflight:     true,
			wantRestore:       true,
		},
		{
			name:          "local path with an unadvertised base under protocol v0",
			global:        true,
			arrange:       rewindUnderProtocolV0,
			wantPreflight: true,
			wantRestore:   true,
		},
		{
			name:          "file URL with an unadvertised base under protocol v0",
			shape:         originShorthandFileURL,
			arrange:       rewindUnderProtocolV0,
			wantPreflight: true,
			wantRestore:   true,
		},
		{
			name:          "checkout rule reaches the origin that holds the base",
			arrange:       func(t *testing.T, w *world) {},
			wantPreflight: true,
			wantRestore:   true,
		},
		{
			name: "checkout rule, the base is in the checkout and the origin",
			arrange: func(t *testing.T, w *world) {
				store.TestGit(w.project, []string{"fetch", "-q", "origin"})
			},
			wantPreflight: true,
			wantRestore:   true,
		},
		{
			// The restore succeeds from the checkout's objects alone; the
			// preflight still asks that the origin can rebuild the clone.
			name: "checkout rule, the base is only in the checkout",
			arrange: func(t *testing.T, w *world) {
				store.TestGit(w.project, []string{"fetch", "-q", "origin"})
				requireNoError(t, os.RemoveAll(w.real))
			},
			wantPreflight: false,
			wantRestore:   true,
			refusal:       "unavailable",
		},
		{
			name: "checkout rule removed before the restore",
			arrange: func(t *testing.T, w *world) {
				store.TestGit(w.project, []string{"config", "--local", "--unset-all", "url." + w.real + ".insteadof"})
			},
			wantPreflight: false,
			wantRestore:   false,
			refusal:       "unavailable",
		},
		{
			// A repository at the recorded path holds the base, but the
			// rule sends every fetch to one that does not.
			name: "checkout rule sends the origin away from the repository that holds the base",
			arrange: func(t *testing.T, w *world) {
				w.publishUpstream(t, w.alias)
				w.resetReal(t)
			},
			wantPreflight: false,
			wantRestore:   false,
			refusal:       "missing required Git objects",
		},
		{
			name: "checkout rule, but the checkout is gone",
			arrange: func(t *testing.T, w *world) {
				w.worktree.SourceRepository = filepath.Join(t.TempDir(), "gone")
			},
			wantPreflight: false,
			wantRestore:   false,
			refusal:       "unavailable",
		},
		{
			// The restore fetches from origin instead of seeding from a
			// checkout of another object format, so the checkout's rule
			// never applies.
			name: "checkout rule, but the checkout has another object format",
			arrange: func(t *testing.T, w *world) {
				other := filepath.Join(t.TempDir(), "sha256")
				output, err := exec.Command("git", "init", "--object-format=sha256", other).CombinedOutput()
				if err != nil {
					t.Fatalf("git init: %v: %s", err, output)
				}
				store.TestGit(other, []string{"remote", "add", "origin", w.alias})
				store.TestGit(other, []string{"config", "url." + w.real + ".insteadOf", w.alias})
				w.worktree.SourceRepository = other
			},
			wantPreflight: false,
			wantRestore:   false,
			refusal:       "unavailable",
		},
		{
			// Git's local transport opens `real.git` for `real`.
			name:          "origin without its .git suffix",
			shape:         originShorthand,
			arrange:       func(t *testing.T, w *world) {},
			wantPreflight: true,
			wantRestore:   true,
		},
		{
			name:          "origin without its .git suffix while Git traces",
			shape:         originShorthand,
			trace:         true,
			arrange:       func(t *testing.T, w *world) {},
			wantPreflight: true,
			wantRestore:   true,
		},
		{
			name:          "file URL origin without its .git suffix",
			shape:         originShorthandFileURL,
			arrange:       func(t *testing.T, w *world) {},
			wantPreflight: true,
			wantRestore:   true,
		},
		{
			name:          "checkout rule to the origin without its .git suffix",
			shape:         ruleToShorthand,
			arrange:       func(t *testing.T, w *world) {},
			wantPreflight: true,
			wantRestore:   true,
		},
		{
			// Git's transport never looks for a repository around the
			// path, so the one around it must not answer for the origin.
			name:          "origin without its .git suffix inside a repository that holds the base",
			shape:         originShorthand,
			arrange:       func(t *testing.T, w *world) { w.shorthandInsideRepository(t) },
			wantPreflight: false,
			wantRestore:   false,
			refusal:       "missing required Git objects",
		},
		{
			name:          "checkout rule to a path inside a repository that holds the base",
			shape:         ruleToShorthand,
			arrange:       func(t *testing.T, w *world) { w.shorthandInsideRepository(t) },
			wantPreflight: false,
			wantRestore:   false,
			refusal:       "missing required Git objects",
		},
		{
			// Git's transport reads a bundle at the path itself and never
			// looks at `real.git`, which holds the base.
			name:  "origin without its .git suffix names a bundle",
			shape: originShorthand,
			arrange: func(t *testing.T, w *world) {
				store.TestGit(w.project, []string{"bundle", "create", "-q", w.alias, "HEAD"})
			},
			wantPreflight: false,
			wantRestore:   false,
			refusal:       "unavailable or lacks required Git objects",
		},
		{
			name:          "global rule between home paths",
			global:        true,
			shape:         ruleToHomeRepository,
			arrange:       func(*testing.T, *world) {},
			wantPreflight: true,
			wantRestore:   true,
		},
		{
			name:          "global rule reaches the origin that holds the base",
			global:        true,
			arrange:       func(t *testing.T, w *world) {},
			wantPreflight: true,
			wantRestore:   true,
		},
		{
			name:   "global rule sends the origin away from the repository that holds the base",
			global: true,
			arrange: func(t *testing.T, w *world) {
				w.publishUpstream(t, w.alias)
				w.resetReal(t)
			},
			wantPreflight: false,
			wantRestore:   false,
			refusal:       "missing required Git objects",
		},
		{
			// Of two rules for the same prefix Git takes the first it
			// reads, and it reads the user's configuration before the
			// clone's.
			name: "user's rule for the same path as the checkout's",
			arrange: func(t *testing.T, w *world) {
				decoy := filepath.Join(filepath.Dir(w.real), "decoy.git")
				w.baseOnly(t, decoy)
				store.TestGit(w.project, []string{"config", "--global", "url." + decoy + ".insteadOf", w.alias})
			},
			wantPreflight: false,
			wantRestore:   false,
			refusal:       "missing required Git objects",
		},
		{
			name:   "global rule, but the checkout is gone",
			global: true,
			arrange: func(t *testing.T, w *world) {
				w.worktree.SourceRepository = filepath.Join(t.TempDir(), "gone")
			},
			wantPreflight: true,
			wantRestore:   true,
		},
		{
			// Git groups values by the URL they stand for, in the order
			// each URL first appears, so `bad` comes first although its
			// first value does not match. The session's clone still has
			// the rule it was made with.
			name: "two checkout rules for the same path",
			arrange: func(t *testing.T, w *world) {
				bad := filepath.Join(filepath.Dir(w.real), "bad.git")
				w.baseOnly(t, bad)
				store.TestGit(w.project, []string{"config", "--local", "--unset-all", "url." + w.real + ".insteadof"})
				config := filepath.Join(w.project, ".git", "config")
				file, err := os.OpenFile(config, os.O_APPEND|os.O_WRONLY, 0)
				requireNoError(t, err)
				_, err = file.WriteString(urlRule(bad, "/unrelated/") + urlRule(w.real, w.alias) + urlRule(bad, w.alias))
				requireNoError(t, err)
				requireNoError(t, file.Close())
			},
			wantPreflight: false,
			wantRestore:   false,
			refusal:       "fetches it from elsewhere",
			resumeRefusal: "missing required Git objects",
		},
		{
			// The same order picks `real` when its first value is the
			// one that does not match.
			name: "two checkout rules for the same path, the first reaches the base",
			arrange: func(t *testing.T, w *world) {
				bad := filepath.Join(filepath.Dir(w.real), "bad.git")
				w.baseOnly(t, bad)
				store.TestGit(w.project, []string{"config", "--local", "--unset-all", "url." + w.real + ".insteadof"})
				config := filepath.Join(w.project, ".git", "config")
				file, err := os.OpenFile(config, os.O_APPEND|os.O_WRONLY, 0)
				requireNoError(t, err)
				_, err = file.WriteString(urlRule(w.real, "/unrelated/") + urlRule(bad, w.alias) + urlRule(w.real, w.alias))
				requireNoError(t, err)
				requireNoError(t, file.Close())
			},
			wantPreflight: true,
			wantRestore:   true,
		},
		{
			// The restore never reads the configuration of a repository
			// around the daemon's working directory.
			name: "rule only in a repository around the working directory",
			arrange: func(t *testing.T, w *world) {
				store.TestGit(w.project, []string{"config", "--local", "--unset-all", "url." + w.real + ".insteadof"})
				around := t.TempDir()
				store.TestGit(around, []string{"init", "-q"})
				store.TestGit(around, []string{"config", "url." + w.real + ".insteadOf", w.alias})
				t.Chdir(around)
			},
			wantPreflight: false,
			wantRestore:   false,
			refusal:       "unavailable",
		},
		{
			// The session's clone still fetches from `real`, but the
			// project's rule now names the clone itself, which Suspend and
			// Destroy remove.
			name: "checkout rule to the session's own clone",
			arrange: func(t *testing.T, w *world) {
				w.sendOriginTo(t, w.worktree.WorktreeRoot)
			},
			wantPreflight: false,
			wantRestore:   false,
			refusal:       "fetches it from elsewhere",
			resumeRefusal: "unavailable",
		},
		{
			name: "checkout rule to a file URL",
			arrange: func(t *testing.T, w *world) {
				w.sendOriginTo(t, "file://"+w.real)
			},
			wantPreflight: false,
			wantRestore:   true,
			refusal:       "not an absolute path",
		},
		{
			name: "checkout rule to a relative path",
			arrange: func(t *testing.T, w *world) {
				w.sendOriginTo(t, "../mirror.git")
			},
			wantPreflight: false,
			wantRestore:   false,
			refusal:       "rewrites",
		},
		{
			name: "checkout rule to a network URL",
			arrange: func(t *testing.T, w *world) {
				w.sendOriginTo(t, "https://example.invalid/real.git")
			},
			wantPreflight: false,
			skipRestore:   true,
			refusal:       "rewrites",
		},
		{
			// A matching rule that names credentials never reaches a
			// command line or the refusal.
			name: "checkout rule to a URL with credentials",
			arrange: func(t *testing.T, w *world) {
				w.sendOriginTo(t, "https://user:mj-secret-token@example.invalid/real.git")
			},
			wantPreflight: false,
			skipRestore:   true,
			refusal:       "credentials",
			secret:        "mj-secret-token",
		},
		{
			// A value with credentials beside the matching one, for the
			// same URL, never reaches a command line either.
			name: "checkout rule with a credentialed value beside the matching one",
			arrange: func(t *testing.T, w *world) {
				store.TestGit(w.project, []string{"config", "--local", "--add", "url." + w.real + ".insteadOf", "https://user:mj-secret-token@example.invalid/"})
			},
			wantPreflight: true,
			wantRestore:   true,
			secret:        "mj-secret-token",
		},
		{
			name: "checkout rule to a remote helper",
			arrange: func(t *testing.T, w *world) {
				w.sendOriginTo(t, "mj-unsupported::"+w.real)
			},
			wantPreflight: false,
			wantRestore:   false,
			refusal:       "rewrites",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			global := filepath.Join(t.TempDir(), "gitconfig")
			requireNoError(t, os.WriteFile(global, nil, 0o666))
			t.Setenv("GIT_CONFIG_GLOBAL", global)
			t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
			if tc.trace {
				t.Setenv("GIT_TRACE_PERFORMANCE", "1")
			}
			w := newRewriteWorld(t, tc.global, tc.shape)
			wantOrigin := w.alias
			if tc.shape == ruleToRelativeRepository {
				relative := store.TestGit(w.project, []string{"remote", "get-url", "origin"})
				// Preserve Git's spelling, including parent components.
				wantOrigin = w.project + string(filepath.Separator) + relative
			}
			if tc.relativeAtCapture {
				// Only the session knows this alias. Resume needs the destination
				// even after removing the clone and its local configuration.
				clone := w.worktree.WorktreeRoot
				relative, err := filepath.Rel(clone, w.real)
				requireNoError(t, err)
				store.TestGit(clone, []string{"remote", "set-url", "origin", "mirror:real.git"})
				store.TestGit(clone, []string{"config", "url." + filepath.ToSlash(relative) + ".insteadOf", "mirror:real.git"})
				wantOrigin, err = core.Canonicalize(w.real)
				requireNoError(t, err)
			}
			snapshot, mirror, manifest := w.capture(t, wantOrigin)
			tc.arrange(t, w)
			executor := &batchProbeRecordingExecutor{}
			check := func(shape string) {
				err := validateMirrorGitPreflight(mirror, &manifest, w.worktree, w.worktree.Target, nil, "test", executor)
				if tc.secret != "" {
					if err != nil && strings.Contains(alternateErrorText(err), tc.secret) {
						t.Fatalf("%s preflight refusal names the secret: %s", shape, alternateErrorText(err))
					}
					executor.mutex.Lock()
					for _, command := range executor.commands {
						if strings.Contains(strings.Join(command.Args, " "), tc.secret) {
							t.Errorf("%s preflight ran %v", shape, command.Args)
						}
					}
					executor.mutex.Unlock()
				}
				if tc.wantPreflight {
					if err != nil {
						t.Errorf("%s preflight refused: %s", shape, alternateErrorText(err))
					}
					return
				}
				if err == nil {
					t.Fatalf("%s preflight accepted", shape)
				}
				want := tc.refusal
				if shape == "resume" && tc.resumeRefusal != "" {
					want = tc.resumeRefusal
				}
				if !strings.Contains(alternateErrorText(err), want) {
					t.Fatalf("%s preflight refusal = %s, want %q", shape, alternateErrorText(err), want)
				}
			}
			// Suspend and Destroy check with the session clone in place,
			// Resume after it is gone.
			check("suspend")
			requireNoError(t, os.RemoveAll(w.worktree.WorktreeRoot))
			check("resume")
			if tc.skipRestore {
				return
			}
			_, err := createManagedCloneWithSnapshot(executor, w.worktree, cloneSeedModeLocalSnapshot{snapshot: &snapshot, git: checkpoint.SystemGit{}}, nil)
			if tc.wantRestore {
				requireNoError(t, err)
				if got := store.TestGit(w.worktree.WorktreeRoot, []string{"rev-parse", "HEAD^"}); got != w.upstream {
					t.Fatalf("restored HEAD^ = %s, want %s", got, w.upstream)
				}
			} else if err == nil {
				t.Fatal("restore succeeded")
			}
		})
	}
}
