// Port of mj-worker/src/checkpoint_tests.rs (`cfg(all(test, unix))`).

//go:build unix || windows

package worker

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"
	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

const (
	checkpointTestsSession = "018f9dd2-a3b4-7c8d-9000-123456789abc"
	checkpointTestsNative  = "0190aabb-ccdd-7eef-9000-abcdef012345"
)

func checkpointTestsMust(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestLiveMuseCheckpointRestoreRelocatesNativeContextAndPreservesQueuedWork(t *testing.T) {
	required := func(name string) string {
		value, ok := os.LookupEnv(name)
		if !ok {
			t.Skip("requires pinned MJ_MUSE_ACP_TEST_BINARY, MJ_MUSE_TEST_BINARY and authenticated MJ_MUSE_TEST_HOME; uses two provider turns")
		}
		return value
	}
	adapter := required("MJ_MUSE_ACP_TEST_BINARY")
	muse := required("MJ_MUSE_TEST_BINARY")
	account := required("MJ_MUSE_TEST_HOME")
	temp := t.TempDir()
	spec, _ := checkpointTestsFixture(t, temp)
	spec.Session.HarnessKind = core.HarnessKindMuse
	spec.Session.ProfileID = "muse-smoke"
	spec.HarnessHome = filepath.Join(temp, "original/muse")
	checkpointTestsMust(t, os.MkdirAll(spec.HarnessHome, 0o755))
	checkpointTestsCopy(t, filepath.Join(account, "auth.json"), filepath.Join(spec.HarnessHome, "auth.json"))
	cwd := filepath.Join(spec.WorkspaceRoot, "app")
	token := "MUSE_" + filepath.Base(temp)
	prompt := fmt.Sprintf("Remember this exact token for the next turn: %s. Reply with only that token. Do not use tools.", token)
	sessionID, reply := nativeMuseTurn(t, adapter, muse, spec.HarnessHome, cwd, nil, prompt)
	if !strings.Contains(reply, token) {
		t.Fatal("provider did not acknowledge the smoke token")
	}
	spec.Session.NativeSessionID = sessionID
	content, err := jsonvalue.Marshal(jsonvalue.Object{{Key: "type", Value: "text"}, {Key: "text", Value: prompt}})
	checkpointTestsMust(t, err)
	spec.CanonicalSession.Transcript[0].Body = core.CanonicalTranscriptBodyUser{Content: []json.RawMessage{content}}
	_, err = checkpoint.ExportCheckpoint(&spec)
	checkpointTestsMust(t, err)
	archive, err := checkpoint.ReadArchiveVerified(spec.OutputPath)
	checkpointTestsMust(t, err)
	for _, payload := range archive.Manifest.Payloads {
		if filepath.Base(payload.Path) == "auth.json" {
			t.Fatal("credentials entered the archive")
		}
	}
	restoredHome := filepath.Join(temp, "restored/muse")
	restoredRelay := filepath.Join(temp, "restored-relay")
	restoredWorkspace := filepath.Join(temp, "restored-workspace")
	checkpointTestsMust(t, os.MkdirAll(restoredWorkspace, 0o755))
	testSupportGit(restoredWorkspace, "clone", "--quiet", cwd, "app")
	checkpointTestsMust(t, checkpoint.RestoreCheckpoint(&checkpoint.CheckpointRestoreSpec{
		ArchivePath:         spec.OutputPath,
		WorkspaceRoot:       restoredWorkspace,
		RelayRoot:           restoredRelay,
		HarnessHome:         restoredHome,
		RestoreRepositories: true,
		RestoreNative:       true,
		QueuePolicy:         checkpoint.QueueRestorePolicyRestore,
	}, checkpoint.SystemGit{}))
	if _, err := os.Stat(filepath.Join(restoredHome, "auth.json")); err == nil {
		t.Fatal("credentials entered the archive")
	}
	if seed := checkpointTestsRestoredSeed(t, restoredRelay); checkpointTestsJSON(t, seed.QueuedPrompts) != checkpointTestsJSON(t, spec.CanonicalSession.QueuedPrompts) {
		t.Fatalf("queued prompts = %+v", seed.QueuedPrompts)
	}
	checkpointTestsCopy(t, filepath.Join(spec.HarnessHome, "auth.json"), filepath.Join(restoredHome, "auth.json"))
	resumed, reply := nativeMuseTurn(t, adapter, muse, restoredHome, filepath.Join(restoredWorkspace, "app"), &sessionID,
		"What exact token did I ask you to remember in the previous turn? Reply only with the token. Do not use tools.")
	if resumed != sessionID {
		t.Fatalf("resumed %s, expected %s", resumed, sessionID)
	}
	if !strings.Contains(reply, token) {
		t.Fatal("native context was not restored")
	}
}

func checkpointTestsCopy(t *testing.T, from, to string) {
	t.Helper()
	data, err := os.ReadFile(from)
	checkpointTestsMust(t, err)
	checkpointTestsMust(t, os.WriteFile(to, data, 0o600))
}

// checkpointTestsFixture is checkpoint_tests::fixture: a Codex session with
// one native rollout and one repository "app" with a base commit and an
// origin, exported to worker/source.hel.zip. It returns the spec and that
// output path.
func checkpointTestsFixture(t *testing.T, temp string) (checkpoint.CheckpointExportSpec, string) {
	t.Helper()
	workerRoot := filepath.Join(temp, "worker")
	checkpointTestsMust(t, os.MkdirAll(workerRoot, 0o755))
	harnessHome := filepath.Join(temp, "codex")
	native := filepath.Join(harnessHome, "sessions/2026/08/09")
	checkpointTestsMust(t, os.MkdirAll(native, 0o755))
	checkpointTestsMust(t, os.WriteFile(filepath.Join(native, "rollout-"+checkpointTestsNative+".jsonl"), []byte("native"), 0o644))
	workspace := filepath.Join(temp, "workspace")
	repository := filepath.Join(workspace, "app")
	checkpointTestsMust(t, os.MkdirAll(repository, 0o755))
	testSupportGit(repository, "init")
	testSupportGit(repository, "config", "user.email", "hel@example.test")
	testSupportGit(repository, "config", "user.name", "Hel Test")
	checkpointTestsMust(t, os.WriteFile(filepath.Join(repository, "README.md"), []byte("hello"), 0o644))
	testSupportGit(repository, "add", ".")
	testSupportGit(repository, "-c", "user.name=Hel Test", "-c", "user.email=hel@example.test", "commit", "-m", "base")
	testSupportGit(repository, "remote", "add", "origin", "https://github.com/example/app.git")
	base := testSupportGit(repository, "rev-parse", "HEAD")
	output := filepath.Join(workerRoot, "source.hel.zip")
	lastActivity := int64(1)
	title := "test"
	return checkpoint.CheckpointExportSpec{
		ProtocolVersion: checkpoint.CheckpointExportProtocolVersion,
		Session: core.SessionManifest{
			ID:              checkpointTestsSession,
			Title:           "test",
			HarnessKind:     core.HarnessKindCodex,
			ProfileID:       "codex-1",
			NativeSessionID: checkpointTestsNative,
			CreatedAt:       "2026-08-09T00:00:00Z",
			CheckpointedAt:  "2026-08-09T00:01:00Z",
			HelVersion:      "0.1.0",
			RelayVersion:    "0.1.0",
			AdapterVersion:  "test",
		},
		Target: core.TargetManifest{
			TemplateID: "local",
			TargetKind: "podman",
			Details:    map[string]string{},
		},
		Bundle: core.BundleManifest{
			ID:                "bundle",
			PrimaryRepository: "app",
		},
		RelayRoot:     workerRoot,
		HarnessHome:   harnessHome,
		WorkspaceRoot: workspace,
		Repositories: []checkpoint.CheckpointRepositorySpec{{
			ID:                  "app",
			RelativeDestination: "app",
			Capture:             checkpoint.CheckpointRepositoryCapture{Mode: checkpoint.CheckpointRepositoryCaptureDeltaFrom, BaseCommit: base},
		}},
		CanonicalSession: core.CanonicalSessionSnapshot{
			EventFrontier:       1,
			EventFrontierDigest: strings.Repeat("a", 64),
			Session: core.CanonicalSessionState{
				Execution:        core.CanonicalExecutionState{State: core.CanonicalExecutionStateIdle},
				LastActivityAtMs: &lastActivity,
				SessionTitle:     &title,
			},
			Transcript: []core.CanonicalTranscriptItem{{
				StableID:        "user-1",
				Position:        1,
				CreatedAtMs:     1,
				LastChangedAtMs: 1,
				Body: core.CanonicalTranscriptBodyUser{
					Content: []json.RawMessage{json.RawMessage(`{"type":"text","text":"hello"}`)},
				},
			}},
			QueuedPrompts: []core.CanonicalQueuedPrompt{{
				CommandID:  "queued-1",
				Kind:       core.CanonicalQueuedCommandKind{Kind: core.CanonicalQueuedCommandKindPrompt},
				Content:    []json.RawMessage{json.RawMessage(`{"type":"text","text":"next"}`)},
				QueuedAtMs: 2,
			}},
		},
		OutputPath: output,
	}, output
}

func checkpointTestsRestoredSeed(t *testing.T, relayRoot string) core.RestoredRelaySeed {
	t.Helper()
	data, err := os.ReadFile(core.RestoredRelaySeedPath(relayRoot))
	checkpointTestsMust(t, err)
	var seed core.RestoredRelaySeed
	checkpointTestsMust(t, json.Unmarshal(data, &seed))
	return seed
}

// Hard-won: 055d8a772 review: recovery of one component must preserve newer parent state and current files.
func TestCheckoutRecoveryPublishesOnlyTheStagedCheckoutAndPreservesANewCurrentDirectory(t *testing.T) {
	temp := t.TempDir()
	source, archivePath := checkpointTestsFixture(t, temp)
	testSupportGit(source.WorkspaceRoot, "clone", "--quiet", "app", "second")
	source.Repositories = append(source.Repositories, checkpoint.CheckpointRepositorySpec{
		ID:                  "second",
		RelativeDestination: "second",
		Capture: checkpoint.CheckpointRepositoryCapture{
			Mode:       checkpoint.CheckpointRepositoryCaptureDeltaFrom,
			BaseCommit: testSupportGit(filepath.Join(source.WorkspaceRoot, "second"), "rev-parse", "HEAD"),
		},
	})
	checkpointTestsMust(t, os.WriteFile(filepath.Join(source.WorkspaceRoot, "second/README.md"), []byte("archived second repository work"), 0o644))
	_, err := checkpoint.ExportCheckpoint(&source)
	checkpointTestsMust(t, err)
	stage := filepath.Join(temp, "checkout-stage")
	checkpointTestsMust(t, os.Mkdir(stage, 0o755))
	testSupportGit(stage, "clone", "--quiet", filepath.Join(source.WorkspaceRoot, "app"), "app")
	testSupportGit(stage, "clone", "--quiet", filepath.Join(source.WorkspaceRoot, "second"), "second")
	parentNative := filepath.Join(temp, "current-native")
	checkpointTestsMust(t, os.Mkdir(parentNative, 0o755))
	checkpointTestsMust(t, os.WriteFile(filepath.Join(parentNative, "sentinel"), []byte("newer native state"), 0o644))
	parentRelay := filepath.Join(temp, "current-relay")
	checkpointTestsMust(t, os.Mkdir(parentRelay, 0o755))
	checkpointTestsMust(t, os.WriteFile(filepath.Join(parentRelay, core.RelayStateFile), []byte("current relay"), 0o644))
	destination := filepath.Join(temp, "checkout-current")
	verified, err := checkpoint.VerifyArchiveStreaming(archivePath)
	checkpointTestsMust(t, err)
	spec := checkpoint.CheckoutRecoverySpec{
		Version:             1,
		CheckpointSha256:    verified.ArchiveSha256,
		StagingRoot:         stage,
		StagedCheckout:      filepath.Join(stage, "app"),
		DestinationCheckout: filepath.Join(destination, "app"),
		AdditionalCheckouts: []checkpoint.CheckoutRecoveryPublication{{
			StagedCheckout:      filepath.Join(stage, "second"),
			DestinationCheckout: filepath.Join(destination, "second"),
		}},
		Restore: checkpoint.CheckpointRestoreSpec{
			ArchivePath:         archivePath,
			WorkspaceRoot:       stage,
			RelayRoot:           parentRelay,
			HarnessHome:         parentNative,
			RestoreRepositories: true,
			RestoreNative:       false,
			QueuePolicy:         checkpoint.QueueRestorePolicyRestore,
		},
	}
	specPath := filepath.Join(temp, "checkout-recovery.json")
	encoded, err := json.Marshal(spec)
	checkpointTestsMust(t, err)
	checkpointTestsMust(t, os.WriteFile(specPath, encoded, 0o644))
	checkpointTestsMust(t, RestoreCheckoutFromSpecFile(specPath))
	if info, err := os.Stat(filepath.Join(destination, "app/.git")); err != nil || !info.IsDir() {
		t.Fatal("the primary checkout was not published")
	}
	for _, staged := range []string{"app", "second"} {
		if _, err := os.Stat(filepath.Join(stage, staged)); err == nil {
			t.Fatalf("staged %s was left behind", staged)
		}
	}
	checkpointTestsExpectFile(t, filepath.Join(destination, "second/README.md"), "archived second repository work")
	checkpointTestsMust(t, os.WriteFile(filepath.Join(destination, "app/current-work"), []byte("new current files"), 0o644))
	// An interrupted caller can retry after publication; it must not replay
	// the archive over the now-current checkout, even without its old
	// staging.
	checkpointTestsMust(t, RestoreCheckoutFromSpecFile(specPath))
	checkpointTestsExpectFile(t, filepath.Join(destination, "app/current-work"), "new current files")
	checkpointTestsExpectFile(t, filepath.Join(parentNative, "sentinel"), "newer native state")
	checkpointTestsExpectFile(t, filepath.Join(parentRelay, core.RelayStateFile), "current relay")
}

// When the managed root survives, Resume restores a whole clone in staging
// and publishes only the project directory. The linked worktrees nested in
// that directory must end up linked to the surviving repository, which
// still holds their registrations, not to the staging clone that is deleted
// afterwards (#2803). A worktree whose registration was pruned keeps its
// files. Another registration of the survivor whose path now holds a
// different repository's worktree, or a clone, is neither rewritten nor
// allowed to fail the recovery. With worktree.useRelativePaths the moved
// links are relative, and staged links Git wrote relative to the staging
// clone are still recognized after the move. HEAD and index stay those of
// the survivor's registration, even when they moved after the checkpoint.
func TestCheckoutRecoveryProjectSubdirectoryWithLinkedWorktrees(t *testing.T) {
	for _, name := range []string{"publish", "retry", "lost race", "pruned", "sibling reused by another repository", "sibling reused by a clone", "relative links", "relative staging links", "survivor advanced"} {
		t.Run(name, func(t *testing.T) {
			temp := t.TempDir()
			source, archivePath := checkpointTestsFixture(t, temp)
			repo := filepath.Join(source.WorkspaceRoot, "app")
			root := filepath.Join(temp, "managed")
			dest := filepath.Join(root, "proj")
			testSupportGit(repo, "worktree", "add", "-b", "managed", root)
			write := func(path, text string) { checkpointTestsMust(t, os.WriteFile(path, []byte(text), 0o644)) }
			commit := func(path string) {
				testSupportGit(path, "-c", "user.name=Test", "-c", "user.email=test@example.org", "commit", "-am", "change")
			}
			checkpointTestsMust(t, os.Mkdir(dest, 0o755))
			write(filepath.Join(dest, "tracked"), "project")
			testSupportGit(root, "add", "proj")
			commit(root)
			nested := []string{"proj/.mj/lanes/a", "proj/.mj/lanes/a/.mj/lanes/b"}
			lane := filepath.Join(root, nested[0])
			testSupportGit(repo, "worktree", "add", "-b", "lane", lane, "managed")
			readme := filepath.Join(lane, "README.md")
			write(readme, "committed")
			commit(lane)
			head := testSupportGit(lane, "rev-parse", "HEAD")
			write(readme, "index")
			testSupportGit(lane, "add", "README.md")
			write(readme, "working")
			write(filepath.Join(lane, "extra"), "extra")
			testSupportGit(repo, "worktree", "add", "--detach", filepath.Join(root, nested[1]))
			source.WorkspaceRoot = root
			source.Repositories[0].RelativeDestination = "proj"
			_, err := checkpoint.ExportCheckpoint(&source)
			checkpointTestsMust(t, err)
			if name == "publish" {
				testSupportGit(repo, "worktree", "lock", "--reason", "kept", filepath.Join(root, nested[1]))
			}
			if name == "relative links" {
				testSupportGit(repo, "config", "worktree.useRelativePaths", "true")
			}
			var advanced string
			if name == "survivor advanced" {
				write(readme, "later")
				commit(lane)
				advanced = testSupportGit(lane, "rev-parse", "HEAD")
				write(filepath.Join(lane, "later"), "staged later")
				testSupportGit(lane, "add", "later")
			}
			sibling := filepath.Join(temp, "sibling")
			var siblingCommon string
			if strings.HasPrefix(name, "sibling") {
				testSupportGit(repo, "worktree", "add", "--detach", sibling)
				checkpointTestsMust(t, os.RemoveAll(sibling))
				other := filepath.Join(temp, "other")
				checkpointTestsMust(t, os.Mkdir(other, 0o755))
				testSupportGit(other, "init", "--quiet")
				testSupportGit(other, "-c", "user.name=Test", "-c", "user.email=test@example.org", "commit", "--quiet", "--allow-empty", "-m", "other")
				if name == "sibling reused by a clone" {
					testSupportGit(temp, "clone", "--quiet", other, sibling)
				} else {
					testSupportGit(other, "worktree", "add", "--detach", sibling)
				}
				siblingCommon = testSupportGit(sibling, "rev-parse", "--path-format=absolute", "--git-common-dir")
			}
			checkpointTestsMust(t, os.RemoveAll(dest))
			if name == "pruned" {
				testSupportGit(repo, "worktree", "prune")
			}
			stage := filepath.Join(temp, ".mj-resume-stage")
			staged := filepath.Join(stage, "managed")
			testSupportGit(temp, "clone", "--quiet", "-b", "managed", repo, staged)
			verified, err := checkpoint.VerifyArchiveStreaming(archivePath)
			checkpointTestsMust(t, err)
			spec := checkpoint.CheckoutRecoverySpec{
				Version:             1,
				CheckpointSha256:    verified.ArchiveSha256,
				StagingRoot:         stage,
				StagedCheckout:      filepath.Join(staged, "proj"),
				DestinationCheckout: dest,
				Restore: checkpoint.CheckpointRestoreSpec{
					ArchivePath:         archivePath,
					WorkspaceRoot:       staged,
					RestoreRepositories: true,
					QueuePolicy:         checkpoint.QueueRestorePolicyRestore,
				},
			}
			specPath := checkpointTestsWriteRecoverySpec(t, temp, spec)
			if name == "retry" || name == "lost race" || name == "relative staging links" {
				checkpointTestsMust(t, checkpoint.RestoreRepositories(archivePath, staged, checkpoint.SystemGit{}))
				if name == "relative staging links" {
					// Git 2.48 and later writes these with worktree.useRelativePaths.
					for _, rel := range nested {
						directory := filepath.Join(staged, rel)
						link, err := os.ReadFile(filepath.Join(directory, ".git"))
						checkpointTestsMust(t, err)
						checkpointTestsWriteRelativeGitFile(t, directory, strings.TrimSpace(strings.TrimPrefix(string(link), "gitdir: ")))
					}
				}
				checkpointTestsMust(t, checkpoint.PrepareCheckoutPublication(checkpoint.SystemGit{}, spec.StagingRoot, spec.StagedCheckout))
				if name == "lost race" {
					checkpointTestsMust(t, os.MkdirAll(lane, 0o755))
					checkpointTestsMust(t, RestoreCheckoutFromSpecFile(specPath))
					if _, err := os.Lstat(filepath.Join(lane, ".git")); !os.IsNotExist(err) {
						t.Fatalf("repaired another directory: %v", err)
					}
					checkpointTestsMust(t, os.RemoveAll(dest))
				}
				checkpointTestsMust(t, os.Rename(spec.StagedCheckout, dest))
				if name == "relative staging links" {
					// An earlier attempt relinked the first lane before it stopped.
					checkpointTestsWriteRelativeGitFile(t, lane, checkpointTestsRegistrationOf(t, repo, lane))
				}
			}
			checkpointTestsMust(t, RestoreCheckoutFromSpecFile(specPath))
			if name == "retry" {
				commit(lane)
				advanced := testSupportGit(lane, "rev-parse", "HEAD")
				checkpointTestsMust(t, RestoreCheckoutFromSpecFile(specPath))
				if testSupportGit(lane, "rev-parse", "HEAD") != advanced {
					t.Fatal("retry lost new commit")
				}
			}
			checkpointTestsMust(t, os.RemoveAll(stage))
			if name == "retry" {
				checkpointTestsMust(t, RestoreCheckoutFromSpecFile(specPath))
			}

			checkpointTestsExpectFile(t, filepath.Join(dest, "tracked"), "project")
			if name == "pruned" {
				checkpointTestsExpectFile(t, readme, "working")
				checkpointTestsExpectFile(t, filepath.Join(lane, "extra"), "extra")
				if strings.Contains(testSupportGit(repo, "worktree", "list", "--porcelain"), "proj/.mj/") {
					t.Fatal("unexpected registration")
				}
				return
			}
			checkpointTestsExpectNestedWorktreesSurvivePrune(t, repo, root, nested)
			common, err := filepath.EvalSymlinks(filepath.Join(repo, ".git"))
			checkpointTestsMust(t, err)
			for _, rel := range nested {
				directory := filepath.Join(root, rel)
				got := testSupportGit(directory, "rev-parse", "--git-common-dir")
				if !filepath.IsAbs(got) {
					got = filepath.Join(directory, got)
				}
				if filepath.Clean(got) != common {
					t.Fatalf("common dir %s, want %s", got, common)
				}
			}
			if name == "retry" {
				return
			}
			if name == "survivor advanced" {
				if testSupportGit(lane, "rev-parse", "HEAD") != advanced ||
					testSupportGit(lane, "branch", "--show-current") != "lane" ||
					testSupportGit(lane, "show", ":later") != "staged later" {
					t.Fatal("recovery replaced the survivor's later HEAD or index")
				}
				checkpointTestsExpectFile(t, readme, "working")
				return
			}
			if testSupportGit(lane, "rev-parse", "HEAD") != head ||
				testSupportGit(lane, "branch", "--show-current") != "lane" ||
				testSupportGit(lane, "show", ":README.md") != "index" ||
				!strings.Contains(testSupportGit(lane, "status", "--porcelain"), "?? extra") {
				t.Fatal("lost nested branch or changes")
			}
			checkpointTestsExpectFile(t, readme, "working")
			checkpointTestsExpectFile(t, filepath.Join(lane, "extra"), "extra")
			if name == "relative links" {
				for _, rel := range nested {
					link, err := os.ReadFile(filepath.Join(root, rel, ".git"))
					checkpointTestsMust(t, err)
					if !strings.HasPrefix(string(link), "gitdir: ../") {
						t.Fatalf("%s links to its registration with %q, want a relative path", rel, link)
					}
				}
			}
			if siblingCommon != "" {
				if got := testSupportGit(sibling, "rev-parse", "--path-format=absolute", "--git-common-dir"); got != siblingCommon {
					t.Fatalf("the reused sibling now belongs to %s, want %s", got, siblingCommon)
				}
			}
			if name != "publish" {
				return
			}
			deep, err := filepath.EvalSymlinks(filepath.Join(root, nested[1]))
			checkpointTestsMust(t, err)
			listed := testSupportGit(repo, "worktree", "list", "--porcelain")
			// Git for Windows lists forward slashes, so the path is compared
			// cleaned, as checkpointTestsExpectNestedWorktreesSurvivePrune does.
			if !slices.ContainsFunc(strings.Split(listed, "\n\n"), func(entry string) bool {
				lines := strings.Split(strings.ReplaceAll(entry, "\r", ""), "\n")
				path, ok := strings.CutPrefix(lines[0], "worktree ")
				return ok && filepath.Clean(path) == filepath.Clean(deep) && slices.Contains(lines, "locked kept")
			}) {
				t.Fatalf("the locked nested worktree lost its lock:\n%s", listed)
			}
		})
	}
}

// checkpointTestsWriteRelativeGitFile points directory's `.git` file at
// admin with a path relative to directory, as Git does with
// worktree.useRelativePaths.
func checkpointTestsWriteRelativeGitFile(t *testing.T, directory string, admin string) {
	t.Helper()
	from, err := filepath.EvalSymlinks(directory)
	checkpointTestsMust(t, err)
	to, err := filepath.EvalSymlinks(admin)
	checkpointTestsMust(t, err)
	relative, err := filepath.Rel(from, to)
	checkpointTestsMust(t, err)
	checkpointTestsMust(t, os.WriteFile(filepath.Join(directory, ".git"), []byte("gitdir: "+filepath.ToSlash(relative)+"\n"), 0o644))
}

// checkpointTestsRegistrationOf is repository's administrative directory
// for its linked worktree at directory.
func checkpointTestsRegistrationOf(t *testing.T, repository string, directory string) string {
	t.Helper()
	want, err := filepath.EvalSymlinks(directory)
	checkpointTestsMust(t, err)
	admins, err := filepath.Glob(filepath.Join(repository, ".git", "worktrees", "*"))
	checkpointTestsMust(t, err)
	var found string
	for _, admin := range admins {
		named, err := os.ReadFile(filepath.Join(admin, "gitdir"))
		checkpointTestsMust(t, err)
		path := strings.TrimSpace(string(named))
		if !filepath.IsAbs(path) {
			path = filepath.Join(admin, path)
		}
		if got, err := filepath.EvalSymlinks(filepath.Dir(path)); err == nil && core.HostPathEqual(got, want) {
			if found != "" {
				t.Fatalf("%s registered twice at %s and %s", directory, found, admin)
			}
			found = admin
		}
	}
	if found == "" {
		t.Fatalf("%s has no registration for %s", repository, directory)
	}
	return found
}

// A missing linked root leaves nested registrations in the source repository.
// Duplicates let Git prune the live registrations after recovery (#3133).
func TestCheckoutRecoveryOfAMissingLinkedRootReplacesTheRegistrationsOfItsNestedWorktrees(t *testing.T) {
	for _, name := range []string{"plain", "locked", "relative backlink", "origin delta", "submodules"} {
		t.Run(name, func(t *testing.T) {
			temp := core.ShortTempDir(t)
			source, archivePath := checkpointTestsFixture(t, temp)
			repo := filepath.Join(source.WorkspaceRoot, "app")
			worktrees := filepath.Join(repo, ".mj", "worktrees")
			root := filepath.Join(worktrees, checkpointTestsSession)
			testSupportGit(repo, "worktree", "add", "-b", "managed", root)
			if name == "origin delta" {
				origin := filepath.Join(temp, "origin.git")
				testSupportGit(repo, "clone", "--bare", ".", origin)
				testSupportGit(repo, "remote", "set-url", "origin", origin)
				checkpointTestsMust(t, checkpoint.RecordLaunchIfAbsent(checkpoint.SystemGit{}, root, source.Session.ID))
				source.Repositories[0].Capture = checkpoint.CheckpointRepositoryCapture{Mode: checkpoint.CheckpointRepositoryCaptureOriginDeltaRaw}
				source.ProtocolVersion = checkpoint.CheckpointRepositoryCaptureExportProtocolVersion(source.Repositories)
			}
			other := filepath.Join(worktrees, "other-session")
			testSupportGit(repo, "worktree", "add", "-b", "other", other)
			nested := []string{".mj/lanes/a", ".mj/lanes/a/.mj/lanes/b"}
			a, b := filepath.Join(root, nested[0]), filepath.Join(root, nested[1])
			testSupportGit(root, "worktree", "add", "-b", "lane", a)
			testSupportGit(root, "worktree", "add", "--detach", b)
			checkpointTestsMust(t, os.WriteFile(filepath.Join(b, "README.md"), []byte("nested work"), 0o644))
			if name == "locked" {
				testSupportGit(repo, "worktree", "lock", "--reason", "kept", a)
			}
			source.WorkspaceRoot = worktrees
			source.Repositories[0].RelativeDestination = checkpointTestsSession
			_, err := checkpoint.ExportCheckpoint(&source)
			checkpointTestsMust(t, err)

			rootAdmin := checkpointTestsRegistrationOf(t, repo, root)
			otherAdmin := checkpointTestsRegistrationOf(t, repo, other)
			admin := checkpointTestsRegistrationOf(t, repo, a)
			deepAdmin := checkpointTestsRegistrationOf(t, repo, b)
			var lateAdmin, commit string
			switch name {
			case "plain":
				testSupportGit(b, "add", "README.md")
				testSupportGit(b, "commit", "-m", "after checkpoint")
				commit = testSupportGit(b, "rev-parse", "HEAD")
				late := filepath.Join(root, ".mj/lanes/late")
				testSupportGit(root, "worktree", "add", "--detach", late)
				lateAdmin = checkpointTestsRegistrationOf(t, repo, late)
			case "relative backlink":
				// A relative backlink in the surviving registration, as Git 2.48 writes.
				resolved, err := filepath.EvalSymlinks(admin)
				checkpointTestsMust(t, err)
				target, err := filepath.EvalSymlinks(filepath.Join(a, ".git"))
				checkpointTestsMust(t, err)
				rel, err := filepath.Rel(resolved, target)
				checkpointTestsMust(t, err)
				checkpointTestsMust(t, os.WriteFile(filepath.Join(admin, "gitdir"), []byte(filepath.ToSlash(rel)+"\n"), 0o644))
			}

			checkpointTestsMust(t, os.RemoveAll(root))
			// The controller (unregisterMissingWorktree) removes only the root's own registration.
			checkpointTestsMust(t, os.RemoveAll(rootAdmin))
			// The deeper registration is refused after the first one matched, which
			// must then still be there.
			modules := filepath.Join(deepAdmin, "modules")
			if name == "submodules" {
				checkpointTestsMust(t, os.Mkdir(modules, 0o755))
			}
			stage := filepath.Join(worktrees, ".mj-resume-"+checkpointTestsSession+"-operation")
			staged := filepath.Join(stage, checkpointTestsSession)
			testSupportGit(repo, "worktree", "add", "--", staged, "managed")
			verified, err := checkpoint.VerifyArchiveStreaming(archivePath)
			checkpointTestsMust(t, err)
			specPath := checkpointTestsWriteRecoverySpec(t, temp, checkpoint.CheckoutRecoverySpec{
				Version:             1,
				CheckpointSha256:    verified.ArchiveSha256,
				StagingRoot:         stage,
				StagedCheckout:      staged,
				DestinationCheckout: root,
				Restore: checkpoint.CheckpointRestoreSpec{
					ArchivePath:         archivePath,
					WorkspaceRoot:       stage,
					RestoreRepositories: true,
					QueuePolicy:         checkpoint.QueueRestorePolicyRestore,
				},
			})

			err = RestoreCheckoutFromSpecFile(specPath)
			if name == "submodules" {
				if err == nil || !strings.Contains(err.Error(), modules) {
					t.Fatalf("expected recovery error naming %s, got %v", modules, err)
				}
				_, err = os.Stat(filepath.Join(admin, "gitdir"))
				checkpointTestsMust(t, err)
				_, err = os.Stat(modules)
				checkpointTestsMust(t, err)
				if _, err := os.Lstat(root); !os.IsNotExist(err) {
					t.Fatalf("expected missing destination, got %v", err)
				}
				// The user removes it, as the error says, and resumes again.
				checkpointTestsMust(t, os.RemoveAll(deepAdmin))
				err = RestoreCheckoutFromSpecFile(specPath)
			}
			checkpointTestsMust(t, err)
			admin = checkpointTestsRegistrationOf(t, repo, a)
			checkpointTestsRegistrationOf(t, repo, b)
			if head := testSupportGit(a, "symbolic-ref", "HEAD"); head != "refs/heads/lane" {
				t.Fatalf("restored lane HEAD = %s", head)
			}
			checkpointTestsExpectFile(t, filepath.Join(b, "README.md"), "nested work")
			switch name {
			case "plain":
				ref := "refs/mj/recovery/" + checkpointTestsSession + "/" + commit
				if got := testSupportGit(repo, "rev-parse", "--verify", ref); got != commit {
					t.Fatalf("%s = %s, want %s", ref, got, commit)
				}
				// Recovery leaves this prunable registration outside the snapshot alone.
				_, err := os.Stat(filepath.Join(lateAdmin, "gitdir"))
				checkpointTestsMust(t, err)
				checkpointTestsMust(t, os.RemoveAll(lateAdmin))
			case "locked":
				reason, err := os.ReadFile(filepath.Join(admin, "locked"))
				checkpointTestsMust(t, err)
				if strings.TrimSpace(string(reason)) != "kept" {
					t.Fatalf("lock reason = %q", reason)
				}
			}
			checkpointTestsExpectNestedWorktreesSurvivePrune(t, repo, root, nested)
			if got := checkpointTestsRegistrationOf(t, repo, other); got != otherAdmin {
				t.Fatalf("other session registration changed from %s to %s", otherAdmin, got)
			}
			resolved, err := filepath.EvalSymlinks(other)
			checkpointTestsMust(t, err)
			if got := testSupportGit(other, "rev-parse", "--show-toplevel"); filepath.Clean(got) != resolved {
				t.Fatalf("other session resolves to %s, want %s", got, resolved)
			}
		})
	}
}

// Linked worktrees inside a recovered checkout are restored in staging and
// must be registered at the published path, or `git worktree prune` deletes
// their registrations (#2732). This covers clones, whose nested worktrees'
// own `.git` files also name the staging clone, at two depths and under a
// name that reads as an option.
func TestCheckoutRecoveryRegistersNestedLinkedWorktreesAtThePublishedPath(t *testing.T) {
	temp := t.TempDir()
	source, archivePath := checkpointTestsFixture(t, temp)
	app := filepath.Join(source.WorkspaceRoot, "app")
	nested := []string{".mj/lanes/a", ".mj/lanes/a/.mj/lanes/-b c"}
	testSupportGit(app, "worktree", "add", "--detach", "--", filepath.Join(app, nested[0]))
	testSupportGit(app, "worktree", "add", "--detach", "--", filepath.Join(app, nested[1]))
	checkpointTestsMust(t, os.WriteFile(filepath.Join(app, nested[1], "work"), []byte("nested work"), 0o644))
	_, err := checkpoint.ExportCheckpoint(&source)
	checkpointTestsMust(t, err)
	stage := filepath.Join(temp, ".mj-resume-stage")
	checkpointTestsMust(t, os.Mkdir(stage, 0o755))
	testSupportGit(stage, "clone", "--quiet", app, "app")
	destination := filepath.Join(temp, "checkout-current", "app")
	verified, err := checkpoint.VerifyArchiveStreaming(archivePath)
	checkpointTestsMust(t, err)
	specPath := checkpointTestsWriteRecoverySpec(t, temp, checkpoint.CheckoutRecoverySpec{
		Version:             1,
		CheckpointSha256:    verified.ArchiveSha256,
		StagingRoot:         stage,
		StagedCheckout:      filepath.Join(stage, "app"),
		DestinationCheckout: destination,
		Restore: checkpoint.CheckpointRestoreSpec{
			ArchivePath:         archivePath,
			WorkspaceRoot:       stage,
			RelayRoot:           filepath.Join(temp, "current-relay"),
			HarnessHome:         filepath.Join(temp, "current-native"),
			RestoreRepositories: true,
			QueuePolicy:         checkpoint.QueueRestorePolicyRestore,
		},
	})
	checkpointTestsMust(t, RestoreCheckoutFromSpecFile(specPath))
	checkpointTestsExpectFile(t, filepath.Join(destination, nested[1], "work"), "nested work")
	checkpointTestsExpectNestedWorktreesSurvivePrune(t, destination, destination, nested)
}

// A Resume interrupted after publishing a managed linked worktree, but
// before repairing it, is retried with the staged checkout gone. The retry
// must still register the checkout and the worktrees nested in it, which
// share the source repository's registrations, at the published path
// (#2732).
func TestCheckoutRecoveryRetryRegistersNestedLinkedWorktreesAfterAnInterruptedPublication(t *testing.T) {
	temp := core.ShortTempDir(t)
	source := filepath.Join(temp, "source")
	checkpointTestsMust(t, os.Mkdir(source, 0o755))
	testSupportGit(source, "init", "--quiet")
	testSupportGit(source, "-c", "user.name=Hel Test", "-c", "user.email=hel@example.test", "commit", "--quiet", "--allow-empty", "-m", "base")
	stage := filepath.Join(source, ".mj/worktrees", ".mj-resume-"+checkpointTestsSession+"-operation")
	staged := filepath.Join(stage, checkpointTestsSession)
	testSupportGit(source, "worktree", "add", "--quiet", "--detach", "--", staged)
	nested := []string{".mj/lanes/a", ".mj/lanes/a/.mj/lanes/-b c"}
	testSupportGit(staged, "worktree", "add", "--quiet", "--detach", "--", filepath.Join(staged, nested[0]))
	testSupportGit(staged, "worktree", "add", "--quiet", "--detach", "--", filepath.Join(staged, nested[1]))
	destination := filepath.Join(source, ".mj/worktrees", checkpointTestsSession)
	// The interrupted attempt restored, recorded the publication and renamed;
	// staging is removed only after the worker succeeds.
	identity := strings.Repeat("a", 64)
	checkpointTestsMust(t, os.WriteFile(filepath.Join(stage, ".mj-checkouts-restored"), []byte(identity), 0o644))
	checkpointTestsMust(t, checkpoint.PrepareCheckoutPublication(checkpoint.SystemGit{}, filepath.Dir(staged), staged))
	checkpointTestsMust(t, os.Rename(staged, destination))
	specPath := checkpointTestsWriteRecoverySpec(t, temp, checkpoint.CheckoutRecoverySpec{
		Version:             1,
		CheckpointSha256:    identity,
		StagingRoot:         stage,
		StagedCheckout:      staged,
		DestinationCheckout: destination,
		Restore: checkpoint.CheckpointRestoreSpec{
			ArchivePath:         filepath.Join(temp, "gone.hel.zip"),
			WorkspaceRoot:       stage,
			RelayRoot:           filepath.Join(temp, "relay"),
			HarnessHome:         filepath.Join(temp, "native"),
			RestoreRepositories: true,
			QueuePolicy:         checkpoint.QueueRestorePolicyRestore,
		},
	})
	checkpointTestsMust(t, RestoreCheckoutFromSpecFile(specPath))
	checkpointTestsExpectNestedWorktreesSurvivePrune(t, source, destination, nested)
	// A second retry finds nothing left to repair.
	checkpointTestsMust(t, RestoreCheckoutFromSpecFile(specPath))
	checkpointTestsExpectNestedWorktreesSurvivePrune(t, source, destination, nested)
}

// With `worktree.useRelativePaths`, a linked worktree's `.git` file names
// its Git directory in the source repository relative to itself. Recovery
// restores a managed linked worktree, and the worktrees nested in it, one
// directory deeper than the path it publishes them at, so the rename breaks
// those links and Git cannot find the repository from the published path.
// Between the rename and the repair, another `git worktree repair` in the
// repository, such as another session's recovery, rewrites the links of
// every worktree it can still find, and a retry after an interruption there
// must still register everything at the published path (#2804).
func TestCheckoutRecoveryRegistersALinkedWorktreeWithRelativeLinksAfterAnInterruptedPublication(t *testing.T) {
	temp := core.ShortTempDir(t)
	source := filepath.Join(temp, "source")
	checkpointTestsMust(t, os.Mkdir(source, 0o755))
	testSupportGit(source, "init", "--quiet")
	// Git 2.48 and newer then write relative links both ways; older Git
	// ignores the setting, and the `.git` files are written below.
	testSupportGit(source, "config", "worktree.useRelativePaths", "true")
	testSupportGit(source, "-c", "user.name=Hel Test", "-c", "user.email=hel@example.test", "commit", "--quiet", "--allow-empty", "-m", "base")
	stage := filepath.Join(source, ".mj/worktrees", ".mj-resume-"+checkpointTestsSession+"-operation")
	staged := filepath.Join(stage, checkpointTestsSession)
	testSupportGit(source, "worktree", "add", "--quiet", "--detach", "--", staged)
	nested := []string{".mj/lanes/a", ".mj/lanes/a/.mj/lanes/-b c"}
	for _, relative := range append([]string{""}, nested...) {
		directory := filepath.Join(staged, relative)
		if relative != "" {
			testSupportGit(staged, "worktree", "add", "--quiet", "--detach", "--", directory)
		}
		resolved, err := filepath.EvalSymlinks(directory)
		checkpointTestsMust(t, err)
		pointer, err := filepath.Rel(resolved, testSupportGit(directory, "rev-parse", "--absolute-git-dir"))
		checkpointTestsMust(t, err)
		checkpointTestsMust(t, os.WriteFile(filepath.Join(directory, ".git"), []byte("gitdir: "+filepath.ToSlash(pointer)+"\n"), 0o644))
	}
	destination := filepath.Join(source, ".mj/worktrees", checkpointTestsSession)
	identity := strings.Repeat("a", 64)
	checkpointTestsMust(t, os.WriteFile(filepath.Join(stage, ".mj-checkouts-restored"), []byte(identity), 0o644))
	checkpointTestsMust(t, checkpoint.PrepareCheckoutPublication(checkpoint.SystemGit{}, filepath.Dir(staged), staged))
	testSupportGit(source, "worktree", "repair")
	checkpointTestsMust(t, os.Rename(staged, destination))
	testSupportGit(source, "worktree", "repair")
	specPath := checkpointTestsWriteRecoverySpec(t, temp, checkpoint.CheckoutRecoverySpec{
		Version:             1,
		CheckpointSha256:    identity,
		StagingRoot:         stage,
		StagedCheckout:      staged,
		DestinationCheckout: destination,
		Restore: checkpoint.CheckpointRestoreSpec{
			ArchivePath:         filepath.Join(temp, "gone.hel.zip"),
			WorkspaceRoot:       stage,
			RelayRoot:           filepath.Join(temp, "relay"),
			HarnessHome:         filepath.Join(temp, "native"),
			RestoreRepositories: true,
			QueuePolicy:         checkpoint.QueueRestorePolicyRestore,
		},
	})
	checkpointTestsMust(t, RestoreCheckoutFromSpecFile(specPath))
	checkpointTestsExpectNestedWorktreesSurvivePrune(t, source, destination, nested)
}

// With relative links, the published root's `.git` file, read one directory
// shallower than where it was written, can name another repository's
// registration of the same name, and Git then reads that repository. The
// publication must still be finished from the repository that holds this
// recovery's record, leave the other repository alone, and stay finished on
// a retry, also one interrupted before the record was removed, and also when
// the relinked pointer, read from staged's old place, leads to a registration
// of a third checkout with a pending publication of its own, even one whose
// backlink is damaged. The same holds
// when the other registration has a pending publication of its own, and
// after an attempt interrupted between rewriting the root's backlink and
// rewriting its `.git` file.
func TestFinishCheckoutPublicationRepairsFromTheRecordedRepositoryWhenARelativeLinkNamesAnother(t *testing.T) {
	for _, test := range []struct {
		name                        string
		otherRecorded, halfRelinked bool
	}{
		{name: "other repository unrecorded"},
		{name: "other repository recorded", otherRecorded: true},
		{name: "backlink already relinked", halfRelinked: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			temp, err := filepath.EvalSymlinks(core.ShortTempDir(t))
			checkpointTestsMust(t, err)
			commit := []string{"-c", "user.name=Hel Test", "-c", "user.email=hel@example.test", "commit", "--quiet", "--allow-empty", "-m", "base"}
			outer := filepath.Join(temp, "outer")
			source := filepath.Join(outer, "source")
			for _, repository := range []string{outer, source} {
				checkpointTestsMust(t, os.Mkdir(repository, 0o755))
				testSupportGit(repository, "init", "--quiet")
				testSupportGit(repository, commit...)
			}
			testSupportGit(source, "config", "worktree.useRelativePaths", "true")
			stage := filepath.Join(source, ".mj/worktrees", ".mj-resume-"+checkpointTestsSession+"-operation")
			staged := filepath.Join(stage, checkpointTestsSession)
			testSupportGit(source, "worktree", "add", "--quiet", "--detach", "--", staged)
			nested := []string{".mj/lanes/a"}
			for _, relative := range append([]string{""}, nested...) {
				directory := filepath.Join(staged, relative)
				if relative != "" {
					testSupportGit(staged, "worktree", "add", "--quiet", "--detach", "--", directory)
				}
				pointer, err := filepath.Rel(directory, testSupportGit(directory, "rev-parse", "--absolute-git-dir"))
				checkpointTestsMust(t, err)
				checkpointTestsMust(t, os.WriteFile(filepath.Join(directory, ".git"), []byte("gitdir: "+filepath.ToSlash(pointer)+"\n"), 0o644))
			}
			// From the published path, the root's link leads to the outer
			// repository's registration of a worktree of the same name.
			other := filepath.Join(outer, "elsewhere", checkpointTestsSession)
			testSupportGit(outer, "worktree", "add", "--quiet", "--detach", "--", other)
			otherAdmin := testSupportGit(other, "rev-parse", "--absolute-git-dir")
			otherGitFile, err := os.ReadFile(filepath.Join(other, ".git"))
			checkpointTestsMust(t, err)
			otherBacklink, err := os.ReadFile(filepath.Join(otherAdmin, "gitdir"))
			checkpointTestsMust(t, err)
			checkpointTestsMust(t, checkpoint.PrepareCheckoutPublication(checkpoint.SystemGit{}, stage, staged))
			record := filepath.Join(testSupportGit(staged, "rev-parse", "--absolute-git-dir"), "mj-publication-worktrees")
			recorded, err := os.ReadFile(record)
			checkpointTestsMust(t, err)
			otherRecord := filepath.Join(otherAdmin, "mj-publication-worktrees")
			if test.otherRecorded {
				checkpointTestsMust(t, os.WriteFile(otherRecord, nil, 0o644))
			}
			destination := filepath.Join(source, ".mj/worktrees", checkpointTestsSession)
			checkpointTestsMust(t, os.Rename(staged, destination))
			if found := testSupportGit(destination, "rev-parse", "--absolute-git-dir"); found != otherAdmin {
				t.Fatalf("the published root's link leads to %s, not the other registration %s", found, otherAdmin)
			}
			if test.halfRelinked {
				// The relink writes the backlink before the `.git` file.
				checkpointTestsMust(t, os.WriteFile(filepath.Join(filepath.Dir(record), "gitdir"), []byte(filepath.ToSlash(filepath.Join(destination, ".git"))+"\n"), 0o644))
			}

			err = checkpoint.FinishCheckoutPublication(checkpoint.SystemGit{}, stage, staged, destination)
			for path, contents := range map[string][]byte{filepath.Join(other, ".git"): otherGitFile, filepath.Join(otherAdmin, "gitdir"): otherBacklink} {
				if current, readErr := os.ReadFile(path); readErr != nil || !bytes.Equal(current, contents) {
					t.Fatalf("the other repository's %s changed to %q: %v", path, current, readErr)
				}
			}
			checkpointTestsMust(t, err)
			if _, err := os.Lstat(otherRecord); test.otherRecorded != (err == nil) {
				t.Fatalf("the other repository's record %s: %v", otherRecord, err)
			}
			if _, err := os.Lstat(record); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("publication record %s was not removed: %v", record, err)
			}
			checkpointTestsExpectNestedWorktreesSurvivePrune(t, source, destination, nested)
			// The relinked root's pointer, read from staged's old place, now
			// leads to a registration of another checkout whose publication
			// is still pending.
			relinked, err := os.ReadFile(filepath.Join(destination, ".git"))
			checkpointTestsMust(t, err)
			pointer, found := strings.CutPrefix(strings.TrimSpace(string(relinked)), "gitdir: ")
			pending := filepath.Join(source, ".mj")
			pendingAdmin := filepath.Join(pending, ".git/worktrees", checkpointTestsSession)
			if !found || filepath.Join(staged, filepath.FromSlash(pointer)) != pendingAdmin {
				t.Fatalf("the relinked root's link %q does not lead to %s from staged's old place", relinked, pendingAdmin)
			}
			testSupportGit(pending, "init", "--quiet")
			testSupportGit(pending, commit...)
			testSupportGit(pending, "worktree", "add", "--quiet", "--detach", "--", filepath.Join(temp, "pending", checkpointTestsSession))
			pendingRecord := filepath.Join(pendingAdmin, "mj-publication-worktrees")
			checkpointTestsMust(t, os.WriteFile(pendingRecord, nil, 0o644))
			pendingBacklink, err := os.ReadFile(filepath.Join(pendingAdmin, "gitdir"))
			checkpointTestsMust(t, err)
			// A retry finds nothing left to repair, and one interrupted
			// before the record was removed finishes the removal.
			checkpointTestsMust(t, checkpoint.FinishCheckoutPublication(checkpoint.SystemGit{}, stage, staged, destination))
			checkpointTestsMust(t, os.WriteFile(record, recorded, 0o644))
			checkpointTestsMust(t, checkpoint.FinishCheckoutPublication(checkpoint.SystemGit{}, stage, staged, destination))
			if _, err := os.Lstat(record); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("publication record %s was not removed on retry: %v", record, err)
			}
			checkpointTestsExpectNestedWorktreesSurvivePrune(t, source, destination, nested)
			if _, err := os.Lstat(pendingRecord); err != nil {
				t.Fatalf("the pending publication's record %s was not kept: %v", pendingRecord, err)
			}
			if current, err := os.ReadFile(filepath.Join(pendingAdmin, "gitdir")); err != nil || !bytes.Equal(current, pendingBacklink) {
				t.Fatalf("the pending registration's backlink changed to %q: %v", current, err)
			}
			// A damaged backlink there does not stop a retry either.
			damaged := []byte("not a backlink\n")
			checkpointTestsMust(t, os.WriteFile(filepath.Join(pendingAdmin, "gitdir"), damaged, 0o644))
			checkpointTestsMust(t, checkpoint.FinishCheckoutPublication(checkpoint.SystemGit{}, stage, staged, destination))
			checkpointTestsExpectNestedWorktreesSurvivePrune(t, source, destination, nested)
			if current, err := os.ReadFile(filepath.Join(pendingAdmin, "gitdir")); err != nil || !bytes.Equal(current, damaged) {
				t.Fatalf("the pending registration's backlink changed to %q: %v", current, err)
			}
		})
	}
}

