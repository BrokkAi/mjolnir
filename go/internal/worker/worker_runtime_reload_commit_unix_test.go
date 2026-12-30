// Port of the tests in mj-worker/src/worker_runtime/reload_commit.rs
// (`#[cfg(all(test, unix))]`).

//go:build unix || windows

package worker

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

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

func TestAcknowledgementCannotDeleteAReplacedTentativeReceipt(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, retiredLoginsDir), 0o777); err != nil {
		t.Fatal(err)
	}
	old := []byte(`{"last_refresh":"2026-11-24T00:00:00Z"}`)
	newer := []byte(`{"last_refresh":"2026-11-25T00:00:00Z"}`)
	record := retiredLoginRecord{
		OperationID: "move",
		StoreID:     "store",
		Login: &core.RetiredLoginSnapshot{
			ID:                "move",
			ProfileID:         "profile",
			Harness:           core.HarnessKindCodex,
			StoreID:           "store",
			LoginRelativePath: "auth.json",
			Bytes:             newer,
		},
	}
	path, err := retiredLoginPath(root, "move")
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	reloadCommitWrite(t, path, string(encoded))
	err = ackRetiredLogin(root, "move", core.CredentialFingerprint(old))
	if err == nil || !strings.Contains(err.Error(), "changed before acknowledgement") {
		t.Fatalf("%v", err)
	}
	logins, err := readRetiredLogins(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(logins) == 0 || !bytes.Equal(logins[0].Bytes, newer) {
		t.Fatalf("retired %v", logins)
	}
	if err := ackRetiredLogin(root, "move", core.CredentialFingerprint(newer)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the acknowledged receipt survived: %v", err)
	}
}

func TestReloadCommitRetainsLateSourceGrantsAcrossEveryReplayCut(t *testing.T) {
	for _, kind := range []core.HarnessKind{
		core.HarnessKindCodex,
		core.HarnessKindKimi,
		core.HarnessKindGrok,
		core.HarnessKindMuse,
		core.HarnessKindAntigravity,
		core.HarnessKindClaude,
	} {
		for cut := range 3 {
			root := t.TempDir()
			pending := reloadCommitFixture(t, root)
			candidate := filepath.Join(root, "reload-candidates/candidate")
			home := filepath.Join(root, "home")
			ownership := core.WorkerOwnership{
				Version:             3,
				NoGithubCredentials: false,
				WorkspaceID:         "default",
				SessionID:           "session",
				ProfileID:           "source",
				BundleID:            "bundle",
				TargetTemplateID:    "target",
				InstanceID:          nil,
			}
			if err := ownership.Write(filepath.Join(root, "ownership.json")); err != nil {
				t.Fatal(err)
			}
			if err := ownership.Write(filepath.Join(candidate, "ownership.json")); err != nil {
				t.Fatal(err)
			}
			launch := launchConfig(home)
			launch.Harness = kind
			if err := launch.Write(filepath.Join(root, "launch.json")); err != nil {
				t.Fatal(err)
			}
			if err := launch.Write(filepath.Join(candidate, "launch.json")); err != nil {
				t.Fatal(err)
			}
			grant := func(late bool) []byte {
				time, epoch := "2026-11-24T00:00:00Z", int64(1795478400)
				if late {
					time, epoch = "2026-11-25T00:00:00Z", 1795564800
				}
				var value any
				switch kind {
				case core.HarnessKindCodex:
					value = map[string]any{"last_refresh": time, "tokens": map[string]any{"refresh_token": "grant"}}
				case core.HarnessKindKimi:
					value = map[string]any{"expires_at": epoch, "refresh_token": "grant"}
				case core.HarnessKindGrok:
					value = map[string]any{"issuer::grant": map[string]any{"expires_at": time, "refresh_token": "grant"}}
				case core.HarnessKindMuse:
					value = map[string]any{"providers": map[string]any{"meta": map[string]any{"expires_at": epoch, "refresh_token": "grant"}}}
				case core.HarnessKindAntigravity:
					value = map[string]any{"token": map[string]any{"expiry": time, "refresh_token": "grant"}}
				case core.HarnessKindClaude:
					value = map[string]any{"claudeAiOauth": map[string]any{"expiresAt": epoch * 1000, "refreshToken": "grant"}}
				default:
					panic("unreachable")
				}
				encoded, err := json.Marshal(value)
				if err != nil {
					t.Fatal(err)
				}
				return encoded
			}
			relative, ok := core.CopiedLoginRelativePath(kind)
			if !ok {
				t.Fatalf("%s has no copied login", kind)
			}
			live := filepath.Join(home, relative)
			staged := filepath.Join(candidate, "profile", relative)
			for _, path := range []string{live, staged} {
				if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
					t.Fatal(err)
				}
			}
			reloadCommitWrite(t, live, string(grant(false)))
			reloadCommitWrite(t, staged, string(core.CredentialCopyForHarness(kind, grant(false))))
			var manifest core.ReloadCandidateManifest
			if err := json.Unmarshal([]byte(reloadCommitRead(t, filepath.Join(candidate, "manifest.json"))), &manifest); err != nil {
				t.Fatal(err)
			}
			manifest.Harness = kind
			manifest.SharedLogin = nil
			first, _, _ := strings.Cut(relative, "/")
			manifest.ClearPaths = append(manifest.ClearPaths, first)
			encoded, err := json.Marshal(manifest)
			if err != nil {
				t.Fatal(err)
			}
			reloadCommitWrite(t, filepath.Join(candidate, "manifest.json"), string(encoded))
			// The source spends/rotates its grant after candidate preparation.
			reloadCommitWrite(t, live, string(grant(true)))
			if err := commitPendingReload(root, &pending); err != nil {
				t.Fatal(err)
			}
			if logins, err := readRetiredLogins(root); err != nil || len(logins) != 0 {
				t.Fatalf("%s cut %d: retired logins during the WAL (%v, %v)", kind, cut, logins, err)
			}
			if ackRetiredLogin(root, "move", core.CredentialFingerprint(grant(true))) == nil {
				t.Fatalf("%s cut %d: acknowledged during the WAL", kind, cut)
			}
			if cut >= 1 {
				reloadCommitWrite(t, live, string(grant(false)))
			}
			if cut >= 2 {
				destination := ownership
				destination.ProfileID = "already-promoted"
				if err := destination.Write(filepath.Join(root, "ownership.json")); err != nil {
					t.Fatal(err)
				}
				if err := launch.Write(filepath.Join(root, "launch.json")); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := RollForwardPendingReloadIfAny(root); err != nil {
				t.Fatalf("%s cut %d: %v", kind, cut, err)
			}
			logins, err := readRetiredLogins(root)
			if err != nil {
				t.Fatal(err)
			}
			if len(logins) != 1 {
				t.Fatalf("%s cut %d: %d retired logins", kind, cut, len(logins))
			}
			if logins[0].ProfileID != "source" {
				t.Fatalf("%s cut %d: profile %q", kind, cut, logins[0].ProfileID)
			}
			if !bytes.Equal(logins[0].Bytes, grant(true)) {
				t.Fatalf("%s cut %d: retired %s", kind, cut, logins[0].Bytes)
			}
			if got := reloadCommitRead(t, live); got != string(core.CredentialCopyForHarness(kind, grant(true))) {
				t.Fatalf("%s cut %d: live %s", kind, cut, got)
			}
			path, err := retiredLoginPath(root, "move")
			if err != nil {
				t.Fatal(err)
			}
			requireOwnerOnly(t, path, 0o600)
			for range 2 {
				if err := ackRetiredLogin(root, "move", core.CredentialFingerprint(grant(true))); err != nil {
					t.Fatal(err)
				}
			}
			if logins, err := readRetiredLogins(root); err != nil || len(logins) != 0 {
				t.Fatalf("%s cut %d: retired logins after the ack (%v, %v)", kind, cut, logins, err)
			}
			if ackRetiredLogin(root, "../launch", "unused") == nil {
				t.Fatal("acknowledged a path outside the receipts")
			}
		}
	}
}

