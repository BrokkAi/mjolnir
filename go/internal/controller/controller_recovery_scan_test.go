// Port of the `#[cfg(test)]` module of mj-controller/src/controller/recovery_scan.rs.

package controller

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
)

const failedAdoptionChild = "MJ_TEST_FAILED_ADOPTION_CHILD"

// adoptOrphanWorker is the `#[cfg(test)]` method `Controller::adopt_orphan_worker`:
// an adoption nobody can cancel, behind a gate of its own.
func (c *Controller) adoptOrphanWorker(ctx context.Context, sessionID string, targetID string, profileOverride *string, bundleOverride *string, allInstances bool, executor core.CommandExecutor) error {
	request := client.RecoveryAdoptionRequest{
		SessionID:    sessionID,
		TargetID:     targetID,
		Profile:      profileOverride,
		Bundle:       bundleOverride,
		AllInstances: allInstances,
	}
	outcome := c.AdoptOrphanWorkerControlled(ctx, &request, executor, AdoptionControl{
		Cancelled:     context.Background(),
		Progress:      nil,
		Installed:     nil,
		LifecycleGate: core.NewRecoveryGate(),
	})
	// Rust drops the outcome's admission with the rest of it.
	outcome.Admission.Release()
	return outcome.Result.Err
}

// resolveRecoveryWorkspaceID is the `#[cfg(test)]` function
// `resolve_recovery_workspace_id`: worker markers can outlive the controller
// database that created them. Keep a workspace marker only when this
// controller knows its identity; otherwise group the adopted worker under one
// durable recovery workspace.
func resolveRecoveryWorkspaceID(markedWorkspaceID string) (string, error) {
	if markedWorkspaceID == core.DefaultWorkspaceID {
		return markedWorkspaceID, nil
	}
	workspaces, err := store.ListWorkspaces()
	if err != nil {
		return "", err
	}
	if slices.ContainsFunc(workspaces, func(workspace core.WorkspaceRecord) bool { return workspace.ID == markedWorkspaceID }) {
		return markedWorkspaceID, nil
	}
	recovered, err := store.CreateOrGetWorkspace("Recovered")
	if err != nil {
		return "", err
	}
	return recovered.ID, nil
}

// Hard-won: 91163d55: failed orphan adoption became non-retryable instead of preserving ownership
func TestAFailedAdoptionRecordsTheFailureAndStaysRetryable(t *testing.T) {
	skipLocalBareOnWindows(t)
	// MJ_DATA_DIR is process-global, so the database-backed half runs in
	// an exact child test with its own data directory.
	if !checkpointTestsInChild(t, failedAdoptionChild, func(test *targets.IsolatedTest, root string) {
		test.IsolatedStore(root)
	}) {
		return
	}
	// Alone in this child process, so it installs the one writer.
	installIsolatedWriter(t)
	skipWhenUnported(t, func() {
		ctx := context.Background()
		sessionID := "0123456789abcdef0123456789abcdef"
		workers := t.TempDir()
		// Exactly what an adoption commits before its handshake, on a worker
		// root that holds no worker binary, so the handshake cannot succeed.
		record := adoptedSessionRecord(
			sessionID,
			"local-bare",
			"codex",
			core.HarnessKindCodex,
			"project",
			core.DefaultWorkspaceID,
			core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(workers, sessionID)},
		)
		unfinished, err := adoptionUnfinished(&record, "local-bare")
		requireNoError(t, err)
		if !unfinished {
			t.Fatal("the record adoption commits must be the record adoption can retry")
		}
		original := "the original worker failure"
		record.LastError = &original
		requireNoError(t, store.SaveSession(&record))
		config := core.DefaultConfig()
		config.Targets["local-bare"] = core.TargetTemplateLocalBare{}
		state := core.NewStateState()
		state.Sessions.Insert(sessionID, record)
		controller := Controller{Config: config, State: state}

		// Hard-won: 3210bf3: validation failures overwrote a session the request never owned.
		unchanged, err := store.ReadDurableSessionRecord(sessionID)
		requireNoError(t, err)
		if unchanged == nil {
			t.Fatal("the saved session is missing")
		}
		for _, attempt := range []struct {
			target  string
			profile *string
			bundle  *string
		}{
			{"different-target", nil, nil},
			{"local-bare", ctlStr("different-profile"), nil},
			{"local-bare", nil, ctlStr("different-bundle")},
		} {
			if err := controller.adoptOrphanWorker(ctx, sessionID, attempt.target, attempt.profile, attempt.bundle, false, core.ProcessExecutor{}); err == nil {
				t.Fatalf("adopting with target %q, profile %v, bundle %v must fail", attempt.target, attempt.profile, attempt.bundle)
			}
			current, err := store.ReadDurableSessionRecord(sessionID)
			requireNoError(t, err)
			if !reflect.DeepEqual(current, unchanged) {
				t.Fatalf("a validation failure rewrote the session: %+v, want %+v", current, unchanged)
			}
			if labels := core.UpgradeActiveLabels(); len(labels) != 0 {
				t.Fatalf("active labels = %v", labels)
			}
		}

		failure := controller.adoptOrphanWorker(ctx, sessionID, "local-bare", nil, nil, false, core.ProcessExecutor{})
		if failure == nil {
			t.Fatal("a worker root without a worker cannot complete the handshake")
		}
		if !strings.Contains(failure.Error(), "orphan relay") {
			t.Fatalf("unexpected failure: %v", failure)
		}
		session := controller.State.Sessions.GetShared(sessionID)
		if session == nil || session.LastError == nil {
			t.Fatal("the failed handshake was recorded on the session")
		}
		recorded := *session.LastError
		if !strings.Contains(recorded, "orphan adoption failed") {
			t.Fatalf("unexpected recorded failure: %s", recorded)
		}
		if session.State != core.SessionStateDisconnected {
			t.Fatalf("state = %v", session.State)
		}
		stored, err := store.LoadState()
		requireNoError(t, err)
		if stored.Sessions.GetShared(sessionID).LastError == nil || *stored.Sessions.GetShared(sessionID).LastError != recorded {
			t.Fatalf("the adoption failure was not persisted: %v", stored.Sessions.GetShared(sessionID).LastError)
		}

		retry := controller.adoptOrphanWorker(ctx, sessionID, "local-bare", nil, nil, false, core.ProcessExecutor{})
		if retry == nil {
			t.Fatal("the worker is still unreachable")
		}
		if !strings.Contains(retry.Error(), "orphan relay") {
			t.Fatalf("adoption did not retry the handshake: %v", retry)
		}
		if strings.Contains(retry.Error(), "already tracked") {
			t.Fatalf("a session adoption never finished blocked its own retry: %v", retry)
		}
	})
}

const recoveryWorkspaceChild = "MJ_TEST_RECOVERY_WORKSPACE_CHILD"

