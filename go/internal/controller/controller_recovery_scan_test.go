// Port of the `#[cfg(test)]` module of mj-controller/src/controller/recovery_scan.rs.

package controller

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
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
		Chosen:        new(atomic.Pointer[string]),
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
		if strings.Contains(retry.Error(), "Mjolnir already has") {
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
		map[string]any{"Names": []string{"/other/alias", "/mj-first"}, "Labels": map[string]any{"dev.mj.managed": "true", "dev.mj.session": "0123456789abcdef0123456789abcdef", "dev.mj.instance": "qa0916"}},
		map[string]any{"Labels": map[string]any{"dev.mj.managed": "false", "dev.mj.session": "not-owned"}},
		// Apple's listing: https://github.com/apple/container, ManagedContainer.
		map[string]any{"id": "mj-second", "configuration": map[string]any{"id": "mj-second", "labels": map[string]any{"dev.mj.managed": "true", "dev.mj.session": "abcdef0123456789abcdef0123456789"}}},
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
	if first, second := candidates[0].Resource(), candidates[1].Resource(); first != "mj-first" || second != "mj-second" {
		t.Fatalf("the scan does not keep the listed names: %q, %q", first, second)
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
	// mounts is what the engine answers to `container inspect` of the
	// listed container: the JSON of its mounts. Empty makes the inspection fail.
	mounts string
}

type recoveryContainerTeardown struct {
	allowRemove        bool
	allowRevoke        bool
	revocationCommands atomic.Int64
	removed            atomic.Bool
	stopped            atomic.Bool
}

func (l *recoveryListing) executor(t *testing.T) *ctlTestExecutor {
	return &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		if command.Program == "podman" && len(command.Args) > 0 && command.Args[0] == "ps" {
			return core.CommandOutput{Status: 0, Stdout: []byte(l.listing)}, nil
		}
		if command.Purpose == "inspect session container storage" && l.mounts != "" {
			return core.CommandOutput{Status: 0, Stdout: []byte(l.mounts)}, nil
		}
		if teardown := l.teardown; teardown != nil {
			if command.Purpose == "stop Mjolnir worker daemon" {
				teardown.stopped.Store(true)
				return core.CommandOutput{}, nil
			}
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
		if command.Purpose == "read worker ownership marker" {
			return core.CommandOutput{Stdout: []byte("absent\n")}, nil
		}
		return core.CommandOutput{Status: 1}, nil
	}}
}

// resourceName is the container name of a session that never moved.
func resourceName(sessionID string) string {
	name, err := core.ResourceName(sessionID)
	if err != nil {
		panic(err)
	}
	return name
}

// listedContainer is a container of the session in Podman's listing.
func listedContainer(sessionID, name string) map[string]any {
	return map[string]any{"Names": []string{name}, "Labels": map[string]any{"dev.mj.managed": "true", "dev.mj.session": sessionID}}
}