// Recovery publishes the missing checkouts of a bundle and leaves a
// destination that was already there alone, even one Git cannot read, such
// as a broken checkout or one that `safe.directory` refuses.
func TestCheckoutRecoveryLeavesAnExistingDestinationItCannotReadAlone(t *testing.T) {
	temp := t.TempDir()
	source, archivePath := checkpointTestsFixture(t, temp)
	app := filepath.Join(source.WorkspaceRoot, "app")
	stage := filepath.Join(temp, ".mj-resume-stage")
	checkpointTestsMust(t, os.Mkdir(stage, 0o755))
	testSupportGit(stage, "clone", "--quiet", app, "app")
	testSupportGit(stage, "clone", "--quiet", app, "second")
	destination := filepath.Join(temp, "checkout-current")
	existing := filepath.Join(destination, "second")
	checkpointTestsMust(t, os.MkdirAll(filepath.Join(existing, ".git"), 0o755))
	_, err := checkpoint.ExportCheckpoint(&source)
	checkpointTestsMust(t, err)
	verified, err := checkpoint.VerifyArchiveStreaming(archivePath)
	checkpointTestsMust(t, err)
	specPath := checkpointTestsWriteRecoverySpec(t, temp, checkpoint.CheckoutRecoverySpec{
		Version:             1,
		CheckpointSha256:    verified.ArchiveSha256,
		StagingRoot:         stage,
		StagedCheckout:      filepath.Join(stage, "app"),
		DestinationCheckout: filepath.Join(destination, "app"),
		AdditionalCheckouts: []checkpoint.CheckoutRecoveryPublication{{
			StagedCheckout:      filepath.Join(stage, "second"),
			DestinationCheckout: existing,
		}},
		Restore: checkpoint.CheckpointRestoreSpec{
			ArchivePath:         archivePath,
			WorkspaceRoot:       stage,
			RelayRoot:           filepath.Join(temp, "current-relay"),
			HarnessHome:         filepath.Join(temp, "current-native"),
			RestoreRepositories: true,
			QueuePolicy:         checkpoint.QueueRestorePolicyRestore,
		},
	})
	checkpointTestsMust(t, RestoreCheckoutFromSpecFile(specPath))
	if info, err := os.Stat(filepath.Join(destination, "app/.git")); err != nil || !info.IsDir() {
		t.Fatal("the missing checkout was not published")
	}
	if entries, err := os.ReadDir(filepath.Join(existing, ".git")); err != nil || len(entries) != 0 {
		t.Fatalf("the existing destination was changed: %v %v", entries, err)
	}
}