func TestReloadCommitNeverCapturesSharedOrStrippedLogins(t *testing.T) {
	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	if err := os.Mkdir(home, 0o777); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(dir, "canonical")
	reloadCommitWrite(t, outside, `{"last_refresh":"2026-11-25T00:00:00Z"}`)
	if _, err := core.InstallObstructingLink(outside, filepath.Join(home, "auth.json")); err != nil {
		t.Fatal(err)
	}
	expectNone := func(kind core.HarnessKind) {
		t.Helper()
		bytes, err := core.ReadHarvestableCopiedLogin(kind, home)
		if err != nil {
			t.Fatal(err)
		}
		if bytes != nil {
			t.Fatalf("%s harvested %s", kind, bytes)
		}
	}
	expectNone(core.HarnessKindCodex)
	if err := os.Mkdir(filepath.Join(dir, "credentials"), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := core.InstallDirectoryLink(filepath.Join(dir, "credentials"), filepath.Join(home, "credentials")); err != nil {
		t.Fatal(err)
	}
	expectNone(core.HarnessKindKimi)
	reloadCommitWrite(t, filepath.Join(home, ".credentials.json"), `{"claudeAiOauth":{"expiresAt":9999999999999}}`)
	expectNone(core.HarnessKindClaude)
	for _, kind := range []core.HarnessKind{core.HarnessKindOpenCode, core.HarnessKindDsh} {
		expectNone(kind)
	}
}

func TestReloadCommitPrecommitFailureCannotPinAnOldGrantForRetry(t *testing.T) {
	root := t.TempDir()
	pending := reloadCommitFixture(t, root)
	home := filepath.Join(root, "home")
	launch := launchConfig(home)
	if err := launch.Write(filepath.Join(root, "launch.json")); err != nil {
		t.Fatal(err)
	}
	reloadCommitWrite(t, filepath.Join(root, "ownership.json"),
		`{"version":3,"session_id":"session","profile_id":"source","bundle_id":"bundle","target_template_id":"target"}`)
	reloadCommitWrite(t, filepath.Join(home, "auth.json"), `{"last_refresh":"2026-11-24T00:00:00Z","tokens":{"refresh_token":"grant"}}`)
	candidate := filepath.Join(root, "reload-candidates/candidate")
	saved := filepath.Join(root, "saved-candidate")
	if err := os.Rename(candidate, saved); err != nil {
		t.Fatal(err)
	}
	if commitPendingReload(root, &pending) == nil {
		t.Fatal("committed without its candidate")
	}
	if _, err := os.Stat(filepath.Join(root, core.PendingReloadFile)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a failed commit left its WAL: %v", err)
	}
	path, err := retiredLoginPath(root, "move")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a failed commit left a receipt: %v", err)
	}
	if err := os.Rename(saved, candidate); err != nil {
		t.Fatal(err)
	}
	refreshed := `{"last_refresh":"2026-11-25T00:00:00Z","tokens":{"refresh_token":"grant"}}`
	reloadCommitWrite(t, filepath.Join(home, "auth.json"), refreshed)
	if err := commitPendingReload(root, &pending); err != nil {
		t.Fatal(err)
	}
	record, err := readRetiredLoginRecord(root, &pending)
	if err != nil {
		t.Fatal(err)
	}
	if record == nil || record.Login == nil || string(record.Login.Bytes) != refreshed {
		t.Fatalf("receipt %v", record)
	}
}

// applyLoginReload checks the expected outcome and reports whether the
// login was installed. Windows refuses a manifest requesting a Unix link.
func applyLoginReload(t *testing.T, root string, pending *core.PendingInPlaceReload, shared bool) bool {
	t.Helper()
	_, err := applyCommittedReload(root, pending)
	if shared && runtime.GOOS == "windows" {
		if err == nil || err.Error() != "shared reload login requires Unix symlinks" {
			t.Fatalf("shared login refusal: %v", err)
		}
		return false
	}
	if err != nil {
		t.Fatal(err)
	}
	return true
}

func TestReloadCommitRetiredGrantsNeverCrossProfilesOrReplaceSharedLinks(t *testing.T) {
	for _, shared := range []bool{false, true} {
		root := t.TempDir()
		pending := reloadCommitFixture(t, root)
		candidate := filepath.Join(root, "reload-candidates/candidate")
		home := filepath.Join(root, "home")
		fresh := `{"last_refresh":"2026-11-25T00:00:00Z","tokens":{"refresh_token":"grant"}}`
		stale := `{"last_refresh":"2026-11-24T00:00:00Z","tokens":{"refresh_token":"grant"}}`
		reloadCommitWrite(t, filepath.Join(home, "auth.json"), fresh)
		reloadCommitWrite(t, filepath.Join(candidate, "profile/auth.json"), stale)
		source := map[string]any{"version": 3, "session_id": "session", "profile_id": "source",
			"bundle_id": "bundle", "target_template_id": "target"}
		encoded, err := json.Marshal(source)
		if err != nil {
			t.Fatal(err)
		}
		reloadCommitWrite(t, filepath.Join(root, "ownership.json"), string(encoded))
		destination := maps.Clone(source)
		if !shared {
			destination["profile_id"] = "different-profile"
		}
		encoded, err = json.Marshal(destination)
		if err != nil {
			t.Fatal(err)
		}
		reloadCommitWrite(t, filepath.Join(candidate, "ownership.json"), string(encoded))
		launch := launchConfig(home)
		if err := launch.Write(filepath.Join(root, "launch.json")); err != nil {
			t.Fatal(err)
		}
		if err := launch.Write(filepath.Join(candidate, "launch.json")); err != nil {
			t.Fatal(err)
		}
		var manifest core.ReloadCandidateManifest
		if err := json.Unmarshal([]byte(reloadCommitRead(t, filepath.Join(candidate, "manifest.json"))), &manifest); err != nil {
			t.Fatal(err)
		}
		if shared {
			manifest.SharedLogin = reloadSharedLogin(root)
		} else {
			manifest.SharedLogin = nil
		}
		encoded, err = json.Marshal(manifest)
		if err != nil {
			t.Fatal(err)
		}
		reloadCommitWrite(t, filepath.Join(candidate, "manifest.json"), string(encoded))
		if err := commitPendingReload(root, &pending); err != nil {
			t.Fatal(err)
		}
		if !applyLoginReload(t, root, &pending, shared) {
			continue
		}
		logins, err := readRetiredLogins(root)
		if err != nil {
			t.Fatal(err)
		}
		if len(logins) == 0 || string(logins[0].Bytes) != fresh {
			t.Fatalf("shared %v: retired %v", shared, logins)
		}
		if shared {
			info, err := os.Lstat(filepath.Join(home, "auth.json"))
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode()&fs.ModeSymlink == 0 {
				t.Fatal("the shared login link was replaced")
			}
			if got := reloadCommitRead(t, filepath.Join(root, "shared-auth")); got != "shared login" {
				t.Fatalf("shared login %q", got)
			}
		} else if got := reloadCommitRead(t, filepath.Join(home, "auth.json")); got != stale {
			t.Fatalf("a retired grant crossed profiles: %s", got)
		}
	}
}

func TestReloadCommitRetiredRotationsWinTiesButAStrictlyNewerCandidateWins(t *testing.T) {
	equalRetired := `{"last_refresh":"2026-11-25T00:00:00Z","tokens":{"refresh_token":"retired"}}`
	equalCandidate := `{"last_refresh":"2026-11-25T00:00:00Z","tokens":{"refresh_token":"candidate"}}`
	older := `{"last_refresh":"2026-11-24T00:00:00Z","tokens":{"refresh_token":"retired"}}`
	unknownRetired := `{"tokens":{"refresh_token":"retired"}}`
	unknownCandidate := `{"tokens":{"refresh_token":"candidate"}}`
	for _, c := range []struct{ retired, candidate, expected string }{
		{equalRetired, equalCandidate, equalRetired},
		{unknownRetired, unknownCandidate, unknownRetired},
		{older, equalCandidate, equalCandidate},
	} {
		root := t.TempDir()
		pending := reloadCommitCopiedFixture(t, root, core.HarnessKindCodex, []byte(c.retired), []byte(c.candidate))
		if err := commitPendingReload(root, &pending); err != nil {
			t.Fatal(err)
		}
		if _, err := applyCommittedReload(root, &pending); err != nil {
			t.Fatal(err)
		}
		// A restored retired login is a copy: it omits the refresh token the
		// receipt carries. A candidate is staged already stripped.
		expected := c.expected
		if expected == c.retired {
			expected = string(core.CredentialCopyForHarness(core.HarnessKindCodex, []byte(c.retired)))
		}
		if got := reloadCommitRead(t, filepath.Join(root, "home/auth.json")); got != expected {
			t.Fatalf("retired %s, candidate %s: live %s", c.retired, c.candidate, got)
		}
	}
}

