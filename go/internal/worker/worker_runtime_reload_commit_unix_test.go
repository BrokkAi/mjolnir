// Port of the tests in mj-worker/src/worker_runtime/reload_commit.rs
// (`#[cfg(all(test, unix))]`).

//go:build unix

package worker

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func reloadCommitWrite(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
}

func reloadCommitRead(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func reloadCommitFixture(t *testing.T, root string) core.PendingInPlaceReload {
	t.Helper()
	home := filepath.Join(root, "home")
	candidate := filepath.Join(root, "reload-candidates/candidate")
	for _, directory := range []string{filepath.Join(candidate, "profile/skills/user"), filepath.Join(home, "skills/.system")} {
		if err := os.MkdirAll(directory, 0o777); err != nil {
			t.Fatal(err)
		}
	}
	reloadCommitWrite(t, filepath.Join(home, "skills/.system/native"), "native skill")
	reloadCommitWrite(t, filepath.Join(home, "history.jsonl"), "native history")
	reloadCommitWrite(t, filepath.Join(home, "config.toml"), "source")
	reloadCommitWrite(t, filepath.Join(candidate, "profile/config.toml"), "destination")
	reloadCommitWrite(t, filepath.Join(candidate, "profile/skills/user/SKILL.md"), "new skill")
	reloadCommitWrite(t, filepath.Join(candidate, "launch.json"), "destination launch")
	reloadCommitWrite(t, filepath.Join(candidate, "ownership.json"), "destination ownership")
	reloadCommitWrite(t, filepath.Join(root, "shared-auth"), "shared login")
	manifest := core.ReloadCandidateManifest{
		OperationID:       "move",
		ExpectedStoreID:   "store",
		CandidateID:       "candidate",
		Harness:           core.HarnessKindCodex,
		TargetProfileHome: home,
		ClearPaths:        []string{"config.toml", "skills", "auth.json"},
		ProtectedPaths:    []string{"skills/.system"},
		SharedLogin: &core.ReloadSharedLogin{
			RelativeMarker: "auth.json",
			SourcePath:     filepath.Join(root, "shared-auth"),
		},
		ClearGithubToken: true,
	}
	encoded, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	reloadCommitWrite(t, filepath.Join(candidate, "manifest.json"), string(encoded))
	if err := os.Mkdir(filepath.Join(root, "harness-git-candidate"), 0o777); err != nil {
		t.Fatal(err)
	}
	gitSetupName := "harness-git-candidate"
	return core.PendingInPlaceReload{
		OperationID:     "move",
		ExpectedStoreID: "store",
		CandidateID:     "candidate",
		GitSetupName:    &gitSetupName,
	}
}

func TestReloadCommitReplacesLegacyHomeLinkWithoutMutatingExternalProfile(t *testing.T) {
	root := t.TempDir()
	pending := reloadCommitFixture(t, root)
	external := t.TempDir()
	reloadCommitWrite(t, filepath.Join(external, "config.toml"), "user profile")
	reloadCommitWrite(t, filepath.Join(external, "history.jsonl"), "user history")
	if err := os.RemoveAll(filepath.Join(root, "home")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(external, filepath.Join(root, "home")); err != nil {
		t.Fatal(err)
	}
	if err := commitPendingReload(root, &pending); err != nil {
		t.Fatal(err)
	}
	if _, err := applyCommittedReload(root, &pending); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(filepath.Join(root, "home"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		t.Fatal("the home is still a link")
	}
	info, err = os.Stat(filepath.Join(root, "home"))
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o700 {
		t.Fatalf("home mode %o", mode)
	}
	if got := reloadCommitRead(t, filepath.Join(root, "home/config.toml")); got != "destination" {
		t.Fatal(got)
	}
	if got := reloadCommitRead(t, filepath.Join(external, "config.toml")); got != "user profile" {
		t.Fatal(got)
	}
	if got := reloadCommitRead(t, filepath.Join(external, "history.jsonl")); got != "user history" {
		t.Fatal(got)
	}
}

func TestReloadCommitReconcilesCrashBeforeRelayCommitWithoutDowngradingHolds(t *testing.T) {
	root := t.TempDir()
	relay, err := DurableRelayOpen(root, "session-1", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	store := *relay.OperationalState().StoreID
	pending := reloadCommitFixture(t, root)
	pending.ExpectedStoreID = store
	candidate := filepath.Join(root, "reload-candidates/candidate")
	var manifest core.ReloadCandidateManifest
	if err := json.Unmarshal([]byte(reloadCommitRead(t, filepath.Join(candidate, "manifest.json"))), &manifest); err != nil {
		t.Fatal(err)
	}
	manifest.ExpectedStoreID = store
	encoded, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	reloadCommitWrite(t, filepath.Join(candidate, "manifest.json"), string(encoded))
	launch := launchConfig(filepath.Join(root, "home"))
	operation := "move"
	launch.AcceptedReloadOperationID = &operation
	if err := launch.Write(filepath.Join(candidate, "launch.json")); err != nil {
		t.Fatal(err)
	}
	response := relay.Handle(core.RelayRequestEnvelope{
		RequestID:       "hold",
		ProtocolVersion: core.RelayProtocolVersion,
		Request:         core.RelayRequestHoldInPlaceMoveDispatch{OperationID: "move", ExpectedStoreID: store},
	})
	if _, ok := response.Body.(core.RelayResponseBodyOk); !ok {
		t.Fatalf("%#v", response.Body)
	}
	if err := commitPendingReload(root, &pending); err != nil {
		t.Fatal(err)
	}
	// Crash before the relay's Committed phase is persisted.
	if _, err := RollForwardPendingReloadIfAny(root); err != nil {
		t.Fatal(err)
	}
	accepted, err := core.WorkerLaunchConfigRead(filepath.Join(root, "launch.json"))
	if err != nil {
		t.Fatal(err)
	}
	phase := func(relay *DurableRelay) *core.InPlaceReloadPhase {
		t.Helper()
		hold := relay.OperationalState().InPlaceMoveHold
		if hold == nil {
			t.Fatal("the hold is gone")
		}
		return hold.ReloadPhase
	}
	relay, err = DurableRelayOpen(root, "session-1", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	if err := relay.reconcileCommittedReload("older-move"); err != nil {
		t.Fatal(err)
	}
	if got := phase(relay); got != nil {
		t.Fatalf("phase = %#v", got)
	}
	if err := relay.reconcileCommittedReload(*accepted.AcceptedReloadOperationID); err != nil {
		t.Fatal(err)
	}
	relay, err = DurableRelayOpen(root, "session-1", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	if got := phase(relay); got == nil || *got != (core.InPlaceReloadPhase{Phase: core.InPlaceReloadPhaseCommitted}) {
		t.Fatalf("phase = %#v", got)
	}
	if err := relay.finishCommittedReload(); err != nil {
		t.Fatal(err)
	}
	if err := relay.reconcileCommittedReload("move"); err != nil {
		t.Fatal(err)
	}
	hold := *relay.OperationalState().InPlaceMoveHold
	if hold.ReloadPhase == nil || *hold.ReloadPhase != (core.InPlaceReloadPhase{Phase: core.InPlaceReloadPhaseStarted}) {
		t.Fatalf("phase = %#v", hold.ReloadPhase)
	}
	if !hold.HarnessRestarted {
		t.Fatal("the hold does not record the restart")
	}
	if err := relay.markInPlaceHarnessFailedAfterCommit("move", store, "failed"); err != nil {
		t.Fatal(err)
	}
	if err := relay.reconcileCommittedReload("move"); err != nil {
		t.Fatal(err)
	}
	relay, err = DurableRelayOpen(root, "session-1", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	if got := phase(relay); got == nil || *got != (core.InPlaceReloadPhase{Phase: core.InPlaceReloadPhaseFailedAfterCommit, Message: "failed"}) {
		t.Fatalf("phase = %#v", got)
	}
}

func TestReloadCommitResolvesRelativeSSHProfileHomeFromStartupDirectory(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp(cwd, ".tmp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	pending := reloadCommitFixture(t, dir)
	path := filepath.Join(dir, "reload-candidates/candidate/manifest.json")
	var manifest core.ReloadCandidateManifest
	if err := json.Unmarshal([]byte(reloadCommitRead(t, path)), &manifest); err != nil {
		t.Fatal(err)
	}
	relative, err := filepath.Rel(cwd, filepath.Join(dir, "home"))
	if err != nil {
		t.Fatal(err)
	}
	manifest.TargetProfileHome = relative
	encoded, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	reloadCommitWrite(t, path, string(encoded))
	if err := commitPendingReload(dir, &pending); err != nil {
		t.Fatal(err)
	}
	if _, err := RollForwardPendingReloadIfAny(dir); err != nil {
		t.Fatal(err)
	}
	if got := reloadCommitRead(t, filepath.Join(dir, "home/config.toml")); got != "destination" {
		t.Fatal(got)
	}
}

func TestReloadCommitRollsForwardBeforeOverlayAfterPartialOverlayAndAfterLaunchPromotion(t *testing.T) {
	for cut := range 3 {
		root := t.TempDir()
		pending := reloadCommitFixture(t, root)
		if err := os.MkdirAll(filepath.Join(root, "reload-candidates/orphan"), 0o777); err != nil {
			t.Fatal(err)
		}
		reloadCommitWrite(t, filepath.Join(root, "github-token"), "old secret")
		if err := commitPendingReload(root, &pending); err != nil {
			t.Fatal(err)
		}
		if cut >= 1 {
			if err := os.Remove(filepath.Join(root, "home/config.toml")); err != nil {
				t.Fatal(err)
			}
			reloadCommitWrite(t, filepath.Join(root, "home/skills/partial"), "partial")
		}
		if cut >= 2 {
			if err := atomicPrivateWrite(filepath.Join(root, "launch.json"), []byte("destination launch")); err != nil {
				t.Fatal(err)
			}
		}
		operation, err := RollForwardPendingReloadIfAny(root)
		if err != nil {
			t.Fatal(err)
		}
		if operation == nil || *operation != "move" {
			t.Fatalf("cut %d: rolled forward %v", cut, operation)
		}
		for path, want := range map[string]string{
			"home/config.toml":           "destination",
			"home/history.jsonl":         "native history",
			"home/skills/.system/native": "native skill",
			"home/auth.json":             "shared login",
			"launch.json":                "destination launch",
			"ownership.json":             "destination ownership",
			"current-git-setup":          "harness-git-candidate",
		} {
			if got := reloadCommitRead(t, filepath.Join(root, path)); got != want {
				t.Fatalf("cut %d: %s = %q, want %q", cut, path, got, want)
			}
		}
		if _, err := os.Lstat(filepath.Join(root, "home/skills/partial")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("cut %d: the partial overlay file survived: %v", cut, err)
		}
		info, err := os.Lstat(filepath.Join(root, "home/auth.json"))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode()&fs.ModeSymlink == 0 {
			t.Fatalf("cut %d: the shared login is not a link", cut)
		}
		info, err = os.Stat(filepath.Join(root, "launch.json"))
		if err != nil {
			t.Fatal(err)
		}
		if mode := info.Mode().Perm(); mode != 0o600 {
			t.Fatalf("cut %d: launch.json mode %o", cut, mode)
		}
		if _, err := os.Lstat(filepath.Join(root, core.PendingReloadFile)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("cut %d: the write-ahead record survived: %v", cut, err)
		}
		if _, err := os.Lstat(filepath.Join(root, "github-token")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("cut %d: the GitHub token survived: %v", cut, err)
		}
		entries, err := os.ReadDir(filepath.Join(root, core.ReloadCandidatesDir))
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("cut %d: candidates left: %v", cut, entries)
		}
		again, err := RollForwardPendingReloadIfAny(root)
		if err != nil {
			t.Fatal(err)
		}
		if again != nil {
			t.Fatalf("cut %d: rolled forward again: %s", cut, *again)
		}
	}
}

func TestReloadCommitRefusesWrongIdentityAndOverlayLinksBeforeLiveWrites(t *testing.T) {
	dir := t.TempDir()
	pending := reloadCommitFixture(t, dir)
	if _, err := validateReloadCandidate(dir, "candidate", "other", "store"); err == nil {
		t.Fatal("a candidate of another operation validated")
	}
	if _, err := validateReloadCandidate(dir, "../candidate", "move", "store"); err == nil {
		t.Fatal("an unsafe candidate ID validated")
	}
	if err := os.Symlink(filepath.Join(dir, "shared-auth"), filepath.Join(dir, "reload-candidates/candidate/profile/escape")); err != nil {
		t.Fatal(err)
	}
	if err := commitPendingReload(dir, &pending); err != nil {
		t.Fatal(err)
	}
	if _, err := applyCommittedReload(dir, &pending); err == nil {
		t.Fatal("an overlay holding a link was applied")
	}
	if _, err := os.Lstat(filepath.Join(dir, core.PendingReloadFile)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "reload-candidates/candidate")); err != nil {
		t.Fatal(err)
	}
	if got := reloadCommitRead(t, filepath.Join(dir, "shared-auth")); got != "shared login" {
		t.Fatal(got)
	}
}

func TestReloadCommitOrphanSweepRefusesALinkedCandidatesRoot(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	reloadCommitWrite(t, filepath.Join(outside, "keep"), "outside data")
	if err := os.Symlink(outside, filepath.Join(root, core.ReloadCandidatesDir)); err != nil {
		t.Fatal(err)
	}
	if _, err := RollForwardPendingReloadIfAny(root); err == nil {
		t.Fatal("the sweep followed a linked candidates root")
	}
	if got := reloadCommitRead(t, filepath.Join(outside, "keep")); got != "outside data" {
		t.Fatal(got)
	}
}