func TestOrphanWorkspaceIdsAreReconciledBeforeAdoptionPersistence(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !checkpointTestsInChild(t, recoveryWorkspaceChild, func(test *targets.IsolatedTest, root string) {
		test.IsolatedStore(root)
	}) {
		return
	}
	installIsolatedWriter(t)
	skipWhenUnported(t, func() {
		ctx := context.Background()
		defaultID, err := resolveRecoveryWorkspaceID(core.DefaultWorkspaceID)
		requireNoError(t, err)
		if defaultID != core.DefaultWorkspaceID {
			t.Fatalf("default = %q", defaultID)
		}

		known, err := store.CreateOrGetWorkspace("Known")
		requireNoError(t, err)
		knownID, err := resolveRecoveryWorkspaceID(known.ID)
		requireNoError(t, err)
		if knownID != known.ID {
			t.Fatalf("known = %q, want %q", knownID, known.ID)
		}

		recovered, err := resolveRecoveryWorkspaceID("workspace-from-old-controller")
		requireNoError(t, err)
		repeated, err := resolveRecoveryWorkspaceID("another-old-workspace")
		requireNoError(t, err)
		if repeated != recovered {
			t.Fatalf("repeated = %q, want %q", repeated, recovered)
		}
		workspaces, err := store.ListWorkspaces()
		requireNoError(t, err)
		count := 0
		for _, workspace := range workspaces {
			if workspace.Name == "Recovered" {
				count++
			}
		}
		if count != 1 {
			t.Fatalf("workspaces named Recovered = %d, want 1", count)
		}

		sessionID := "0123456789abcdef0123456789abcdef"
		workers := t.TempDir()
		record := adoptedSessionRecord(
			sessionID,
			"local-bare",
			"codex",
			core.HarnessKindCodex,
			"project",
			recovered,
			core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(workers, sessionID)},
		)
		requireNoError(t, store.SaveSession(&record))
		loaded, err := store.LoadState()
		requireNoError(t, err)
		if loaded.Sessions.GetShared(sessionID).WorkspaceID != recovered {
			t.Fatalf("workspace = %q, want %q", loaded.Sessions.GetShared(sessionID).WorkspaceID, recovered)
		}

		// Adoption has already committed the reconciled workspace. Exercise
		// the post-save handshake path with the same fake used by the retry
		// regression, which leaves and persists a diagnostic on failure.
		state := core.NewStateState()
		state.Sessions.Insert(sessionID, record)
		config := core.DefaultConfig()
		config.Targets["local-bare"] = core.TargetTemplateLocalBare{}
		controller := Controller{Config: config, State: state}
		failure := controller.adoptOrphanWorker(ctx, sessionID, "local-bare", nil, nil, false, core.ProcessExecutor{})
		if failure == nil {
			t.Fatal("a worker root without a worker cannot complete the handshake")
		}
		if !strings.Contains(failure.Error(), "orphan relay") {
			t.Fatalf("unexpected failure: %v", failure)
		}
		stored, err := store.LoadState()
		requireNoError(t, err)
		session := stored.Sessions.GetShared(sessionID)
		if session.WorkspaceID != recovered {
			t.Fatalf("workspace = %q, want %q", session.WorkspaceID, recovered)
		}
		if session.LastError == nil || !strings.Contains(*session.LastError, "orphan adoption failed") {
			t.Fatalf("last error = %v", session.LastError)
		}
	})
}

func TestInterruptedCreateCannotBeRetriedAsAnOrphanAdoption(t *testing.T) {
	const child = "MJ_TEST_CREATE_ADOPTION_FENCE"
	if !checkpointTestsInChild(t, child, func(test *targets.IsolatedTest, root string) {
		test.Env("MJ_INSTANCE", "create-adoption-fence").IsolatedStore(root)
	}) {
		return
	}
	installIsolatedWriter(t)
	skipWhenUnported(t, func() {
		record := adoptedSessionRecord(
			"0123456789abcdef0123456789abcdef",
			"local-bare",
			"codex",
			core.HarnessKindCodex,
			"project",
			core.DefaultWorkspaceID,
			core.TargetLocatorLocalBare{WorkerRoot: core.LocalPathFixture("/workers/0123456789abcdef0123456789abcdef")},
		)
		requireNoError(t, store.SaveNewSession(&record, nil, nil, false))
		unfinished, err := adoptionUnfinished(&record, "local-bare")
		requireNoError(t, err)
		if unfinished {
			t.Fatal("a session whose creation was interrupted was offered for adoption")
		}

		intents, err := store.LoadSessionCreateIntents()
		requireNoError(t, err)
		if len(intents) == 0 {
			t.Fatal("the interrupted create left no intent")
		}
		requireNoError(t, store.DiscardSessionCreateIntent(record.ID, intents[0].OperationID))
		unfinished, err = adoptionUnfinished(&record, "local-bare")
		requireNoError(t, err)
		if !unfinished {
			t.Fatal("a session whose creation intent was discarded was refused adoption")
		}
	})
}

func TestASessionThatCompletedItsHandshakeIsNotAdoptableAgain(t *testing.T) {
	record := adoptedSessionRecord(
		"0123456789abcdef0123456789abcdef",
		"local-bare",
		"codex",
		core.HarnessKindCodex,
		"project",
		core.DefaultWorkspaceID,
		core.TargetLocatorLocalBare{WorkerRoot: core.LocalPathFixture("/workers/0123456789abcdef0123456789abcdef")},
	)
	native := "native-session"
	record.NativeSessionID = &native
	unfinished, err := adoptionUnfinished(&record, "local-bare")
	requireNoError(t, err)
	if unfinished {
		t.Fatal("a session that completed its handshake is adoptable again")
	}

	record.NativeSessionID = nil
	unfinished, err = adoptionUnfinished(&record, "other-target")
	requireNoError(t, err)
	if unfinished {
		t.Fatal("a record adopted onto another target is not this target's retry")
	}
}

// recoveryContainer is the container template of the Podman and Docker
// targets these tests scan, with the workspace storage its test names.
func recoveryContainer(storage core.PodmanWorkspaceStorage) core.ContainerTemplate {
	return core.ContainerTemplate{
		Image:            "ignored",
		PullPolicy:       core.ImagePullPolicyAuto,
		WorkspaceStorage: storage,
	}
}