// A published directory without its own `.git`, such as a project
// subdirectory, moved no repository, and finishing its publication must not
// fail or query a repository above it.
func TestFinishCheckoutPublicationLeavesADirectoryWithoutItsOwnGitAlone(t *testing.T) {
	plain := filepath.Join(t.TempDir(), "plain")
	checkpointTestsMust(t, os.Mkdir(plain, 0o755))
	checkpointTestsMust(t, checkpoint.FinishCheckoutPublication(checkpoint.SystemGit{}, filepath.Dir(plain), filepath.Join(filepath.Dir(plain), "staged"), plain))
}

// A published linked worktree whose `.git` file Git cannot follow, and
// whose Git directory holds no publication record from this recovery, must
// fail recovery visibly rather than finish without its repair.
func TestFinishCheckoutPublicationReportsALinkedWorktreeGitCannotRead(t *testing.T) {
	checkout := filepath.Join(t.TempDir(), "checkout")
	checkpointTestsMust(t, os.Mkdir(checkout, 0o755))
	checkpointTestsMust(t, os.WriteFile(filepath.Join(checkout, ".git"), []byte("gitdir: ../gone/.git/worktrees/checkout\n"), 0o644))
	if err := checkpoint.FinishCheckoutPublication(checkpoint.SystemGit{}, filepath.Dir(checkout), filepath.Join(filepath.Dir(checkout), "staged"), checkout); err == nil {
		t.Fatal("finishing a linked worktree Git cannot read succeeded")
	}
}