func TestReloadCommitLegacyWalNeverCapturesAPartiallyPromotedDestinationAsSource(t *testing.T) {
	root := t.TempDir()
	sourceA := `{"last_refresh":"2026-11-24T00:00:00Z","tokens":{"account_id":"A"}}`
	destinationB := `{"last_refresh":"2026-11-25T00:00:00Z","tokens":{"account_id":"B"}}`
	pending := reloadCommitCopiedFixture(t, root, core.HarnessKindCodex, []byte(sourceA), []byte(destinationB))
	ownershipPath := filepath.Join(root, "reload-candidates/candidate/ownership.json")
	var destination map[string]any
	if err := json.Unmarshal([]byte(reloadCommitRead(t, ownershipPath)), &destination); err != nil {
		t.Fatal(err)
	}
	destination["profile_id"] = "destination-B"
	encoded, err := json.Marshal(destination)
	if err != nil {
		t.Fatal(err)
	}
	reloadCommitWrite(t, ownershipPath, string(encoded))
	// Old workers could clear/overlay the home before publishing ownership.
	reloadCommitWrite(t, filepath.Join(root, "home/auth.json"), destinationB)
	encoded, err = core.SerdeJSON(pending)
	if err != nil {
		t.Fatal(err)
	}
	if err := atomicPrivateWrite(filepath.Join(root, core.PendingReloadFile), encoded); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, retiredLoginsDir)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("receipts before the replay: %v", err)
	}
	if _, err := RollForwardPendingReloadIfAny(root); err != nil {
		t.Fatal(err)
	}
	if logins, err := readRetiredLogins(root); err != nil || len(logins) != 0 {
		t.Fatalf("(%v, %v)", logins, err)
	}
	if _, err := os.Stat(filepath.Join(root, retiredLoginsDir)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the replay captured a receipt: %v", err)
	}
	if got := reloadCommitRead(t, filepath.Join(root, "home/auth.json")); got != destinationB {
		t.Fatalf("live login %s", got)
	}
}

func TestConfiguredLaunchSnapshotsCommittedReload(t *testing.T) {
	root := t.TempDir()
	pending := reloadCommitCopiedFixture(t, root, core.HarnessKindCodex,
		[]byte(`{"tokens":{"account_id":"old"}}`), []byte(`{"tokens":{"account_id":"new"}}`))
	if err := os.Rename(filepath.Join(root, core.ReloadCandidatesDir), filepath.Join(root, core.FencedReloadCandidatesDir)); err != nil {
		t.Fatal(err)
	}
	candidate := filepath.Join(root, core.FencedReloadCandidatesDir, pending.CandidateID)
	if err := os.Rename(filepath.Join(candidate, "launch.json"), filepath.Join(candidate, core.FencedWorkerSettingsFile)); err != nil {
		t.Fatal(err)
	}
	want := reloadCommitRead(t, filepath.Join(candidate, core.FencedWorkerSettingsFile))
	encoded, err := core.SerdeJSON(pending)
	if err != nil {
		t.Fatal(err)
	}
	if err := atomicPrivateWrite(filepath.Join(root, core.FencedPendingReloadFile), encoded); err != nil {
		t.Fatal(err)
	}
	seedPendingLaunch(t, root, LaunchRecord{OperationID: "worker-owner-prior", BuildID: "build-a", BootInputs: "prior-inputs", IncludedReloadID: "earlier-reload"})
	var result LaunchResult
	owner, err := WorkerRootOwnerAcquire(root)
	if err != nil {
		t.Fatal(err)
	}
	result, err = owner.AcceptLaunch(1, "worker-owner-prior", "build-a", "prior-inputs")
	owner.Release()
	if err != nil || result != LaunchDidAccept {
		t.Fatalf("accept previous = %s, %v", result, err)
	}
	result, err = publishFixture(root, 2, LaunchAccepted, "worker-owner-next", "build-b", launchTestSettings("sent"))
	if err != nil || result != LaunchPublished {
		t.Fatalf("publish successor = %s, %v", result, err)
	}
	record, err := ReadLaunchRecord(root)
	if err != nil {
		t.Fatal(err)
	}
	if got := reloadCommitRead(t, record.BootInputs); got != want {
		t.Fatal("boot snapshot does not contain committed reload")
	}
}

func TestConfiguredLaunchRetryAfterReloadBeforeRecord(t *testing.T) {
	root := t.TempDir()
	pending := reloadCommitCopiedFixture(t, root, core.HarnessKindCodex,
		[]byte(`{"tokens":{"account_id":"old"}}`), []byte(`{"tokens":{"account_id":"new"}}`))
	if err := os.Rename(filepath.Join(root, core.ReloadCandidatesDir), filepath.Join(root, core.FencedReloadCandidatesDir)); err != nil {
		t.Fatal(err)
	}
	candidate := filepath.Join(root, core.FencedReloadCandidatesDir, pending.CandidateID)
	if err := os.Rename(filepath.Join(candidate, "launch.json"), filepath.Join(candidate, core.FencedWorkerSettingsFile)); err != nil {
		t.Fatal(err)
	}
	want := reloadCommitRead(t, filepath.Join(candidate, core.FencedWorkerSettingsFile))
	encoded, err := core.SerdeJSON(pending)
	if err != nil {
		t.Fatal(err)
	}
	if err := atomicPrivateWrite(filepath.Join(root, core.FencedPendingReloadFile), encoded); err != nil {
		t.Fatal(err)
	}
	seedPendingLaunch(t, root, LaunchRecord{OperationID: "worker-owner-prior", BuildID: "build-a", BootInputs: "prior-inputs"})
	var result LaunchResult
	owner, err := WorkerRootOwnerAcquire(root)
	if err != nil {
		t.Fatal(err)
	}
	result, err = owner.AcceptLaunch(1, "worker-owner-prior", "build-a", "prior-inputs")
	owner.Release()
	if err != nil || result != LaunchDidAccept {
		t.Fatalf("accept previous = %s, %v", result, err)
	}
	// Crash after roll-forward applied settings, before launch state changed.
	// The marker remains until the launch record names the included reload.
	if _, err := applyCommittedReloadIn(root, &pending, retireAppliedCandidate, fencedReloadLayout, false); err != nil {
		t.Fatal(err)
	}
	result, err = publishFixture(root, 2, LaunchAccepted, "worker-owner-next", "build-b", launchTestSettings("stale"))
	if err != nil || result != LaunchPublished {
		t.Fatalf("retry publication = %s, %v", result, err)
	}
	record, err := ReadLaunchRecord(root)
	if err != nil {
		t.Fatal(err)
	}
	if got := reloadCommitRead(t, record.BootInputs); got != want {
		t.Fatal("retry replaced the committed reload with sent settings")
	}
	if record.IncludedReloadID != pending.OperationID {
		t.Fatalf("included reload = %q, want %q", record.IncludedReloadID, pending.OperationID)
	}
	if _, err := os.Stat(filepath.Join(root, core.FencedPendingReloadFile)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("included marker remains: %v", err)
	}
}