func podmanScanController(record core.SessionRecord) (Controller, *recoveryListing) {
	config := core.DefaultConfig()
	config.Targets["local"] = core.TargetTemplateLocalPodman{ContainerTemplate: recoveryContainer(core.PodmanWorkspaceStoragePodmanVolume{})}
	listing, err := json.Marshal([]any{
		listedContainer(record.ID, resourceName(record.ID)),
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
					container := resourceName(sessionID)
					outcome, err := controller.DestroyOrphanWorker(ctx, sessionID, "local", &container, sessionID, true, executor)
					if err == nil && outcome.Retained != nil {
						t.Errorf("unexpected retention: %+v", outcome.Retained)
					}
					return err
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

func TestDestroyingAnUnownedOrphanStopsOnlyItsWorkerAndReportsTheContainer(t *testing.T) {
	if !isolatedScan(t) {
		return
	}
	installIsolatedWriter(t)

	state := core.NewStateState()
	requireNoError(t, store.SaveState(&state))
	for _, test := range []struct {
		name      string
		sessionID string
		// mounts is the engine's answer to the inspection, or empty when
		// the engine cannot answer.
		mounts func(container, workspace string) []map[string]any
		want   func(container, workspace string) *core.RetainedRecoveryStorage
	}{
		{
			// The bind at /workspace that is named like a helper's workspace
			// directory is the user's: this target's settings name no helper
			// that makes it, so cleanup would not remove it.
			name: "the storage Mjolnir made and the user's mounts", sessionID: "0123456789abcdef0123456789abcdef",
			mounts: func(container, workspace string) []map[string]any {
				return []map[string]any{
					{"Type": "volume", "Name": container + "-workspace", "Source": "/var/lib/containers/ws", "Destination": workspace, "RW": true},
					{"Type": "volume", "Name": container + "-tmp", "Source": "/var/lib/containers/tmp", "Destination": "/tmp", "RW": true},
					{"Type": "bind", "Source": "/srv/" + container + "-workspace", "Destination": "/workspace", "RW": true},
				}
			},
			want: func(container, workspace string) *core.RetainedRecoveryStorage {
				return &core.RetainedRecoveryStorage{Mounts: []core.RecoveryMount{
					{Type: "volume", Name: container + "-workspace", Source: "/var/lib/containers/ws", Destination: workspace, SessionStorage: core.RecoveryMountWorkspace},
					{Type: "volume", Name: container + "-tmp", Source: "/var/lib/containers/tmp", Destination: "/tmp", SessionStorage: core.RecoveryMountTemporary},
					{Type: "bind", Source: "/srv/" + container + "-workspace", Destination: "/workspace"},
				}}
			},
		},
		{
			name: "a container with no mounts", sessionID: "11111111111111111111111111111111",
			mounts: func(string, string) []map[string]any { return []map[string]any{} },
			want: func(string, string) *core.RetainedRecoveryStorage {
				return &core.RetainedRecoveryStorage{Mounts: []core.RecoveryMount{}}
			},
		},
		{
			// The stop already happened, so a failed inspection is reported
			// with it and does not fail it.
			name: "an engine that cannot say", sessionID: "22222222222222222222222222222222",
			want: func(string, string) *core.RetainedRecoveryStorage {
				return &core.RetainedRecoveryStorage{Unread: &core.RecoveryStorageUnread{}}
			},
		},
	} {
		sessionID := test.sessionID
		controller, listing := podmanScanController(erroredPodmanSession(t, sessionID))

		scan := controller.ScanOrphanWorkers(listing.executor(t), true)

		if len(scan.Candidates) != 1 {
			t.Fatalf("%s: the errored session's container was not offered: %+v", test.name, scan)
		}
		candidate := scan.Candidates[0]
		container := candidate.Resource()
		workspace, err := core.NewContainerWorkspace(sessionID)
		requireNoError(t, err)
		listing.teardown = &recoveryContainerTeardown{allowRemove: true}
		if test.mounts != nil {
			encoded, err := json.Marshal(test.mounts(container, workspace))
			requireNoError(t, err)
			listing.mounts = string(encoded)
		}
		var outcome core.RecoveryDestroyOutcome
		requireNoError(t, store.WorkerTestScope(context.Background(), sessionID, func(ctx context.Context) error {
			var err error
			outcome, err = controller.DestroyOrphanWorker(ctx, sessionID, "local", &container, sessionID, true, listing.executor(t))
			return err
		}))

		if outcome.Retained == nil || outcome.Retained.ContainerID != container {
			t.Fatalf("%s: expected retained container %s, got %+v", test.name, container, outcome.Retained)
		}
		got, want := outcome.Retained.Storage, test.want(container, workspace)
		if want.Unread != nil {
			// The worded reason is the daemon's to add, from the cause.
			if got == nil || got.Unread == nil || got.Unread.Cause == nil || got.Unread.Reason != "" || got.Mounts != nil {
				t.Errorf("%s: storage = %+v, want an unread one with its cause", test.name, got)
			}
			worded := outcome.In(l10n.For("en")).Retained.Storage.Unread
			if worded.Reason == "" || !strings.Contains(worded.Reason, "inspect session container storage failed") {
				t.Errorf("%s: worded unread = %+v", test.name, worded)
			}
		} else if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: storage = %+v, want %+v", test.name, got, want)
		}
		if !listing.teardown.stopped.Load() {
			t.Errorf("%s: worker was not stopped", test.name)
		}
		if listing.teardown.removed.Load() {
			t.Errorf("%s: container was removed", test.name)
		}
	}
}

// Retirement keeps a reclaimed environment record as a tombstone. It does not
// own a live container that reuses its name, so destroy stops only the worker
// and reports the container it kept. A live record for the same container
// still owns it, and destroy retires that record (#2777).
func TestDestroyingAnOrphanCountsOnlyUnreclaimedEnvironmentsAsOwners(t *testing.T) {
	if !isolatedScan(t) {
		return
	}
	installIsolatedWriter(t)
	state := core.NewStateState()
	requireNoError(t, store.SaveState(&state))
	for _, test := range []struct {
		sessionID string
		live      bool
	}{
		{"0123456789abcdef0123456789abcdef", false},
		{"fedcba9876543210fedcba9876543210", true},
	} {
		sessionID, live := test.sessionID, test.live
		session := erroredPodmanSession(t, sessionID)
		container := resourceName(sessionID)
		placed := session
		placed.Target = core.TargetLocatorLocalPodman{ContainerID: container, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
		requireNoError(t, store.SaveSession(&placed))
		retired, err := store.SessionEnvironment(sessionID)
		requireNoError(t, err)
		_, _, err = store.BeginEnvironmentRetirement(retired.ID)
		requireNoError(t, err)
		requireNoError(t, store.FinishEnvironmentRetirement(retired.ID))
		if live {
			// A resume of the reclaimed environment records a new one for
			// the same container name.
			placed.State = core.SessionStateProvisioning
			requireNoError(t, store.SaveSession(&placed))
		}
		phases := func() []store.EnvironmentPhase {
			environments, err := store.WorkerEnvironments(sessionID)
			requireNoError(t, err)
			var phases []store.EnvironmentPhase
			for _, environment := range environments {
				phases = append(phases, environment.Phase)
			}
			return phases
		}
		want := []store.EnvironmentPhase{store.EnvironmentPhaseReclaimed}
		if live {
			want = append(want, store.EnvironmentPhaseActive)
		}
		if got := phases(); !slices.Equal(got, want) {
			t.Fatalf("%s: environment phases = %q, want %q", sessionID, got, want)
		}

		controller, listing := podmanScanController(session)
		listing.teardown = &recoveryContainerTeardown{allowRemove: true}
		requireNoError(t, store.WorkerTestScope(context.Background(), sessionID, func(ctx context.Context) error {
			outcome, err := controller.DestroyOrphanWorker(ctx, sessionID, "local", &container, sessionID, true, listing.executor(t))
			if err != nil {
				return err
			}
			switch {
			case live && outcome.Retained != nil:
				t.Errorf("%s: unexpected retention: %+v", sessionID, outcome.Retained)
			case !live && (outcome.Retained == nil || outcome.Retained.ContainerID != container):
				t.Errorf("%s: expected retained container %s, got %+v", sessionID, container, outcome.Retained)
			}
			return nil
		}))

		if live {
			if !listing.teardown.removed.Load() {
				t.Errorf("%s: the live environment's container was not removed", sessionID)
			}
			want = []store.EnvironmentPhase{store.EnvironmentPhaseReclaimed, store.EnvironmentPhaseReclaimed}
		} else {
			if !listing.teardown.stopped.Load() {
				t.Errorf("%s: worker was not stopped", sessionID)
			}
			if listing.teardown.removed.Load() {
				t.Errorf("%s: a container that no live record owns was removed", sessionID)
			}
		}
		if got := phases(); !slices.Equal(got, want) {
			t.Errorf("%s: environment phases after destroy = %q, want %q", sessionID, got, want)
		}
	}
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

// A scan and the actions on its rows see every container of a moved session, and
// act on one only when the caller's words or the scan's rows single it out
// (#2556). A destroy removes a container only when the caller names it: the
// containers that exist when it runs can differ from the rows the caller read
// (#2659).
func TestRecoveryActsOnlyOnTheContainerTheCallerMeans(t *testing.T) {
	if !isolatedScan(t) {
		return
	}
	installIsolatedWriter(t)
	state := core.NewStateState()
	requireNoError(t, store.SaveState(&state))
	identity, err := store.OwnershipIdentity()
	requireNoError(t, err)
	const sessionID = "0123456789abcdef0123456789abcdef"
	mine, original := identity.String(), resourceName(sessionID)
	moved, err := core.MoveResourceName(sessionID, "first")
	requireNoError(t, err)
	again, err := core.MoveResourceName(sessionID, "second")
	requireNoError(t, err)
	layer := recoveryContainer(core.PodmanWorkspaceStorageContainerLayer{})
	box := core.SshConnection{Host: "box.test"}
	const ambiguous = "ambiguous"
	type container struct{ name, marker, instance string }
	for name, test := range map[string]struct {
		// docker has the containers on Docker over SSH instead of local Podman.
		docker     bool
		containers []container
		// tracked is the container that the session's record names.
		tracked  string
		resource string
		// rows are "target container", and chosen is the container that a
		// command for target "a" acts on.
		rows   []string
		chosen string
		// refusal is what the command says when it acts on none.
		refusal  []string
		warnings int
		// gone is the containers that disappear after the scan, and destroyOn
		// the target of a destroy that names no container, "a" when empty.
		gone      []string
		destroyOn string
		// destroys are the containers whose commands a destroy without a
		// resource gives, when they are not just the chosen ones.
		destroys []string
	}{
		"only the moved container":     {containers: []container{{moved, "a", mine}}, rows: []string{"a " + moved}, chosen: moved},
		"only the moved Docker one":    {docker: true, containers: []container{{moved, "a", mine}}, rows: []string{"a " + moved}, chosen: moved},
		"the original and a moved one": {containers: []container{{moved, "a", mine}, {original, "a", mine}}, rows: []string{"a " + original, "a " + moved}, chosen: ambiguous},
		"two moved ones, named":        {containers: []container{{moved, "a", mine}, {again, "a", mine}}, resource: again, rows: []string{"a " + moved, "a " + again}, chosen: again},
		"a stopped one, whose marker cannot be read": {containers: []container{{moved, "a", mine}, {original, "", mine}},
			rows: []string{"a " + original, "a " + moved}, chosen: ambiguous},
		"one created by each target": {containers: []container{{moved, "b", mine}, {original, "a", mine}},
			rows: []string{"a " + original, "b " + moved}, chosen: original, destroys: []string{original, moved}},
		"another instance's":    {containers: []container{{moved, "a", mine}, {original, "a", "other"}}, rows: []string{"a " + moved}, chosen: moved},
		"a name it cannot have": {containers: []container{{original + "-upgrade-1", "a", mine}}, warnings: 1},
		"a tracked session's":   {containers: []container{{moved, "a", mine}, {original + "-upgrade-1", "a", mine}}, tracked: moved},
		// The scan that the caller read listed a worker under "a" too.
		"another target's, after its own is gone": {containers: []container{{moved, "b", mine}}, rows: []string{"b " + moved},
			refusal: []string{moved + " (target b)", "--target", "--resource"}, destroys: []string{moved}},
		"two other targets'": {containers: []container{{moved, "b", mine}, {original, "c", mine}}, rows: []string{"b " + moved, "c " + original},
			refusal: []string{original + " (target c), " + moved + " (target b)", "--target", "--resource"}, destroys: []string{original, moved}},
		"another target's, named":              {containers: []container{{moved, "b", mine}}, resource: moved, rows: []string{"b " + moved}, chosen: moved},
		"two of another instance's":            {containers: []container{{moved, "a", "other"}, {original, "a", "other"}}, refusal: []string{"--all-instances"}},
		"another target's of another instance": {containers: []container{{moved, "b", "other"}}, refusal: []string{"--all-instances"}},
		"left by a tracked session's Move": {containers: []container{{moved, "a", mine}, {original, "a", mine}}, tracked: moved,
			rows: []string{"a " + original}, chosen: original},
		// The scan lists an unmarked container under the first target that
		// reaches it, and the other under the target that created it.
		"an unmarked one, after the other target's is gone": {containers: []container{{original, "", mine}, {moved, "b", mine}}, gone: []string{moved},
			rows: []string{"a " + original, "b " + moved}, chosen: original, destroyOn: "b"},
	} {
		slices.SortFunc(test.rows, strings.Compare)
		config := core.DefaultConfig()
		config.Targets = map[string]core.TargetTemplate{"a": core.TargetTemplateLocalPodman{ContainerTemplate: layer}, "b": core.TargetTemplateLocalPodman{ContainerTemplate: layer}, "c": core.TargetTemplateLocalPodman{ContainerTemplate: layer}}
		if test.docker {
			config.Targets = map[string]core.TargetTemplate{"a": core.TargetTemplateSshDocker{SSH: box, ContainerTemplate: layer}}
		}
		for id, target := range config.Targets {
			core.StoredTargetOf(id, target, config.Machines)
		}
		controller := Controller{Config: config, State: core.NewStateState()}
		if test.tracked != "" {
			record := erroredPodmanSession(t, sessionID)
			record.State = core.SessionStateRunning
			record.Target = core.TargetLocatorLocalPodman{ContainerID: test.tracked, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
			controller.State.Sessions.Insert(sessionID, record)
		}
		scanned, stopped := false, false
		engine := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
			line := strings.Join(command.Args, " ")
			if command.Purpose == "stop Mjolnir worker daemon" {
				stopped = true
				return core.CommandOutput{}, nil
			}
			if !strings.Contains(line, "ownership.json") {
				listing := []any{}
				for _, container := range test.containers {
					if scanned && slices.Contains(test.gone, container.name) {
						continue
					}
					listed := listedContainer(sessionID, container.name)
					listed["Labels"].(map[string]any)["dev.mj.instance"] = container.instance
					listing = append(listing, listed)
				}
				output, err := json.Marshal(listing)
				return core.CommandOutput{Stdout: output}, err
			}
			for _, container := range test.containers {
				if container.marker != "" && slices.Contains(strings.FieldsFunc(line, func(r rune) bool { return r == ' ' || r == '\'' }), container.name) {
					return core.CommandOutput{Stdout: presentMarker(bareMarker(sessionID, container.marker, container.instance, ""))}, nil
				}
			}
			return core.CommandOutput{Stdout: []byte("absent\n")}, nil
		}}

		scan := controller.ScanOrphanWorkers(engine, false)
		scanned = true

		var rows []string
		for _, candidate := range scan.Candidates {
			rows = append(rows, candidate.TargetTemplateID+" "+candidate.Resource())
		}
		slices.Sort(rows)
		if !slices.Equal(rows, test.rows) || len(scan.Warnings) != test.warnings {
			t.Errorf("%s: rows %q, want %q, warnings %q", name, rows, test.rows, scan.Warnings)
		}

		named, err := controller.scanOrphanWorkersOnTarget("a", engine, true)
		requireNoError(t, err)
		var resource *string
		if test.resource != "" {
			resource = &test.resource
		}
		chosen, err := controller.chooseOrphan(&named, sessionID, "a", resource, false, false, engine)
		switch test.chosen {
		case "":
			if err == nil {
				t.Errorf("%s: chose %q", name, chosen.Resource())
				continue
			}
			for _, words := range test.refusal {
				if !strings.Contains(err.Error(), words) {
					t.Errorf("%s: the refusal does not say %q: %v", name, words, err)
				}
			}
			if slices.Contains(test.refusal, "--all-instances") && strings.Contains(err.Error(), "--resource") {
				t.Errorf("%s: the refusal asks for a flag that does not help: %v", name, err)
			}
		case ambiguous:
			if err == nil || !strings.Contains(err.Error(), original) || !strings.Contains(err.Error(), moved) || !strings.Contains(err.Error(), "--resource") {
				t.Errorf("%s: chose %q: %v", name, chosen.Resource(), err)
			}
		default:
			if err != nil || chosen.Resource() != test.chosen {
				t.Errorf("%s: chose %q, want %q: %v", name, chosen.Resource(), test.chosen, err)
			}
		}
		// A destroy that names no container refuses, and gives the command
		// that names each one it would choose between, or that another
		// target lists, through the target it was asked for.
		destroyOn, destroys := cmp.Or(test.destroyOn, "a"), test.destroys
		switch test.chosen {
		case "":
		case ambiguous:
			destroys = []string{original, moved}
		default:
			if len(destroys) == 0 {
				destroys = []string{test.chosen}
			}
		}
		if len(destroys) == 0 || test.resource != "" {
			continue
		}
		err = store.WorkerTestScope(t.Context(), sessionID, func(ctx context.Context) error {
			_, err := controller.DestroyOrphanWorker(ctx, sessionID, destroyOn, nil, sessionID, false, engine)
			return err
		})
		if err == nil || stopped || strings.Count(err.Error(), " --resource '") != len(destroys) {
			t.Errorf("%s: a destroy without --resource stopped a worker (%t): %v", name, stopped, err)
			continue
		}
		if !strings.Contains(err.Error(), "only when --resource names it") {
			t.Errorf("%s: the destroy refusal does not ask for --resource: %v", name, err)
		}
		again, scanErr := controller.scanOrphanWorkersOnTarget(destroyOn, engine, true)
		requireNoError(t, scanErr)
		for _, container := range destroys {
			if command := RecoveryDestroyCommand(sessionID, destroyOn, &container, false); !strings.Contains(err.Error(), command) {
				t.Errorf("%s: the refusal does not give %q: %v", name, command, err)
			}
			if chosen, err := controller.chooseOrphan(&again, sessionID, destroyOn, &container, false, true, engine); err != nil || chosen.Resource() != container {
				t.Errorf("%s: the suggested command for %q chooses %q: %v", name, container, chosen.Resource(), err)
			}
		}
	}
}

// After a Move whose destination could not be removed, the session's record names
// the destination, and only the Move knows that its retry needs the source.
// Recovery must neither offer nor delete either of them, and must offer both
// what is left over and the source once the Move gives it up (#2556).
func TestRecoveryLeavesTheContainersThatAMoveOwns(t *testing.T) {
	if !isolatedScan(t) {
		return
	}
	installIsolatedWriter(t)
	const sessionID = "0123456789abcdef0123456789abcdef"
	locator := func(name string) core.TargetLocator {
		return core.TargetLocatorLocalPodman{ContainerID: name, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
	}
	moved := func(operationID string) string {
		name, err := core.MoveResourceName(sessionID, operationID)
		requireNoError(t, err)
		return name
	}
	source, destination, leftover := moved("earlier"), moved("move-source-recovery"), resourceName(sessionID)

	session := erroredPodmanSession(t, sessionID)
	session.State, session.Target = core.SessionStateRunning, locator(source)
	controller, listing := podmanScanController(session)
	requireNoError(t, store.SaveSession(&session))
	operation := SourceRecoveryOperation(&session)
	requireNoError(t, store.SaveMoveOperation(&operation))
	sealed := session
	operation.RecoverySession, operation.Phase = &sealed, core.MovePhaseRestoring
	requireNoError(t, store.SaveMoveOperation(&operation))
	session.State, session.Target = core.SessionStateProvisioning, locator(destination)
	requireNoError(t, store.SaveLifecycleSession(&session))

	listed, err := json.Marshal([]any{listedContainer(sessionID, source), listedContainer(sessionID, destination), listedContainer(sessionID, leftover)})
	requireNoError(t, err)
	listing.listing, listing.teardown = string(listed), &recoveryContainerTeardown{allowRemove: true}
	executor := listing.executor(t)
	scanned := func(what string, notes []string, want ...string) {
		t.Helper()
		slices.Sort(want)
		full := controller.ScanOrphanWorkers(executor, true)
		one, err := controller.ScanOrphanWorkersOnTarget("local", executor, true)
		requireNoError(t, err)
		for _, scan := range []core.OrphanScan{full, one} {
			var rows []string
			for _, candidate := range scan.Candidates {
				rows = append(rows, candidate.Resource())
			}
			if !slices.Equal(rows, want) {
				t.Errorf("%s: offered %q, want %q", what, rows, want)
			}
			warnings := strings.Join(scan.In(l10n.Localizer{}).Warnings, "\n")
			for _, note := range notes {
				if !strings.Contains(warnings, note) {
					t.Errorf("%s: the scan does not say %q: %q", what, note, warnings)
				}
			}
			if len(notes) == 0 && warnings != "" {
				t.Errorf("%s: %q", what, warnings)
			}
		}
	}
	destroy := func(name string) error {
		return store.WorkerTestScope(context.Background(), sessionID, func(ctx context.Context) error {
			outcome, err := controller.DestroyOrphanWorker(ctx, sessionID, "local", &name, sessionID, true, executor)
			if err == nil && outcome.Retained != nil {
				t.Errorf("unexpected retention: %+v", outcome.Retained)
			}
			return err
		})
	}
	refused := func(what, name string, words ...string) {
		t.Helper()
		err := destroy(name)
		if err == nil || listing.teardown.removed.Load() {
			t.Fatalf("%s: destroyed %s: %v", what, name, err)
		}
		for _, word := range words {
			if !strings.Contains(err.Error(), word) {
				t.Errorf("%s: the refusal does not say %q: %v", what, word, err)
			}
		}
		environment, err := store.MoveSourceEnvironment(operation.OperationID)
		requireNoError(t, err)
		if environment == nil || environment.Phase != store.EnvironmentPhaseActive || !environment.Placement.Target.SameResource(locator(source)) {
			t.Fatalf("%s: source environment = %+v", what, environment)
		}
	}

	// The controller read the session before the Move reserved its destination,
	// as when an engine answers a full scan slowly.
	scanned("a scan older than the Move", []string{destination}, leftover)

	operation.Phase = core.MovePhaseFailed
	requireNoError(t, store.SaveMoveOperation(&operation))
	session.State = core.SessionStateError
	requireNoError(t, store.SaveLifecycleSession(&session))
	controller.State.Sessions.Insert(sessionID, session)
	unfinished := []string{source, "unfinished Move", "Let the Move finish or retry it."}
	scanned("a failed Move", unfinished, leftover)
	refused("a failed Move", source, unfinished...)
	refused("a failed Move", destination)

	// The ledger still binds the destination when the record lost its locator.
	unnamed := session
	unnamed.Target = nil
	controller.State.Sessions.Insert(sessionID, unnamed)
	scanned("a failed Move without a locator", []string{source, destination}, leftover)
	refused("a failed Move without a locator", destination, "unfinished Move")
	controller.State.Sessions.Insert(sessionID, session)

	// Earlier releases kept a source after the Move completed.
	environment, err := store.MoveSourceEnvironment(operation.OperationID)
	requireNoError(t, err)
	body, err := json.Marshal(sealed)
	requireNoError(t, err)
	db, err := openTestStoreDB()
	requireNoError(t, err)
	defer db.Close()
	_, err = db.Exec("INSERT INTO retained_move_sources(operation_id,session_id,source_json,exclusions_json,created_at,environment_id) VALUES ('earlier',?1,?2,'[]','now',?3)", sessionID, string(body), environment.ID)
	requireNoError(t, err)
	operation.RecoverySession = nil
	requireNoError(t, store.SaveMoveOperation(&operation))
	scanned("a kept source", []string{source, "move-sources --session " + sessionID}, leftover)
	refused("a kept source", source, "move-sources")
	// Adopting the tracked session repeats the note once, whether or not the
	// session left another worker behind and however the request names one.
	withLeftover := listing.listing
	onlySource, err := json.Marshal([]any{listedContainer(sessionID, source)})
	requireNoError(t, err)
	for _, containers := range []string{withLeftover, string(onlySource)} {
		listing.listing = containers
		for _, resource := range []*string{nil, &source} {
			request := client.RecoveryAdoptionRequest{SessionID: sessionID, TargetID: "local", Resource: resource, AllInstances: true}
			outcome := controller.AdoptOrphanWorkerControlled(context.Background(), &request, executor, AdoptionControl{
				Cancelled: context.Background(), LifecycleGate: core.NewRecoveryGate(), Chosen: new(atomic.Pointer[string]),
			})
			outcome.Admission.Release()
			if err := outcome.Result.Err; err == nil || strings.Count(err.Error(), "move-sources --session "+sessionID) != 1 {
				t.Errorf("adopting with the resource %v and %s says %v", resource, containers, err)
			}
		}
	}
	listing.listing = withLeftover

	requireNoError(t, store.ForgetRetainedMoveSource("earlier"))
	scanned("a source that the Move gave up", nil, source, leftover)
	requireNoError(t, destroy(source))
	if !listing.teardown.removed.Load() {
		t.Fatal("the container was not removed")
	}
}

// Adoption saves its session before it attaches, so a retry can name another
// container than the first attempt chose (#2556).
func TestAdoptionRetryWithAnotherContainerNamesBoth(t *testing.T) {
	if !isolatedScan(t) {
		return
	}
	installIsolatedWriter(t)
	const sessionID = "0123456789abcdef0123456789abcdef"
	adopted, other := resourceName(sessionID), "mj-other"
	record := erroredPodmanSession(t, sessionID)
	record.State = core.SessionStateDisconnected
	record.Target = core.TargetLocatorLocalPodman{ContainerID: adopted, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
	requireNoError(t, store.SaveSession(&record))
	controller, listing := podmanScanController(record)
	request := client.RecoveryAdoptionRequest{SessionID: sessionID, TargetID: "local", Resource: &other}
	outcome := controller.AdoptOrphanWorkerControlled(context.Background(), &request, listing.executor(t), AdoptionControl{
		Cancelled: context.Background(), LifecycleGate: core.NewRecoveryGate(), Chosen: new(atomic.Pointer[string]),
	})
	outcome.Admission.Release()
	err := outcome.Result.Err
	if err == nil {
		t.Fatal("the retry adopted another container")
	}
	for _, words := range []string{"--resource " + adopted, RecoveryDestroyCommand(sessionID, "local", &other, false)} {
		if !strings.Contains(err.Error(), words) {
			t.Errorf("the refusal does not say %q: %v", words, err)
		}
	}
	if strings.Contains(err.Error(), "without --resource") {
		t.Errorf("the refusal gives up the caller's choice: %v", err)
	}
}

// Adopting a session that Mjolnir already has suggested destroying what it left
// behind, also when it left nothing behind (#2587).
func TestAdoptingATrackedSessionSuggestsDestroyOnlyForALeftoverWorker(t *testing.T) {
	if !isolatedScan(t) {
		return
	}
	installIsolatedWriter(t)
	state := core.NewStateState()
	requireNoError(t, store.SaveState(&state))
	identity, err := store.OwnershipIdentity()
	requireNoError(t, err)
	const sessionID = "0123456789abcdef0123456789abcdef"
	mine, own := identity.String(), resourceName(sessionID)
	left, err := core.MoveResourceName(sessionID, "a-move")
	requireNoError(t, err)
	type container struct{ name, instance string }
	for name, test := range map[string]struct {
		state core.SessionState
		// named is the container that the session's record names, if any.
		named string
		// unfinished is an adoption that never attached.
		unfinished   bool
		containers   []container
		target       string
		resource     string
		allInstances bool
		unreachable  bool
		// unread is the container whose marker cannot be read.
		unread string
		// destroys is the container that the refusal suggests destroying.
		destroys string
		says     string
	}{
		"its own worker":                 {state: core.SessionStateRunning, named: own, containers: []container{{own, mine}}, says: "in state running"},
		"its own worker, by name":        {state: core.SessionStateRunning, named: own, containers: []container{{own, mine}, {left, mine}}, resource: own, says: "in state running"},
		"its own disconnected worker":    {state: core.SessionStateDisconnected, named: own, containers: []container{{own, mine}}, says: "in state disconnected"},
		"a leftover beside its own":      {state: core.SessionStateRunning, named: own, containers: []container{{own, mine}, {left, mine}}, destroys: left, says: "in state running"},
		"the leftover, by name":          {state: core.SessionStateRunning, named: own, containers: []container{{own, mine}, {left, mine}}, resource: left, destroys: left, says: "in state running"},
		"a name that no worker has":      {state: core.SessionStateRunning, named: own, containers: []container{{own, mine}}, resource: "mj-typo", says: `with the resource "mj-typo" was found`},
		"its own name on another target": {state: core.SessionStateRunning, named: own, target: "second", resource: own, says: "was found on target \"second\""},
		"provisioning":                   {state: core.SessionStateProvisioning, containers: []container{{own, mine}}, says: "in state provisioning"},
		"suspending":                     {state: core.SessionStateClosing, containers: []container{{own, mine}}, says: "in state closing"},
		"checkpointing":                  {state: core.SessionStateCheckpointing, named: own, containers: []container{{own, mine}}, says: "in state checkpointing"},
		"being destroyed":                {state: core.SessionStateDestroying, containers: []container{{own, mine}}, says: "in state destroying"},
		"suspended":                      {state: core.SessionStateStopped, says: "in state stopped"},
		"suspended, with a leftover":     {state: core.SessionStateStopped, containers: []container{{own, mine}}, destroys: own, says: "in state stopped"},
		"failed, with a leftover":        {state: core.SessionStateError, containers: []container{{own, mine}}, destroys: own, says: "in state error"},
		"another instance's worker":      {state: core.SessionStateRunning, named: own, containers: []container{{own, mine}, {left, "other"}}, says: "in state running"},
		"another instance's, by name":    {state: core.SessionStateRunning, named: own, containers: []container{{own, mine}, {left, "other"}}, resource: left, says: "pass --all-instances"},
		"two leftovers":                  {state: core.SessionStateError, containers: []container{{own, mine}, {left, mine}}, says: "add --resource with the one you mean"},
		"another instance's, asked for":  {state: core.SessionStateRunning, named: own, containers: []container{{own, mine}, {left, "other"}}, allInstances: true, destroys: left, says: "in state running"},
		"an unread unlabelled leftover":  {state: core.SessionStateRunning, named: own, containers: []container{{own, mine}, {left, ""}}, unread: left, says: "pass --all-instances"},
		"an unread leftover, asked for":  {state: core.SessionStateRunning, named: own, containers: []container{{own, mine}, {left, ""}}, unread: left, allInstances: true, destroys: left, says: "in state running"},
		"a host that does not answer":    {state: core.SessionStateRunning, named: own, unreachable: true, says: "host is down"},
		"unfinished on another target":   {state: core.SessionStateDisconnected, named: own, unfinished: true, containers: []container{{own, mine}}, target: "second", says: "run the command again with --target local"},
		"finished, asked of another one": {state: core.SessionStateRunning, named: own, containers: []container{{own, mine}}, target: "second", says: "in state running"},
	} {
		record := erroredPodmanSession(t, sessionID)
		record.State = test.state
		// The session has left the bare machine whose workspace was a guess.
		record.AdoptedWorkspaceGuess = "/srv/" + sessionID
		if test.named != "" {
			record.Target = core.TargetLocatorLocalPodman{ContainerID: test.named, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
		}
		if !test.unfinished {
			native := "native-session"
			record.NativeSessionID = &native
		}
		controller, _ := podmanScanController(record)
		controller.Config.Targets["second"] = controller.Config.Targets["local"]
		engine := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
			if command.Purpose == "read worker ownership marker" {
				if test.unread != "" && slices.Contains(command.Args, test.unread) {
					return core.CommandOutput{Status: 125, Stderr: []byte("Error: can only create exec sessions on running containers\n")}, nil
				}
				return core.CommandOutput{Stdout: []byte("absent\n")}, nil
			}
			if command.Program != "podman" || command.Args[0] != "ps" {
				return core.CommandOutput{Status: 1}, nil
			}
			if test.unreachable {
				return core.CommandOutput{}, errors.New("host is down")
			}
			listing := []any{}
			for _, container := range test.containers {
				listed := listedContainer(sessionID, container.name)
				if container.instance != "" {
					listed["Labels"].(map[string]any)["dev.mj.instance"] = container.instance
				}
				listing = append(listing, listed)
			}
			output, err := json.Marshal(listing)
			return core.CommandOutput{Stdout: output}, err
		}}
		request := client.RecoveryAdoptionRequest{SessionID: sessionID, TargetID: cmp.Or(test.target, "local"), AllInstances: test.allInstances}
		if test.resource != "" {
			request.Resource = &test.resource
		}

		outcome := controller.AdoptOrphanWorkerControlled(context.Background(), &request, engine, AdoptionControl{
			Cancelled: context.Background(), LifecycleGate: core.NewRecoveryGate(), Chosen: new(atomic.Pointer[string]),
		})
		outcome.Admission.Release()

		err := outcome.Result.Err
		if err == nil || !strings.Contains(err.Error(), test.says) {
			t.Errorf("%s: the refusal does not say %q: %v", name, test.says, err)
			continue
		}
		if strings.Contains(err.Error(), "workspace_prefix") {
			t.Errorf("%s: the refusal warns about a workspace that the session left: %v", name, err)
		}
		// A tracked session's leftover can only be destroyed, which needs no
		// marker.
		if strings.Contains(err.Error(), "once the marker can be read") {
			t.Errorf("%s: the refusal asks for the marker of a worker that can only be destroyed: %v", name, err)
		}
		if test.destroys == "" {
			if strings.Contains(err.Error(), "destroy") && test.state != core.SessionStateDestroying {
				t.Errorf("%s: the refusal suggests destroying something: %v", name, err)
			}
			continue
		}
		if command := RecoveryDestroyCommand(sessionID, request.TargetID, &test.destroys, test.allInstances); !strings.HasSuffix(err.Error(), command) || strings.Count(err.Error(), "recover destroy") != 1 {
			t.Errorf("%s: the refusal does not suggest only %q: %v", name, command, err)
		}
		// The suggested command must be one that `recover destroy` acts on.
		scan, err := controller.scanOrphanWorkersOnTarget(request.TargetID, engine, true)
		requireNoError(t, err)
		if chosen, err := controller.chooseOrphan(&scan, sessionID, request.TargetID, &test.destroys, test.allInstances, true, engine); err != nil || chosen.Resource() != test.destroys {
			t.Errorf("%s: recover destroy would act on %q: %v", name, chosen.Resource(), err)
		}
	}
}

// A retry of an unfinished adoption checks the saved record again before it
// installs. By then an earlier run of the same adoption may have finished: that
// is the answer for a session that Mjolnir already has, not a discarded cut
// (#2721). Another session that names the worker is still a conflict.
func TestAdoptionRevalidationTellsAFinishedAdoptionFromAnotherOwner(t *testing.T) {
	if !isolatedScan(t) {
		return
	}
	installIsolatedWriter(t)
	native := "native-session"
	for index, test := range []struct {
		name string
		// saved is what the store holds when the retry checks again.
		saved func(expected core.SessionRecord, otherID string) core.SessionRecord
		// says is the whole answer, with %[1]s for the session and %[2]s for
		// the other one; none lets the retry install. french is part of the
		// same answer worded for a French client.
		says    string
		french  string
		refusal bool
	}{
		{name: "still unfinished", saved: func(expected core.SessionRecord, _ string) core.SessionRecord { return expected }},
		{name: "finished first", saved: func(expected core.SessionRecord, _ string) core.SessionRecord {
			expected.State, expected.NativeSessionID = core.SessionStateRunning, &native
			return expected
		}, says: "Mjolnir already has session %[1]s, in state running. Nothing was changed.", french: "Mjolnir a déjà la session %[1]s", refusal: true},
		{name: "named by another session", saved: func(expected core.SessionRecord, otherID string) core.SessionRecord {
			expected.ID, expected.State, expected.NativeSessionID = otherID, core.SessionStateRunning, &native
			return expected
		}, says: "worker is already named by session %[2]s in state running; adoption cut discarded", french: "le worker est déjà désigné par la session %[2]s"},
	} {
		// Each case has its own sessions, as the store keeps them all.
		sessionID, otherID := fmt.Sprintf("%032x", index+1), fmt.Sprintf("%032x", index+101)
		own := resourceName(sessionID)
		// What the retry read when it started: the record that an adoption
		// commits before it attaches.
		expected := erroredPodmanSession(t, sessionID)
		expected.State = core.SessionStateDisconnected
		expected.Target = core.TargetLocatorLocalPodman{ContainerID: own, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
		unfinished, err := adoptionUnfinished(&expected, "local")
		requireNoError(t, err)
		if !unfinished {
			t.Fatal("the retry must start from an unfinished adoption")
		}
		saved := test.saved(expected, otherID)
		requireNoError(t, store.SaveSession(&saved))
		controller, _ := podmanScanController(expected)
		engine := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
			if command.Program != "podman" || command.Args[0] != "ps" {
				return core.CommandOutput{Status: 1}, nil
			}
			output, err := json.Marshal([]any{listedContainer(sessionID, own)})
			return core.CommandOutput{Stdout: output}, err
		}}
		request := client.RecoveryAdoptionRequest{SessionID: sessionID, TargetID: "local"}

		// AdoptOrphanWorkerControlled answers a settled session once its
		// admissions are released.
		err = controller.revalidateAdoptionResource(&expected)
		if settled, ok := errors.AsType[adoptionSettled](err); ok {
			err = controller.refuseTrackedAdoption(&settled.record, &request, engine)
		}

		if test.says == "" {
			if err != nil {
				t.Errorf("%s: the retry may install, got %v", test.name, err)
			}
			continue
		}
		if want := fmt.Sprintf(test.says, sessionID, otherID); err == nil || err.Error() != want {
			t.Errorf("%s: the retry answered %v, want %q", test.name, err, want)
		}
		if want, got := fmt.Sprintf(test.french, sessionID, otherID), l10n.For("fr").Reason(err); !strings.Contains(got, want) {
			t.Errorf("%s: a French client reads %q, want %q in it", test.name, got, want)
		}
		if refusal, ok := errors.AsType[core.Refusal](err); ok != test.refusal || ok && refusal.Kind() != core.RefusalKindPrecondition {
			t.Errorf("%s: the answer is a precondition refusal %v, want %v: %#v", test.name, ok, test.refusal, err)
		}
	}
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
			if command.Purpose == "read worker ownership marker" {
				return core.CommandOutput{Stdout: []byte("absent\n")}, nil
			}
			return core.CommandOutput{}, nil
		}}

		scan := controller.ScanOrphanWorkers(executor, true)

		if orphaned := len(scan.Candidates) != 0; orphaned != test.orphaned || len(scan.Warnings) != 0 {
			t.Errorf("%s: %+v", name, scan)
		}
		if test.target == nil {
			continue
		}
		// The same placement as the source that a failed Move keeps, while the
		// record names the destination (#2556).
		requireNoError(t, store.SaveSession(&record))
		operation := SourceRecoveryOperation(&record)
		operation.OperationID = name
		requireNoError(t, store.SaveMoveOperation(&operation))
		sealed := record
		operation.RecoverySession, operation.Phase = &sealed, core.MovePhaseFailed
		requireNoError(t, store.SaveMoveOperation(&operation))
		record.State, record.Target = core.SessionStateError, core.TargetLocatorLocalDocker{ContainerID: "mj-destination"}
		requireNoError(t, store.SaveLifecycleSession(&record))
		controller.State.Sessions.Insert(sessionID, record)

		scan = controller.ScanOrphanWorkers(executor, true)

		if orphaned := len(scan.Candidates) != 0; orphaned != test.orphaned || len(scan.Warnings) == 0 != test.orphaned {
			t.Errorf("%s, kept by a Move: %+v", name, scan)
		}
		requireNoError(t, store.DeleteSession(sessionID))
	}
}