// A Resume interrupted after recording a publication but before the rename
// is retried after another process created the destination. The record
// stayed with the staged checkout, so the retry must leave that destination
// alone, even one Git cannot read, and still succeed.
func TestCheckoutRecoveryRetryLeavesADestinationCreatedBeforeTheRenameAlone(t *testing.T) {
	temp := t.TempDir()
	source, _ := checkpointTestsFixture(t, temp)
	app := filepath.Join(source.WorkspaceRoot, "app")
	stage := filepath.Join(temp, ".mj-resume-stage")
	checkpointTestsMust(t, os.Mkdir(stage, 0o755))
	testSupportGit(stage, "clone", "--quiet", app, "app")
	staged := filepath.Join(stage, "app")
	testSupportGit(staged, "worktree", "add", "--quiet", "--detach", "--", filepath.Join(staged, ".mj/lanes/a"))
	identity := strings.Repeat("a", 64)
	checkpointTestsMust(t, os.WriteFile(filepath.Join(stage, ".mj-checkouts-restored"), []byte(identity), 0o644))
	checkpointTestsMust(t, checkpoint.PrepareCheckoutPublication(checkpoint.SystemGit{}, filepath.Dir(staged), staged))
	foreign := filepath.Join(temp, "checkout-current", "app")
	checkpointTestsMust(t, os.MkdirAll(filepath.Join(foreign, ".git"), 0o755))
	specPath := checkpointTestsWriteRecoverySpec(t, temp, checkpoint.CheckoutRecoverySpec{
		Version:             1,
		CheckpointSha256:    identity,
		StagingRoot:         stage,
		StagedCheckout:      staged,
		DestinationCheckout: foreign,
		Restore: checkpoint.CheckpointRestoreSpec{
			ArchivePath:         filepath.Join(temp, "gone.hel.zip"),
			WorkspaceRoot:       stage,
			RelayRoot:           filepath.Join(temp, "relay"),
			HarnessHome:         filepath.Join(temp, "native"),
			RestoreRepositories: true,
			QueuePolicy:         checkpoint.QueueRestorePolicyRestore,
		},
	})
	checkpointTestsMust(t, RestoreCheckoutFromSpecFile(specPath))
	if entries, err := os.ReadDir(filepath.Join(foreign, ".git")); err != nil || len(entries) != 0 {
		t.Fatalf("the destination created before the rename was changed: %v %v", entries, err)
	}
}