func TestIncludedReloadMarkerRemovedBeforeCandidateRetirement(t *testing.T) {
	root := t.TempDir()
	marker, err := core.SerdeJSON(core.PendingInPlaceReload{OperationID: "reload", CandidateID: "candidate"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, core.FencedPendingReloadFile), marker, 0600); err != nil {
		t.Fatal(err)
	}
	// An occupied retirement name makes the rename fail after the marker is
	// removed; the settled reload must not fail for it (#1712).
	candidates := filepath.Join(root, core.FencedReloadCandidatesDir)
	if err := os.MkdirAll(filepath.Join(candidates, "candidate"), 0700); err != nil {
		t.Fatal(err)
	}
	// A non-empty directory: Windows renames a directory over a file.
	occupied := filepath.Join(candidates, retiredCandidateName("candidate"))
	if err := os.MkdirAll(occupied, 0700); err != nil {
		t.Fatal(err)
	}
	reloadCommitWrite(t, filepath.Join(occupied, "keep"), "occupied")
	if err := removeIncludedReload(root, "reload"); err != nil {
		t.Fatalf("a failed candidate retirement failed the settled reload: %v", err)
	}
	if _, err := os.Stat(filepath.Join(candidates, "candidate")); err != nil {
		t.Fatalf("the unretired candidate is left for the startup sweep: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, core.FencedPendingReloadFile)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("marker remains: %v", err)
	}
}

// Windows flushes a file only through a handle with write access: a
// read-only staged file must still flush and keep its mode, and a hard link
// to the running worker's own image, which Windows will not open for
// writing, is left alone.
func TestReloadTreeSyncFlushesReadOnlyFilesAndSkipsTheWorkerImage(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// Beside the executable, so the hard link stays on its volume.
	tree, err := os.MkdirTemp(filepath.Dir(executable), "reload-sync-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tree) })
	readOnly := filepath.Join(tree, "profile", "read-only")
	if err := os.MkdirAll(filepath.Dir(readOnly), 0o700); err != nil {
		t.Fatal(err)
	}
	reloadCommitWrite(t, readOnly, "staged")
	if err := os.Chmod(readOnly, 0o400); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(readOnly, 0o600) })
	before, err := os.Stat(readOnly)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(tree, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	testLinkWorkerImage(t, filepath.Join(tree, "bin", "git.exe"))
	if err := syncReloadTree(tree); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(readOnly)
	if err != nil {
		t.Fatal(err)
	}
	if after.Mode() != before.Mode() {
		t.Fatalf("read-only file mode %v, was %v", after.Mode(), before.Mode())
	}
}

func TestAcceptancePreservesIncludedReloadMarker(t *testing.T) {
	root := t.TempDir()
	seedPendingLaunch(t, root, LaunchRecord{OperationID: "worker-owner-prior", BuildID: "build-a", BootInputs: "prior-inputs"})
	var result LaunchResult
	owner, err := WorkerRootOwnerAcquire(root)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Release()
	record, err := ReadLaunchRecord(root)
	if err != nil {
		t.Fatal(err)
	}
	record.IncludedReloadID = "reload-operation"
	if err := owner.writeLaunchRecord(record); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, core.FencedReloadCandidatesDir, "candidate"), 0700); err != nil {
		t.Fatal(err)
	}
	marker, err := core.SerdeJSON(core.PendingInPlaceReload{OperationID: record.IncludedReloadID, CandidateID: "candidate"})
	if err != nil {
		t.Fatal(err)
	}
	if err := atomicPrivateWrite(filepath.Join(root, core.FencedPendingReloadFile), marker); err != nil {
		t.Fatal(err)
	}
	result, err = owner.AcceptLaunch(2, record.OperationID, record.BuildID, record.BootInputs)
	if err != nil || result != LaunchDidAccept {
		t.Fatalf("accept = %s, %v", result, err)
	}
	if got, err := os.ReadFile(filepath.Join(root, core.FencedPendingReloadFile)); err != nil || !bytes.Equal(got, marker) {
		t.Fatalf("included marker changed: %q, %v", got, err)
	}
	accepted, err := ReadLaunchRecord(root)
	if err != nil || accepted.State != LaunchAccepted || accepted.IncludedReloadID != record.IncludedReloadID {
		t.Fatalf("accepted = %#v, %v", accepted, err)
	}
}

func TestPublicationIgnoresIncludedReloadMarkerAfterAcceptance(t *testing.T) {
	root := t.TempDir()
	seedPendingLaunch(t, root, LaunchRecord{OperationID: "worker-owner-prior", BuildID: "build-a", BootInputs: "prior-inputs", IncludedReloadID: "reload-operation"})
	owner, err := WorkerRootOwnerAcquire(root)
	if err != nil {
		t.Fatal(err)
	}
	result, err := owner.AcceptLaunch(1, "worker-owner-prior", "build-a", "prior-inputs")
	owner.Release()
	if err != nil || result != LaunchDidAccept {
		t.Fatalf("accept = %s, %v", result, err)
	}
	if err := os.MkdirAll(filepath.Join(root, core.FencedReloadCandidatesDir, "candidate"), 0700); err != nil {
		t.Fatal(err)
	}
	marker, err := core.SerdeJSON(core.PendingInPlaceReload{OperationID: "reload-operation", CandidateID: "candidate"})
	if err != nil {
		t.Fatal(err)
	}
	if err := atomicPrivateWrite(filepath.Join(root, core.FencedPendingReloadFile), marker); err != nil {
		t.Fatal(err)
	}
	input := launchTestSettings("next")
	result, err = publishFixture(root, 2, LaunchAccepted, "worker-owner-next", "build-b", input)
	if err != nil || result != LaunchPublished {
		t.Fatalf("publish = %s, %v", result, err)
	}
	record, err := ReadLaunchRecord(root)
	if err != nil {
		t.Fatal(err)
	}
	if got := reloadCommitRead(t, record.BootInputs); got != string(input) {
		t.Fatal("leftover marker incorrectly overrode sent settings")
	}
}

func TestAcceptancePreservesMarkerAfterCandidateRetired(t *testing.T) {
	root := t.TempDir()
	seedPendingLaunch(t, root, LaunchRecord{OperationID: "worker-owner-prior", BuildID: "build-a", BootInputs: "prior-inputs", IncludedReloadID: "reload-operation"})
	if err := os.MkdirAll(filepath.Join(root, core.FencedReloadCandidatesDir, retiredCandidateName("candidate")), 0700); err != nil {
		t.Fatal(err)
	}
	marker, err := core.SerdeJSON(core.PendingInPlaceReload{OperationID: "reload-operation", CandidateID: "candidate"})
	if err != nil {
		t.Fatal(err)
	}
	if err := atomicPrivateWrite(filepath.Join(root, core.FencedPendingReloadFile), marker); err != nil {
		t.Fatal(err)
	}
	owner, err := WorkerRootOwnerAcquire(root)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Release()
	result, err := owner.AcceptLaunch(1, "worker-owner-prior", "build-a", "prior-inputs")
	if err != nil || result != LaunchDidAccept {
		t.Fatalf("accept = %s, %v", result, err)
	}
	if got, err := os.ReadFile(filepath.Join(root, core.FencedPendingReloadFile)); err != nil || !bytes.Equal(got, marker) {
		t.Fatalf("included marker changed: %q, %v", got, err)
	}
}

func TestCutoverCommittedReloadWinsSentSettings(t *testing.T) {
	root := t.TempDir()
	pending := reloadCommitCopiedFixture(t, root, core.HarnessKindCodex,
		[]byte(`{"tokens":{"account_id":"old"}}`), []byte(`{"tokens":{"account_id":"new"}}`))
	want := reloadCommitRead(t, filepath.Join(root, core.ReloadCandidatesDir, pending.CandidateID, "launch.json"))
	if err := commitPendingReload(root, &pending); err != nil {
		t.Fatal(err)
	}
	result, err := publishFixture(root, 0, "", "worker-owner-cutover", "build-a", launchTestSettings("sent"))
	if err != nil || result != LaunchPublished {
		t.Fatalf("publish = %s, %v", result, err)
	}
	record, err := ReadLaunchRecord(root)
	if err != nil {
		t.Fatal(err)
	}
	if got := reloadCommitRead(t, record.BootInputs); got != want {
		t.Fatal("boot inputs did not preserve committed reload")
	}
	for _, path := range []string{filepath.Join(root, "launch.json"), filepath.Join(root, core.PendingReloadFile), filepath.Join(root, core.FencedPendingReloadFile)} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s remains after publication: %v", path, err)
		}
	}
}

func TestCutoverResumesAfterMovingLegacyCandidate(t *testing.T) {
	root := t.TempDir()
	pending := reloadCommitCopiedFixture(t, root, core.HarnessKindCodex,
		[]byte(`{"tokens":{"account_id":"old"}}`), []byte(`{"tokens":{"account_id":"new"}}`))
	if err := commitPendingReload(root, &pending); err != nil {
		t.Fatal(err)
	}
	newDir := filepath.Join(root, core.FencedReloadCandidatesDir)
	if err := os.MkdirAll(newDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(root, core.ReloadCandidatesDir, pending.CandidateID), filepath.Join(newDir, pending.CandidateID)); err != nil {
		t.Fatal(err)
	}
	// The old worker still sees its marker, but its candidate has moved.
	if _, err := RollForwardPendingReloadIfAny(root); err == nil {
		t.Fatal("legacy roll-forward succeeded without its candidate")
	}
	result, err := publishFixture(root, 0, "", "worker-owner-resume", "build-a", launchTestSettings("sent"))
	if err != nil || result != LaunchPublished {
		t.Fatalf("publish = %s, %v", result, err)
	}
	if _, err := os.Stat(filepath.Join(root, core.PendingReloadFile)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("legacy marker remains: %v", err)
	}
}