// bareMarkerHost is a POSIX host whose read of each session's worker files
// prints the given records. Every command that does not read them succeeds and
// says nothing.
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
		if command.Purpose == "read worker ownership marker" {
			for sessionID, marker := range markers {
				if strings.Contains(line, sessionID+"/ownership.json") {
					return core.CommandOutput{Stdout: presentMarker(marker)}, nil
				}
			}
		}
		if commands != nil {
			*commands = append(*commands, line)
		}
		return core.CommandOutput{}, nil
	}}
}

// presentMarker is what a POSIX target answers when it reads a worker's records.
func presentMarker(records string) []byte { return []byte("present\n" + records) }

// bareMarker is what a worker's records read gives after its `present` line:
// the ownership marker, then whether the worker has peer metadata and the
// metadata. An empty workspace leaves the metadata out, as the oldest builds
// did; "-" gives metadata without a workspace, as later builds did.
func bareMarker(sessionID, targetID, instanceID, workspace string) string {
	marker := ownershipMarker(sessionID, targetID, instanceID)
	switch workspace {
	case "":
		return withoutPeer(marker)
	case "-":
		return withPeer(marker, fmt.Sprintf(`{"session_id":%q,"orchestrator":false,"oracle":false}`, sessionID))
	default:
		return withPeer(marker, fmt.Sprintf(`{"session_id":%q,"orchestrator":false,"oracle":false,"workspace":%q}`, sessionID, workspace))
	}
}