// A bundle Resume interrupted after publishing one clone, but before
// repairing it, is retried while another checkout is still missing. The
// controller clones every repository missing from staging again, so the
// published clone has a staged copy once more; the retry must still repair
// the worktrees nested in the published clone (#2732).
func TestCheckoutRecoveryRetryRepairsAPublishedCloneWhoseStagedCopyWasClonedAgain(t *testing.T) {
	temp := t.TempDir()
	source, _ := checkpointTestsFixture(t, temp)
	app := filepath.Join(source.WorkspaceRoot, "app")
	stage := filepath.Join(temp, ".mj-resume-stage")
	checkpointTestsMust(t, os.Mkdir(stage, 0o755))
	testSupportGit(stage, "clone", "--quiet", app, "app")
	staged := filepath.Join(stage, "app")
	nested := []string{".mj/lanes/a", ".mj/lanes/a/.mj/lanes/-b c"}
	testSupportGit(staged, "worktree", "add", "--quiet", "--detach", "--", filepath.Join(staged, nested[0]))
	testSupportGit(staged, "worktree", "add", "--quiet", "--detach", "--", filepath.Join(staged, nested[1]))
	identity := strings.Repeat("a", 64)
	checkpointTestsMust(t, os.WriteFile(filepath.Join(stage, ".mj-checkouts-restored"), []byte(identity), 0o644))
	checkpointTestsMust(t, checkpoint.PrepareCheckoutPublication(checkpoint.SystemGit{}, filepath.Dir(staged), staged))
	destination := filepath.Join(temp, "checkout-current")
	checkpointTestsMust(t, os.Mkdir(destination, 0o755))
	checkpointTestsMust(t, os.Rename(staged, filepath.Join(destination, "app")))
	testSupportGit(stage, "clone", "--quiet", app, "app")
	testSupportGit(stage, "clone", "--quiet", app, "second")
	specPath := checkpointTestsWriteRecoverySpec(t, temp, checkpoint.CheckoutRecoverySpec{
		Version:             1,
		CheckpointSha256:    identity,
		StagingRoot:         stage,
		StagedCheckout:      staged,
		DestinationCheckout: filepath.Join(destination, "app"),
		AdditionalCheckouts: []checkpoint.CheckoutRecoveryPublication{{
			StagedCheckout:      filepath.Join(stage, "second"),
			DestinationCheckout: filepath.Join(destination, "second"),
		}},
		Restore: checkpoint.CheckpointRestoreSpec{
			ArchivePath:         filepath.Join(temp, "gone.hel.zip"),
			WorkspaceRoot:       stage,
			RelayRoot:           filepath.Join(temp, "relay"),
			HarnessHome:         filepath.Join(temp, "native"),
			RestoreRepositories: true,
			QueuePolicy:         checkpoint.QueueRestorePolicyRestore,
		},
	})
	checkpointTestsMust(t, RestoreCheckoutFromSpecFile(specPath))
	if info, err := os.Stat(filepath.Join(destination, "second/.git")); err != nil || !info.IsDir() {
		t.Fatal("the missing checkout was not published")
	}
	checkpointTestsExpectNestedWorktreesSurvivePrune(t, filepath.Join(destination, "app"), filepath.Join(destination, "app"), nested)
}