func TestRecoveryContainerScanRequiresBothManagedAndSessionLabels(t *testing.T) {
	template := core.TargetTemplateLocalPodman{ContainerTemplate: recoveryContainer(core.PodmanWorkspaceStoragePodmanVolume{})}
	document, err := json.Marshal([]any{
		map[string]any{"Labels": map[string]any{"dev.mj.managed": "true", "dev.mj.session": "0123456789abcdef0123456789abcdef", "dev.mj.instance": "qa0916"}},
		map[string]any{"Labels": map[string]any{"dev.mj.managed": "false", "dev.mj.session": "not-owned"}},
		map[string]any{"configuration": map[string]any{"labels": "dev.mj.managed=true,dev.mj.session=abcdef0123456789abcdef0123456789"}},
	})
	requireNoError(t, err)
	candidates, err := candidatesFromContainerJSON("local", template, document)
	requireNoError(t, err)
	if len(candidates) != 2 {
		t.Fatalf("candidates = %+v", candidates)
	}
	if candidates[0].SessionID != "0123456789abcdef0123456789abcdef" {
		t.Fatalf("session = %q", candidates[0].SessionID)
	}
	if candidates[0].InstanceID == nil || *candidates[0].InstanceID != "qa0916" {
		t.Fatalf("instance = %v", candidates[0].InstanceID)
	}
	if candidates[1].InstanceID != nil {
		t.Fatalf("a container without an instance label is of unknown origin: %v", *candidates[1].InstanceID)
	}
}

// recoveryListing emulates discovery of a container with no readable worker
// marker.
type recoveryListing struct {
	listing  string
	teardown *recoveryContainerTeardown
}

type recoveryContainerTeardown struct {
	allowRemove        bool
	allowRevoke        bool
	revocationCommands atomic.Int64
	removed            atomic.Bool
}

func (l *recoveryListing) executor(t *testing.T) *ctlTestExecutor {
	return &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		if command.Program == "podman" && len(command.Args) > 0 && command.Args[0] == "ps" {
			return core.CommandOutput{Status: 0, Stdout: []byte(l.listing)}, nil
		}
		if teardown := l.teardown; teardown != nil {
			switch command.Purpose {
			case "remove temporary Move authorized_keys entry", "remove temporary Move SSH key and known_hosts":
				if command.Program != "ssh" {
					t.Errorf("program = %q", command.Program)
				}
				args := strings.Join(command.Args, " ")
				if !strings.Contains(args, "builder@test-remote") {
					t.Errorf("args = %q", args)
				}
				if !strings.Contains(args, "retired-move") {
					t.Errorf("args = %q", args)
				}
				teardown.revocationCommands.Add(1)
				status := 1
				if teardown.allowRevoke {
					status = 0
				}
				return core.CommandOutput{Status: status}, nil
			}
			if slices.Contains(command.Args, "mj-remove-container") {
				if !teardown.allowRemove {
					return core.CommandOutput{}, errors.New("host unavailable during container removal")
				}
				teardown.removed.Store(true)
			}
			if command.Program == "sh" {
				present := slices.Contains(command.Args, "mj-confirm-podman-absent") && !teardown.removed.Load()
				status := 0
				if present {
					status = 1
				}
				return core.CommandOutput{Status: status}, nil
			}
		}
		return core.CommandOutput{Status: 1}, nil
	}}
}

func podmanScanController(record core.SessionRecord) (Controller, *recoveryListing) {
	config := core.DefaultConfig()
	config.Targets["local"] = core.TargetTemplateLocalPodman{ContainerTemplate: recoveryContainer(core.PodmanWorkspaceStoragePodmanVolume{})}
	listing, err := json.Marshal([]any{
		map[string]any{"Labels": map[string]any{"dev.mj.managed": "true", "dev.mj.session": record.ID}},
	})
	if err != nil {
		panic(fmt.Sprintf("called unwrap on an error: %v", err))
	}
	state := core.NewStateState()
	state.Sessions.Insert(record.ID, record)
	return Controller{Config: config, State: state}, &recoveryListing{listing: string(listing)}
}

func erroredPodmanSession(t *testing.T, sessionID string) core.SessionRecord {
	t.Helper()
	container, err := core.ResourceName(sessionID)
	requireNoError(t, err)
	record := adoptedSessionRecord(
		sessionID,
		"local",
		"codex",
		core.HarnessKindCodex,
		"project",
		core.DefaultWorkspaceID,
		core.TargetLocatorLocalPodman{ContainerID: container, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}},
	)
	// What a failed provision or a failed move writes: the session is
	// remembered, the locator that could tear its container down is not.
	record.State = core.SessionStateError
	record.Target = nil
	return record
}

const moveOwnershipScanChild = "MJ_TEST_MOVE_OWNERSHIP_SCAN"

func isolatedScan(t *testing.T) bool {
	t.Helper()
	return checkpointTestsInChild(t, moveOwnershipScanChild, func(test *targets.IsolatedTest, root string) {
		test.Env("MJ_INSTANCE", "move-ownership-scan").IsolatedStore(root)
	})
}

func TestRetiredHarnessDestroyRetriesAndOrphanRecoveryKeepsTheCheckpoint(t *testing.T) {
	if !isolatedScan(t) {
		return
	}
	installIsolatedWriter(t)
	skipWhenUnported(t, func() { retiredHarnessDestroyRetries(t, []bool{false, true}) })
}