func TestReloadCommitPreWalRecaptureReplacesOrRemovesStaleReceipts(t *testing.T) {
	for _, removeLogin := range []bool{false, true} {
		root := t.TempDir()
		old := `{"last_refresh":"2026-11-24T00:00:00Z","tokens":{"refresh_token":"grant"}}`
		fresh := `{"last_refresh":"2026-11-25T00:00:00Z","tokens":{"refresh_token":"grant"}}`
		pending := reloadCommitCopiedFixture(t, root, core.HarnessKindCodex, []byte(old), []byte(fresh))
		if err := captureRetiredLogin(root, &pending); err != nil {
			t.Fatal(err)
		}
		if record, err := readRetiredLoginRecord(root, &pending); err != nil || record == nil {
			t.Fatalf("(%v, %v)", record, err)
		}
		if _, err := os.Stat(filepath.Join(root, core.PendingReloadFile)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("capture wrote the WAL: %v", err)
		}
		if removeLogin {
			if err := os.Remove(filepath.Join(root, "home/auth.json")); err != nil {
				t.Fatal(err)
			}
		} else {
			reloadCommitWrite(t, filepath.Join(root, "home/auth.json"), fresh)
		}
		if err := commitPendingReload(root, &pending); err != nil {
			t.Fatal(err)
		}
		record, err := readRetiredLoginRecord(root, &pending)
		if err != nil {
			t.Fatal(err)
		}
		if removeLogin {
			if record != nil {
				t.Fatalf("a stale receipt survived: %v", record.Login)
			}
		} else if record == nil || record.Login == nil || string(record.Login.Bytes) != fresh {
			t.Fatalf("receipt %v", record)
		}
	}
}

func reloadCommitCopiedFixture(t *testing.T, root string, kind core.HarnessKind, source []byte, destination []byte) core.PendingInPlaceReload {
	t.Helper()
	pending := reloadCommitFixture(t, root)
	candidate := filepath.Join(root, "reload-candidates/candidate")
	home := filepath.Join(root, "home")
	relative, ok := core.CopiedLoginRelativePath(kind)
	if !ok {
		t.Fatalf("%s has no copied login", kind)
	}
	ownership := `{"version":3,"session_id":"session","profile_id":"source","bundle_id":"bundle","target_template_id":"target"}`
	reloadCommitWrite(t, filepath.Join(root, "ownership.json"), ownership)
	reloadCommitWrite(t, filepath.Join(candidate, "ownership.json"), ownership)
	launch := launchConfig(home)
	launch.Harness = kind
	if err := launch.Write(filepath.Join(root, "launch.json")); err != nil {
		t.Fatal(err)
	}
	if err := launch.Write(filepath.Join(candidate, "launch.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(filepath.Join(home, relative)), 0o777); err != nil {
		t.Fatal(err)
	}
	reloadCommitWrite(t, filepath.Join(home, relative), string(source))
	if destination != nil {
		staged := filepath.Join(candidate, "profile", relative)
		if err := os.MkdirAll(filepath.Dir(staged), 0o777); err != nil {
			t.Fatal(err)
		}
		reloadCommitWrite(t, staged, string(destination))
	}
	var manifest core.ReloadCandidateManifest
	if err := json.Unmarshal([]byte(reloadCommitRead(t, filepath.Join(candidate, "manifest.json"))), &manifest); err != nil {
		t.Fatal(err)
	}
	manifest.Harness = kind
	manifest.SharedLogin = nil
	first, _, _ := strings.Cut(relative, "/")
	manifest.ClearPaths = append(manifest.ClearPaths, first)
	encoded, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	reloadCommitWrite(t, filepath.Join(candidate, "manifest.json"), string(encoded))
	return pending
}

func TestReloadCommitRestoresMissingCopiesButNeverSharedLogins(t *testing.T) {
	for _, kind := range []core.HarnessKind{core.HarnessKindCodex, core.HarnessKindKimi, core.HarnessKindClaude} {
		for _, shared := range []bool{false, true} {
			root := t.TempDir()
			login := []byte(`{"last_refresh":"2026-11-25T00:00:00Z","refresh_token":"retired"}`)
			switch kind {
			case core.HarnessKindCodex:
				login = []byte(`{"last_refresh":"2026-11-25T00:00:00Z","tokens":{"refresh_token":"retired"}}`)
			case core.HarnessKindClaude:
				login = []byte(`{"claudeAiOauth":{"refreshToken":"retired","expiresAt":1795564800000}}`)
			default:
			}
			pending := reloadCommitCopiedFixture(t, root, kind, login, nil)
			relative, _ := core.CopiedLoginRelativePath(kind)
			if shared {
				manifestPath := filepath.Join(root, "reload-candidates/candidate/manifest.json")
				var manifest core.ReloadCandidateManifest
				if err := json.Unmarshal([]byte(reloadCommitRead(t, manifestPath)), &manifest); err != nil {
					t.Fatal(err)
				}
				manifest.SharedLogin = &core.ReloadSharedLogin{
					RelativeMarker: relative,
					SourcePath:     filepath.Join(root, "shared-auth"),
				}
				encoded, err := json.Marshal(manifest)
				if err != nil {
					t.Fatal(err)
				}
				reloadCommitWrite(t, manifestPath, string(encoded))
			}
			if err := commitPendingReload(root, &pending); err != nil {
				t.Fatal(err)
			}
			if !applyLoginReload(t, root, &pending, shared) {
				continue
			}
			path := filepath.Join(root, "home", relative)
			if shared {
				info, err := os.Lstat(path)
				if err != nil {
					t.Fatal(err)
				}
				if info.Mode()&fs.ModeSymlink == 0 {
					t.Fatalf("%s: the shared login was replaced", kind)
				}
				if got := reloadCommitRead(t, path); got != "shared login" {
					t.Fatalf("%s: shared login %q", kind, got)
				}
				continue
			}
			if got := reloadCommitRead(t, path); got != string(core.CredentialCopyForHarness(kind, login)) {
				t.Fatalf("%s: restored %s", kind, got)
			}
			requireOwnerOnly(t, path, 0o600)
			// The fixture made the home before the reload, so Windows keeps
			// its ACL; a directory the reload made below it is private.
			if directory := filepath.Dir(path); directory != filepath.Join(root, "home") || runtime.GOOS != "windows" {
				requireOwnerOnly(t, directory, 0o700)
			}
		}
	}
}

func TestReloadCommitCorruptSourceLoginNeverBlocksLiveOrWalPromotion(t *testing.T) {
	for _, corrupt := range []string{"", "{"} {
		for _, replay := range []bool{false, true} {
			root := t.TempDir()
			valid := `{"last_refresh":"2026-11-25T00:00:00Z","tokens":{"refresh_token":"valid"}}`
			pending := reloadCommitCopiedFixture(t, root, core.HarnessKindCodex, []byte(corrupt), []byte(valid))
			if replay {
				encoded, err := core.SerdeJSON(pending)
				if err != nil {
					t.Fatal(err)
				}
				if err := atomicPrivateWrite(filepath.Join(root, core.PendingReloadFile), encoded); err != nil {
					t.Fatal(err)
				}
				if _, err := RollForwardPendingReloadIfAny(root); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := commitPendingReload(root, &pending); err != nil {
					t.Fatal(err)
				}
				record, err := readRetiredLoginRecord(root, &pending)
				if err != nil {
					t.Fatal(err)
				}
				if record != nil {
					t.Fatalf("a corrupt source login was retired: %v", record.Login)
				}
				if _, err := applyCommittedReload(root, &pending); err != nil {
					t.Fatal(err)
				}
			}
			if logins, err := readRetiredLogins(root); err != nil || len(logins) != 0 {
				t.Fatalf("(%v, %v)", logins, err)
			}
			if got := reloadCommitRead(t, filepath.Join(root, "home/auth.json")); got != valid {
				t.Fatalf("live login %s", got)
			}
			if _, err := os.Stat(filepath.Join(root, core.PendingReloadFile)); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("the WAL survived: %v", err)
			}
		}
	}
}