func checkpointTestsWriteRecoverySpec(t *testing.T, temp string, spec checkpoint.CheckoutRecoverySpec) string {
	t.Helper()
	path := filepath.Join(temp, "checkout-recovery.json")
	encoded, err := json.Marshal(spec)
	checkpointTestsMust(t, err)
	checkpointTestsMust(t, os.WriteFile(path, encoded, 0o644))
	return path
}

// checkpointTestsExpectNestedWorktreesSurvivePrune checks that repository
// registers no worktree whose directory is gone, then prunes and checks
// that each nested worktree of checkout is still a working Git checkout.
func checkpointTestsExpectNestedWorktreesSurvivePrune(t *testing.T, repository string, checkout string, nested []string) {
	t.Helper()
	if listed := testSupportGit(repository, "worktree", "list", "--porcelain"); strings.Contains(listed, "prunable") {
		t.Fatalf("stale worktree registrations:\n%s", listed)
	}
	testSupportGit(repository, "worktree", "prune")
	for _, relative := range append([]string{""}, nested...) {
		directory := filepath.Join(checkout, relative)
		resolved, err := filepath.EvalSymlinks(directory)
		checkpointTestsMust(t, err)
		if top := testSupportGit(directory, "rev-parse", "--show-toplevel"); filepath.Clean(top) != resolved {
			t.Fatalf("%s resolves to work tree %s", directory, top)
		}
	}
}

// checkpointTestsJSON is value's wire form, which compares values as Rust's
// derived PartialEq does.
func checkpointTestsJSON(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	checkpointTestsMust(t, err)
	return string(encoded)
}

func checkpointTestsExpectFile(t *testing.T, path string, expected string) {
	t.Helper()
	data, err := os.ReadFile(path)
	checkpointTestsMust(t, err)
	if !bytes.Equal(data, []byte(expected)) {
		t.Fatalf("%s = %q, want %q", path, data, expected)
	}
}

func checkpointTestsParentMail(key string, wake bool) core.MailboxEvent {
	return core.MailboxEvent{
		Key:         key,
		Source:      "parent",
		Wake:        wake,
		CreatedAtMs: 1,
		Body:        core.MailboxEventBodyParentMessage{Text: "message " + key},
	}
}