func retiredHarnessDestroyRetries(t *testing.T, orphans []bool) {
	t.Helper()
	ctx := context.Background()
	sessionID := "0123456789abcdef0123456789abcdef"
	session := erroredPodmanSession(t, sessionID)
	container, err := core.ResourceName(sessionID)
	requireNoError(t, err)
	session.Target = core.TargetLocatorLocalPodman{ContainerID: container, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
	directory := t.TempDir()
	checkpoint := core.CheckpointMetadata{
		ArchivePath:   filepath.Join(directory, "checkpoint.hel.zip"),
		Sha256:        strings.Repeat("a", 64),
		CreatedAt:     session.CreatedAt,
		EventFrontier: 0,
	}
	session.Checkpoint = &checkpoint
	keyPath := filepath.Join(directory, "move-key")
	knownHostsPath := filepath.Join(directory, "move-known-hosts")
	var operation core.MoveOperation
	document, err := json.Marshal(map[string]any{
		"operation_id":              "retired-move",
		"selection":                 map[string]any{"session_id": sessionID},
		"source_profile_id":         session.LastProfile,
		"source_target_template_id": session.TargetTemplateID,
		"source_additional_mounts":  []any{},
		"configuration_fingerprint": "",
		"queue":                     "discard",
		"phase":                     "failed",
		"queue_admission_started":   false,
		"queue_admission_finished":  false,
		"cancellation_requested":    false,
		"created_at":                session.CreatedAt,
		"updated_at":                session.UpdatedAt,
		"granted_keys": []any{map[string]any{
			"host":             "test-host",
			"comment":          "mj-move",
			"private_key_path": keyPath,
			"known_hosts_path": knownHostsPath,
		}},
	})
	requireNoError(t, err)
	requireNoError(t, json.Unmarshal(document, &operation))
	remoteKey := "/remote/mj-move-retired-move.key"
	authorizedKeys := "/remote/authorized_keys"
	workerBin := "/remote/hel"
	operation.GrantedKeys = append(operation.GrantedKeys, core.GrantedMoveKey{
		Host:               "test-remote",
		Comment:            "mj-move-retired-move",
		PrivateKeyPath:     &remoteKey,
		KnownHostsPath:     nil,
		AuthorizedKeysPath: &authorizedKeys,
		WorkerBin:          &workerBin,
		SSHTarget:          &core.SshTarget{Destination: "builder@test-remote", SSHArgs: []string{}},
	})
	controller, listing := podmanScanController(session)
	controller.State.Sessions.Remove(sessionID)

	for _, orphan := range orphans {
		requireNoError(t, os.WriteFile(checkpoint.ArchivePath, []byte("checkpoint"), 0o600))
		requireNoError(t, os.WriteFile(keyPath, []byte("ephemeral key fixture"), 0o600))
		requireNoError(t, os.WriteFile(knownHostsPath, []byte("known hosts fixture"), 0o600))
		requireNoError(t, store.SaveSession(&session))
		requireNoError(t, store.SaveMoveOperation(&operation))
		requireNoError(t, store.RetireTestHarness(sessionID))
		listing.teardown = &recoveryContainerTeardown{}
		executor := listing.executor(t)
		destroy := func() error {
			return store.WorkerTestScope(ctx, sessionID, func(ctx context.Context) error {
				if orphan {
					return controller.DestroyOrphanWorker(ctx, sessionID, "local", sessionID, true, executor)
				}
				_, err := controller.ForceDestroySession(ctx, sessionID, executor, BranchDispositionKeep)
				return err
			})
		}
		if !orphan {
			err := destroy()
			if err == nil || !strings.Contains(alternateErrorText(err), "could not revoke all temporary Move SSH credentials") {
				t.Fatalf("%v", err)
			}
			row, err := store.LoadRetiredHarnessSession(sessionID)
			requireNoError(t, err)
			if row == nil || row.OwnedEnvironment == nil || row.OwnedEnvironment.Phase != store.EnvironmentPhaseActive {
				t.Fatalf("retired session = %+v", row)
			}
			granted, err := store.LoadMoveGrantedKeys(sessionID)
			requireNoError(t, err)
			if granted == nil || granted.OperationID != operation.OperationID {
				t.Fatalf("granted keys = %+v", granted)
			}
			if !reflect.DeepEqual(granted.Keys, operation.GrantedKeys[1:]) {
				t.Fatalf("keys = %+v, want %+v", granted.Keys, operation.GrantedKeys[1:])
			}
			listing.teardown.allowRevoke = true
		}
		err := destroy()
		if err == nil || !strings.Contains(alternateErrorText(err), "host unavailable") {
			t.Fatalf("%v", err)
		}
		retained, err := store.LoadRetiredHarnessSession(sessionID)
		requireNoError(t, err)
		if retained == nil || retained.OwnedEnvironment == nil || retained.OwnedEnvironment.Phase != store.EnvironmentPhaseRetiring {
			t.Fatalf("retained session = %+v", retained)
		}
		stored, err := store.LoadSessionCheckpoint(sessionID)
		requireNoError(t, err)
		if !reflect.DeepEqual(stored, &checkpoint) {
			t.Fatalf("checkpoint = %+v, want %+v", stored, &checkpoint)
		}
		if isFile(keyPath) != orphan {
			t.Fatalf("key file present = %v, want %v", isFile(keyPath), orphan)
		}
		listing.teardown.allowRemove = true
		requireNoError(t, destroy())
		if !listing.teardown.removed.Load() {
			t.Fatal("the container was not removed")
		}
		// The successful revocation is durable before the failed teardown.
		// Only the first two attempts can reach SSH.
		want := int64(4)
		if orphan {
			want = 0
		}
		if got := listing.teardown.revocationCommands.Load(); got != want {
			t.Fatalf("revocation commands = %d, want %d", got, want)
		}
		row, err := store.LoadRetiredHarnessSession(sessionID)
		requireNoError(t, err)
		storedCheckpoint, err := store.LoadSessionCheckpoint(sessionID)
		requireNoError(t, err)
		if orphan {
			if row == nil || row.OwnedEnvironment == nil || row.OwnedEnvironment.Phase != store.EnvironmentPhaseReclaimed {
				t.Fatalf("row = %+v", row)
			}
			if !reflect.DeepEqual(storedCheckpoint, &checkpoint) {
				t.Fatalf("checkpoint = %+v, want %+v", storedCheckpoint, &checkpoint)
			}
			if !isFile(checkpoint.ArchivePath) {
				t.Fatal("the checkpoint archive was removed")
			}
			if !isFile(keyPath) || !isFile(knownHostsPath) {
				t.Fatal("an orphan destroy removed the Move credentials")
			}
		} else {
			if row != nil {
				t.Fatalf("row = %+v", row)
			}
			if storedCheckpoint != nil {
				t.Fatalf("checkpoint = %+v", storedCheckpoint)
			}
			environments, err := store.WorkerEnvironments(sessionID)
			requireNoError(t, err)
			if len(environments) != 0 {
				t.Fatalf("environments = %+v", environments)
			}
			if _, err := os.Stat(checkpoint.ArchivePath); err == nil {
				t.Fatal("the checkpoint archive remains")
			}
			if _, err := os.Stat(keyPath); err == nil {
				t.Fatal("the Move key remains")
			}
			if _, err := os.Stat(knownHostsPath); err == nil {
				t.Fatal("the Move known hosts remain")
			}
		}
	}
}

func isFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

// Hard-won: 75136459: recovery missed a container after its errored session stopped naming it
func TestAContainerAnErroredSessionNoLongerNamesIsAnOrphan(t *testing.T) {
	if !isolatedScan(t) {
		return
	}
	installIsolatedWriter(t)
	skipWhenUnported(t, func() {
		state := core.NewStateState()
		requireNoError(t, store.SaveState(&state))
		sessionID := "0123456789abcdef0123456789abcdef"
		controller, listing := podmanScanController(erroredPodmanSession(t, sessionID))

		scan := controller.ScanOrphanWorkers(listing.executor(t), true)

		if len(scan.Candidates) != 1 {
			t.Fatalf("the errored session's container was not offered: %+v", scan)
		}
		candidate := scan.Candidates[0]
		if candidate.SessionID != sessionID {
			t.Fatalf("session = %q", candidate.SessionID)
		}
		if candidate.TrackedSession == nil || *candidate.TrackedSession != core.SessionStateError {
			t.Fatalf("recovery must say the session id is still taken, so only destroy applies: %v", candidate.TrackedSession)
		}
	})
}

func TestAContainerASessionStillNamesIsNotAnOrphan(t *testing.T) {
	if !isolatedScan(t) {
		return
	}
	installIsolatedWriter(t)
	skipWhenUnported(t, func() {
		state := core.NewStateState()
		requireNoError(t, store.SaveState(&state))
		sessionID := "0123456789abcdef0123456789abcdef"
		record := erroredPodmanSession(t, sessionID)
		// The same failure, except the record kept its locator: the session's
		// own forced destroy still reaches the container, so recovery stays out.
		container, err := core.ResourceName(sessionID)
		requireNoError(t, err)
		record.Target = core.TargetLocatorLocalPodman{ContainerID: container, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
		controller, listing := podmanScanController(record)

		scan := controller.ScanOrphanWorkers(listing.executor(t), true)

		if len(scan.Candidates) != 0 {
			t.Fatalf("a container the controller can still drive was offered for destruction: %+v", scan)
		}
	})
}

func TestAContainerBeingProvisionedIsNotAnOrphan(t *testing.T) {
	if !isolatedScan(t) {
		return
	}
	installIsolatedWriter(t)
	skipWhenUnported(t, func() {
		state := core.NewStateState()
		requireNoError(t, store.SaveState(&state))
		sessionID := "0123456789abcdef0123456789abcdef"
		record := erroredPodmanSession(t, sessionID)
		// Provisioning writes the locator as it runs, so a scan that catches
		// the window between `podman run` and locator discovery must not
		// mistake the new container for a leftover.
		record.State = core.SessionStateProvisioning
		controller, listing := podmanScanController(record)

		scan := controller.ScanOrphanWorkers(listing.executor(t), true)

		if len(scan.Candidates) != 0 {
			t.Fatalf("a container still being provisioned was offered for destruction: %+v", scan)
		}
	})
}

// Without a recorded workspace, the scan derives a bare SSH worker's from the
// prefix as configured now. A session created under another prefix, or another spelling of this one,
// still owns its worker; recovery must not offer to destroy it.
func TestABareSSHWorkerItsSessionStillNamesIsNotAnOrphan(t *testing.T) {
	if !isolatedScan(t) {
		return
	}
	installIsolatedWriter(t)
	const sessionID = "0123456789abcdef0123456789abcdef"
	state := core.NewStateState()
	requireNoError(t, store.SaveState(&state))
	alice, bob := "alice", "bob"
	bare := func(host string, user *string, prefix string) core.TargetTemplate {
		return core.TargetTemplateSshBare{SSH: core.SshConnection{Host: host, User: user}, WorkspacePrefix: prefix}
	}
	at := func(host, workspace string) core.TargetLocator {
		return core.TargetLocatorSshBare{Host: host, Workspace: workspace + sessionID}
	}
	for name, test := range map[string]struct {
		target core.TargetLocator
		// The session's target when it was placed, and as configured now.
		placed, now core.TargetTemplate
		orphaned    bool
	}{
		"an older spelling of the prefix":    {at("box.test", "./work/"), bare("box.test", &alice, "./work"), bare("box.test", &alice, "./work"), false},
		"a prefix since edited":              {at("box.test", "/old/"), bare("box.test", &alice, "/old"), bare("box.test", &alice, "/srv"), false},
		"a target since removed":             {at("box.test", "./work/"), bare("box.test", &alice, "./work"), nil, false},
		"a target since repointed":           {at("box.test", "./work/"), bare("box.test", &alice, "./work"), bare("other.test", &alice, "./work"), false},
		"placed on another host":             {at("other.test", "./work/"), bare("other.test", &alice, "./work"), bare("box.test", &alice, "./work"), true},
		"moved to another login of the host": {at("box.test", "/srv/"), bare("box.test", &bob, "/srv"), bare("box.test", &alice, "/srv/new"), true},
		"a failed provision or Move":         {nil, bare("box.test", &alice, "./work"), bare("box.test", &alice, "./work"), true},
	} {
		config := core.DefaultConfig()
		config.Targets["scanned"] = bare("box.test", &alice, "./work")
		if test.now != nil {
			config.Targets["recorded"] = test.now
		}
		record := adoptedSessionRecord(sessionID, "recorded", "codex", core.HarnessKindCodex, "project", core.DefaultWorkspaceID, test.target)
		record.State = core.SessionStateDisconnected
		settings := core.TargetRuntimeSettingsFromTemplate(test.placed)
		record.TargetRuntime = &settings
		controller := Controller{Config: config, State: core.NewStateState()}
		controller.State.Sessions.Insert(sessionID, record)
		// Only alice's login holds the worker.
		executor := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
			if slices.Contains(command.Args, "alice@box.test") && strings.Contains(command.Args[len(command.Args)-1], "'find'") {
				return core.CommandOutput{Stdout: []byte(".local/share/hel/workers/" + sessionID + "/ownership.json\n")}, nil
			}
			return core.CommandOutput{}, nil
		}}

		scan := controller.ScanOrphanWorkers(executor, true)

		if orphaned := len(scan.Candidates) != 0; orphaned != test.orphaned || len(scan.Warnings) != 0 {
			t.Errorf("%s: %+v", name, scan)
		}
	}
}