func TestReloadCommitRetiredPagesFitFramesAndAdvanceEvenWithATinyBudget(t *testing.T) {
	root := t.TempDir()
	if err := reloadDirectory(filepath.Join(root, retiredLoginsDir)); err != nil {
		t.Fatal(err)
	}
	padding, err := json.Marshal(map[string]string{"padding": strings.Repeat("x", 800000)})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"a", "a-1", "a-1-1", "b"} {
		login := core.RetiredLoginSnapshot{
			ID:                id,
			ProfileID:         "source",
			Harness:           core.HarnessKindCodex,
			StoreID:           "store",
			LoginRelativePath: "auth.json",
			Bytes:             padding,
		}
		path, err := retiredLoginPath(root, id)
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := json.Marshal(retiredLoginRecord{OperationID: id, StoreID: "store", Login: &login})
		if err != nil {
			t.Fatal(err)
		}
		if err := atomicPrivateWrite(path, encoded); err != nil {
			t.Fatal(err)
		}
	}
	tiny, hasMore, err := readRetiredLoginsPage(root, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(tiny) != 1 || !hasMore {
		t.Fatalf("a tiny budget read %d logins, more %v", len(tiny), hasMore)
	}
	var after *string
	var ids []string
	pages := 0
	for {
		logins, hasMore, err := readRetiredLoginsPage(root, after, core.RetiredLoginPageRawBytes)
		if err != nil {
			t.Fatal(err)
		}
		if len(logins) > 0 {
			last := logins[len(logins)-1].ID
			after = &last
		} else {
			after = nil
		}
		for _, login := range logins {
			ids = append(ids, login.ID)
		}
		response := core.RelayResponseEnvelope{
			RequestID:       "page",
			ProtocolVersion: 93,
			Body: core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadRetiredLogins{
				Logins:   logins,
				HasMore:  hasMore,
				Deferred: false,
			}},
		}
		encoded, err := json.Marshal(response)
		if err != nil {
			t.Fatal(err)
		}
		if len(encoded) >= core.MaxFrameBytes {
			t.Fatalf("a page of %d bytes", len(encoded))
		}
		var roundTrip core.RelayResponseEnvelope
		if err := json.Unmarshal(encoded, &roundTrip); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(roundTrip, response) {
			t.Fatalf("the page did not round-trip:\n%#v\n%#v", roundTrip, response)
		}
		pages++
		if !hasMore {
			break
		}
	}
	if pages != 2 {
		t.Fatalf("%d pages", pages)
	}
	if want := []string{"a", "a-1", "a-1-1", "b"}; !slices.Equal(ids, want) {
		t.Fatalf("ids %q", ids)
	}
}

func reloadSharedLogin(root string) *core.ReloadSharedLogin {
	return &core.ReloadSharedLogin{RelativeMarker: "auth.json", SourcePath: filepath.Join(root, "shared-auth")}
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
	launch := launchConfig(home)
	if err := launch.Write(filepath.Join(candidate, "launch.json")); err != nil {
		t.Fatal(err)
	}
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
		ClearGithubToken:  true,
	}
	// Only local bare workers receive a linked login.
	if runtime.GOOS != "windows" {
		manifest.SharedLogin = reloadSharedLogin(root)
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

// Hard-won: 075843136: in-place Move restaged canonical memory over unsynced replica edits
func TestReloadCommitPreservesUnsyncedProjectMemoryEditAndDeletion(t *testing.T) {
	root := t.TempDir()
	pending := reloadCommitFixture(t, root)
	home := filepath.Join(root, "home")
	candidate := filepath.Join(root, "reload-candidates/candidate")
	replica := filepath.Join(home, "projects/replica/memory")
	baseline := filepath.Join(home, "projects/replica/.hel-memory-baseline")
	seed := core.ProjectMemorySeedRoot(baseline)
	for _, path := range []string{replica, baseline, seed} {
		if err := os.MkdirAll(path, 0o777); err != nil {
			t.Fatal(err)
		}
	}
	old := strings.Repeat("canonical memory before local edits\n", 4096)
	edited := strings.Repeat("local unsynced changes survive\n", 4096)
	for _, path := range []string{baseline, seed} {
		reloadCommitWrite(t, filepath.Join(path, "note.md"), old)
		reloadCommitWrite(t, filepath.Join(path, "deleted.md"), "deleted locally")
	}
	reloadCommitWrite(t, filepath.Join(replica, "note.md"), edited)
	launch := launchConfig(home)
	launch.ProjectMemory = &core.ProjectMemoryLaunchConfig{
		HistorySocket:   nil,
		ProjectKey:      "key",
		Root:            replica,
		BaselineRoot:    baseline,
		RepositoryRoots: map[string]string{},
	}
	if err := launch.Write(filepath.Join(candidate, "launch.json")); err != nil {
		t.Fatal(err)
	}
	if err := commitPendingReload(root, &pending); err != nil {
		t.Fatal(err)
	}
	if _, err := applyCommittedReload(root, &pending); err != nil {
		t.Fatal(err)
	}
	if got := reloadCommitRead(t, filepath.Join(replica, "note.md")); got != edited {
		t.Fatalf("replica note %q", got)
	}
	if _, err := os.Stat(filepath.Join(replica, "deleted.md")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the locally deleted note came back: %v", err)
	}
	if got := reloadCommitRead(t, filepath.Join(baseline, "note.md")); got != old {
		t.Fatalf("baseline note %q", got)
	}
	if got := reloadCommitRead(t, filepath.Join(baseline, "deleted.md")); got != "deleted locally" {
		t.Fatalf("baseline deleted note %q", got)
	}
	if _, err := os.Stat(seed); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the seed survived: %v", err)
	}
}

// reloadWaitForPathGone waits for a detached sweep to remove path.
func reloadWaitForPathGone(t *testing.T, path string) {
	t.Helper()
	for range 200 {
		if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s was not removed", path)
}

// reloadWaitForDirEmpty waits for a detached sweep to empty path.
func reloadWaitForDirEmpty(t *testing.T, path string) {
	t.Helper()
	for range 200 {
		entries, err := os.ReadDir(path)
		if err != nil || len(entries) == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s was not emptied", path)
}

// Hard-won: #1712: a committed in-place Move was reported failed, and its
// session put in Error, because removing the consumed candidate returned
// ENOTEMPTY after the destination profile and launch were already published.
func TestCommittedReloadRetiresTheCandidateForTheWorkerGC(t *testing.T) {
	root := t.TempDir()
	pending := reloadCommitFixture(t, root)
	if err := commitPendingReload(root, &pending); err != nil {
		t.Fatal(err)
	}
	candidate := filepath.Join(root, core.ReloadCandidatesDir, pending.CandidateID)
	retired := filepath.Join(root, core.ReloadCandidatesDir, ".retired-candidate")
	applied, err := applyCommittedReload(root, &pending)
	if err != nil {
		t.Fatal(err)
	}
	if applied.CandidateID != pending.CandidateID {
		t.Fatalf("candidate = %s", applied.CandidateID)
	}
	if _, err := os.Lstat(candidate); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the consumed candidate leaves the staging namespace: %v", err)
	}
	if info, err := os.Stat(retired); err != nil || !info.IsDir() {
		t.Fatalf("the worker's GC owns the retired tree, not the commit: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, core.PendingReloadFile)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the write-ahead record survived: %v", err)
	}
	if got, want := reloadCommitRead(t, filepath.Join(root, "launch.json")), reloadCommitRead(t, filepath.Join(retired, "launch.json")); got != want {
		t.Fatalf("launch.json = %q, want %q", got, want)
	}
	if got := reloadCommitRead(t, filepath.Join(root, "home/config.toml")); got != "destination" {
		t.Fatalf("config.toml = %q", got)
	}
	// The next worker start sweeps the retired tree and serves the committed
	// launch instead of failing startup.
	operation, err := RollForwardPendingReloadIfAny(root)
	if err != nil {
		t.Fatal(err)
	}
	if operation != nil {
		t.Fatalf("rolled forward %s", *operation)
	}
	reloadWaitForPathGone(t, retired)
}

func TestAFailedCandidateRetirementDoesNotUnsettleTheCommittedReload(t *testing.T) {
	root := t.TempDir()
	pending := reloadCommitFixture(t, root)
	if err := commitPendingReload(root, &pending); err != nil {
		t.Fatal(err)
	}
	candidate := filepath.Join(root, core.ReloadCandidatesDir, pending.CandidateID)
	applied, err := applyCommittedReloadWith(root, &pending, func(candidate, retired string) error {
		if info, err := os.Stat(candidate); err != nil || !info.IsDir() {
			t.Errorf("the candidate is not a directory: %v", err)
		}
		if name := filepath.Base(retired); name != ".retired-candidate" {
			t.Errorf("retired name = %s", name)
		}
		return syscall.ENOTEMPTY
	})
	if err != nil {
		t.Fatalf("a garbage candidate must not unsettle the committed reload: %v", err)
	}
	if applied.CandidateID != pending.CandidateID {
		t.Fatalf("candidate = %s", applied.CandidateID)
	}
	if info, err := os.Stat(candidate); err != nil || !info.IsDir() {
		t.Fatalf("a failed retirement leaves the candidate for the next worker start: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, core.PendingReloadFile)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the write-ahead record survived: %v", err)
	}
	if got := reloadCommitRead(t, filepath.Join(root, "home/config.toml")); got != "destination" {
		t.Fatalf("config.toml = %q", got)
	}
	operation, err := RollForwardPendingReloadIfAny(root)
	if err != nil {
		t.Fatal(err)
	}
	if operation != nil {
		t.Fatalf("rolled forward %s", *operation)
	}
	reloadWaitForPathGone(t, candidate)
}

func TestACandidateIDCannotUseTheRetiredNamespace(t *testing.T) {
	if err := core.ValidateCandidateID("candidate"); err != nil {
		t.Fatal(err)
	}
	if err := core.ValidateCandidateID(".retired-candidate"); err == nil {
		t.Fatal("a candidate id took the retired namespace")
	}
}

func TestTheWorkerGCSweepsTheRetiredCandidate(t *testing.T) {
	root := t.TempDir()
	retired := filepath.Join(root, core.ReloadCandidatesDir, ".retired-candidate")
	if err := os.MkdirAll(filepath.Join(retired, "nested"), 0o777); err != nil {
		t.Fatal(err)
	}
	reloadCommitWrite(t, filepath.Join(retired, "nested/keep.md"), "x")
	sweepRetiredCandidate(root, "candidate")
	if _, err := os.Lstat(retired); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the retired candidate survived: %v", err)
	}
}