// Mail the worker accepted before a checkpoint cut, but had not handed to
// the agent, is archived from the relay at that cut and arrives exactly once
// from whichever relay restores it, in its order. Queue policies that defer
// mail leave it for the controller's admission, while a queued prompt's
// claimed mail is bound to its command ID before that prompt can start.
func TestAcceptedMailCrossesACheckpointIntoTheRestoredRelayExactlyOnce(t *testing.T) {
	deliver := func(event core.MailboxEvent) core.RelayCommand {
		return core.RelayCommandDeliverMailboxEvent{Event: event}
	}
	configured := func(root string) *DurableRelay {
		relay, err := openRelay(t, root, checkpointTestsSession, "1.0.0")
		checkpointTestsMust(t, err)
		_, err = relay.RecordObservation(core.RelayObservationSessionConfigured{ConfigOptions: []acpschema.SessionConfigOption{}})
		checkpointTestsMust(t, err)
		return relay
	}
	temp := t.TempDir()

	// The source delivered one waking message and holds two that wait for
	// the agent's next prompt.
	source := configured(filepath.Join(temp, "source-relay"))
	submitRelay(source, "deliver-delivered", deliver(checkpointTestsParentMail("delivered", true)))
	wake, err := source.ClaimPendingCommands(true)
	checkpointTestsMust(t, err)
	if _, ok := wake[0].Command.(core.RelayCommandMailboxWake); !ok {
		t.Fatalf("claimed %#v", wake[0].Command)
	}
	_, err = source.RecordCommandCompleted(wake[0].CommandID, core.RelayCommandOutcomePrompt{StopReason: "end_turn"})
	checkpointTestsMust(t, err)
	finishKey := core.SubagentReportKey("parent", "child", nil)
	finish := checkpointTestsParentMail(finishKey, false)
	submitRelay(source, "deliver-finish", deliver(finish))
	if _, count := drainMailboxForTest(t, source, "finish-drain"); count != 1 {
		t.Fatalf("finish drain = %d", count)
	}
	retired := source.Handle(relayRequest("retire-finish", core.RelayRequestRetireFinishedKeys{Pins: []core.FinishedKeyPin{{EventKey: finishKey, PinID: source.snapshot.FinishedKeyPins[finishKey]}}}))
	if ok, valid := retired.Body.(core.RelayResponseBodyOk); !valid {
		t.Fatalf("retire finish: %#v", retired.Body)
	} else if _, valid := ok.Payload.(core.RelayResponsePayloadFinishedKeysRetired); !valid {
		t.Fatalf("retire finish response: %#v", ok.Payload)
	}
	pinnedFinish := core.SubagentReportKey("parent", "pinned-checkpoint-child", nil)
	submitRelay(source, "deliver-pinned-finish", deliver(checkpointTestsParentMail(pinnedFinish, false)))
	if _, count := drainMailboxForTest(t, source, "pinned-finish-drain"); count != 1 {
		t.Fatalf("pinned finish drain = %d", count)
	}
	pinAtCut := source.snapshot.FinishedKeyPins[pinnedFinish]
	if pinAtCut == "" {
		t.Fatal("missing finish pin before checkpoint")
	}
	submitRelay(source, "deliver-first", deliver(checkpointTestsParentMail("first", false)))
	submitRelay(source, "deliver-second", deliver(checkpointTestsParentMail("second", false)))
	cut := readyCheckpoint(source, "suspend-barrier")
	// The request and its answer are decoded from their wire form: the relay
	// protocol owns ReadCheckpointMailbox (protocol 75).
	readAtCut := func(relay *DurableRelay) map[string]json.RawMessage {
		params, err := json.Marshal(map[string]any{"barrier_command_id": "suspend-barrier", "cut": cut})
		checkpointTestsMust(t, err)
		request, err := core.UnmarshalRelayRequestJSON([]byte(fmt.Sprintf(`{"method":"read_checkpoint_mailbox","params":%s}`, params)))
		checkpointTestsMust(t, err)
		body, err := json.Marshal(relay.Handle(relayRequest("read-mail", request)))
		checkpointTestsMust(t, err)
		var fields map[string]json.RawMessage
		checkpointTestsMust(t, json.Unmarshal(body, &fields))
		return fields
	}
	response := readAtCut(source)
	var payload struct {
		Type string `json:"type"`
		Data struct {
			Mailbox core.CanonicalMailbox `json:"mailbox"`
		} `json:"data"`
	}
	if string(response["result"]) != `"ok"` || json.Unmarshal(response["payload"], &payload) != nil || payload.Type != "checkpoint_mailbox" {
		t.Fatalf("the relay refused to report its mail at the ready cut: %s", response)
	}
	mailbox := payload.Data.Mailbox
	if mailbox.FinishedKeyPins[pinnedFinish] != pinAtCut {
		t.Fatal("checkpoint mailbox lost pin")
	}
	if !reflect.DeepEqual(mailbox.ReleasedFinishedKeys, []string{finishKey}) {
		t.Fatalf("released at cut = %v", mailbox.ReleasedFinishedKeys)
	}
	pending := []core.MailboxEvent{checkpointTestsParentMail("first", false), checkpointTestsParentMail("second", false)}
	if got, want := checkpointTestsJSON(t, mailbox.PendingEvents), checkpointTestsJSON(t, pending); got != want {
		t.Fatalf("pending = %s, want %s", got, want)
	}
	if _, ok := mailbox.DeliveredEventKeys["delivered"]; !ok {
		t.Fatalf("delivered = %v", mailbox.DeliveredEventKeys)
	}
	// The paged read serves the same mail from one serialization of the cut.
	readPageAtCut := func(relay *DurableRelay) core.RelayResponseBody {
		return relay.Handle(relayRequest("read-mail-page", core.RelayRequestReadCheckpointMailboxPage{
			BarrierCommandID: "suspend-barrier",
			Cut:              cut,
			Offset:           0,
		})).Body
	}
	ok, isOk := readPageAtCut(source).(core.RelayResponseBodyOk)
	page, isPage := ok.Payload.(core.RelayResponsePayloadCheckpointMailboxPage)
	if !isOk || !isPage || page.NextOffset != nil {
		t.Fatal("the relay refused to page its mail at the ready cut")
	}
	var paged core.CheckpointMailboxRead
	checkpointTestsMust(t, json.Unmarshal([]byte(page.Page), &paged))
	if got, want := checkpointTestsJSON(t, paged.Mailbox), checkpointTestsJSON(t, mailbox); got != want {
		t.Fatalf("paged mailbox = %s, want %s", got, want)
	}
	// Mail submitted after the cut is refused until the barrier ends. The
	// daemon's outbox retries it, so the cut keeps the mail it had and a Close
	// still matches it.
	refusedMail := source.Handle(relayRequest("deliver-late", core.RelayRequestSubmit{
		CommandID: "deliver-late",
		Command:   deliver(checkpointTestsParentMail("late", false)),
	}))
	mailFailure, isError := refusedMail.Body.(core.RelayResponseBodyError)
	if !isError {
		t.Fatal("the relay accepted mail after its checkpoint cut")
	}
	if mailFailure.Error.Code != core.RelayErrorCodeInvalidState {
		t.Fatalf("code = %s", mailFailure.Error.Code)
	}
	if !mailFailure.Error.Retryable {
		t.Fatal("the refusal of mail after the cut is not retryable")
	}
	heldResponse := readAtCut(source)
	var held struct {
		Type string `json:"type"`
		Data struct {
			Mailbox core.CanonicalMailbox `json:"mailbox"`
		} `json:"data"`
	}
	if string(heldResponse["result"]) != `"ok"` || json.Unmarshal(heldResponse["payload"], &held) != nil || held.Type != "checkpoint_mailbox" {
		t.Fatalf("mail submitted after the cut moved it: %s", heldResponse)
	}
	if got, want := checkpointTestsJSON(t, held.Data.Mailbox.PendingEvents), checkpointTestsJSON(t, pending); got != want {
		t.Fatalf("held pending = %s, want %s", got, want)
	}
	// Another observation can also move the journal while the barrier stays
	// active. The ready cut is now stale, so both cut-bound reads must refuse
	// it; otherwise a Close could seal a cut the relay has already passed.
	asked, err := source.RecordObservation(core.RelayObservationElicitationRequested{Request: core.ElicitationRequest{
		ID:             "question-after-cut",
		Message:        "May I continue?",
		Title:          nil,
		Description:    nil,
		Fields:         []core.ElicitationField{},
		ToolPermission: nil,
	}})
	checkpointTestsMust(t, err)
	if asked <= cut.Ordinal {
		t.Fatalf("asked at %d, cut %d", asked, cut.Ordinal)
	}
	stale := source.OperationalState()
	if stale.CheckpointBarrier == nil || *stale.CheckpointBarrier != "suspend-barrier" {
		t.Fatalf("barrier = %v", stale.CheckpointBarrier)
	}
	if stale.CheckpointReady == nil || !reflect.DeepEqual(*stale.CheckpointReady, cut) {
		t.Fatalf("checkpoint ready = %#v, want %#v", stale.CheckpointReady, cut)
	}
	staleRead := readAtCut(source)
	var staleFailure core.RelayProtocolError
	if string(staleRead["result"]) != `"error"` || json.Unmarshal(staleRead["error"], &staleFailure) != nil {
		t.Fatalf("the relay reported mail for a cut it has moved past: %s", staleRead)
	}
	if staleFailure.Code != core.RelayErrorCodeInvalidState {
		t.Fatalf("code = %s", staleFailure.Code)
	}
	stalePage, isError := readPageAtCut(source).(core.RelayResponseBodyError)
	if !isError {
		t.Fatal("the relay paged mail for a cut it has moved past")
	}
	if stalePage.Error.Code != core.RelayErrorCodeInvalidState {
		t.Fatalf("code = %s", stalePage.Error.Code)
	}
	// Releasing the barrier lets the outbox's retry in. The cut is still
	// past, so neither read serves it; the barrier check now refuses first.
	submitRelease(source, "release-late-mail", "suspend-barrier")
	submitRelay(source, "deliver-late", deliver(checkpointTestsParentMail("late", false)))
	refused := readAtCut(source)
	var failure core.RelayProtocolError
	if string(refused["result"]) != `"error"` || json.Unmarshal(refused["error"], &failure) != nil {
		t.Fatalf("the relay reported mail for a cut it has moved past: %s", refused)
	}
	if failure.Code != core.RelayErrorCodeInvalidState {
		t.Fatalf("code = %s", failure.Code)
	}
	// The serialization the relay cached for the cut is not served past it.
	pageFailure, isError := readPageAtCut(source).(core.RelayResponseBodyError)
	if !isError {
		t.Fatal("the relay paged mail for a cut it has moved past")
	}
	if pageFailure.Error.Code != core.RelayErrorCodeInvalidState {
		t.Fatalf("code = %s", pageFailure.Error.Code)
	}

	// The fixture's queued prompt carries claimed mail, as a recovery prompt
	// does after a worker restart.
	spec, _ := checkpointTestsFixture(t, temp)
	claimed := "claimed mail for the queued prompt"
	textBlockValue := func(text string) json.RawMessage {
		encoded, err := json.Marshal(relayTextBlock(text))
		checkpointTestsMust(t, err)
		return encoded
	}
	laterPendingContext := "later pending context"
	spec.CanonicalSession.PendingPromptContext = &laterPendingContext
	archived := mailbox
	archived.QuotaInput = core.CanonicalQuotaInput{
		FrozenPromptContexts: map[string]string{"queued-1": "frozen handoff"},
		Pending:              []json.RawMessage{textBlockValue("newer quota input")},
		Claimed:              map[string][]json.RawMessage{"queued-1": {textBlockValue("older quota input")}},
	}
	archived.PromptContexts = map[string]string{"queued-1": claimed}
	spec.CanonicalSession.Mailbox = &archived
	_, err = checkpoint.ExportCheckpoint(&spec)
	checkpointTestsMust(t, err)
	verified, err := checkpoint.ReadArchiveVerified(spec.OutputPath)
	checkpointTestsMust(t, err)
	if verified.Manifest.SchemaVersion != core.ArchiveSchemaVersionQuotaInput {
		t.Fatalf("schema = %d", verified.Manifest.SchemaVersion)
	}
	restore := func(name string, queuePolicy checkpoint.QueueRestorePolicy) *DurableRelay {
		workspace := filepath.Join(temp, name+"-workspace")
		checkpointTestsMust(t, os.MkdirAll(workspace, 0o755))
		testSupportGit(workspace, "clone", "--quiet", filepath.Join(spec.WorkspaceRoot, "app"), "app")
		relayRoot := filepath.Join(temp, name+"-relay")
		checkpointTestsMust(t, checkpoint.RestoreCheckpoint(&checkpoint.CheckpointRestoreSpec{
			ArchivePath:   spec.OutputPath,
			WorkspaceRoot: workspace,
			RelayRoot:     relayRoot,
			HarnessHome:   filepath.Join(temp, name+"-home"),
			RestoreNative: true,
			QueuePolicy:   queuePolicy,
		}, checkpoint.SystemGit{}))
		return configured(relayRoot)
	}
	pendingKeys := func(relay *DurableRelay) []string {
		return relay.OperationalState().UndeliveredMailboxEventKeys
	}
	expectKeys := func(relay *DurableRelay, keys ...string) {
		t.Helper()
		if got := pendingKeys(relay); !reflect.DeepEqual(got, keys) && !(len(got) == 0 && len(keys) == 0) {
			t.Fatalf("pending keys = %q, want %q", got, keys)
		}
	}
	hiddenContext := func(command core.ClaimedRelayCommand) string {
		if command.HiddenPromptContext == nil {
			return ""
		}
		return *command.HiddenPromptContext
	}

	// The restored worker owns the mail at once. The queued prompt starts
	// with its claimed mail and leaves the waiting messages for the next one.
	// A producer's retry of a message under any command ID is acknowledged
	// without a second copy, whether it is pending or was delivered.
	restored := restore("restored", checkpoint.QueueRestorePolicyRestore)
	if restored.snapshot.FinishedKeyPins[pinnedFinish] != pinAtCut {
		t.Fatal("restored worker lost pin identity")
	}
	if slices.ContainsFunc(restored.snapshot.PinnedFinishedKeys(), func(pin core.FinishedKeyPin) bool { return pin.EventKey == finishKey }) {
		t.Fatal("released finish was pinned after archive restore")
	}
	submitRelay(restored, "retry-finish", deliver(finish))
	if _, pending := restored.snapshot.DeliveredMailboxEventKeys[finishKey]; !pending || rtContainsEvent(restored.snapshot.PendingMailboxEvents, finish) {
		t.Fatal("released finish was not deduplicated after restore")
	}
	// A pre-field archive leaves the same delivered finish pinned on restore.
	encodedMailbox, err := json.Marshal(archived)
	checkpointTestsMust(t, err)
	var legacyFields map[string]json.RawMessage
	checkpointTestsMust(t, json.Unmarshal(encodedMailbox, &legacyFields))
	delete(legacyFields, "released_finished_keys")
	legacyJSON, err := json.Marshal(legacyFields)
	checkpointTestsMust(t, err)
	var legacyMailbox core.CanonicalMailbox
	checkpointTestsMust(t, json.Unmarshal(legacyJSON, &legacyMailbox))
	spec.CanonicalSession.Mailbox = &legacyMailbox
	originalArchive := spec.OutputPath
	spec.OutputPath = filepath.Join(filepath.Dir(originalArchive), "legacy.tar")
	_, err = checkpoint.ExportCheckpoint(&spec)
	checkpointTestsMust(t, err)
	legacy := restore("legacy", checkpoint.QueueRestorePolicyRestore)
	if !slices.ContainsFunc(legacy.snapshot.PinnedFinishedKeys(), func(pin core.FinishedKeyPin) bool { return pin.EventKey == finishKey }) {
		t.Fatal("legacy delivered finish was not pinned")
	}
	submitRelay(legacy, "legacy-retry-finish", deliver(finish))
	if rtContainsEvent(legacy.snapshot.PendingMailboxEvents, finish) {
		t.Fatal("legacy finish was not deduplicated")
	}
	legacy.Shutdown()
	spec.OutputPath = originalArchive
	expectKeys(restored, "first", "second")
	started, err := restored.ClaimPendingCommands(true)
	checkpointTestsMust(t, err)
	if started[0].CommandID != "queued-1" {
		t.Fatalf("started %+v", started[0])
	}
	if got, want := checkpointTestsJSON(t, started[0].QuotaInterruptedInput),
		checkpointTestsJSON(t, []acpschema.ContentBlock{relayTextBlock("older quota input"), relayTextBlock("newer quota input")}); got != want {
		t.Fatalf("quota input = %s, want %s", got, want)
	}
	if !strings.Contains(hiddenContext(started[0]), claimed) || !strings.Contains(hiddenContext(started[0]), "frozen handoff") {
		t.Fatalf("started %+v", started[0])
	}
	submitRelay(restored, "retry-first", deliver(checkpointTestsParentMail("first", false)))
	submitRelay(restored, "retry-delivered", deliver(checkpointTestsParentMail("delivered", true)))
	expectKeys(restored, "first", "second")

	// Deferred: nothing pending until the controller admits it. The prompt it
	// admits under its original ID finds its claimed mail before it starts.
	deferred := restore("deferred", checkpoint.QueueRestorePolicyDefer)
	expectKeys(deferred)
	if started, err := deferred.ClaimPendingCommands(true); err != nil || len(started) != 0 {
		t.Fatalf("started %+v, %v", started, err)
	}
	submitRelay(deferred, "queued-1", prompt("next"))
	started, err = deferred.ClaimPendingCommands(true)
	checkpointTestsMust(t, err)
	if !strings.Contains(hiddenContext(started[0]), claimed) || !strings.Contains(hiddenContext(started[0]), "frozen handoff") {
		t.Fatalf("started %+v", started[0])
	}
	for _, event := range pending {
		submitRelay(deferred, "admit-"+event.Key, deliver(event))
		submitRelay(deferred, "again-"+event.Key, deliver(event))
	}
	expectKeys(deferred, "first", "second")

	// A discarded queue takes its claimed mail with it; pending mail still
	// waits for the controller, and delivered keys still deduplicate.
	discarded := restore("discarded", checkpoint.QueueRestorePolicyDiscardDeferringMail)
	expectKeys(discarded)
	submitRelay(discarded, "retry-delivered", deliver(checkpointTestsParentMail("delivered", true)))
	expectKeys(discarded)
	submitRelay(discarded, "queued-1", prompt("next"))
	started, err = discarded.ClaimPendingCommands(true)
	checkpointTestsMust(t, err)
	if started[0].CommandID != "queued-1" {
		t.Fatalf("started %+v", started[0])
	}
	// Hard-won: 74e095a3a: queue discard lost the restart's frozen context.
	if got := started[0].HiddenPromptContext; got == nil || *got != "frozen handoff\n\nlater pending context" {
		t.Fatalf("hidden context %v", got)
	}
}