// bareMarkerHost is a POSIX host whose `cat` of each session's worker files
// prints the given records. Like `cat`, it fails when the second file is missing.
// Every command that does not read them succeeds and says nothing.
func bareMarkerHost(markers map[string]string, commands *[]string) *ctlTestExecutor {
	return &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		line := command.Args[len(command.Args)-1]
		if strings.Contains(line, "'find'") {
			var found strings.Builder
			for _, sessionID := range slices.Sorted(maps.Keys(markers)) {
				found.WriteString(".local/share/hel/workers/" + sessionID + "/ownership.json\n")
			}
			return core.CommandOutput{Stdout: []byte(found.String())}, nil
		}
		if strings.Contains(line, "'cat'") {
			for sessionID, marker := range markers {
				if strings.Contains(line, sessionID+"/ownership.json") {
					status := 0
					if !strings.Contains(marker, "}{") {
						status = 1
					}
					return core.CommandOutput{Status: status, Stdout: []byte(marker)}, nil
				}
			}
		}
		if commands != nil {
			*commands = append(*commands, line)
		}
		return core.CommandOutput{}, nil
	}}
}

// bareMarker is a worker's ownership marker and peer metadata. An empty
// workspace leaves the metadata out, as the oldest builds did; "-" gives
// metadata without a workspace, as later builds did.
func bareMarker(sessionID, targetID, instanceID, workspace string) string {
	peer := ""
	switch workspace {
	case "":
	case "-":
		peer = fmt.Sprintf(`{"session_id":%q,"orchestrator":false,"oracle":false}`, sessionID)
	default:
		peer = fmt.Sprintf(`{"session_id":%q,"orchestrator":false,"oracle":false,"workspace":%q}`, sessionID, workspace)
	}
	return fmt.Sprintf(`{"version":3,"workspace_id":"default","session_id":%q,"profile_id":"codex","bundle_id":"project","target_template_id":%q,"instance_id":%q}%s`,
		sessionID, targetID, instanceID, peer)
}