func TestTheWorkerGCRemovesAStrayFileFromTheCandidatesDirectory(t *testing.T) {
	root := t.TempDir()
	candidates := filepath.Join(root, core.ReloadCandidatesDir)
	if err := os.MkdirAll(candidates, 0o777); err != nil {
		t.Fatal(err)
	}
	stray := filepath.Join(candidates, "stray")
	reloadCommitWrite(t, stray, "x")
	retireAbandonedCandidates(root)
	if _, err := os.Lstat(stray); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the stray stayed in the live namespace: %v", err)
	}
	spawnAbandonedCandidateCleanup(root)
	reloadWaitForDirEmpty(t, filepath.Join(root, abandonedCandidatesDir))
}

// Hard-won: #1712: a candidate id from a legacy request must not become a
// path component that escapes the candidates directory.
func TestTheWorkerGCRefusesACandidateIDThatWouldEscapeTheCandidatesDirectory(t *testing.T) {
	root := t.TempDir()
	candidates := filepath.Join(root, core.ReloadCandidatesDir)
	// `.retired-x/../../victim` resolves to `root/victim`.
	if err := os.MkdirAll(filepath.Join(candidates, ".retired-x"), 0o777); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(root, "victim")
	if err := os.MkdirAll(victim, 0o777); err != nil {
		t.Fatal(err)
	}
	reloadCommitWrite(t, filepath.Join(victim, "keep.md"), "x")
	sweepRetiredCandidate(root, "x/../../victim")
	if _, err := os.Stat(filepath.Join(victim, "keep.md")); err != nil {
		t.Fatalf("the sweep escaped the candidates directory: %v", err)
	}
}

// Hard-won: #1712: a leftover reload candidate that would not delete made
// worker startup report "recover committed harness reload: Directory not
// empty", so a session whose profile switch had committed could not start.
func TestAnAbandonedCandidateThatWillNotDeleteDoesNotFailWorkerStart(t *testing.T) {
	root := t.TempDir()
	abandoned := filepath.Join(root, abandonedCandidatesDir)
	for _, directory := range []string{"stuck", "sweepable"} {
		if err := os.MkdirAll(filepath.Join(abandoned, directory), 0o777); err != nil {
			t.Fatal(err)
		}
	}
	reloadCommitWrite(t, filepath.Join(abandoned, "stuck/keep"), "keep")
	reloadCommitWrite(t, filepath.Join(abandoned, "sweepable/old"), "old")
	// This is the loop production startup hands to its detached cleanup;
	// one failing tree must not stop its siblings.
	sweepAbandonedCandidatesWith(abandoned, func(path string) error {
		if filepath.Base(path) == "stuck" {
			return syscall.ENOTEMPTY
		}
		return reloadRemove(path)
	})
	if _, err := os.Stat(filepath.Join(abandoned, "stuck")); err != nil {
		t.Fatalf("stuck was removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(abandoned, "sweepable")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("sweepable survived: %v", err)
	}
}

// Hard-won: b15961b: abandoned-candidate retirement failure blocked worker startup
func TestAbandonedCandidateRetirementFailureDoesNotBlockStartup(t *testing.T) {
	root := t.TempDir()
	candidates := filepath.Join(root, core.ReloadCandidatesDir)
	if err := os.MkdirAll(filepath.Join(candidates, "leftover"), 0o777); err != nil {
		t.Fatal(err)
	}
	reloadCommitWrite(t, filepath.Join(candidates, "leftover/launch.json"), "x")
	reloadCommitWrite(t, filepath.Join(root, abandonedCandidatesDir), "not a directory")
	operation, err := RollForwardPendingReloadIfAny(root)
	if err != nil {
		t.Fatal(err)
	}
	if operation != nil {
		t.Fatalf("operation = %q", *operation)
	}
	if _, err := os.Stat(filepath.Join(candidates, "leftover")); err != nil {
		t.Fatalf("the leftover candidate must still be reported: %v", err)
	}
}

func TestAbandonedCandidatesLeaveTheLiveNamespaceBeforeCleanup(t *testing.T) {
	root := t.TempDir()
	candidates := filepath.Join(root, core.ReloadCandidatesDir)
	if err := os.MkdirAll(filepath.Join(candidates, "candidate"), 0o777); err != nil {
		t.Fatal(err)
	}
	reloadCommitWrite(t, filepath.Join(candidates, "candidate/launch.json"), "x")
	reloadCommitWrite(t, filepath.Join(candidates, "stray"), "x")
	retireAbandonedCandidates(root)
	entries, err := os.ReadDir(candidates)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("no live candidate may remain when the worker starts serving: %v", entries)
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
	if err := core.InstallDirectoryLink(external, filepath.Join(root, "home")); err != nil {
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
	// The reload made this home where the link was.
	requireOwnerOnly(t, filepath.Join(root, "home"), 0o700)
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
	relay, err := openRelay(t, root, "session-1", "1.0.0")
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
	// Crash before the relay's Committed phase is persisted: dropping the
	// relay releases the root's exclusive lock.
	relay.Shutdown()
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
	relay, err = openRelay(t, root, "session-1", "1.0.0")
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
	relay.Shutdown()
	relay, err = openRelay(t, root, "session-1", "1.0.0")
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
	relay.Shutdown()
	relay, err = openRelay(t, root, "session-1", "1.0.0")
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
		if runtime.GOOS == "windows" {
			reloadCommitWrite(t, filepath.Join(root, "reload-candidates/candidate/profile/auth.json"), "shared login")
		}
		expectedLaunch := reloadCommitRead(t, filepath.Join(root, "reload-candidates/candidate/launch.json"))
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
			"launch.json":                expectedLaunch,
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
		if linked := info.Mode()&fs.ModeSymlink != 0; linked != (runtime.GOOS != "windows") {
			t.Fatalf("cut %d: login linked = %t", cut, linked)
		}
		requireOwnerOnly(t, filepath.Join(root, "launch.json"), 0o600)
		if _, err := os.Lstat(filepath.Join(root, core.PendingReloadFile)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("cut %d: the write-ahead record survived: %v", cut, err)
		}
		if _, err := os.Lstat(filepath.Join(root, "github-token")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("cut %d: the GitHub token survived: %v", cut, err)
		}
		reloadWaitForDirEmpty(t, filepath.Join(root, core.ReloadCandidatesDir))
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
	if _, err := core.InstallObstructingLink(filepath.Join(dir, "shared-auth"), filepath.Join(dir, "reload-candidates/candidate/profile/escape")); err != nil {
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
	if err := core.InstallDirectoryLink(outside, filepath.Join(root, core.ReloadCandidatesDir)); err != nil {
		t.Fatal(err)
	}
	// The sweep is garbage collection; refusing to follow the link must
	// warn and let startup continue.
	if _, err := RollForwardPendingReloadIfAny(root); err != nil {
		t.Fatal(err)
	}
	if got := reloadCommitRead(t, filepath.Join(outside, "keep")); got != "outside data" {
		t.Fatal(got)
	}
}

// A retired login of another profile or harness is kept whatever the
// destination holds: the identity settles it before anything at the
// destination is read, so a destination that cannot be read (a regular file
// where the login's directory should be) does not fail the reload.
// A restore decided on a Codex login that a native commit replaces while the
// restore waits for the commit lock keeps the commit. The restore decides again
// under the lock, so the grant the native commit spent is not overwritten with
// the receipt (#1839).
func TestReloadCommitRestoreKeepsANativeCodexCommitThatLandsWhileItWaits(t *testing.T) {
	root := t.TempDir()
	candidate := filepath.Join(root, "candidate")
	home := filepath.Join(root, "home")
	for _, directory := range []string{candidate, home} {
		if err := os.MkdirAll(directory, 0o777); err != nil {
			t.Fatal(err)
		}
	}
	ownership := []byte(`{"version":3,"session_id":"session","profile_id":"profile","bundle_id":"bundle","target_template_id":"target"}`)
	if err := os.WriteFile(filepath.Join(candidate, "ownership.json"), ownership, 0o666); err != nil {
		t.Fatal(err)
	}
	launch := launchConfig(home)
	if err := launch.Write(filepath.Join(candidate, "launch.json")); err != nil {
		t.Fatal(err)
	}
	// The Codex login sits at the home's root: CODEX_HOME is the home.
	auth := filepath.Join(home, "auth.json")
	older := reconcileCodexLogin("a", "2026-01-01T00:00:00Z")
	if err := os.WriteFile(auth, older, 0o600); err != nil {
		t.Fatal(err)
	}
	receipt := reconcileCodexLogin("b", "2026-01-02T00:00:00Z")
	committed := reconcileCodexLogin("c", "2026-01-03T00:00:00Z")
	record := retiredLoginRecord{
		OperationID: "move",
		StoreID:     "store",
		Login: &core.RetiredLoginSnapshot{
			ID:                "move",
			ProfileID:         "profile",
			Harness:           core.HarnessKindCodex,
			StoreID:           "store",
			LoginRelativePath: "auth.json",
			Bytes:             receipt,
		},
	}
	manifest := core.ReloadCandidateManifest{
		OperationID:       "move",
		ExpectedStoreID:   "store",
		CandidateID:       "candidate",
		Harness:           core.HarnessKindCodex,
		TargetProfileHome: home,
		ClearPaths:        []string{},
		ProtectedPaths:    []string{},
	}

	// A native Codex commit holds its lock. The restore reads the older login,
	// decides to write the receipt, and waits for the lock.
	commitLock, locked, err := core.TryAcquireFileLock(filepath.Join(home, "auth.json.lock"))
	if err != nil || !locked {
		t.Fatalf("take the commit lock: locked=%v err=%v", locked, err)
	}
	done := make(chan error, 1)
	go func() {
		done <- reconcileRetiredLogin(candidate, home, &record, &manifest)
	}()
	time.Sleep(100 * time.Millisecond)
	if got := reloadCommitRead(t, auth); got != string(older) {
		t.Fatalf("the login changed while the native commit held its lock: %s", got)
	}
	// The native commit writes the login it refreshed while it holds the lock.
	if err := core.AtomicWrite(auth, committed); err != nil {
		t.Fatal(err)
	}
	commitLock.Drop()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the restore did not finish after the commit lock was released")
	}
	if got := reloadCommitRead(t, auth); got != string(committed) {
		t.Fatalf("the login is %s, want the native commit", got)
	}
	entries, err := os.ReadDir(home)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".auth.json.") {
			t.Fatalf("a staged login was left behind: %s", entry.Name())
		}
	}
}