func TestWorkerSuspendPreflightReportsUntrackedKeepDirAndDryRun(t *testing.T) {
	temp := t.TempDir()
	repo := filepath.Join(temp, "repo")
	checkpointTestsMust(t, os.MkdirAll(repo, 0o777))
	git := func(args ...string) string {
		command := exec.Command("git", args...)
		command.Dir = repo
		var stdout, stderr bytes.Buffer
		command.Stdout, command.Stderr = &stdout, &stderr
		if err := command.Run(); err != nil {
			t.Fatalf("git %v failed: %s", args, stderr.String())
		}
		return strings.TrimSpace(stdout.String())
	}
	git("init", "-b", "main")
	git("config", "user.name", "Test")
	git("config", "user.email", "test@example.com")
	checkpointTestsMust(t, os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("base\n"), 0o666))
	git("add", "tracked.txt")
	git("commit", "-m", "initial")
	head := git("rev-parse", "HEAD")

	checkpointTestsMust(t, os.WriteFile(filepath.Join(repo, ".git", "info", "exclude"), []byte("/.mj/keep/\n"), 0o666))
	checkpointTestsMust(t, os.WriteFile(filepath.Join(repo, "scratch.txt"), []byte("untracked\n"), 0o666))
	keepRoot := filepath.Join(repo, ".mj", "keep")
	keepDir := filepath.Join(keepRoot, "s1")
	checkpointTestsMust(t, os.MkdirAll(filepath.Join(keepRoot, "other", "empty"), 0o777))
	checkpointTestsMust(t, os.MkdirAll(keepDir, 0o777))
	checkpointTestsMust(t, os.WriteFile(filepath.Join(keepDir, "evidence.txt"), []byte("keep\n"), 0o666))

	excludeCommits := []string{head}
	spec := core.WorkerSuspendPreflightSpec{
		SessionID: "s1",
		Repositories: []core.WorkerPreflightRepo{{
			ID:                     "workspace",
			Path:                   repo,
			Raw:                    false,
			ExcludeCommits:         &excludeCommits,
			KeepDir:                &keepRoot,
			OriginOverride:         nil,
			AcceptedOriginOverride: false,
		}},
		DryRun: true,
	}
	result, err := checkpoint.SuspendPreflight(&spec, checkpoint.SystemGit{})
	checkpointTestsMust(t, err)
	found := false
	for _, untracked := range result.Untracked {
		if untracked.Path == "scratch.txt" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected scratch.txt in untracked: %+v", result.Untracked)
	}
	if len(result.KeepDirs) != 1 || result.KeepDirs[0].Path != keepDir {
		t.Fatalf("keep dir entries %+v", result.KeepDirs)
	}
	if result.KeepDirBytes == 0 {
		t.Fatal("keep dir bytes are zero")
	}
	if result.DryRun == nil {
		t.Fatal("dry_run estimate")
	}
	if result.DryRun.SessionStateBytes != nil {
		t.Fatalf("session state bytes %d", *result.DryRun.SessionStateBytes)
	}
	if result.DryRun.GitDeltaBytes == nil {
		t.Fatal("no Git delta estimate")
	}

	spec.MoveKeep = &core.MoveKeepSpec{Directory: keepDir}
	result, err = checkpoint.SuspendPreflight(&spec, checkpoint.SystemGit{})
	checkpointTestsMust(t, err)
	if len(result.KeepDirs) != 0 || result.KeepDirBytes != 0 {
		t.Fatalf("carried and empty directories: %+v", result)
	}
	spec.MoveKeep = nil

	rawRepo := &spec.Repositories[0]
	rawRepo.Raw = true
	rawRepo.ExcludeCommits = nil
	rawRepo.KeepDir = nil
	spec.DryRun = false
	if origin, ok := result.AcceptedOrigins["workspace"]; !ok || origin != nil {
		t.Fatalf("expected a repository with no origin, got %+v", result.AcceptedOrigins)
	}
	git("remote", "add", "origin", repo)
	inventory, err := checkpoint.SuspendPreflight(&spec, checkpoint.SystemGit{})
	checkpointTestsMust(t, err)
	if inventory.AcceptedOrigins == nil {
		t.Fatal("accepted origins are absent")
	}
	if origin := inventory.AcceptedOrigins["workspace"]; origin == nil || *origin != repo {
		t.Fatalf("accepted origin %v, want %s", origin, repo)
	}
	git("remote", "remove", "origin")
	moduleSource := filepath.Join(temp, "module-source")
	git("clone", ".", moduleSource)
	git("-c", "protocol.file.allow=always", "submodule", "add", moduleSource, "module")
	moduleFile := filepath.Join("module", "scratch.txt")
	checkpointTestsMust(t, os.WriteFile(filepath.Join(repo, moduleFile), []byte("untracked in submodule\n"), 0o666))
	if runtime.GOOS == "linux" {
		checkpointTestsMust(t, os.WriteFile(filepath.Join(repo, "untracked-\xff"), []byte("untracked\n"), 0o666))
	}
	scratch := filepath.Join(repo, "scratch.txt")
	result, err = checkpoint.SuspendPreflight(&spec, &removeAfterListing{path: scratch, runner: checkpoint.SystemGit{}})
	checkpointTestsMust(t, err)
	if !result.Raw {
		t.Fatal("the preflight is not raw")
	}
	if _, err := os.Lstat(scratch); !os.IsNotExist(err) {
		t.Fatalf("scratch.txt still exists: %v", err)
	}
	encoded, err := json.Marshal(result)
	checkpointTestsMust(t, err)
	var wire struct {
		Untracked []struct {
			Path string `json:"path"`
		} `json:"untracked"`
	}
	checkpointTestsMust(t, json.Unmarshal(encoded, &wire))
	if len(wire.Untracked) < 2 || wire.Untracked[0].Path != moduleFile || wire.Untracked[1].Path != "scratch.txt" {
		t.Fatalf("untracked %+v", wire.Untracked)
	}
	if runtime.GOOS == "linux" && (len(wire.Untracked) < 3 || wire.Untracked[2].Path != `"untracked-\xFF"`) {
		t.Fatalf("untracked %+v", wire.Untracked)
	}
	want := 2
	if runtime.GOOS == "linux" {
		want++
	}
	if len(wire.Untracked) != want {
		t.Fatalf("untracked %+v, want %d", wire.Untracked, want)
	}

	checkpointTestsMust(t, os.WriteFile(scratch, []byte("untracked\n"), 0o666))
	module := filepath.Join(repo, "module")
	checkpointTestsMust(t, os.WriteFile(filepath.Join(module, ".git"), []byte("gitdir: missing\n"), 0o666))
	assertParentOnly := func() {
		t.Helper()
		result, err := checkpoint.SuspendPreflight(&spec, checkpoint.SystemGit{})
		checkpointTestsMust(t, err)
		wantParent := 1
		if runtime.GOOS == "linux" {
			wantParent++
		}
		if len(result.Untracked) == 0 || result.Untracked[0].Path != "scratch.txt" || len(result.Untracked) != wantParent {
			t.Fatalf("untracked %+v, want scratch.txt and %d in all", result.Untracked, wantParent)
		}
	}
	assertParentOnly()

	checkpointTestsMust(t, os.RemoveAll(module))
	// A module that is a link to a repository. Git for Windows walks into a
	// junction, so one that led back to this repository would never end;
	// there the link leads to a directory outside that looks like one.
	linked := repo
	if runtime.GOOS == "windows" {
		linked = filepath.Join(temp, "elsewhere")
		checkpointTestsMust(t, os.MkdirAll(linked, 0o777))
		checkpointTestsMust(t, os.WriteFile(filepath.Join(linked, ".git"), []byte("gitdir: missing\n"), 0o666))
	}
	checkpointTestsMust(t, core.InstallDirectoryLink(linked, module))
	assertParentOnly()
}

// removeAfterListing runs Git and then removes path once Git has listed the
// untracked files of the directory that holds it, so the file vanishes
// between enumeration and any later inspection.
type removeAfterListing struct {
	path   string
	runner checkpoint.GitCommandRunner
}

func (r *removeAfterListing) Run(repository string, command *checkpoint.GitCommand) (checkpoint.GitOutput, error) {
	output, err := r.runner.Run(repository, command)
	if err != nil {
		return checkpoint.GitOutput{}, err
	}
	if filepath.Dir(r.path) == repository && slices.Contains(command.Arguments, "--others") {
		if err := os.Remove(r.path); err != nil {
			return checkpoint.GitOutput{}, err
		}
	}
	return output, nil
}

func TestStandaloneCaptureSettlesInterruptedCutover(t *testing.T) {
	root := t.TempDir()
	settings := []byte(`{"session_id":"legacy"}`)
	checkpointTestsMust(t, os.WriteFile(filepath.Join(root, "launch.json"), settings, 0600))
	checkpointTestsMust(t, os.WriteFile(filepath.Join(root, core.WorkerLaunchStateFile), []byte(`{"revision":1,"state":"cutover"}`), 0600))
	data, err := json.Marshal(checkpoint.CheckpointCaptureSpec{RelayRoot: root, Session: core.SessionManifest{HarnessKind: core.HarnessKindCodex}})
	checkpointTestsMust(t, err)
	// An unsupported protocol ends capture after its root is settled.
	if _, err := CaptureFromSpecReader(bytes.NewReader(data)); err == nil || !strings.Contains(err.Error(), "unsupported checkpoint staging protocol") {
		t.Fatalf("capture error = %v", err)
	}
	got, err := os.ReadFile(filepath.Join(root, core.FencedWorkerSettingsFile))
	if err != nil || !bytes.Equal(got, settings) {
		t.Fatalf("settings = %s, %v", got, err)
	}
}