// ownershipMarker is a worker's ownership.json.
func ownershipMarker(sessionID, targetID, instanceID string) string {
	return fmt.Sprintf(`{"version":3,"workspace_id":"default","session_id":%q,"profile_id":"codex","bundle_id":"project","target_template_id":%q,"instance_id":%q}`,
		sessionID, targetID, instanceID)
}

// withPeer is a marker followed by the answer that the worker has peer.json,
// its bytes, and the answer that all of them were read.
func withPeer(marker, peer string) string { return marker + "\n\"present\"\n" + peer + "\n\"ok\"\n" }

// withoutPeer is a marker followed by the answer that the worker has no
// peer.json.
func withoutPeer(marker string) string { return marker + "\n\"absent\"\n" }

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
	const sessionID, otherSession = "0123456789abcdef0123456789abcdef", "fedcba9876543210fedcba9876543210"
	mine := identity.String()
	for name, test := range map[string]struct {
		prefix       string
		instance     string
		markedTarget string
		recorded     string
		// records replaces the worker's records that bareMarker gives.
		records string
		// other gives the worker to otherSession, so that a command for
		// sessionID finds nothing and must not name it.
		other bool
		// all scans every instance's workers.
		all     bool
		tracked bool
		// leftover is a session Mjolnir still tracks whose record no longer
		// names the worker, so the worker can only be destroyed.
		leftover bool
		// want is the workspace of the listed worker, "" when none is listed.
		want     string
		warnings []string
		hidden   int
		// guessed is whether the listed workspace comes from the prefix.
		guessed bool
	}{
		"a prefix since changed":                {prefix: "/srv", instance: mine, recorded: "/old/" + sessionID, want: "/old/" + sessionID},
		"an older reading of the prefix":        {prefix: "~//srv", instance: mine, recorded: "/srv/" + sessionID, want: "/srv/" + sessionID},
		"a target since renamed":                {prefix: "/srv", instance: mine, markedTarget: "old-name", recorded: "/old/" + sessionID, want: "/old/" + sessionID},
		"a renamed target and no record":        {prefix: "/srv", instance: mine, markedTarget: "old-name", want: "/srv/" + sessionID, guessed: true},
		"a backslash in a POSIX name":           {prefix: "/srv", instance: mine, recorded: `\srv/` + sessionID, want: `\srv/` + sessionID},
		"a marker from an older build":          {prefix: "/srv", instance: mine, want: "/srv/" + sessionID, guessed: true},
		"a recorded path like the derived one":  {prefix: "/srv", instance: mine, recorded: "/srv/" + sessionID, want: "/srv/" + sessionID},
		"metadata from an older build":          {prefix: "/srv", instance: mine, recorded: "-", want: "/srv/" + sessionID, guessed: true},
		"a refused prefix and a recorded path":  {prefix: "./", instance: mine, recorded: "/old/" + sessionID, want: "/old/" + sessionID},
		"a refused prefix and an older marker":  {prefix: "./", instance: mine, warnings: []string{`target box: workspace_prefix "./" must name`}},
		"a refused prefix and a tracked worker": {prefix: "./", instance: mine, tracked: true},
		"a refused prefix elsewhere":            {prefix: "./", instance: "another", hidden: 1},
		// The worker is left out for its workspace, and the scan also says
		// that its records could not be read, which adoption needs (#3113).
		"a refused prefix and an unreadable marker": {prefix: "./", records: "{not json\n", all: true,
			warnings: []string{`target box: workspace_prefix "./" must name`, "the ownership marker of the worker (session " + sessionID + ") could not be read"}},
		"a refused prefix and an unread marker hidden": {prefix: "./", records: "{not json\n", hidden: 1},
		"a refused prefix and an unreadable peer.json": {prefix: "./", records: ownershipMarker(sessionID, "box", mine) + "\n\"unreadable\"\n",
			warnings: []string{`target box: workspace_prefix "./" must name`, "the workspace of the worker (session " + sessionID + ") could not be read"}},
		"a refused prefix and another session's unread worker": {prefix: "./", records: ownershipMarker(otherSession, "box", mine) + "\n\"unreadable\"\n", other: true,
			warnings: []string{`target box: workspace_prefix "./" must name`, "the workspace of the worker (session " + otherSession + ") could not be read"}},
		"a refused prefix and an unread leftover": {prefix: "./", records: ownershipMarker(sessionID, "box", mine) + "\n\"unreadable\"\n", leftover: true,
			warnings: []string{`target box: workspace_prefix "./" must name`}},
		"another session's directory": {prefix: "/srv", instance: mine, recorded: "/old/ffffffffffffffffffffffffffffffff", want: "/srv/" + sessionID, guessed: true,
			warnings: []string{`records the unsafe workspace "/old/ffffffffffffffffffffffffffffffff"`}},
		"a parent component": {prefix: "/srv", instance: mine, recorded: "/old/../" + sessionID, want: "/srv/" + sessionID, guessed: true,
			warnings: []string{"records the unsafe workspace"}},
		"a separator of another system": {prefix: "/srv", instance: mine, recorded: `/old\` + sessionID, want: "/srv/" + sessionID, guessed: true,
			warnings: []string{"records the unsafe workspace"}},
	} {
		template := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "box.test"}, WorkspacePrefix: test.prefix}
		config := core.DefaultConfig()
		config.Targets["box"] = template
		controller := Controller{Config: config, State: core.NewStateState()}
		if test.tracked {
			record := adoptedSessionRecord(sessionID, "box", "codex", core.HarnessKindCodex, "project", core.DefaultWorkspaceID,
				core.TargetLocatorSshBare{Host: "box.test", Workspace: "/old/" + sessionID})
			settings := core.TargetRuntimeSettingsFromTemplate(template)
			record.TargetRuntime = &settings
			controller.State.Sessions.Insert(sessionID, record)
		}
		if test.leftover {
			record := adoptedSessionRecord(sessionID, "box", "codex", core.HarnessKindCodex, "project", core.DefaultWorkspaceID, nil)
			record.State = core.SessionStateError
			controller.State.Sessions.Insert(sessionID, record)
		}
		markedTarget := "box"
		if test.markedTarget != "" {
			markedTarget = test.markedTarget
		}
		records := bareMarker(sessionID, markedTarget, test.instance, test.recorded)
		if test.records != "" {
			records = test.records
		}
		worker := sessionID
		if test.other {
			worker = otherSession
		}
		host := bareMarkerHost(map[string]string{worker: records}, nil)

		scan := controller.ScanOrphanWorkers(host, test.all)

		got := ""
		for _, candidate := range scan.Candidates {
			got += candidate.Locator.(core.TargetLocatorSshBare).Workspace
			if candidate.Ownership == nil || candidate.Ownership.ProfileID != "codex" || candidate.Ownership.BundleID != "project" {
				t.Errorf("%s: adoption would need the profile and project: %+v", name, candidate)
			}
			if guess := candidate.GuessedWorkspace; (guess != "") != test.guessed || guess != "" && guess != test.want {
				t.Errorf("%s: the guess is %q", name, guess)
			}
		}
		if got != test.want || scan.HiddenOtherInstances != test.hidden || len(scan.Warnings) != len(test.warnings) {
			t.Errorf("%s: %+v", name, scan)
			continue
		}
		for index, want := range test.warnings {
			if !strings.Contains(scan.Warnings[index].English(), want) {
				t.Errorf("%s: warning %q does not say %q", name, scan.Warnings[index], want)
			}
		}
		if len(test.warnings) != 0 && test.want == "" && !test.leftover {
			// An adoption or a destroy that finds nothing says why, but
			// names no other session's worker.
			adoption := controller.adoptOrphanWorker(context.Background(), sessionID, "box", nil, nil, false, host)
			named, err := controller.scanOrphanWorkersOnTarget("box", host, true)
			requireNoError(t, err)
			_, destroy := controller.chooseOrphan(&named, sessionID, "box", nil, false, true, host)
			for _, err := range []error{adoption, destroy} {
				if err == nil || strings.Contains(err.Error(), otherSession) {
					t.Errorf("%s: the command names another session: %v", name, err)
					continue
				}
				for _, want := range test.warnings {
					if !strings.Contains(want, otherSession) && !strings.Contains(err.Error(), want) {
						t.Errorf("%s: the command does not say %q: %v", name, want, err)
					}
				}
			}
		}
	}
}

// A bare SSH worker's peer metadata records its workspace. When it is there
// but cannot be used, even when it is empty, the worker is listed under its
// verified marker with a warning, is not adopted at a workspace guessed from
// the prefix, and can still be destroyed without --all-instances (#3117).
func TestABareSSHWorkerWhosePeerMetadataCannotBeReadIsNotAdoptedAtAGuess(t *testing.T) {
	if !isolatedScan(t) {
		return
	}
	installIsolatedWriter(t)
	state := core.NewStateState()
	requireNoError(t, store.SaveState(&state))
	identity, err := store.OwnershipIdentity()
	requireNoError(t, err)
	const sessionID = "0123456789abcdef0123456789abcdef"
	config := core.DefaultConfig()
	config.Targets["box"] = core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "box.test"}, WorkspacePrefix: "/srv"}
	controller := Controller{Config: config, State: state}
	marker := ownershipMarker(sessionID, "box", identity.String())
	for name, records := range map[string]string{
		"torn":       withPeer(marker, `{"session_id":"`+sessionID+`","workspace":`),
		"empty":      withPeer(marker, ""),
		"unreadable": marker + "\n\"unreadable\"\n",
	} {
		host := bareMarkerHost(map[string]string{sessionID: records}, nil)

		scan := controller.ScanOrphanWorkers(host, false)

		if len(scan.Candidates) != 1 || scan.Candidates[0].Ownership == nil || scan.Candidates[0].Unread == nil ||
			scan.Candidates[0].Unread.Record != core.RecoveryRecordWorkspace || len(scan.Warnings) != 1 || !strings.Contains(scan.Warnings[0].English(), "peer.json") {
			t.Fatalf("%s: scan: %+v", name, scan)
		}
		err = controller.adoptOrphanWorker(context.Background(), sessionID, "box", nil, nil, false, host)
		if err == nil || !strings.Contains(err.Error(), "cannot read the workspace") || !strings.Contains(err.Error(), "peer.json") {
			t.Fatalf("%s: adoption: %v", name, err)
		}
		if _, tracked := controller.State.Sessions.Get(sessionID); tracked {
			t.Fatalf("%s: the failed adoption recorded the session", name)
		}
		requireNoError(t, store.WorkerTestScope(context.Background(), sessionID, func(ctx context.Context) error {
			outcome, err := controller.DestroyOrphanWorker(ctx, sessionID, "box", nil, sessionID, false, host)
			if err != nil {
				return err
			}
			if kept := outcome.Retained; kept == nil || kept.Workspace != "" {
				t.Errorf("%s: retained %+v, want no workspace", name, kept)
			}
			return nil
		}))
	}
}

// Only a bare SSH worker's peer metadata says anything recovery uses, so a
// container worker whose peer.json is broken keeps its verified marker and
// can be adopted (#3117).
func TestAContainerWorkerKeepsItsOwnershipBesideBrokenPeerMetadata(t *testing.T) {
	if !isolatedScan(t) {
		return
	}
	installIsolatedWriter(t)
	identity, err := store.OwnershipIdentity()
	requireNoError(t, err)
	const sessionID = "0123456789abcdef0123456789abcdef"
	config := core.DefaultConfig()
	config.Targets["local"] = core.TargetTemplateLocalPodman{ContainerTemplate: recoveryContainer(core.PodmanWorkspaceStoragePodmanVolume{})}
	row := listedContainer(sessionID, resourceName(sessionID))
	row["Labels"].(map[string]any)["dev.mj.instance"] = identity.String()
	listing, err := json.Marshal([]any{row})
	requireNoError(t, err)
	controller := Controller{Config: config, State: core.NewStateState()}
	executor := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		switch {
		case command.Program == "podman" && len(command.Args) > 0 && command.Args[0] == "ps":
			return core.CommandOutput{Stdout: listing}, nil
		case command.Purpose == "read worker ownership marker":
			return core.CommandOutput{Stdout: presentMarker(withPeer(ownershipMarker(sessionID, "local", identity.String()), `{"session_id":`))}, nil
		}
		t.Fatalf("unexpected command %s %q", command.Program, command.Args)
		return core.CommandOutput{}, nil
	}}

	scan := controller.ScanOrphanWorkers(executor, false)

	if len(scan.Candidates) != 1 || len(scan.Warnings) != 0 {
		t.Fatalf("scan: %+v", scan)
	}
	candidate := scan.Candidates[0]
	if candidate.Ownership == nil || candidate.Ownership.ProfileID != "codex" || candidate.Unread != nil {
		t.Fatalf("candidate: %+v", candidate)
	}
	if err := unreadAdoptionRefusal(&scan, sessionID, nil, false); err != nil {
		t.Fatalf("adoption refused: %v", err)
	}
}

func TestDestroyingAnUnownedBareSSHOrphanReportsOnlyRecordedWorkspaces(t *testing.T) {
	if !isolatedScan(t) {
		return
	}
	installIsolatedWriter(t)
	state := core.NewStateState()
	requireNoError(t, store.SaveState(&state))
	identity, err := store.OwnershipIdentity()
	requireNoError(t, err)
	const sessionID = "0123456789abcdef0123456789abcdef"
	config := core.DefaultConfig()
	config.Targets["box"] = core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "box.test"}, WorkspacePrefix: "/srv"}
	controller := Controller{Config: config, State: state}
	for _, tc := range []struct {
		recorded, want string
	}{
		{"/old/" + sessionID, "/old/" + sessionID},
		{"", ""},
	} {
		host := bareMarkerHost(map[string]string{sessionID: bareMarker(sessionID, "box", identity.String(), tc.recorded)}, nil)
		requireNoError(t, store.WorkerTestScope(context.Background(), sessionID, func(ctx context.Context) error {
			outcome, err := controller.DestroyOrphanWorker(ctx, sessionID, "box", nil, sessionID, false, host)
			if err != nil {
				return err
			}
			if kept := outcome.Retained; kept == nil || kept.Workspace != tc.want {
				t.Errorf("recorded %q: retained %+v, want workspace %q", tc.recorded, kept, tc.want)
			} else if kept.Storage != nil {
				t.Errorf("recorded %q: a bare machine reported storage %+v", tc.recorded, kept.Storage)
			}
			return nil
		}))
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
// orphan retires that environment only when the worker records the same
// workspace; otherwise it stops the worker and leaves the files.
func TestDestroyingABareSSHOrphanAfterAPrefixChangeRemovesItsEnvironment(t *testing.T) {
	if !isolatedScan(t) {
		return
	}
	installIsolatedWriter(t)
	destroyOrphanAfterAPrefixChange(t, "0123456789abcdef0123456789abcdef", "box")
	// A command that names another target of the machine reaches it too.
	destroyOrphanAfterAPrefixChange(t, "fedcba9876543210fedcba9876543210", "alias")
}

func destroyOrphanAfterAPrefixChange(t *testing.T, sessionID, throughTarget string) {
	t.Helper()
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
	config.Targets["box"], config.Targets["alias"] = current, current
	controller := Controller{Config: config, State: core.NewStateState()}
	var commands []string
	host := bareMarkerHost(map[string]string{
		sessionID: bareMarker(sessionID, "box", identity.String(), "/old/"+sessionID),
	}, &commands)

	requireNoError(t, store.WorkerTestScope(context.Background(), sessionID, func(ctx context.Context) error {
		outcome, err := controller.DestroyOrphanWorker(ctx, sessionID, throughTarget, nil, sessionID, false, host)
		if err == nil && outcome.Retained != nil {
			t.Errorf("unexpected retention: %+v", outcome.Retained)
		}
		return err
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

// A bare SSH worker that records no usable workspace is found at one derived
// from the prefix as configured now. That guess does not say whose files are
// there, so an environment of the session at the same path is left alone: the
// worker is stopped and nothing is removed.
func TestDestroyingABareSSHOrphanAtAGuessedWorkspaceKeepsTheEnvironmentThere(t *testing.T) {
	if !isolatedScan(t) {
		return
	}
	installIsolatedWriter(t)
	identity, err := store.OwnershipIdentity()
	requireNoError(t, err)
	template := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "box.test"}, WorkspacePrefix: "/srv"}
	config := core.DefaultConfig()
	config.Targets["box"] = template
	for sessionID, records := range map[string]func(marker string) string{
		"0123456789abcdef0123456789abcdef": withoutPeer,
		"fedcba9876543210fedcba9876543210": func(marker string) string { return marker + "\n\"unreadable\"\n" },
	} {
		record := adoptedSessionRecord(sessionID, "box", "codex", core.HarnessKindCodex, "project", core.DefaultWorkspaceID,
			core.TargetLocatorSshBare{Host: "box.test", Workspace: "/srv/" + sessionID})
		settings := core.TargetRuntimeSettingsFromTemplate(template)
		record.TargetRuntime = &settings
		requireNoError(t, store.SaveSession(&record))
		requireNoError(t, store.RetireTestHarness(sessionID))
		controller := Controller{Config: config, State: core.NewStateState()}
		var commands []string
		host := bareMarkerHost(map[string]string{
			sessionID: records(ownershipMarker(sessionID, "box", identity.String())),
		}, &commands)

		requireNoError(t, store.WorkerTestScope(context.Background(), sessionID, func(ctx context.Context) error {
			outcome, err := controller.DestroyOrphanWorker(ctx, sessionID, "box", nil, sessionID, false, host)
			if err == nil && (outcome.Retained == nil || outcome.Retained.Workspace != "") {
				t.Errorf("%s: retained %+v, want the worker stopped and no workspace named", sessionID, outcome.Retained)
			}
			return err
		}))

		environments, err := store.WorkerEnvironments(sessionID)
		requireNoError(t, err)
		if len(environments) != 1 || environments[0].Phase == store.EnvironmentPhaseReclaimed {
			t.Errorf("%s: environments = %+v, want the environment kept", sessionID, environments)
		}
		if ran := strings.Join(commands, "\n"); strings.Contains(ran, "rm -rf") || strings.Contains(ran, "/srv/"+sessionID) {
			t.Errorf("%s: destroy touched the guessed workspace: %s", sessionID, ran)
		}
	}
}

// recoveryHosts answers a scan of several targets: every engine and host holds
// the same workers, and each listing and marker read is recorded.
type recoveryHosts struct {
	// markers is each worker's marker text, by session, empty when the worker
	// has none.
	markers  map[string]string
	instance string
	// failing makes every listing fail.
	failing      bool
	failLogin    string
	lists, reads []string
}

func (h *recoveryHosts) executor(t *testing.T) *ctlTestExecutor {
	return &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		line := command.Program + " " + strings.Join(command.Args, " ")
		if command.Purpose == "read worker ownership marker" {
			h.reads = append(h.reads, line)
			if h.failLogin != "" && strings.Contains(line, h.failLogin) {
				return core.CommandOutput{Status: 255}, nil
			}
			for sessionID, marker := range h.markers {
				container, err := core.ResourceName(sessionID)
				requireNoError(t, err)
				if marker != "" && (strings.Contains(line, sessionID) || strings.Contains(line, container)) {
					return core.CommandOutput{Stdout: presentMarker(marker)}, nil
				}
			}
			return core.CommandOutput{Stdout: []byte("absent\n")}, nil
		}
		h.lists = append(h.lists, line)
		if h.failing {
			return core.CommandOutput{Status: 1, Stderr: []byte("unreachable")}, nil
		}
		var found strings.Builder
		containers := []any{}
		for _, sessionID := range slices.Sorted(maps.Keys(h.markers)) {
			found.WriteString(".local/share/hel/workers/" + sessionID + "/ownership.json\n")
			containers = append(containers, map[string]any{"Names": []string{resourceName(sessionID)}, "Labels": map[string]any{
				"dev.mj.managed": "true", "dev.mj.session": sessionID, "dev.mj.instance": h.instance,
			}})
		}
		if strings.Contains(line, "find") {
			return core.CommandOutput{Stdout: []byte(found.String())}, nil
		}
		listing, err := json.Marshal(containers)
		requireNoError(t, err)
		return core.CommandOutput{Stdout: listing}, nil
	}}
}

// Two targets of one engine or machine used to give two rows for one worker,
// one of them without its profile, and to count another instance's worker
// twice. A renamed target's worker lost its profile, and was hidden on a bare
// SSH machine (#2362, #2377).
func TestAFullRecoveryScanReadsEachEngineOnce(t *testing.T) {
	if !isolatedScan(t) {
		return
	}
	installIsolatedWriter(t)
	state := core.NewStateState()
	requireNoError(t, store.SaveState(&state))
	identity, err := store.OwnershipIdentity()
	requireNoError(t, err)
	const first, second = "0123456789abcdef0123456789abcdef", "fedcba9876543210fedcba9876543210"
	mine := identity.String()
	layer := recoveryContainer(core.PodmanWorkspaceStorageContainerLayer{})
	volume := recoveryContainer(core.PodmanWorkspaceStoragePodmanVolume{})
	box := core.SshConnection{Host: "box.test"}
	routed := func(name string) core.TargetTemplate {
		return core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "box.test", ExtraArgs: []string{"-o", "HostName=" + name}}, WorkspacePrefix: "/srv"}
	}
	bare := core.TargetTemplateSshBare{SSH: box, WorkspacePrefix: "/srv"}
	type targetMap = map[string]core.TargetTemplate
	for name, test := range map[string]struct {
		targets targetMap
		// markers is the target each session's marker names, empty when the
		// worker has no marker to read.
		markers  map[string]string
		instance string
		failing  bool
		// listings is how many the scan makes. It reads each worker's marker
		// once for each listing.
		listings int
		// rows are "target session" with whether the workspace is a guess,
		// and the other targets it could be.
		rows     []string
		hidden   int
		warnings []string
	}{
		"local Docker": {
			targets:  targetMap{"a": core.TargetTemplateLocalDocker{ContainerTemplate: layer}, "b": core.TargetTemplateLocalDocker{ContainerTemplate: layer}},
			markers:  map[string]string{first: "b", second: "a"},
			listings: 1, rows: []string{"b " + first, "a " + second},
		},
		"local Podman with different storage": {
			targets:  targetMap{"a": core.TargetTemplateLocalPodman{ContainerTemplate: layer}, "b": core.TargetTemplateLocalPodman{ContainerTemplate: volume}},
			markers:  map[string]string{first: "b", second: "a"},
			listings: 1, rows: []string{"b " + first, "a " + second},
		},
		"a renamed Podman target": {
			targets:  targetMap{"a": core.TargetTemplateLocalPodman{ContainerTemplate: layer}, "b": core.TargetTemplateLocalPodman{ContainerTemplate: volume}},
			markers:  map[string]string{first: "old"},
			listings: 1, rows: []string{"a " + first + " or b"},
		},
		"one renamed Podman target": {
			targets:  targetMap{"a": core.TargetTemplateLocalPodman{ContainerTemplate: layer}},
			markers:  map[string]string{first: "old", second: ""},
			listings: 1, rows: []string{"a " + first, "a " + second},
		},
		"Podman workers with and without a marker": {
			targets:  targetMap{"a": core.TargetTemplateLocalPodman{ContainerTemplate: layer}, "b": core.TargetTemplateLocalPodman{ContainerTemplate: volume}, "c": core.TargetTemplateLocalPodman{ContainerTemplate: layer}},
			markers:  map[string]string{first: "", second: "b"},
			listings: 1, rows: []string{"a " + first + " or b, c", "b " + second},
		},
		"SSH Podman": {
			targets:  targetMap{"a": core.TargetTemplateSshPodman{SSH: box, ContainerTemplate: layer}, "b": core.TargetTemplateSshPodman{SSH: box, ContainerTemplate: volume}},
			markers:  map[string]string{first: "b"},
			listings: 1, rows: []string{"b " + first},
		},
		"SSH Docker": {
			targets:  targetMap{"a": core.TargetTemplateSshDocker{SSH: box, ContainerTemplate: layer}, "b": core.TargetTemplateSshDocker{SSH: box, ContainerTemplate: layer}},
			markers:  map[string]string{first: "b"},
			listings: 1, rows: []string{"b " + first},
		},
		"bare SSH": {
			targets:  targetMap{"a": bare, "b": bare},
			markers:  map[string]string{first: "b", second: "a"},
			listings: 1, rows: []string{"b " + first + " derived", "a " + second + " derived"},
		},
		"a renamed bare SSH target": {
			targets:  targetMap{"a": bare, "b": bare},
			markers:  map[string]string{first: "old"},
			listings: 1, rows: []string{"a " + first + " derived or b"},
		},
		"an old name now used on another machine": {
			targets:  targetMap{"a": bare, "b": core.TargetTemplateLocalBare{}},
			markers:  map[string]string{first: "b"},
			listings: 1, rows: []string{"a " + first + " derived"},
		},
		"two machines behind one host name": {
			targets:  targetMap{"a": routed("one.test"), "b": routed("two.test")},
			markers:  map[string]string{first: "b"},
			listings: 2, rows: []string{"a " + first + " derived", "b " + first + " derived"},
		},
		"two engines on one machine": {
			targets:  targetMap{"a": core.TargetTemplateSshDocker{SSH: box, ContainerTemplate: layer}, "b": core.TargetTemplateSshPodman{SSH: box, ContainerTemplate: layer}},
			markers:  map[string]string{first: "b"},
			listings: 2, rows: []string{"a " + first, "b " + first},
		},
		"another instance's container": {
			targets:  targetMap{"a": core.TargetTemplateLocalDocker{ContainerTemplate: layer}, "b": core.TargetTemplateLocalDocker{ContainerTemplate: layer}},
			markers:  map[string]string{first: "b"},
			instance: "another", listings: 1, hidden: 1,
		},
		"another instance's bare SSH worker": {
			targets:  targetMap{"a": bare, "b": bare},
			markers:  map[string]string{first: "b"},
			instance: "another", listings: 1, hidden: 1,
		},
		"an engine that does not answer": {
			targets: targetMap{"a": core.TargetTemplateLocalDocker{ContainerTemplate: layer}, "b": core.TargetTemplateLocalDocker{ContainerTemplate: layer}},
			markers: map[string]string{first: "b"},
			failing: true, listings: 1, warnings: []string{"targets a, b: scan managed container workers failed with status 1: unreachable"},
		},
	} {
		config := core.DefaultConfig()
		config.Targets = test.targets
		for id, target := range test.targets {
			core.StoredTargetOf(id, target, config.Machines)
		}
		controller := Controller{Config: config, State: core.NewStateState()}
		instance := mine
		if test.instance != "" {
			instance = test.instance
		}
		hosts := &recoveryHosts{markers: map[string]string{}, instance: instance, failing: test.failing}
		for sessionID, target := range test.markers {
			hosts.markers[sessionID] = ""
			if target != "" {
				hosts.markers[sessionID] = bareMarker(sessionID, target, instance, "-")
			}
		}

		scan := controller.ScanOrphanWorkers(hosts.executor(t), false)

		var rows []string
		for _, candidate := range scan.Candidates {
			row := candidate.TargetTemplateID + " " + candidate.SessionID
			if candidate.GuessedWorkspace != "" {
				row += " derived"
			}
			if len(candidate.OtherTargets) != 0 {
				row += " or " + strings.Join(candidate.OtherTargets, ", ")
			}
			if marked := test.markers[candidate.SessionID] != ""; marked != (candidate.Ownership != nil) || marked && candidate.Ownership.ProfileID != "codex" {
				t.Errorf("%s: adoption would need the profile: %+v", name, candidate)
			}
			rows = append(rows, row)
		}
		reads := test.listings * len(test.markers)
		if test.failing {
			reads = 0
		}
		if len(hosts.lists) != test.listings || len(hosts.reads) != reads {
			t.Errorf("%s: listings %q, marker reads %q", name, hosts.lists, hosts.reads)
		}
		if !slices.Equal(rows, test.rows) || scan.HiddenOtherInstances != test.hidden || !slices.Equal(scan.In(l10n.Localizer{}).Warnings, test.warnings) {
			t.Errorf("%s: rows %q, hidden %d, warnings %q", name, rows, scan.HiddenOtherInstances, scan.Warnings)
		}
		if test.hidden != 0 {
			if all := controller.ScanOrphanWorkers(hosts.executor(t), true); len(all.Candidates) != test.hidden {
				t.Errorf("%s: a scan of all instances lists %+v", name, all.Candidates)
			}
		}
		if test.failing {
			continue
		}
		// A command that names one target finds every worker there through
		// that target, and through no other.
		for targetID := range test.targets {
			if _, local := test.targets[targetID].(core.TargetTemplateLocalBare); local {
				continue
			}
			hosts.lists = nil
			named, err := controller.ScanOrphanWorkersOnTarget(targetID, hosts.executor(t), true)
			requireNoError(t, err)
			if len(hosts.lists) != 1 || len(named.Candidates) != len(test.markers) {
				t.Errorf("%s: a scan of %s lists %+v with %q", name, targetID, named.Candidates, hosts.lists)
			}
			for _, candidate := range named.Candidates {
				if candidate.TargetTemplateID != targetID || (candidate.Ownership == nil) != (test.markers[candidate.SessionID] == "") || len(candidate.OtherTargets) != 0 {
					t.Errorf("%s: a scan of %s lists %+v", name, targetID, candidate)
				}
			}
		}
	}
}

// Each profile and login gets its own scan. Repeated sightings of an EC2
// worker should yield one row under a usable target (#2362, #2443).
func TestARecoveryScanAsksOneAwsAccountOnce(t *testing.T) {
	if !isolatedScan(t) {
		return
	}
	installIsolatedWriter(t)
	state := core.NewStateState()
	requireNoError(t, store.SaveState(&state))
	identity, err := store.OwnershipIdentity()
	requireNoError(t, err)
	const sessionID = "0123456789abcdef0123456789abcdef"
	settings := filepath.Join(t.TempDir(), "aws")
	requireNoError(t, os.WriteFile(settings, []byte(`[default]
aws_access_key_id = fixture
aws_secret_access_key = fixture
[alias]
aws_access_key_id = alias
aws_secret_access_key = fixture
[other]
aws_access_key_id = other
aws_secret_access_key = fixture
`), 0o600))
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(t.TempDir(), "config"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", settings)

	template := core.TargetTemplateAwsEc2{Region: "us-east-1", LaunchTemplate: "small", SSHUser: "ubuntu", AddressSource: core.AwsAddressSourcePrivateIP}
	large, named, admin, public, dns := template, template, template, template, template
	alias, other, west, key, aliasAdmin := template, template, template, template, template
	large.LaunchTemplate = "large"
	named.AWSProfile = ctlStr("default")
	admin.SSHUser = "admin"
	public.AddressSource = core.AwsAddressSourcePublicIP
	dns.AddressSource = core.AwsAddressSourcePublicDNS
	alias.AWSProfile = ctlStr("alias")
	aliasAdmin.AWSProfile, aliasAdmin.SSHUser = ctlStr("alias"), "admin"
	other.AWSProfile = ctlStr("other")
	west.Region = "us-west-2"
	key.IdentityFile = ctlStr("old-key")
	for _, test := range []struct {
		name                    string
		targets                 []core.TargetTemplateAwsEc2
		rows                    []string
		describes, reads        int
		failLogin, denyDescribe string
		hidden, namedScan       bool
		// asks says that a command for target "a" without a resource asks
		// target "b"'s own scan whether it lists the worker.
		asks              bool
		duplicateInstance bool
		marker, address   string
		unmarked          bool
		// absent is that a login that reaches the worker answers that it has
		// no marker.
		absent bool
		others []string
		// refusal is what a command for target "a" without a resource says about
		// the worker it can see; empty when it acts on that one.
		refusal string
	}{
		{name: "what they launch", targets: []core.TargetTemplateAwsEc2{template, large, named}, rows: []string{"b"}, describes: 1, reads: 1, refusal: "(target b)"},
		{name: "their SSH user", targets: []core.TargetTemplateAwsEc2{template, admin, large}, rows: []string{"b"}, describes: 2, reads: 2, failLogin: "ubuntu@", refusal: "(target unknown)"},
		{name: "their address source", targets: []core.TargetTemplateAwsEc2{template, public}, rows: []string{"b"}, describes: 2, reads: 2, failLogin: "10.0.0.7", marker: "a", address: "192.0.2.7", refusal: "(target unknown)"},
		{name: "their identity file", targets: []core.TargetTemplateAwsEc2{key, template}, rows: []string{"b"}, describes: 2, reads: 2, failLogin: "old-key", refusal: "(target unknown)"},
		{name: "same account", targets: []core.TargetTemplateAwsEc2{template, alias}, rows: []string{"b"}, describes: 2, reads: 2, hidden: true, asks: true, refusal: "(target b)"},
		{name: "first profile denied describe", targets: []core.TargetTemplateAwsEc2{template, alias}, rows: []string{"b"}, describes: 2, reads: 1, denyDescribe: "Credential=fixture/"},
		{name: "second profile denied describe", targets: []core.TargetTemplateAwsEc2{template, alias}, rows: []string{"a"}, describes: 2, reads: 1, denyDescribe: "Credential=alias/", asks: true},
		{name: "second login cannot read the marker", targets: []core.TargetTemplateAwsEc2{template, aliasAdmin}, rows: []string{"a"}, describes: 2, reads: 2, failLogin: "admin@", asks: true},
		{name: "different accounts", targets: []core.TargetTemplateAwsEc2{template, other}, rows: []string{"a", "b"}, describes: 2, reads: 2, asks: true},
		{name: "different regions", targets: []core.TargetTemplateAwsEc2{template, west}, rows: []string{"a", "b"}, describes: 2, reads: 2},
		{name: "no working login", targets: []core.TargetTemplateAwsEc2{template, admin, large}, rows: []string{"a"}, describes: 2, reads: 2, failLogin: "10.0.0.7", unmarked: true, others: []string{"b", "c"}, refusal: "(target unknown)"},
		{name: "first address missing", targets: []core.TargetTemplateAwsEc2{dns, template}, rows: []string{"b"}, describes: 2, reads: 1, failLogin: "ubuntu@", unmarked: true, address: "10.0.0.7", refusal: "(target unknown)"},
		{name: "renamed target", targets: []core.TargetTemplateAwsEc2{template, admin, large, alias}, rows: []string{"a"}, describes: 3, reads: 3, marker: "old", others: []string{"b", "c", "d"}},
		{name: "named scan", targets: []core.TargetTemplateAwsEc2{template, admin}, rows: []string{"a"}, describes: 1, reads: 1, failLogin: "ubuntu@", namedScan: true, unmarked: true, refusal: "(target unknown)"},
		{name: "duplicate session tag in one target", targets: []core.TargetTemplateAwsEc2{template}, rows: []string{"a", "a"}, describes: 1, reads: 2, duplicateInstance: true, marker: "a", refusal: "more than one worker"},
		{name: "one login answers absent, the first fails", targets: []core.TargetTemplateAwsEc2{template, admin}, rows: []string{"b"}, describes: 2, reads: 2, failLogin: "ubuntu@", absent: true, unmarked: true, refusal: "(target unknown)"},
		{name: "one login answers absent, the second fails", targets: []core.TargetTemplateAwsEc2{template, admin}, rows: []string{"a"}, describes: 2, reads: 2, failLogin: "admin@", absent: true, unmarked: true, refusal: "(target unknown)"},
		{name: "duplicate session tag across targets", targets: []core.TargetTemplateAwsEc2{template, admin}, rows: []string{"b", "b"}, describes: 2, reads: 4, duplicateInstance: true, failLogin: "ubuntu@", refusal: "more than one worker"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var described atomic.Int64
			// stall holds every listing until its caller gives up.
			var stall atomic.Bool
			api := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, r *http.Request) {
				if stall.Load() {
					// The server sees the client go only once the body is read.
					_, _ = io.Copy(io.Discard, r.Body)
					<-r.Context().Done()
					return
				}
				response.Header().Set("Content-Type", "text/xml")
				if action := r.FormValue("Action"); action != "DescribeInstances" {
					t.Errorf("unexpected AWS action %q", action)
					response.WriteHeader(http.StatusBadRequest)
					return
				}
				described.Add(1)
				if test.denyDescribe != "" && strings.Contains(r.Header.Get("Authorization"), test.denyDescribe) {
					response.WriteHeader(http.StatusForbidden)
					_, _ = fmt.Fprint(response, `<Response><Errors><Error><Code>UnauthorizedOperation</Code><Message>denied</Message></Error></Errors></Response>`)
					return
				}
				worker := func(id, session, owner, addresses string) string {
					return fmt.Sprintf(`<item><instanceId>%s</instanceId>%s<tagSet><item><key>%s</key><value>true</value></item><item><key>%s</key><value>%s</value></item><item><key>%s</key><value>%s</value></item></tagSet></item>`, id, addresses, core.ManagedTag, core.SessionTag, session, core.InstanceTag, owner)
				}
				instanceID := "i-0123456789abcdef0"
				auth := r.Header.Get("Authorization")
				switch {
				case strings.Contains(auth, "Credential=other/"):
					instanceID = "i-0123456789abcdef2"
				case strings.Contains(auth, "/us-west-2/"):
					instanceID = "i-0123456789abcdef3"
				}
				workers := worker(instanceID, sessionID, identity.String(), "<privateIpAddress>10.0.0.7</privateIpAddress><ipAddress>192.0.2.7</ipAddress>")
				if test.duplicateInstance {
					workers += worker("i-0123456789abcdef9", sessionID, identity.String(), "<privateIpAddress>10.0.0.8</privateIpAddress><ipAddress>192.0.2.8</ipAddress>")
				}
				if test.hidden {
					workers += worker("i-0123456789abcdef1", "1123456789abcdef0123456789abcdef", "other", "")
				}
				_, _ = fmt.Fprintf(response, `<DescribeInstancesResponse><reservationSet><item><instancesSet>%s</instancesSet></item></reservationSet></DescribeInstancesResponse>`, workers)
			}))
			defer api.Close()
			t.Setenv("AWS_ENDPOINT_URL", api.URL)
			config := core.DefaultConfig()
			config.Targets = map[string]core.TargetTemplate{}
			for i, target := range test.targets {
				config.Targets[string(rune('a'+i))] = target
			}
			controller := Controller{Config: config, State: core.NewStateState()}
			marker := test.marker
			if marker == "" {
				marker = "b"
			}
			hosts := &recoveryHosts{markers: map[string]string{sessionID: bareMarker(sessionID, marker, identity.String(), "-")}, failLogin: test.failLogin}
			if test.absent {
				hosts.markers[sessionID] = ""
			}
			var scan core.OrphanScan
			if test.namedScan {
				var err error
				scan, err = controller.ScanOrphanWorkersOnTarget("a", hosts.executor(t), false)
				requireNoError(t, err)
			} else {
				scan = controller.ScanOrphanWorkers(hosts.executor(t), false)
			}
			var rows []string
			for _, candidate := range scan.Candidates {
				rows = append(rows, candidate.TargetTemplateID)
				if (candidate.Ownership == nil) != test.unmarked || !slices.Equal(candidate.OtherTargets, test.others) {
					t.Errorf("unexpected ownership or alternative targets: %+v", candidate)
				}
				if test.address != "" {
					address := candidate.Locator.(core.TargetLocatorAwsEc2).Address
					if address == nil || *address != test.address {
						t.Errorf("lost working address: %+v", candidate)
					}
				}
			}
			if !slices.Equal(rows, test.rows) || int(described.Load()) != test.describes || len(hosts.reads) != test.reads {
				t.Fatalf("rows %q, %d describes, marker reads %q, warnings %q", rows, described.Load(), hosts.reads, scan.Warnings)
			}
			if test.denyDescribe != "" {
				if len(scan.Warnings) != 1 || !strings.Contains(scan.Warnings[0].English(), "UnauthorizedOperation") {
					t.Errorf("expected permission warning, got %q", scan.Warnings)
				}
				named, err := controller.ScanOrphanWorkersOnTarget(rows[0], hosts.executor(t), false)
				requireNoError(t, err)
				if len(named.Candidates) != 1 || named.Candidates[0].Ownership == nil {
					t.Errorf("named rescan lost worker: %+v", named)
				}
			} else if test.unmarked && !test.namedScan && !test.absent {
				// Every login that lists the worker failed to read its marker,
				// which only the full listing reports. A login whose target
				// gives no address does not try.
				if len(scan.Warnings) != 1 || !strings.Contains(scan.Warnings[0].English(), "status 255") {
					t.Errorf("expected a warning about the unread marker, got %q", scan.Warnings)
				}
			} else if len(scan.Warnings) != 0 {
				t.Errorf("unexpected warnings: %q", scan.Warnings)
			}
			if !strings.Contains(test.denyDescribe, "fixture") {
				named, err := controller.scanOrphanWorkersOnTarget("a", hosts.executor(t), false)
				requireNoError(t, err)
				chosen, err := controller.chooseOrphan(&named, sessionID, "a", nil, false, false, hosts.executor(t))
				if (err == nil) != (test.refusal == "") || err != nil && !strings.Contains(err.Error(), test.refusal) || err == nil && chosen.Resource() != named.Candidates[0].Resource() {
					t.Errorf("without a resource: chose %+v, want the refusal %q: %v", chosen, test.refusal, err)
				}
				// No login of target a read the marker: adoption says so, and
				// does not offer --resource or another target, which cannot
				// help it.
				if test.unmarked && !test.absent {
					profile, bundle := "codex", "project"
					err := controller.adoptOrphanWorker(context.Background(), sessionID, "a", &profile, &bundle, false, hosts.executor(t))
					if err == nil || !strings.Contains(err.Error(), "cannot read the ownership marker") || strings.Contains(err.Error(), "--resource") {
						t.Errorf("adoption of an unread worker: %v", err)
					}
				}
				// A command that names the resource asks no other target, so it
				// needs no executor.
				// A cancelled command stops while it asks the other target,
				// instead of taking that target to list nothing.
				if test.asks {
					stall.Store(true)
					cancelled := hosts.executor(t)
					cancelled.cancelled = func() bool { return true }
					_, err := controller.chooseOrphan(&named, sessionID, "a", nil, false, false, cancelled)
					stall.Store(false)
					if !errors.Is(err, context.Canceled) && !errors.Is(err, core.ErrOperationCancelled) {
						t.Errorf("a cancelled command asking target b: %v", err)
					}
				}
				// A cancel or a deadline that cuts short b's marker read, after b
				// listed its instances, is no answer that b lacks the marker.
				for _, deadline := range []bool{false, true} {
					if !test.asks || test.denyDescribe != "" {
						break
					}
					var stopped atomic.Bool
					cut := hosts.executor(t)
					listed := cut.execute
					cut.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
						if strings.Contains(strings.Join(command.Args, " "), "ownership.json") {
							stopped.Store(true)
							return core.CommandOutput{}, errors.New("the marker read was cut short")
						}
						return listed(command)
					}
					want := core.ErrOperationCancelled
					if deadline {
						cut.expired, want = stopped.Load, context.DeadlineExceeded
					} else {
						cut.cancelled = stopped.Load
					}
					chosen, err := controller.chooseOrphan(&named, sessionID, "a", nil, false, false, cut)
					if !stopped.Load() || !errors.Is(err, want) || chosen.Locator != nil {
						t.Errorf("a command stopped (deadline %t) while target b read the marker chose %+v: %v", deadline, chosen, err)
					}
				}
				resource := named.Candidates[0].Resource()
				if chosen, err := controller.chooseOrphan(&named, sessionID, "a", &resource, false, false, nil); err != nil || chosen.Resource() != resource {
					t.Errorf("with the resource %q: chose %+v: %v", resource, chosen, err)
				}
				// A destroy removes the instance only when the caller names it,
				// and gives the command through this target, which reached it:
				// the one its marker names can have another account or lack
				// access (#2659). Whatever that one would answer, the destroy
				// refuses alike, so it lists through this target alone.
				before := described.Load()
				err = store.WorkerTestScope(t.Context(), sessionID, func(ctx context.Context) error {
					_, err := controller.DestroyOrphanWorker(ctx, sessionID, "a", nil, sessionID, false, hosts.executor(t))
					return err
				})
				if command := RecoveryDestroyCommand(sessionID, "a", &resource, false); err == nil || !strings.Contains(err.Error(), command) || !strings.Contains(err.Error(), "only when --resource names it") {
					t.Errorf("a destroy without --resource did not give %q: %v", command, err)
				}
				if listed := described.Load() - before; listed != 1 {
					t.Errorf("a destroy without --resource listed %d times", listed)
				}
				if _, err := controller.chooseOrphan(&named, sessionID, "a", nil, false, true, nil); err == nil || !strings.Contains(err.Error(), "only when --resource names it") {
					t.Errorf("a destroy without --resource chose a worker: %v", err)
				}
				if chosen, err := controller.chooseOrphan(&named, sessionID, "a", &resource, false, true, nil); err != nil || chosen.Resource() != resource {
					t.Errorf("the suggested destroy of %q chooses %+v: %v", resource, chosen, err)
				}
			}
			if test.hidden && scan.HiddenOtherInstances != 1 {
				t.Errorf("hidden = %d", scan.HiddenOtherInstances)
			}
			if test.duplicateInstance {
				named, err := controller.ScanOrphanWorkersOnTarget(rows[0], hosts.executor(t), false)
				requireNoError(t, err)
				if len(named.Candidates) != 2 || named.Candidates[0].Resource() != scan.Candidates[0].Resource() || named.Candidates[1].Resource() != scan.Candidates[1].Resource() {
					t.Errorf("named rescan instance mismatch: full=%+v named=%+v", scan.Candidates, named.Candidates)
				}
			}
		})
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
	scan := core.OrphanScan{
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

// Hard-won: 4f38727b: removing a recovered worker left its Podman workspace volume behind
func TestClosingAnAdoptedPodmanWorkerRemovesItsWorkspaceVolume(t *testing.T) {
	// The target's settings no longer say that the workspace is in a volume;
	// the container does (#2444).
	const session = "0123456789abcdef0123456789abcdef"
	container, err := core.ResourceName(session)
	requireNoError(t, err)
	volume := container + "-workspace"
	layer := recoveryContainer(core.PodmanWorkspaceStorageContainerLayer{})
	box := core.SshConnection{Host: "box.test"}
	for name, test := range map[string]struct {
		template core.TargetTemplate
		locator  core.TargetLocator
	}{
		"local": {core.TargetTemplateLocalPodman{ContainerTemplate: layer}, core.TargetLocatorLocalPodman{ContainerID: container}},
		"SSH":   {core.TargetTemplateSshPodman{SSH: box, ContainerTemplate: layer}, core.TargetLocatorSshPodman{Host: box.Host, ContainerID: container}},
	} {
		var inspected []string
		executor := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
			inspected = append(inspected, command.Program+" "+strings.Join(command.Args, " "))
			return core.CommandOutput{Stdout: fmt.Appendf(nil, `[{"Type":"volume","Name":%q,"Source":"/volumes/x/_data","Destination":"/workspace/%s","RW":true}]`, volume, session)}, nil
		}}
		locator, err := adoptedWorkspaceStorage(test.template, test.locator, session, "box", executor)
		requireNoError(t, err)
		if len(inspected) != 1 || !strings.Contains(inspected[0], "inspect") || strings.HasPrefix(inspected[0], "ssh ") != (name == "SSH") {
			t.Fatalf("%s: commands %q", name, inspected)
		}
		backend, err := recoveryBackendLocator(test.template, locator, session)
		requireNoError(t, err)
		plan, err := targets.ClosePlan(&backend, session)
		requireNoError(t, err)
		if !slices.ContainsFunc(plan.Scripts(), func(command core.CommandSpec) bool {
			script := strings.Join(command.Args, " ")
			return strings.Contains(script, "podman volume rm") && strings.Contains(script, volume)
		}) {
			t.Fatalf("%s: the close plan does not remove the workspace volume: %+v", name, plan)
		}
	}
}

func TestAdoptionReadsTheContainerWorkspaceOnlyFromAnAnswer(t *testing.T) {
	// An engine or SSH that cannot run the probe also exits non-zero; that is
	// not a container without `/workspace/<session id>` (#3025).
	const session = "0123456789abcdef0123456789abcdef"
	container, err := core.ResourceName(session)
	requireNoError(t, err)
	workspace, err := core.NewContainerWorkspace(session)
	requireNoError(t, err)
	ssh := core.SshTarget{Destination: "box.test"}
	backends := map[string]core.TargetsTargetLocator{
		"docker":     {Kind: core.TargetsTargetLocatorLocalDocker, ContainerID: container},
		"SSH podman": {Kind: core.TargetsTargetLocatorSshPodman, SSH: &ssh, ContainerID: container},
	}
	for name, test := range map[string]struct {
		output core.CommandOutput
		want   *string
		fails  bool
	}{
		"present":             {output: core.CommandOutput{Stdout: []byte("present\n")}, want: &workspace},
		"absent":              {output: core.CommandOutput{Stdout: []byte("absent\n")}},
		"engine refuses exec": {output: core.CommandOutput{Status: 1, Stderr: []byte("Error response from daemon: permission denied\n")}, fails: true},
		"SSH transport fails": {output: core.CommandOutput{Status: 255, Stderr: []byte("ssh: connect to host box.test port 22: Connection refused\n")}, fails: true},
		"no answer":           {output: core.CommandOutput{}, fails: true},
	} {
		for kind, backend := range backends {
			executor := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
				if line := command.Program + " " + strings.Join(command.Args, " "); !strings.Contains(line, " exec ") || !strings.Contains(line, workspace) {
					t.Fatalf("%s/%s: command %s %q does not probe %s in the container", name, kind, command.Program, command.Args, workspace)
				}
				return test.output, nil
			}}
			got, err := adoptedContainerWorkspace(&backend, session, executor)
			if test.fails {
				if err == nil {
					t.Errorf("%s/%s: workspace %v, want an error", name, kind, got)
				}
				continue
			}
			requireNoError(t, err)
			if (got == nil) != (test.want == nil) || got != nil && *got != *test.want {
				t.Errorf("%s/%s: workspace %v, want %v", name, kind, got, test.want)
			}
		}
	}
}

func TestRecoveryDockerScanAcceptsJSONLinesAndBuildsADockerLocator(t *testing.T) {
	template := core.TargetTemplateLocalDocker{ContainerTemplate: recoveryContainer(core.PodmanWorkspaceStoragePodmanVolume{})}
	session := "0123456789abcdef0123456789abcdef"
	container, err := core.MoveResourceName(session, "a-move")
	requireNoError(t, err)
	output := fmt.Sprintf("{\"Names\":\"other/alias, %s\",\"Labels\":\"dev.mj.managed=true,dev.mj.session=%s,dev.mj.instance=abc123\"}\n{\"Labels\":\"dev.mj.managed=false,dev.mj.session=ignored\"}\n", container, session)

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
		"BlockDeviceMappings": []any{
			map[string]any{"DeviceName": "/dev/xvda", "Ebs": map[string]any{"VolumeId": "vol-root", "DeleteOnTermination": true}},
			map[string]any{"DeviceName": "/dev/sdf", "Ebs": map[string]any{"VolumeId": "vol-data", "DeleteOnTermination": false}},
			map[string]any{"DeviceName": "/dev/sdg", "Ebs": map[string]any{"VolumeId": "vol-unsaid"}},
			map[string]any{"DeviceName": "/dev/sdh"},
		},
	}, map[string]any{
		"InstanceId": "i-no-disks",
		"Tags": []any{
			map[string]any{"Key": "dev.mj.managed", "Value": "true"},
			map[string]any{"Key": "dev.mj.session", "Value": "11111111111111111111111111111111"},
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
	if len(candidates) != 2 {
		t.Fatalf("candidates = %+v", candidates)
	}
	yes, no := true, false
	wantDisks := []core.RecoveryDisk{
		{VolumeID: "vol-root", Device: "/dev/xvda", DeleteOnTermination: &yes},
		{VolumeID: "vol-data", Device: "/dev/sdf", DeleteOnTermination: &no},
		{VolumeID: "vol-unsaid", Device: "/dev/sdg"},
	}
	// An instance whose EBS volumes the scan read and found none still reports
	// that it read them, which is not the same as a report that read nothing.
	for i, want := range [][]core.RecoveryDisk{wantDisks, {}} {
		storage := retainedStorage(nil, &candidates[i], nil, candidates[i].SessionID, nil)
		if storage == nil || !reflect.DeepEqual(storage.Disks, want) || storage.Mounts != nil || storage.Unread != nil {
			t.Errorf("candidate %d: storage = %+v, want disks %+v", i, storage, want)
		}
	}
	if candidates[0].InstanceID == nil || *candidates[0].InstanceID != "qa0916" {
		t.Fatalf("instance = %v", candidates[0].InstanceID)
	}
	ec2, ok := candidates[0].Locator.(core.TargetLocatorAwsEc2)
	if !ok || ec2.InstanceID != "i-exact" || ec2.Address == nil || *ec2.Address != "10.0.0.7" {
		t.Fatalf("locator = %+v", candidates[0].Locator)
	}
}

func TestRecoveryWarningsAndMissingOrphanInFrench(t *testing.T) {
	fr := l10n.For("fr")
	warning := moveHeldNote(&core.RecoveryCandidate{TargetTemplateID: "host", Locator: core.TargetLocatorLocalBare{}}, &store.MoveHeldEnvironment{SessionID: "abc"})
	scan := orphanScan{OrphanScan: core.OrphanScan{Warnings: []l10n.Message{warning}}}
	const want = "cible host : le worker a été écarté car un déplacement inachevé de la session abc en a encore besoin. Attendez la fin du déplacement ou réessayez."
	if got := scan.In(fr).Warnings[0]; got != want {
		t.Errorf("French warning = %q", got)
	}
	err := noManagedOrphan(&scan, "abc", "host", nil)
	if _, ok := core.RefusalOf(err); !ok {
		t.Fatalf("expected refusal, got %v", err)
	}
	if got := fr.Reason(err); got != "aucun orphelin géré abc trouvé sur la cible \"host\" ; "+want {
		t.Errorf("French refusal = %q", got)
	}
}

// A marker read that did not run, such as an SSH or engine failure, is no
// answer that the worker has no marker. Adoption then took the default
// workspace and GitHub credential policy instead of the recorded ones (#3052).
func TestRecoveryMarkerReadIsAnAnswerOnlyWhenTheTargetGaveOne(t *testing.T) {
	const session = "0123456789abcdef0123456789abcdef"
	container, err := core.ResourceName(session)
	requireNoError(t, err)
	ssh := core.SshTarget{Destination: "box.test"}
	backends := map[string]core.TargetsTargetLocator{
		"docker":     {Kind: core.TargetsTargetLocatorLocalDocker, ContainerID: container},
		"SSH podman": {Kind: core.TargetsTargetLocatorSshPodman, SSH: &ssh, ContainerID: container},
		"bare SSH":   {Kind: core.TargetsTargetLocatorSshBare, SSH: &ssh},
	}
	marker := bareMarker(session, "t", "i", "")
	own := ownershipMarker(session, "t", "i")
	for name, test := range map[string]struct {
		output  core.CommandOutput
		err     error
		present bool
		// unread is what the reason peer.json was not used says.
		unread string
		fails  bool
	}{
		"absent":                           {output: core.CommandOutput{Stdout: []byte("absent\n")}},
		"a marker":                         {output: core.CommandOutput{Stdout: presentMarker(marker)}, present: true},
		"a marker that says absent":        {output: core.CommandOutput{Stdout: presentMarker("absent\n")}, fails: true},
		"an untagged marker":               {output: core.CommandOutput{Stdout: []byte(marker)}, fails: true},
		"engine refuses exec":              {output: core.CommandOutput{Status: 1, Stderr: []byte("Error response from daemon: container is not running\n")}, fails: true},
		"SSH transport fails":              {output: core.CommandOutput{Status: 255, Stderr: []byte("ssh: connect to host box.test port 22: Connection refused\n")}, fails: true},
		"the executor fails":               {err: errors.New("ssh: executable file not found"), fails: true},
		"no answer":                        {fails: true},
		"a marker that is broken":          {output: core.CommandOutput{Stdout: presentMarker(`{"version":3,`)}, fails: true},
		"another session's":                {output: core.CommandOutput{Stdout: presentMarker(bareMarker("fedcba9876543210fedcba9876543210", "t", "i", ""))}, fails: true},
		"no answer about peer metadata":    {output: core.CommandOutput{Stdout: presentMarker(own)}, fails: true},
		"another answer about it":          {output: core.CommandOutput{Stdout: presentMarker(own + `"maybe"`)}, fails: true},
		"no peer metadata, then more":      {output: core.CommandOutput{Stdout: presentMarker(withoutPeer(own) + "{}")}, fails: true},
		"unreadable, then more":            {output: core.CommandOutput{Stdout: presentMarker(own + "\n\"unreadable\"\n{}")}, fails: true},
		"a marker and peer metadata":       {output: core.CommandOutput{Stdout: presentMarker(bareMarker(session, "t", "i", "/srv/"+session))}, present: true},
		"peer metadata that is unreadable": {output: core.CommandOutput{Stdout: presentMarker(own + "\n\"unreadable\"\n")}, present: true, unread: "could not be read"},
		"a cat that failed at once":        {output: core.CommandOutput{Stdout: presentMarker(own + "\n\"present\"\n\n\"unreadable\"\n")}, present: true, unread: "could not be read"},
		"a cat that failed part way":       {output: core.CommandOutput{Stdout: presentMarker(own + "\n\"present\"\n{\"session_id\":\"" + session + "\"}\n\"unreadable\"\n")}, present: true, unread: "could not be read"},
		"no last answer":                   {output: core.CommandOutput{Stdout: presentMarker(own + "\n\"present\"\n{\"session_id\":\"" + session + "\"}")}, present: true, unread: "trailing data"},
		"empty peer metadata":              {output: core.CommandOutput{Stdout: presentMarker(withPeer(own, ""))}, present: true, unread: "not valid"},
		"blank peer metadata":              {output: core.CommandOutput{Stdout: presentMarker(withPeer(own, " \n"))}, present: true, unread: "not valid"},
		"null peer metadata":               {output: core.CommandOutput{Stdout: presentMarker(withPeer(own, "null"))}, present: true, unread: "not valid"},
		"torn peer metadata":               {output: core.CommandOutput{Stdout: presentMarker(withPeer(own, `{"session_id":`))}, present: true, unread: "not valid"},
		"peer metadata and more":           {output: core.CommandOutput{Stdout: presentMarker(withPeer(own, `{"session_id":"`+session+`"}{}`))}, present: true, unread: "trailing data"},
		"another session's peer metadata":  {output: core.CommandOutput{Stdout: presentMarker(withPeer(own, `{"session_id":"fedcba9876543210fedcba9876543210","workspace":"/srv/x"}`))}, present: true, unread: "names session"},
	} {
		for kind, backend := range backends {
			executor := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
				if command.Purpose != "read worker ownership marker" {
					t.Fatalf("%s/%s: unexpected command %s %q", name, kind, command.Program, command.Args)
				}
				return test.output, test.err
			}}
			got, workspace, present, err := readRecoveryMarker(&backend, ".local/share/hel/workers/"+session, session, executor)
			if test.fails {
				if err == nil {
					t.Errorf("%s/%s: present %v, want an error", name, kind, present)
				}
				continue
			}
			requireNoError(t, err)
			if present != test.present || present && got.SessionID != session {
				t.Errorf("%s/%s: present %v, marker %+v", name, kind, present, got)
			}
			if (workspace.unread == nil) != (test.unread == "") || workspace.unread != nil && !strings.Contains(workspace.unread.Error(), test.unread) {
				t.Errorf("%s/%s: peer.json unread %v, want %q", name, kind, workspace.unread, test.unread)
			}
		}
	}
}

// A worker whose marker could not be read is listed with a warning, and its
// adoption fails even with --profile and --bundle: the marker also holds the
// workspace and the GitHub credential policy, which no flag replaces (#3052).
// The adoption says so first, and asks for a flag only when the flag is also
// needed.
func TestAWorkerWhoseMarkerCouldNotBeReadIsListedButNotAdopted(t *testing.T) {
	if !isolatedScan(t) {
		return
	}
	installIsolatedWriter(t)
	identity, err := store.OwnershipIdentity()
	requireNoError(t, err)
	const sessionID = "0123456789abcdef0123456789abcdef"
	own, moved := resourceName(sessionID), resourceName(sessionID)+"-move-a7937b64b8caa58f"
	mine := identity.String()
	type container struct {
		name, instance string
		// readable gives the container a marker that can be read.
		readable bool
	}
	scanOf := func(containers []container) (Controller, *ctlTestExecutor) {
		config := core.DefaultConfig()
		config.Targets["local"] = core.TargetTemplateLocalPodman{ContainerTemplate: recoveryContainer(core.PodmanWorkspaceStoragePodmanVolume{})}
		listed := []any{}
		for _, container := range containers {
			row := listedContainer(sessionID, container.name)
			if container.instance != "" {
				row["Labels"].(map[string]any)["dev.mj.instance"] = container.instance
			}
			listed = append(listed, row)
		}
		listing, err := json.Marshal(listed)
		requireNoError(t, err)
		return Controller{Config: config, State: core.NewStateState()}, &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
			switch {
			case command.Program == "podman" && len(command.Args) > 0 && command.Args[0] == "ps":
				return core.CommandOutput{Stdout: listing}, nil
			case command.Purpose == "read worker ownership marker":
				for _, container := range containers {
					if container.readable && slices.Contains(command.Args, container.name) {
						return core.CommandOutput{Stdout: presentMarker(bareMarker(sessionID, "local", container.instance, ""))}, nil
					}
				}
				return core.CommandOutput{Status: 125, Stderr: []byte("Error: can only create exec sessions on running containers\n")}, nil
			}
			t.Fatalf("unexpected command %s %q", command.Program, command.Args)
			return core.CommandOutput{}, nil
		}}
	}
	profile, bundle := "codex", "project"
	for name, test := range map[string]struct {
		containers []container
		// flag is whether an adoption without --all-instances is also told
		// that it needs it.
		flag bool
		// widened is what an adoption with --all-instances says instead, when
		// it reaches a worker whose marker was read.
		widened string
	}{
		"no instance label":          {containers: []container{{name: own}}},
		"another instance's":         {containers: []container{{name: own, instance: "other"}}, flag: true},
		"this instance's":            {containers: []container{{name: own, instance: mine}}},
		"beside another's readable":  {containers: []container{{name: own, instance: mine}, {name: moved, instance: "other", readable: true}}, widened: "add --resource with the one you mean"},
		"beside another's, unread":   {containers: []container{{name: own, instance: mine}, {name: moved, instance: "other"}}},
		"two other instances' alike": {containers: []container{{name: own, instance: "other"}, {name: moved, instance: "third"}}, flag: true},
	} {
		controller, executor := scanOf(test.containers)
		for _, allInstances := range []bool{false, true} {
			err := controller.adoptOrphanWorker(context.Background(), sessionID, "local", &profile, &bundle, allInstances, executor)
			if allInstances && test.widened != "" {
				if err == nil || !strings.Contains(err.Error(), test.widened) {
					t.Errorf("%s: adoption with all instances: %v", name, err)
				}
				continue
			}
			flag := test.flag && !allInstances
			if err == nil || !strings.Contains(err.Error(), "cannot read the ownership marker") || !strings.Contains(err.Error(), "running containers") ||
				strings.Contains(err.Error(), "--all-instances") != flag || strings.Contains(err.Error(), "older build") {
				t.Errorf("%s: adoption with all instances %v: %v", name, allInstances, err)
			}
		}
		if _, tracked := controller.State.Sessions.Get(sessionID); tracked {
			t.Fatalf("%s: the failed adoption recorded the session", name)
		}
	}

	controller, executor := scanOf([]container{{name: own}})
	scan := controller.ScanOrphanWorkers(executor, true)
	if len(scan.Candidates) != 1 || scan.Candidates[0].Ownership != nil || len(scan.Warnings) != 1 ||
		!strings.Contains(scan.Warnings[0].In(l10n.For("en")), "running containers") {
		t.Fatalf("scan: %+v", scan)
	}
	// The listing hides a worker whose creator is unknown, and only the
	// listing warns about it.
	if hidden := controller.ScanOrphanWorkers(executor, false); len(hidden.Candidates) != 0 || hidden.HiddenOtherInstances != 1 || len(hidden.Warnings) != 0 {
		t.Fatalf("scan of this instance: %+v", hidden)
	}
	// A destroy needs no marker, so it is told to widen the scope.
	named, err := controller.scanOrphanWorkersOnTarget("local", executor, true)
	requireNoError(t, err)
	_, err = controller.chooseOrphan(&named, sessionID, "local", &own, false, true, executor)
	if err == nil || !strings.Contains(err.Error(), "pass --all-instances") || !strings.Contains(err.Error(), "running containers") || strings.Contains(err.Error(), "older build") {
		t.Fatalf("destroy without all instances: %v", err)
	}
	// Another session's command does not report this worker.
	err = controller.adoptOrphanWorker(context.Background(), "fedcba9876543210fedcba9876543210", "local", &profile, &bundle, true, executor)
	if err == nil || strings.Contains(err.Error(), "running containers") {
		t.Fatalf("adoption of another session: %v", err)
	}
}

func projectAdoption(t *testing.T, config core.Config) func() error {
	installIsolatedWriter(t)
	identity, err := store.OwnershipIdentity()
	requireNoError(t, err)
	const id = core.LatchRelaySession
	config.Targets["box"] = core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "box.test"}, WorkspacePrefix: "/srv", Permissions: core.PermissionModeGuardian}
	requireNoError(t, config.Save())
	bin := t.TempDir()
	core.InstallFakeCommand(bin, "ssh", LatchRelayProxyCommand(t.TempDir())+"\n")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	c := Controller{Config: config, State: core.NewStateState()}
	host := bareMarkerHost(map[string]string{id: bareMarker(id, "box", identity.String(), "/srv/"+id)}, nil)
	// Config-only projects resolve their local checkout through this executor.
	markerCommand := host.execute
	host.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
		if command.Program == "git" {
			return projectCatalogExecutor().Execute(command)
		}
		return markerCommand(command)
	}
	return func() error { return c.adoptOrphanWorker(context.Background(), id, "box", nil, nil, false, host) }
}

func requireProjectAdoptionRefused(t *testing.T, err error) {
	t.Helper()
	if refusal, ok := core.RefusalOf(err); !ok || refusal.Kind() != core.RefusalKindPrecondition || !strings.Contains(err.Error(), `project "project" changed or is no longer saved`) {
		t.Errorf("expected project refusal, got %v", err)
	}
	durable, err := store.LoadState()
	requireNoError(t, err)
	if durable.Sessions.Len() != 0 {
		t.Fatal("adoption recorded a session")
	}
}

func TestAdoptionRefusesAProjectHiddenByRemoval(t *testing.T) {
	if !isolatedScan(t) {
		return
	}
	config := registrationConfig()
	adopt := projectAdoption(t, config)
	saveProject(t, "project", config.Bundles["project"])
	_, err := RemoveBundle("project")
	requireNoError(t, err)
	if _, shown := catalogShows(t, "project"); shown {
		t.Fatal("removed project still visible")
	}
	requireProjectAdoptionRefused(t, adopt())
}

// adoptPausedBeforeInstall runs adopt, runs during while it waits at the
// install decision, and returns what adopt returned.
func adoptPausedBeforeInstall(t *testing.T, adopt func() error, during func()) error {
	t.Helper()
	const hook = "adoption_cut_before_install"
	dir := t.TempDir()
	core.EnableTestHooks()
	t.Setenv("MJ_CHAOS_ISOLATED", "1")
	t.Setenv("MJ_TEST_HOOK", hook)
	t.Setenv("MJ_TEST_HOOK_DIR", dir)
	done := make(chan error, 1)
	go func() { done <- adopt() }()
	for {
		if _, err := os.Stat(filepath.Join(dir, hook+".reached")); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("adoption returned before reaching install: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	during()
	requireNoError(t, os.WriteFile(filepath.Join(dir, hook+".continue"), nil, 0600))
	return <-done
}

func TestAdoptionRefusesAConfiguredProjectRemovedBeforeInstall(t *testing.T) {
	if !isolatedScan(t) {
		return
	}
	adopt := projectAdoption(t, registrationConfig())
	result := adoptPausedBeforeInstall(t, adopt, func() {
		_, err := RemoveBundle("project")
		requireNoError(t, err)
	})
	requireProjectAdoptionRefused(t, result)
}

// A project removed and saved again under its ID for another repository
// while the adoption prepares is no longer the project the adoption read,
// although its ID shows a visible catalog row again.
func TestAdoptionRefusesACatalogProjectReplacedUnderItsIDBeforeInstall(t *testing.T) {
	if !isolatedScan(t) {
		return
	}
	config := registrationConfig()
	original := config.Bundles["project"]
	adopt := projectAdoption(t, config)
	saveProject(t, "project", original)
	result := adoptPausedBeforeInstall(t, adopt, func() {
		_, err := RemoveBundle("project")
		requireNoError(t, err)
		replacement := cloneBundle(original)
		replacement.Repositories[0].Github = ctlStr("owner/replacement")
		saveProject(t, "project", replacement)
		if _, shown := catalogShows(t, "project"); !shown {
			t.Fatal("the replacement is not shown under the reused ID")
		}
	})
	requireProjectAdoptionRefused(t, result)
}

func TestAdoptionAcceptsAVisibleCatalogOnlyProject(t *testing.T) {
	if !isolatedScan(t) {
		return
	}
	config := registrationConfig()
	bundle := config.Bundles["project"]
	delete(config.Bundles, "project")
	adopt := projectAdoption(t, config)
	project, err := mjimport.Snapshot(&bundle, projectCatalogExecutor(), false)
	requireNoError(t, err)
	_, err = store.StoreCatalogProject("project", &project, true)
	requireNoError(t, err)
	requireNoError(t, adopt())
	durable, err := store.LoadState()
	requireNoError(t, err)
	if session, ok := durable.Sessions.Get(core.LatchRelaySession); !ok || session.BundleID != "project" {
		t.Fatal("adoption did not record the catalog project")
	}
}

func TestAdoptionRefusesAProjectSavedAgainFromAMovedCheckoutBeforeInstall(t *testing.T) {
	for _, tc := range []struct {
		name      string
		cataloged bool
	}{{"cataloged", true}, {"config_only", false}} {
		t.Run(tc.name, func(t *testing.T) {
			if !isolatedScan(t) {
				return
			}
			t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
			dir := t.TempDir()
			convGit(t, dir, "-c", "user.name=t", "-c", "user.email=t@t", "init")
			convGit(t, dir, "remote", "add", "origin", "https://github.com/owner/a.git")
			config := registrationConfig()
			bundle := config.Bundles["project"]
			bundle.Repositories[0].Github = nil
			bundle.Repositories[0].Local = &dir
			adopt := projectAdoption(t, config)
			if tc.cataloged {
				saveProject(t, "project", bundle)
			}
			before, err := mjimport.Snapshot(&bundle, projectCatalogExecutor(), false)
			requireNoError(t, err)
			result := adoptPausedBeforeInstall(t, adopt, func() {
				_, err := RemoveBundle("project")
				requireNoError(t, err)
				convGit(t, dir, "remote", "set-url", "origin", "https://github.com/owner/b.git")
				saveProject(t, "project", bundle)
				after, shown := catalogShows(t, "project")
				if !shown || !before.Bundle.SameRepositoryDefinition(after.Bundle) {
					t.Fatal("expected the same checkout under the reused ID")
				}
				oldKey, err := before.Key()
				requireNoError(t, err)
				newKey, err := after.Key()
				requireNoError(t, err)
				if oldKey == newKey {
					t.Fatal("changing origin did not change the project key")
				}
			})
			requireProjectAdoptionRefused(t, result)
		})
	}
}

// An HTTP reader may still be busy with an earlier worker wait when the
// controller needs the session. Admission must not wait for that reader.
func TestAdoptionAdmissionReplacesUnreadWorkerWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		progress, waiting := async.NewWatch(sessionruntime.AdoptionWait{
			Blockers: []l10n.Message{l10n.Msg("%s", "busy worker")}, WorkerIdle: true,
		})
		defer waiting.Close()
		control := AdoptionControl{LifecycleGate: core.NewRecoveryGate(), Progress: progress}
		holder, refusal := control.LifecycleGate.TryStart("session", core.BackgroundWorkDelegationDelivery)
		if refusal != nil {
			t.Fatal(refusal)
		}
		done := make(chan error, 1)
		go func() {
			admission, err := control.enterForeground(t.Context(), "session", "adoption install", core.ProcessExecutor{})
			admission.Release()
			done <- err
		}()
		synctest.Wait()
		holder.Release()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		wait := waiting.BorrowAndUpdate()
		if wait.WorkerIdle || len(wait.Blockers) != 1 || wait.Blockers[0].English() != "delegation delivery to stop" {
			t.Fatalf("expected only the admission blocker, got %+v", wait)
		}
	})
}

func TestRecoveryDestroyCommandLeadingDashInstance(t *testing.T) {
	t.Setenv(core.InstanceEnv, "-qa")
	resource := "worker one"
	got := RecoveryDestroyCommand("abc", "bare", &resource, true)
	want := "mj --instance=-qa recover destroy --session 'abc' --target 'bare' --confirm 'abc' --resource 'worker one' --all-instances"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