// Recovery guessed the workspace of a bare SSH worker from the prefix as
// configured now, and hid the worker when that prefix was refused (#2310).
func TestABareSSHOrphanIsRecoveredAtTheWorkspaceItsWorkerRecords(t *testing.T) {
	if !isolatedScan(t) {
		return
	}
	installIsolatedWriter(t)
	state := core.NewStateState()
	requireNoError(t, store.SaveState(&state))
	identity, err := store.OwnershipIdentity()
	requireNoError(t, err)
	const sessionID = "0123456789abcdef0123456789abcdef"
	mine := identity.String()
	bare := func(host, prefix string) core.TargetTemplate {
		return core.TargetTemplateSshBare{SSH: core.SshConnection{Host: host}, WorkspacePrefix: prefix}
	}
	for name, test := range map[string]struct {
		prefix       string
		instance     string
		markedTarget string
		recorded     string
		tracked      bool
		// others are further configured targets.
		others map[string]core.TargetTemplate
		// noMachines leaves out the machines that loading a configuration
		// gives its targets.
		noMachines bool
		// want is the workspace of the listed worker, "" when none is listed,
		// and on is the target it is listed under, "box" when empty.
		want string
		on   string
		// elsewhere is the workspace of a worker also listed under the other
		// target.
		elsewhere string
		warnings  []string
		hidden    int
	}{
		"a prefix since changed":         {prefix: "/srv", instance: mine, recorded: "/old/" + sessionID, want: "/old/" + sessionID},
		"an older reading of the prefix": {prefix: "~//srv", instance: mine, recorded: "/srv/" + sessionID, want: "/srv/" + sessionID},
		"a target since renamed":         {prefix: "/srv", instance: mine, markedTarget: "old-name", recorded: "/old/" + sessionID, want: "/old/" + sessionID},
		"a second target of the machine": {prefix: "/srv", instance: mine, recorded: "/old/" + sessionID, want: "/old/" + sessionID,
			others: map[string]core.TargetTemplate{"a-twin": bare("box.test", "/srv")}},
		"the machine's other target": {prefix: "/srv", instance: mine, markedTarget: "twin", recorded: "/old/" + sessionID, want: "/old/" + sessionID, on: "twin",
			others: map[string]core.TargetTemplate{"twin": bare("box.test", "/srv")}},
		"a renamed target of a machine with two": {prefix: "/srv", instance: mine, markedTarget: "old-name", recorded: "/old/" + sessionID, want: "/old/" + sessionID,
			others: map[string]core.TargetTemplate{"twin": bare("box.test", "/srv")}},
		"another instance's worker on a machine with two targets": {prefix: "/srv", instance: "another", recorded: "/old/" + sessionID, hidden: 1,
			others: map[string]core.TargetTemplate{"twin": bare("box.test", "/srv")}},
		"a target name since given to another host": {prefix: "/srv", instance: mine, markedTarget: "moved", want: "/srv/" + sessionID,
			others: map[string]core.TargetTemplate{"moved": bare("other.test", "/moved")}},
		// Each machine has a worker of the session, from an older build.
		"one host name for two machines": {prefix: "/srv", instance: mine, markedTarget: "routed", want: "/srv/" + sessionID, elsewhere: "/routed/" + sessionID,
			others: map[string]core.TargetTemplate{"routed": core.TargetTemplateSshBare{
				SSH: core.SshConnection{Host: "box.test", ExtraArgs: []string{"-o", "HostName=routed.test"}}, WorkspacePrefix: "/routed"}}},
		"targets without a configured machine": {prefix: "/srv", instance: mine, recorded: "/old/" + sessionID, want: "/old/" + sessionID, elsewhere: "/old/" + sessionID,
			others: map[string]core.TargetTemplate{"twin": bare("box.test", "/srv")}, noMachines: true},
		"a backslash in a POSIX name":           {prefix: "/srv", instance: mine, recorded: `\srv/` + sessionID, want: `\srv/` + sessionID},
		"a marker from an older build":          {prefix: "/srv", instance: mine, want: "/srv/" + sessionID},
		"metadata from an older build":          {prefix: "/srv", instance: mine, recorded: "-", want: "/srv/" + sessionID},
		"a refused prefix and a recorded path":  {prefix: "./", instance: mine, recorded: "/old/" + sessionID, want: "/old/" + sessionID},
		"a refused prefix and an older marker":  {prefix: "./", instance: mine, warnings: []string{`target box: workspace_prefix "./" must name`}},
		"a refused prefix and a tracked worker": {prefix: "./", instance: mine, tracked: true},
		"a refused prefix elsewhere":            {prefix: "./", instance: "another", hidden: 1},
		"another session's directory": {prefix: "/srv", instance: mine, recorded: "/old/ffffffffffffffffffffffffffffffff", want: "/srv/" + sessionID,
			warnings: []string{`records the unsafe workspace "/old/ffffffffffffffffffffffffffffffff"`}},
		"a parent component": {prefix: "/srv", instance: mine, recorded: "/old/../" + sessionID, want: "/srv/" + sessionID,
			warnings: []string{"records the unsafe workspace"}},
		"a separator of another system": {prefix: "/srv", instance: mine, recorded: `/old\` + sessionID, want: "/srv/" + sessionID,
			warnings: []string{"records the unsafe workspace"}},
	} {
		template := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "box.test"}, WorkspacePrefix: test.prefix}
		config := core.DefaultConfig()
		config.Targets["box"] = template
		maps.Copy(config.Targets, test.others)
		if !test.noMachines {
			for _, id := range slices.Sorted(maps.Keys(config.Targets)) {
				stored := core.StoredTargetOf(id, config.Targets[id], config.Machines)
				resolved, err := core.ResolveTarget(id, stored, config.Machines)
				requireNoError(t, err)
				config.Targets[id] = resolved
			}
		}
		controller := Controller{Config: config, State: core.NewStateState()}
		if test.tracked {
			record := adoptedSessionRecord(sessionID, "box", "codex", core.HarnessKindCodex, "project", core.DefaultWorkspaceID,
				core.TargetLocatorSshBare{Host: "box.test", Workspace: "/old/" + sessionID})
			settings := core.TargetRuntimeSettingsFromTemplate(template)
			record.TargetRuntime = &settings
			controller.State.Sessions.Insert(sessionID, record)
		}
		markedTarget := "box"
		if test.markedTarget != "" {
			markedTarget = test.markedTarget
		}
		box := bareMarkerHost(map[string]string{sessionID: bareMarker(sessionID, markedTarget, test.instance, test.recorded)}, nil)
		host := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
			if slices.Contains(command.Args, "other.test") {
				return core.CommandOutput{}, nil
			}
			return box.execute(command)
		}}

		scan := controller.ScanOrphanWorkers(host, false)

		listed := func(scan core.RecoveryScan) string {
			workspaces := ""
			for _, candidate := range scan.Candidates {
				workspaces += candidate.Locator.(core.TargetLocatorSshBare).Workspace
				if candidate.Ownership == nil || candidate.Ownership.ProfileID != "codex" || candidate.Ownership.BundleID != "project" {
					t.Errorf("%s: adoption would need the profile and project: %+v", name, candidate)
				}
			}
			return workspaces
		}
		got := listed(scan)
		if on := cmp.Or(test.on, "box"); got != "" && scan.Candidates[0].TargetTemplateID != on {
			t.Errorf("%s: listed under %s, not %s", name, scan.Candidates[0].TargetTemplateID, on)
		}
		// The user may name any target that reaches the worker.
		onBox, err := controller.ScanOrphanWorkersOnTarget("box", host, false)
		if err != nil || listed(onBox) != test.want {
			t.Errorf("%s: scan of box alone: %+v, %v", name, onBox, err)
		}
		if got != test.want+test.elsewhere || scan.HiddenOtherInstances != test.hidden || len(scan.Warnings) != len(test.warnings) {
			t.Errorf("%s: %+v", name, scan)
			continue
		}
		for index, want := range test.warnings {
			if !strings.Contains(scan.Warnings[index], want) {
				t.Errorf("%s: warning %q does not say %q", name, scan.Warnings[index], want)
			}
		}
		if len(test.warnings) != 0 && test.want == "" {
			err := controller.adoptOrphanWorker(context.Background(), sessionID, "box", nil, nil, false, host)
			if err == nil || !strings.Contains(err.Error(), test.warnings[0]) {
				t.Errorf("%s: adoption does not say why it found nothing: %v", name, err)
			}
		}
	}
}

// The adopted record keeps the scan's locator, so the session's own close later
// removes the directory the session used, not one below the current prefix.
func TestABareSSHWorkerAdoptedAfterAPrefixChangeClosesItsRealWorkspace(t *testing.T) {
	if !isolatedScan(t) {
		return
	}
	installIsolatedWriter(t)
	state := core.NewStateState()
	requireNoError(t, store.SaveState(&state))
	identity, err := store.OwnershipIdentity()
	requireNoError(t, err)
	const sessionID = "0123456789abcdef0123456789abcdef"
	template := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "box.test"}, WorkspacePrefix: "/srv"}
	config := core.DefaultConfig()
	config.Targets["box"] = template
	controller := Controller{Config: config, State: core.NewStateState()}
	scan := controller.ScanOrphanWorkers(bareMarkerHost(map[string]string{
		sessionID: bareMarker(sessionID, "box", identity.String(), "/old/"+sessionID),
	}, nil), false)
	if len(scan.Candidates) != 1 {
		t.Fatalf("%+v", scan)
	}

	record := adoptedSessionRecord(sessionID, "box", "codex", core.HarnessKindCodex, "project", core.DefaultWorkspaceID, scan.Candidates[0].Locator)
	settings := core.TargetRuntimeSettingsFromTemplate(template)
	record.TargetRuntime = &settings
	requireNoError(t, store.SaveSession(&record))
	stored, err := store.ReadDurableSessionRecord(sessionID)
	requireNoError(t, err)
	backend, err := targets.BackendLocator(stored.Target, stored, &config)
	requireNoError(t, err)
	plan, err := targets.ClosePlan(&backend, sessionID)
	requireNoError(t, err)
	var scripts strings.Builder
	for _, command := range plan.Scripts() {
		scripts.WriteString(strings.Join(command.Args, " "))
	}
	if !strings.Contains(scripts.String(), "/old/"+sessionID) || strings.Contains(scripts.String(), "/srv/") {
		t.Fatalf("the close plan does not remove the session's workspace: %s", scripts.String())
	}
}

// The environment row outlives a session this build cannot load. Destroying the
// orphan retires that environment only when the scan names the same workspace;
// otherwise it stops the worker and leaves the files.
func TestDestroyingABareSSHOrphanAfterAPrefixChangeRemovesItsEnvironment(t *testing.T) {
	if !isolatedScan(t) {
		return
	}
	installIsolatedWriter(t)
	const sessionID = "0123456789abcdef0123456789abcdef"
	created := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "box.test"}, WorkspacePrefix: "/old"}
	record := adoptedSessionRecord(sessionID, "box", "codex", core.HarnessKindCodex, "project", core.DefaultWorkspaceID,
		core.TargetLocatorSshBare{Host: "box.test", Workspace: "/old/" + sessionID})
	settings := core.TargetRuntimeSettingsFromTemplate(created)
	record.TargetRuntime = &settings
	requireNoError(t, store.SaveSession(&record))
	requireNoError(t, store.RetireTestHarness(sessionID))
	identity, err := store.OwnershipIdentity()
	requireNoError(t, err)
	config := core.DefaultConfig()
	current := created
	current.WorkspacePrefix = "/srv"
	config.Targets["box"] = current
	controller := Controller{Config: config, State: core.NewStateState()}
	var commands []string
	host := bareMarkerHost(map[string]string{
		sessionID: bareMarker(sessionID, "box", identity.String(), "/old/"+sessionID),
	}, &commands)

	requireNoError(t, store.WorkerTestScope(context.Background(), sessionID, func(ctx context.Context) error {
		return controller.DestroyOrphanWorker(ctx, sessionID, "box", sessionID, false, host)
	}))

	environments, err := store.WorkerEnvironments(sessionID)
	requireNoError(t, err)
	if len(environments) != 1 || environments[0].Phase != store.EnvironmentPhaseReclaimed {
		t.Fatalf("environments = %+v", environments)
	}
	ran := strings.Join(commands, "\n")
	if !strings.Contains(ran, "rm -rf") || !strings.Contains(ran, "/old/"+sessionID) || strings.Contains(ran, "/srv/") {
		t.Fatalf("the session's workspace was not removed: %s", ran)
	}
}

func recoveryCandidate(sessionID string, instanceID *string) core.RecoveryCandidate {
	return core.RecoveryCandidate{
		SessionID:        sessionID,
		TargetTemplateID: "local",
		Locator:          core.TargetLocatorLocalDocker{ContainerID: "mj-" + sessionID},
		Ownership:        nil,
		InstanceID:       instanceID,
		TrackedSession:   nil,
	}
}

// Hard-won: 18de1bb4: default orphan scan exposed resources belonging to other or unstamped instances
func TestDefaultScanScopeHidesOtherAndUnknownInstances(t *testing.T) {
	scan := core.RecoveryScan{
		Candidates: []core.RecoveryCandidate{
			recoveryCandidate("mine", ctlStr("qa")),
			recoveryCandidate("theirs", ctlStr("prod")),
			recoveryCandidate("legacy", nil),
		},
		InstanceID: "qa",
	}
	restrictToInstance(&scan)
	var sessions []string
	for _, candidate := range scan.Candidates {
		sessions = append(sessions, candidate.SessionID)
	}
	if !slices.Equal(sessions, []string{"mine"}) {
		t.Fatalf("sessions = %v", sessions)
	}
	if scan.HiddenOtherInstances != 2 {
		t.Fatalf("hidden = %d", scan.HiddenOtherInstances)
	}
}

// Hard-won: 18de1bb4: destructive recovery acted on another or unstamped instance without opt-in
func TestActingOnAnotherOrUnknownInstanceRequiresTheExplicitFlag(t *testing.T) {
	mine := recoveryCandidate("mine", ctlStr("qa"))
	requireNoError(t, requireInstanceAccess(&mine, "qa", false))

	theirs := recoveryCandidate("theirs", ctlStr("prod"))
	other := requireInstanceAccess(&theirs, "qa", false)
	if other == nil {
		t.Fatal("another instance's worker is refused by default")
	}
	if !strings.Contains(other.Error(), `belongs to instance "prod"`) {
		t.Fatalf("%v", other)
	}
	requireNoError(t, requireInstanceAccess(&theirs, "qa", true))

	legacy := recoveryCandidate("legacy", nil)
	unknown := requireInstanceAccess(&legacy, "qa", false)
	if unknown == nil {
		t.Fatal("a worker without a stamp is refused by default")
	}
	if !strings.Contains(unknown.Error(), "no instance stamp") {
		t.Fatalf("%v", unknown)
	}
	requireNoError(t, requireInstanceAccess(&legacy, "qa", true))
}

// Hard-won: 4f38727b: orphan destruction left the Podman workspace volume behind
func TestAPodmanOrphanDestroyPlanRemovesItsWorkspaceVolume(t *testing.T) {
	// `destroy_orphan_worker` rescans, so this drives the two steps it runs
	// on the candidate it finds: the scan's locator and the close plan
	// built from it. Those are what carried the container-layer default.
	session := "0123456789abcdef0123456789abcdef"
	template := core.TargetTemplateLocalPodman{ContainerTemplate: recoveryContainer(core.PodmanWorkspaceStoragePodmanVolume{})}
	document, err := json.Marshal([]any{
		map[string]any{"Labels": map[string]any{"dev.mj.managed": "true", "dev.mj.session": session}},
	})
	requireNoError(t, err)

	candidates, err := candidatesFromContainerJSON("local", template, document)
	requireNoError(t, err)

	if len(candidates) != 1 {
		t.Fatalf("expected one orphan candidate, got %+v", candidates)
	}
	candidate := candidates[0]
	container, err := core.ResourceName(session)
	requireNoError(t, err)
	volume := container + "-workspace"
	podman, ok := candidate.Locator.(core.TargetLocatorLocalPodman)
	if !ok {
		t.Fatalf("candidate locator = %+v", candidate.Locator)
	}
	if storage, ok := podman.WorkspaceStorage.(core.PodmanWorkspaceLocatorVolume); !ok || storage.Name != volume {
		t.Fatalf("candidate locator lost the volume storage: %+v", candidate.Locator)
	}
	backend, err := recoveryBackendLocator(template, candidate.Locator, session)
	requireNoError(t, err)
	plan, err := targets.ClosePlan(&backend, session)
	requireNoError(t, err)
	removesVolume := false
	for _, command := range plan.Scripts() {
		if slices.Contains(command.Args, volume) && slices.ContainsFunc(command.Args, func(argument string) bool {
			return strings.Contains(argument, "podman volume rm")
		}) {
			removesVolume = true
		}
	}
	if !removesVolume {
		t.Fatalf("destroy plan does not remove the workspace volume: %+v", plan)
	}
}

func TestRecoveryDockerScanAcceptsJSONLinesAndBuildsADockerLocator(t *testing.T) {
	template := core.TargetTemplateLocalDocker{ContainerTemplate: recoveryContainer(core.PodmanWorkspaceStoragePodmanVolume{})}
	session := "0123456789abcdef0123456789abcdef"
	output := fmt.Sprintf("{\"Labels\":\"dev.mj.managed=true,dev.mj.session=%s,dev.mj.instance=abc123\"}\n{\"Labels\":\"dev.mj.managed=false,dev.mj.session=ignored\"}\n", session)

	candidates, err := candidatesFromContainerJSON("docker", template, []byte(output))
	requireNoError(t, err)

	if len(candidates) != 1 {
		t.Fatalf("candidates = %+v", candidates)
	}
	if candidates[0].SessionID != session {
		t.Fatalf("session = %q", candidates[0].SessionID)
	}
	if candidates[0].InstanceID == nil || *candidates[0].InstanceID != "abc123" {
		t.Fatalf("instance = %v", candidates[0].InstanceID)
	}
	container, err := core.ResourceName(session)
	requireNoError(t, err)
	docker, ok := candidates[0].Locator.(core.TargetLocatorLocalDocker)
	if !ok || docker.ContainerID != container {
		t.Fatalf("locator = %+v", candidates[0].Locator)
	}
}

func TestRecoveryAwsScanUsesExactTaggedInstanceAndAddress(t *testing.T) {
	document, err := json.Marshal(map[string]any{"Reservations": []any{map[string]any{"Instances": []any{map[string]any{
		"InstanceId":       "i-exact",
		"PrivateIpAddress": "10.0.0.7",
		"Tags": []any{
			map[string]any{"Key": "dev.mj.managed", "Value": "true"},
			map[string]any{"Key": "dev.mj.session", "Value": "0123456789abcdef0123456789abcdef"},
			map[string]any{"Key": "dev.mj.instance", "Value": "qa0916"},
		},
	}}}}})
	requireNoError(t, err)
	var response struct {
		Reservations []struct{ Instances []types.Instance }
	}
	if err := json.Unmarshal(document, &response); err != nil {
		t.Fatal(err)
	}
	var instances []types.Instance
	for _, reservation := range response.Reservations {
		instances = append(instances, reservation.Instances...)
	}
	candidates, err := candidatesFromAwsInstances("aws", core.AwsAddressSourcePrivateIP, instances)
	requireNoError(t, err)
	if len(candidates) != 1 {
		t.Fatalf("candidates = %+v", candidates)
	}
	if candidates[0].InstanceID == nil || *candidates[0].InstanceID != "qa0916" {
		t.Fatalf("instance = %v", candidates[0].InstanceID)
	}
	ec2, ok := candidates[0].Locator.(core.TargetLocatorAwsEc2)
	if !ok || ec2.InstanceID != "i-exact" || ec2.Address == nil || *ec2.Address != "10.0.0.7" {
		t.Fatalf("locator = %+v", candidates[0].Locator)
	}
}