// reconcileCodexLogin is a Codex login whose refresh token is refresh, last
// refreshed at lastRefresh.
func reconcileCodexLogin(refresh, lastRefresh string) []byte {
	return []byte(fmt.Sprintf(`{"auth_mode":"chatgpt","tokens":{"access_token":"access-%s","refresh_token":%q},"last_refresh":%q}`,
		refresh, refresh, lastRefresh))
}

func TestReloadCommitARetiredLoginOfAnotherIdentityNeverReadsTheDestination(t *testing.T) {
	root := t.TempDir()
	candidate := filepath.Join(root, "candidate")
	home := filepath.Join(root, "home")
	if err := os.MkdirAll(candidate, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(home, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "credentials"), []byte("not a directory"), 0o666); err != nil {
		t.Fatal(err)
	}
	ownership := []byte(`{"version":3,"session_id":"session","profile_id":"destination","bundle_id":"bundle","target_template_id":"target"}`)
	if err := os.WriteFile(filepath.Join(candidate, "ownership.json"), ownership, 0o666); err != nil {
		t.Fatal(err)
	}
	launch := launchConfig(home)
	if err := launch.Write(filepath.Join(candidate, "launch.json")); err != nil {
		t.Fatal(err)
	}
	record := retiredLoginRecord{
		OperationID: "move",
		StoreID:     "store",
		Login: &core.RetiredLoginSnapshot{
			ID:                "move",
			ProfileID:         "source",
			Harness:           core.HarnessKindKimi,
			StoreID:           "store",
			LoginRelativePath: "credentials/kimi-code.json",
			Bytes:             []byte(`{"expires_at":1}`),
		},
	}
	manifest := core.ReloadCandidateManifest{
		OperationID:       "move",
		ExpectedStoreID:   "store",
		CandidateID:       "candidate",
		Harness:           core.HarnessKindCodex,
		TargetProfileHome: home,
		ClearPaths:        []string{},
		ProtectedPaths:    []string{},
	}
	if err := reconcileRetiredLogin(candidate, home, &record, &manifest); err != nil {
		t.Fatal(err)
	}
	if got := reloadCommitRead(t, filepath.Join(home, "credentials")); got != "not a directory" {
		t.Fatal(got)
	}
}

func TestLegacyReloadCutoverResumesAfterInterruption(t *testing.T) {
	for _, afterMoves := range []bool{false, true} {
		t.Run(fmt.Sprintf("after_moves=%t", afterMoves), func(t *testing.T) {
			root := t.TempDir()
			pending := reloadCommitCopiedFixture(t, root, core.HarnessKindCodex, []byte(`{"tokens":{"account_id":"old"}}`), []byte(`{"tokens":{"account_id":"new"}}`))
			want := reloadCommitRead(t, filepath.Join(root, core.ReloadCandidatesDir, pending.CandidateID, "launch.json"))
			marker, err := core.SerdeJSON(pending)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, core.PendingReloadFile), marker, 0600); err != nil {
				t.Fatal(err)
			}
			if !afterMoves {
				if err := os.WriteFile(filepath.Join(root, core.FencedReloadCandidatesDir), []byte("block"), 0600); err != nil {
					t.Fatal(err)
				}
				_, err := publishFixture(root, 0, "", "worker-owner-cutover", "build", launchTestSettings("input"))
				if err == nil {
					t.Fatal("blocked move succeeded")
				}
				if err := os.Remove(filepath.Join(root, core.FencedReloadCandidatesDir)); err != nil {
					t.Fatal(err)
				}
			} else {
				owner, err := WorkerRootOwnerAcquire(root)
				if err != nil {
					t.Fatal(err)
				}
				err = owner.writeLaunchRecord(LaunchRecord{State: LaunchCutover})
				owner.Release()
				if err != nil {
					t.Fatal(err)
				}
				if err := cutoverLegacyLaunch(root); err != nil {
					t.Fatal(err)
				}
			}
			record, err := ReadLaunchRecord(root)
			if err != nil || record.State != LaunchCutover {
				t.Fatalf("cutover record = %+v, %v", record, err)
			}
			path, err := core.CurrentLocalWorkerSettingsPath(root)
			if err != nil || path != filepath.Join(root, core.FencedWorkerSettingsFile) {
				t.Fatalf("settings = %s, %v", path, err)
			}
			result, err := publishFixture(root, record.Revision, record.State, "worker-owner-cutover", "build", launchTestSettings("input"))
			if err != nil || result != LaunchPublished {
				t.Fatalf("publish = %s, %v", result, err)
			}
			record, err = ReadLaunchRecord(root)
			if err != nil {
				t.Fatal(err)
			}
			if got := reloadCommitRead(t, record.BootInputs); got != want {
				t.Fatalf("boot settings %s, want %s", got, want)
			}
			if _, err := os.Stat(filepath.Join(root, core.PendingReloadFile)); !os.IsNotExist(err) {
				t.Fatalf("legacy marker: %v", err)
			}
		})
	}
}
